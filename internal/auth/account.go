package auth

import (
	"sync"
	"time"
)

// The account-wide budget for wrong passwords: the first AccountFreeFailures
// against one username are free whatever their address, then one more is
// allowed every AccountFailureInterval. That is about a dozen guesses an hour
// at any one account from the whole internet, against hundreds of thousands
// with only the per-address lockout and a large enough address pool.
const (
	AccountFreeFailures    = 20
	AccountFailureInterval = 5 * time.Minute
	// KnownAddressTTL is how long a right password from an address keeps
	// that address trusted for the account, here and in the database's
	// record of sign-in addresses: as long as an idle session lives.
	KnownAddressTTL = 30 * 24 * time.Hour
	// trustedAddressTTL is KnownAddressTTL, for the in-memory half.
	trustedAddressTTL = KnownAddressTTL
	// maxTrustedAddresses bounds the addresses remembered per account. A mod
	// team rarely signs in from more; past it the least recent is forgotten.
	maxTrustedAddresses = 16
)

// AccountThrottle is the account-wide half of the defence against online
// password guessing. Lockout, keyed by (username, address), stops one address
// from guessing for long, but on its own it puts no ceiling on an attacker
// with many addresses: an IPv6 /48 is 65,536 /64s, each with its own free
// failures. This puts the ceiling on the account. Wrong passwords against a
// username, from wherever they come, draw on one budget (AccountFreeFailures,
// refilled by one every AccountFailureInterval); while it is empty a password
// check for that username from an unfamiliar address is turned away before
// any hashing, with the time until the next allowance.
//
// It is built so that a stranger cannot use it to lock the owners out of where
// they already sign in from:
//
//   - the wait it hands out is never more than one interval and never
//     escalates, and the budget refills on its own;
//   - an address the account is known to use is never held back by it: one
//     that gave the right password recently (Trusted, remembered here; its
//     typos do not spend the budget either) or, checked by the caller once
//     the budget is spent, one the database has on record for the account -
//     it gave the right password within KnownAddressTTL, or a session of the
//     account signed in from it. The record survives restarts and sign-outs,
//     so a mod team signing in from where it usually does never notices an
//     attack;
//   - sessions are not touched: the budget gates sign-in only. A signed-in
//     member's own password checks (change password, delete account) are
//     bounded per session instead, so a member can still change the password
//     during an attack, from wherever they are.
//
// What a determined stranger can do is keep the budget empty, by spending
// each allowance as soon as it frees. While that goes on, a sign-in from an
// address not on record - a member somewhere new, or whose address changed -
// is refused for as long as the attack lasts, not merely slowed: the
// stranger's script takes each allowance before the member's retry. The
// operator's unlock refills the budget, which buys about AccountFreeFailures
// attempts before the script drains it again.
//
// An allowance is reserved before the password is checked and given back if
// it was right, so a burst of concurrent guesses cannot all get through on the
// last one. Unknown usernames have a budget exactly like real ones, so the
// answer says nothing about which usernames exist.
//
// In memory, like Lockout: a restart forgets the budgets and the trusted
// addresses. The database's record of sign-in addresses survives it, and so
// does what it vouches for.
type AccountThrottle struct {
	mu      sync.Mutex
	entries map[string]*accountEntry
	now     func() time.Time
	sweeps  int
}

type accountEntry struct {
	// full is when the budget will be whole again. Every allowance spent
	// pushes it one interval later, and none is given while that would put
	// it more than AccountFreeFailures intervals ahead.
	full time.Time
	// trusted maps an address to when it last gave the right password.
	trusted map[string]time.Time
}

// NewAccountThrottle creates an empty throttle.
func NewAccountThrottle() *AccountThrottle {
	return &AccountThrottle{entries: map[string]*accountEntry{}, now: time.Now}
}

// Take reserves one wrong-password allowance for the account and returns
// zero, or reserves nothing and returns how long until one is free.
func (t *AccountThrottle) Take(account string) time.Duration {
	if t == nil {
		return 0
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	e := t.entry(account)
	next := later(e.full, now).Add(AccountFailureInterval)
	if over := next.Sub(now) - AccountFreeFailures*AccountFailureInterval; over > 0 {
		return over
	}
	e.full = next
	return 0
}

// Refund gives back an allowance Take reserved, for a password that turned
// out to be right or a check that never ran.
func (t *AccountThrottle) Refund(account string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.entries[account]; ok && !e.full.IsZero() {
		e.full = e.full.Add(-AccountFailureInterval)
	}
}

// Exhausted reports whether the account has no allowance left, without
// taking one.
func (t *AccountThrottle) Exhausted(account string) bool {
	if t == nil {
		return false
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[account]
	return ok && exhausted(e, now)
}

func exhausted(e *accountEntry, now time.Time) bool {
	return later(e.full, now).Add(AccountFailureInterval).Sub(now) > AccountFreeFailures*AccountFailureInterval
}

// Trust records that address gave the account's right password.
func (t *AccountThrottle) Trust(account, address string) {
	if t == nil || address == "" {
		return
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	e := t.entry(account)
	if e.trusted == nil {
		e.trusted = map[string]time.Time{}
	}
	e.trusted[address] = now
	for len(e.trusted) > maxTrustedAddresses {
		oldest := ""
		for a, at := range e.trusted {
			if oldest == "" || at.Before(e.trusted[oldest]) {
				oldest = a
			}
		}
		delete(e.trusted, oldest)
	}
}

// Trusted reports whether address gave the account's right password within
// the last trustedAddressTTL.
func (t *AccountThrottle) Trusted(account, address string) bool {
	if t == nil || address == "" {
		return false
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[account]
	if !ok {
		return false
	}
	at, ok := e.trusted[address]
	if !ok {
		return false
	}
	if now.Sub(at) > trustedAddressTTL {
		delete(e.trusted, address)
		return false
	}
	return true
}

// Reset refills the account's budget - the operator's unlock - and reports
// whether it was empty, that is, whether it was holding anyone back. The
// trusted addresses stay.
func (t *AccountThrottle) Reset(account string) bool {
	if t == nil {
		return false
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[account]
	if !ok {
		return false
	}
	was := exhausted(e, now)
	e.full = time.Time{}
	return was
}

// Forget drops everything about the account: it was deleted, so the username
// may go to someone else, or its password changed, so what vouched for an
// address no longer does.
func (t *AccountThrottle) Forget(account string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, account)
}

func (t *AccountThrottle) entry(account string) *accountEntry {
	e, ok := t.entries[account]
	if !ok {
		e = &accountEntry{}
		t.entries[account] = e
	}
	return e
}

// sweep drops, now and then, entries with a whole budget and no address
// still trusted, so a scan of usernames cannot grow the table without bound.
func (t *AccountThrottle) sweep(now time.Time) {
	t.sweeps++
	if t.sweeps < 1024 {
		return
	}
	t.sweeps = 0
	for k, e := range t.entries {
		for a, at := range e.trusted {
			if now.Sub(at) > trustedAddressTTL {
				delete(e.trusted, a)
			}
		}
		if !e.full.After(now) && len(e.trusted) == 0 {
			delete(t.entries, k)
		}
	}
}

// later returns the later of two times.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
