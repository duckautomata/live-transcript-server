package livedetect

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// The restart boost is for the channel whose stream just ended: a restart
// mints a new id only discovery can find. It used to speed up the pass over
// every channel, re-reading all of them four times as often for half an hour
// after any one stream ended - around 360 units a stream end with six
// channels, every one spent on channels that had not ended anything. A restart
// pass reads the boosted channel alone, members-only playlist included, since
// a members-only stream's restart is listed only there.
func TestRestartPassReadsOnlyTheChannelInItsRestartWindow(t *testing.T) {
	api, baseURL := newMembersFakeAPI(t)
	api.setPlaylist(MembersOnlyPlaylistID(membersDoki))
	api.setPlaylist(MembersOnlyPlaylistID(membersMint))
	d := membersDetector(t, &recordingSink{}, baseURL)

	reads := func() map[string]int {
		return map[string]int{
			"doki uploads": api.count(UploadsPlaylistID(membersDoki)),
			"doki members": api.count(MembersOnlyPlaylistID(membersDoki)),
			"mint uploads": api.count(UploadsPlaylistID(membersMint)),
			"mint members": api.count(MembersOnlyPlaylistID(membersMint)),
		}
	}

	d.youtubeDiscoverRestarts()
	for what, n := range reads() {
		if n != 0 {
			t.Errorf("%s read %d times with no channel in its restart window, want 0", what, n)
		}
	}

	d.watch.BoostChannel("doki", time.Now())
	d.youtubeDiscoverRestarts()
	want := map[string]int{"doki uploads": 1, "doki members": 1, "mint uploads": 0, "mint members": 0}
	for what, n := range reads() {
		if n != want[what] {
			t.Errorf("%s read %d times by a restart pass for doki, want %d", what, n, want[what])
		}
	}
}

// A restart pass reaches no verdict on the legs. Its success would reset, every
// thirty seconds, the failure count full passes built up for another channel,
// so that channel's broken playlist could not alert while the window lasted;
// its failures would count four times as fast as failuresBeforeAlert means.
func TestRestartPassReachesNoVerdictOnTheLegs(t *testing.T) {
	api, baseURL := newMembersFakeAPI(t)
	api.failPlaylist(UploadsPlaylistID(membersMint), http.StatusInternalServerError, `{}`)
	d := membersDetector(t, &recordingSink{}, baseURL)

	d.youtubeDiscoverOnce()
	if h := membersHealth(d, MechanismYouTubeDiscover); h.failures != 1 {
		t.Fatalf("after a full pass with mint failing: failures = %d, want 1", h.failures)
	}

	d.watch.BoostChannel("doki", time.Now())
	d.youtubeDiscoverRestarts()
	if h := membersHealth(d, MechanismYouTubeDiscover); h.failures != 1 || !h.lastSuccess.IsZero() {
		t.Errorf("after a clean restart pass: failures = %d, lastSuccess = %v; want mint's failure left standing",
			h.failures, h.lastSuccess)
	}

	api.failPlaylist(UploadsPlaylistID(membersDoki), http.StatusInternalServerError, `{}`)
	d.youtubeDiscoverRestarts()
	if h := membersHealth(d, MechanismYouTubeDiscover); h.failures != 1 {
		t.Errorf("after a failed restart pass: failures = %d, want it not counted", h.failures)
	}
}

