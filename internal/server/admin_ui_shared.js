// What both admin pages need besides their own content: escaping, times,
// rendering without disturbing the reader, dialogs, messages, the log-in and
// the views behind the links at the top.
const ui = (() => {
  const $ = (id) => document.getElementById(id);

  // ---------- Text ----------
  const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
  const plural = (n, word) => `${Number(n || 0).toLocaleString()} ${word}${n === 1 ? '' : 's'}`;
  const nowSeconds = () => Date.now() / 1000;
  const absolute = (unix) => new Date(unix * 1000).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' });
  // Shown without the scheme, which nobody reads.
  const shortURL = (u) => String(u || '').replace(/^https?:\/\/(www\.)?/, '');
  // Only web addresses become links: a queued entry is whatever was typed.
  const link = (url, label) => (/^https?:\/\//i.test(url || '') ? `<a href="${esc(url)}" target="_blank" rel="noopener">${esc(label)}</a>` : esc(label));

  // "45 s", "12 min", "3 h 5 min", "1 day"; precise adds the seconds.
  function duration(seconds, precise = false) {
    const s = Math.max(0, Math.round(seconds));
    if (s < 60) return `${s} s`;
    const m = Math.floor(s / 60);
    if (m < 60) return precise && s % 60 ? `${m} min ${s % 60} s` : `${m} min`;
    const h = Math.floor(m / 60);
    if (h < 24) return m % 60 ? `${h} h ${m % 60} min` : `${h} h`;
    return plural(Math.floor(h / 24), 'day');
  }
  function ago(unix) {
    const s = nowSeconds() - unix;
    if (s < 60) return 'just now';
    // The minutes stop mattering after the first hour.
    return `${duration(s < 3600 ? s : Math.floor(s / 3600) * 3600)} ago`;
  }

  // Times are put in the page as elements that tick() fills in, so they keep
  // counting without the rows around them being rendered again.
  const timeElement = (unix, kind) => `<time data-t="${Number(unix)}" data-kind="${kind}" datetime="${new Date(unix * 1000).toISOString()}" title="${esc(absolute(unix))}"></time>`;
  const time = (unix) => (unix ? timeElement(unix, 'ago') : 'never');
  const elapsed = (unix) => timeElement(unix, 'elapsed');
  const countdown = (unix) => timeElement(unix, 'left');
  function tick(root = document) {
    for (const el of root.querySelectorAll('time[data-t]')) {
      const t = Number(el.dataset.t);
      const text = el.dataset.kind === 'ago' ? ago(t) : el.dataset.kind === 'left' ? duration(t - nowSeconds(), true) : duration(nowSeconds() - t);
      if (el.textContent !== text) el.textContent = text;
    }
  }
  setInterval(() => { if (!document.hidden) tick(); }, 1000);

  // Gives the focus to the control in root that does the same as btn did. If
  // there is none (its row was deleted), the section's heading gets it, so the
  // keyboard stays where it was.
  function refocus(root, btn) {
    const same = btn && root.querySelector(`[data-action="${CSS.escape(btn.dataset.action)}"][data-id="${CSS.escape(btn.dataset.id || '')}"]`);
    const target = same || root.querySelector('h2');
    if (target) target.focus({ preventScroll: true });
  }

  // Writes html into el, but only if it changed, and without losing the focus.
  const written = new WeakMap();
  function setHTML(el, html) {
    if (written.get(el) === html) return;
    const active = el.contains(document.activeElement) ? document.activeElement : null;
    const btn = active && active.closest('[data-action]');
    el.innerHTML = html;
    written.set(el, html);
    tick(el);
    if (active) refocus(el.closest('section') || el, btn);
  }

  // A list that starts with its first rows and a button for the rest.
  const openLists = new Set();
  const FIRST_ROWS = 8;
  function list(el, name, rows, empty) {
    if (!rows.length) { setHTML(el, `<p class="empty">${empty}</p>`); return; }
    const all = openLists.has(name) || rows.length <= FIRST_ROWS + 2;
    setHTML(el, `<ul class="list">${(all ? rows : rows.slice(0, FIRST_ROWS)).join('')}</ul>${
      all ? '' : `<button type="button" class="quiet more" data-action="show-all" data-id="${esc(name)}">Show all ${rows.length}</button>`}`);
  }

  // ---------- Notifications ----------
  const triggers = (ids) => (ids || []).join(', ');
  // Webhooks arrive with their address already masked ("webhook 123/••••").
  const webhook = (h) => (h.name ? `${h.name} (${h.url})` : h.url);

  // The ways live detection finds out about streams, as the server names them.
  const sourceNames = {
    'twitch-eventsub': 'Twitch EventSub', 'twitch-eventsub-reconcile': 'Twitch EventSub upkeep', 'twitch-poll': 'Twitch polling',
    'youtube-websub': 'YouTube WebSub', 'youtube-websub-renew': 'YouTube WebSub renewal', 'youtube-state-poll': 'YouTube watched videos',
    'youtube-discovery': 'YouTube playlists', 'youtube-members-discovery': 'YouTube members-only playlists', 'youtube-manual': 'YouTube manual checks',
    'youtube-search-audit': 'YouTube search audit', 'callback-probe': "This server's public address",
  };
  const sources = {
    // How detection is doing, and the sources that something is wrong with.
    summary(legs) {
      const down = legs.filter((l) => l.state === 'down').length;
      const quiet = legs.filter((l) => l.state === 'degraded').length;
      if (!down && !quiet) return '<p>Working normally.</p>';
      return (down ? `<p class="bad">${plural(down, 'source')} ${down === 1 ? 'is' : 'are'} down. Streams may be missed or found late.</p>` : '')
        + (quiet ? `<p class="warn">${plural(quiet, 'source')} ${quiet === 1 ? 'has' : 'have'} gone quiet.</p>` : '')
        + sources.list(legs.filter((l) => l.state === 'down' || l.state === 'degraded'));
    },
    list(legs) {
      const name = (l) => sourceNames[l.mechanism] || l.mechanism;
      const sorted = legs.slice().sort((a, b) => name(a).localeCompare(name(b)));
      return `<ul class="list">${sorted.map((l) => {
        const state = { down: '<div class="meta bad">Down</div>', degraded: '<div class="meta warn">Quiet</div>' }[l.state] || '';
        const detail = [l.detail ? esc(l.detail) : l.lastSuccess ? `Worked ${time(l.lastSuccess)}` : '', l.failures ? `failed ${plural(l.failures, 'time')} in a row` : ''].filter(Boolean).join(' · ');
        return `<li class="row"><div class="main"><div class="title" title="${esc(l.mechanism)}">${esc(name(l))}</div>${state}<div class="meta">${detail}</div></div></li>`;
      }).join('')}</ul>`;
    },
  };

  // ---------- Actions ----------
  // Buttons carry data-action and data-id; one listener serves them all, so
  // rendering a list again never leaves a button without its handler.
  const actions = {};
  let running = 0;
  document.addEventListener('click', (e) => {
    const btn = e.target.closest('button[data-action]');
    if (btn && !btn.disabled && actions[btn.dataset.action]) actions[btn.dataset.action](btn.dataset.id, btn);
  });
  // Runs fn with the button disabled, and shows what went wrong. A disabled
  // button loses the focus, so it is given back at the end.
  async function run(btn, fn) {
    const section = btn && document.activeElement === btn && btn.closest('section');
    if (btn) btn.disabled = true;
    running++;
    try { await fn(); } catch (e) { if (!e.signedOut) toast(e.message, 'error'); } finally {
      if (btn) btn.disabled = false;
      running--;
      if (section && document.activeElement === document.body) {
        if (btn.isConnected) btn.focus(); else refocus(section, btn);
      }
    }
  }

  // ---------- Messages ----------
  // Confirmations leave by themselves; errors stay until they are closed.
  function toast(message, kind = '') {
    const el = document.createElement('div');
    el.className = `toast ${kind}`;
    el.setAttribute('role', kind === 'error' ? 'alert' : 'status');
    el.append(Object.assign(document.createElement('span'), { textContent: message }));
    if (kind === 'error') {
      const close = Object.assign(document.createElement('button'), { type: 'button', className: 'quiet', textContent: 'Close' });
      close.addEventListener('click', () => el.remove());
      el.append(close);
    } else {
      setTimeout(() => el.remove(), 5000);
    }
    $('toasts').append(el);
    const passing = document.querySelectorAll('.toast:not(.error)');
    if (passing.length > 3) passing[0].remove();
  }

  // ---------- Dialogs ----------
  // Asks before something is done. Resolves to { ok, checked, text }: whether
  // to go ahead, the optional checkbox and the optional text field.
  function confirm({ title, message, okLabel, danger = true, checkbox = null, textLabel = '' }) {
    const d = document.createElement('dialog');
    d.setAttribute('aria-labelledby', 'confirm-title');
    d.innerHTML = `<form method="dialog">
      <h2 id="confirm-title">${esc(title)}</h2>
      <p>${esc(message)}</p>
      ${checkbox ? `<label class="check"><input type="checkbox" name="check"><span>${esc(checkbox.label)}<small>${esc(checkbox.hint)}</small></span></label>` : ''}
      ${textLabel ? `<label class="field"><span>${esc(textLabel)}</span><textarea name="text"></textarea></label>` : ''}
      <div class="buttons">
        <button type="submit" value="">Cancel</button>
        <button type="submit" value="ok" class="${danger ? 'danger-solid' : 'primary'}">${esc(okLabel)}</button>
      </div>
    </form>`;
    document.body.append(d);
    closeOnBackdrop(d);
    d.showModal();
    return new Promise((resolve) => d.addEventListener('close', () => {
      const f = d.querySelector('form').elements;
      resolve({ ok: d.returnValue === 'ok', checked: !!(f.check && f.check.checked), text: f.text ? f.text.value.trim() : '' });
      d.remove();
    }));
  }
  // The press has to start on the backdrop too, or selecting text in a field
  // and letting go outside would close the dialog.
  function closeOnBackdrop(d) {
    let pressed = false;
    d.addEventListener('mousedown', (e) => { pressed = e.target === d; });
    d.addEventListener('click', (e) => { if (pressed && e.target === d) d.close(''); });
  }

  // ---------- Log-in and requests ----------
  // Shows #login until a key is accepted and #app from then on. The key is
  // kept in localStorage, or only in memory when the box is unticked.
  // load(api) fetches and renders the page; it runs on logging in and on every
  // refresh.
  function session({ storageKey, base, load, onLogout }) {
    let memoryKey = '';
    let loadedAt = 0;
    const key = () => memoryKey || localStorage.getItem(storageKey) || '';
    const signedOut = () => Object.assign(new Error('not logged in'), { signedOut: true });

    function showLogin(error = '') {
      for (const d of document.querySelectorAll('dialog[open]')) d.close('');
      $('app').hidden = true;
      $('login').hidden = false;
      $('login-error').textContent = error;
      $('login-error').hidden = !error;
      $('login-key').focus();
    }
    function showPage() {
      loadedAt = nowSeconds();
      $('login').hidden = true;
      $('app').hidden = false;
      $('content').hidden = false;
      $('connection').hidden = true;
    }
    function forget() { memoryKey = ''; localStorage.removeItem(storageKey); loadedAt = 0; onLogout(); }

    // The server words its errors for the operator, as text or as {"error"}.
    async function api(method, route, body) {
      const sent = key();
      if (!sent) throw signedOut();
      const headers = { 'X-Admin-Key': sent };
      if (body !== undefined) headers['Content-Type'] = 'application/json';
      let res;
      try { res = await fetch(base + route, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) }); } catch { throw new Error('Could not reach the server.'); }
      if (res.status === 401 || res.status === 403) {
        forget();
        showLogin('That key was not accepted.');
        throw signedOut();
      }
      const text = res.status === 204 ? '' : await res.text();
      if (key() !== sent) throw signedOut(); // logged out in the meantime
      let data = null;
      try { data = text ? JSON.parse(text) : null; } catch { data = null; }
      if (!res.ok) throw new Error((data && data.error) || text.trim() || `The server answered ${res.status}.`);
      return data === null && text ? text : data;
    }

    // Fetches and shows the page's state. When that fails, a line above the
    // content says so and how old what is on screen is, until it works again.
    async function refresh() {
      if (!key()) { showLogin(); return; }
      try {
        await load(api);
        showPage();
      } catch (e) {
        if (e.signedOut) return;
        $('login').hidden = true;
        $('app').hidden = false;
        $('content').hidden = !loadedAt;
        $('connection').hidden = false;
        setHTML($('connection'), `${esc(e.message)} ${loadedAt ? `This is the state from ${esc(absolute(loadedAt))}.` : ''} Trying again every few seconds.`);
      }
    }

    $('login-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      const k = $('login-key').value.trim();
      const keep = $('login-keep').checked;
      const btn = $('login-form').querySelector('button');
      btn.disabled = true;
      // Tried from memory first: a key that is refused is never stored.
      memoryKey = k;
      try {
        await load(api);
        if (keep) { localStorage.setItem(storageKey, k); memoryKey = ''; } else localStorage.removeItem(storageKey);
        $('login-key').value = '';
        showPage();
      } catch (err) {
        if (!err.signedOut) { memoryKey = ''; showLogin(err.message); }
      } finally { btn.disabled = false; }
    });
    $('logout').addEventListener('click', () => { forget(); showLogin(); });

    // Runs refresh on a timer, sooner while the server cannot be reached, and
    // not while busy() says that rendering would get in the way.
    function keepFresh(ms, busy = () => false) {
      let last = Date.now();
      setInterval(() => {
        const failing = !$('connection').hidden;
        if (document.hidden || running || busy() || !key() || Date.now() - last < (failing ? 5000 : ms)) return;
        last = Date.now();
        refresh();
      }, 1000);
      document.addEventListener('visibilitychange', () => { if (!document.hidden && key()) { last = Date.now(); refresh(); } });
    }
    return { api, refresh, keepFresh, key };
  }

  // ---------- Views ----------
  // Each link at the top names a view in its address (#notifications), so a
  // view can be bookmarked and the back button works. "#help/restart" also
  // opens that topic. onShow(name) runs whenever a view is shown.
  function views(names, onShow) {
    let shown = '';
    let handled = ''; // the address last acted on: refreshing must not scroll
    function show() {
      const [want, topic] = location.hash.slice(1).split('/');
      const linkTo = (n) => document.querySelector(`nav.views a[href="#${n}"]`);
      const name = names.includes(want) && !linkTo(want).hidden ? want : names[0];
      for (const n of names) {
        $(`view-${n}`).hidden = n !== name;
        if (n === name) linkTo(n).setAttribute('aria-current', 'page'); else linkTo(n).removeAttribute('aria-current');
      }
      const target = topic && location.hash !== handled && $(`${name}-${topic}`);
      handled = location.hash;
      if (target) {
        target.open = true;
        window.scrollTo(0, 0);
        target.scrollIntoView({ block: 'nearest' });
        target.querySelector('summary').focus({ preventScroll: true });
      } else if (shown && shown !== name) window.scrollTo(0, 0);
      if (shown !== name) { shown = name; onShow(name); }
    }
    window.addEventListener('hashchange', () => { if (!$('content').hidden) show(); });
    return { show, reset: () => { shown = ''; handled = ''; } };
  }

  actions['show-all'] = (name) => { openLists.add(name); actions.rerender(); };

  return { $, esc, plural, absolute, shortURL, link, duration, time, elapsed, countdown, setHTML, list, actions, run, toast, confirm, closeOnBackdrop, session, views, sources, triggers, webhook };
})();