// The schedule: the full pass on its cadence, and a restart pass
// ytRestartDiscovery after the last pass only while some channel is in its
// restart window and only when that comes before the full pass.
func TestDiscoveryWakeAddsRestartPassesOnlyInARestartWindow(t *testing.T) {
	_, baseURL := newMembersFakeAPI(t)
	d := membersDetector(t, &recordingSink{}, baseURL)
	now := time.Now()
	s := d.scheduleAfterFullPass(now)

	if got := d.discoveryWake(s, now); !got.Equal(s.full) {
		t.Errorf("wake = %v with nothing boosted, want the full pass at %v", got, s.full)
	}

	d.watch.BoostChannel("doki", now)
	if got, want := d.discoveryWake(s, now), now.Add(ytRestartDiscovery); !got.Equal(want) {
		t.Errorf("wake = %v with doki boosted, want a restart pass at %v", got, want)
	}

	// A full pass due sooner covers the boosted channel anyway.
	soon := discoverySchedule{full: now.Add(ytRestartDiscovery / 2), last: now}
	if got := d.discoveryWake(soon, now); !got.Equal(soon.full) {
		t.Errorf("wake = %v, want the full pass due first at %v", got, soon.full)
	}

	// The window closes.
	later := now.Add(ytRestartBoost + time.Minute)
	if got := d.discoveryWake(d.scheduleAfterFullPass(later), later); !got.Equal(later.Add(d.ytDiscoveryInterval())) {
		t.Errorf("wake = %v once the window has closed, want the full pass", got)
	}
}

// The loop end to end: with a channel in its restart window and the full pass
// far off, the loop runs a restart pass - doki's playlists alone - and leaves
// the full pass where it was.
func TestDiscoveryLoopRunsARestartPassBetweenFullPasses(t *testing.T) {
	api, baseURL := newMembersFakeAPI(t)
	d := membersDetector(t, &recordingSink{}, baseURL)
	d.watch.BoostChannel("doki", time.Now())

	// The last pass was a restart interval ago, so a restart pass is due now;
	// the full pass is an hour out.
	full := time.Now().Add(time.Hour)
	done := make(chan discoverySchedule, 1)
	go func() {
		s, ok := d.awaitDiscovery(discoverySchedule{full: full, last: time.Now().Add(-ytRestartDiscovery)})
		if !ok {
			t.Error("awaitDiscovery reported shutdown")
		}
		done <- s
	}()
	select {
	case s := <-done:
		if !s.full.Equal(full) {
			t.Errorf("full = %v, want the full pass left at %v", s.full, full)
		}
		if !time.Now().Before(s.full) {
			t.Fatal("the loop would run a full pass; want a restart pass")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a due restart pass did not wake the loop")
	}

	d.youtubeDiscoverRestarts()
	if n := api.count(UploadsPlaylistID(membersMint)); n != 0 {
		t.Errorf("mint read %d times by the restart pass, want 0", n)
	}
	if n := api.count(UploadsPlaylistID(membersDoki)); n != 1 {
		t.Errorf("doki read %d times by the restart pass, want 1", n)
	}
}

// A manual pass reads every channel, so it restarts the restart-pass clock as
// well as the full one: a restart pass moments after it would only re-read
// what it just read.
func TestManualPassRestartsTheRestartPassClock(t *testing.T) {
	_, baseURL := newMembersFakeAPI(t)
	d := membersDetector(t, &recordingSink{}, baseURL)
	d.watch.BoostChannel("doki", time.Now())

	// A restart pass is due in half a second; a manual pass arrives first.
	done := make(chan discoverySchedule, 1)
	go func() {
		s, _ := d.awaitDiscovery(discoverySchedule{
			full: time.Now().Add(time.Hour),
			last: time.Now().Add(-ytRestartDiscovery + 500*time.Millisecond),
		})
		done <- s
	}()
	before := time.Now()
	if err := d.onDiscoveryGoroutine(context.Background(), discoveryRequest{isPass: true, run: func(time.Time) error { return nil }}); err != nil {
		t.Fatalf("pass: %v", err)
	}
	select {
	case s := <-done:
		t.Fatalf("awaitDiscovery returned %+v; a manual pass must push the restart pass a whole restart interval out", s)
	case <-time.After(time.Second):
	}
	d.Close()
	s := <-done
	if s.last.Before(before) {
		t.Errorf("last = %v, want the manual pass's end, after %v", s.last, before)
	}
	if want := before.Add(d.ytDiscoveryInterval()); s.full.Before(want) {
		t.Errorf("full = %v, want at least %v", s.full, want)
	}
}
