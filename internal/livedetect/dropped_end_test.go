package livedetect

import (
	"slices"
	"testing"
	"time"
)

// removeVideo makes videos.list stop returning an id, as YouTube does for a
// video made private or deleted.
func (a *membersFakeAPI) removeVideo(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.videos, id)
}

// missUntilDropped polls an id through every miss it is allowed, so the last
// poll drops it.
func missUntilDropped(t *testing.T, d *Detector, videoID string) {
	t.Helper()
	for range ytMaxConsecutiveMisses {
		membersMakeDue(d, videoID)
		d.youtubeStateOnce()
	}
	if d.watch.Known(videoID) {
		t.Fatalf("%s is still on the watchlist after %d misses", videoID, ytMaxConsecutiveMisses)
	}
}

// A live broadcast whose video is made private or deleted as it ends - an
// unarchived karaoke stream, say - is never seen "ended": videos.list simply
// stops returning it, and it is dropped after five misses. That drop has to
// end its ledger row, or the row reads as live forever, on the admin page and
// in lt_livedetect_live_broadcasts, and is re-polled on every restart. The
// channel gets the restart boost an ordinary end would give it.
func TestUnreturnedLiveBroadcastIsEnded(t *testing.T) {
	api, baseURL := newMembersFakeAPI(t)
	sink := &recordingSink{}
	d := membersDetector(t, sink, baseURL)
	started := time.Now().Add(-time.Hour)
	api.setVideo(membersBroadcast("karaoke", "live", started, time.Time{}, started))

	d.watch.Seed("karaoke", "doki", time.Now(), false)
	d.youtubeStateOnce()
	sink.mu.Lock()
	observed := len(sink.live)
	sink.mu.Unlock()
	if observed != 1 {
		t.Fatalf("live observations = %d, want the broadcast detected first", observed)
	}

	api.removeVideo("karaoke")
	missUntilDropped(t, d, "karaoke")

	if got := sink.endedIDs(); !slices.Equal(got, []string{"karaoke"}) {
		t.Errorf("ended = %v, want the dropped live broadcast ended", got)
	}
	if !d.watch.ChannelBoosted("doki", time.Now()) {
		t.Error("the channel must get the restart boost an ordinary end gives it")
	}
	if d.watch.ChannelBoosted("mint", time.Now()) {
		t.Error("only the channel whose broadcast ended may be boosted")
	}
}

// Only a broadcast seen live is owed an end. An ordinary upload being deleted
// is not one, and a broadcast whose end was already reported must not be
// reported again when its video is pulled later.
func TestUnreturnedVideoIsEndedOnlyWhenAnEndIsOwed(t *testing.T) {
	api, baseURL := newMembersFakeAPI(t)
	sink := &recordingSink{}
	d := membersDetector(t, sink, baseURL)
	now := time.Now()
	api.setVideo(membersBroadcast("upload", "none", now.Add(-48*time.Hour), time.Time{}, time.Time{}))
	api.setVideo(membersBroadcast("finished", "live", now.Add(-time.Hour), time.Time{}, now.Add(-time.Hour)))

	d.watch.Seed("upload", "doki", now, false)
	d.watch.Seed("finished", "doki", now, false)
	d.youtubeStateOnce()

	ended := membersBroadcast("finished", "none", now.Add(-time.Hour), time.Time{}, now.Add(-time.Hour))
	ended.LiveStreamingDetails.ActualEndTime = now.UTC().Format(time.RFC3339)
	api.setVideo(ended)
	membersMakeDue(d, "finished")
	d.youtubeStateOnce()
	if got := sink.endedIDs(); !slices.Equal(got, []string{"finished"}) {
		t.Fatalf("ended = %v, want the finished broadcast ended once by the state poll", got)
	}

	api.removeVideo("upload")
	api.removeVideo("finished")
	missUntilDropped(t, d, "upload")
	missUntilDropped(t, d, "finished")
	if got := sink.endedIDs(); !slices.Equal(got, []string{"finished"}) {
		t.Errorf("ended = %v, want nothing more: neither drop is owed an end", got)
	}
}

// The rows this left behind in production. On a restart the ledger re-seeds
// each one (SeedClaimed) with SawLive set; its video is still gone, so it is
// dropped again after five misses - and now ended, so the first restart after
// the fix clears every stuck row with no maintenance step of its own.
func TestReseededRowWhoseVideoIsGoneIsEnded(t *testing.T) {
	_, baseURL := newMembersFakeAPI(t)
	sink := &recordingSink{active: []Broadcast{
		{Platform: PlatformYouTube, ChannelKey: "doki", ID: "stuck"},
	}}
	d := membersDetector(t, sink, baseURL)

	d.reseedFromLedger()
	if !d.watch.Known("stuck") {
		t.Fatal("the ledger's live row must be re-seeded")
	}
	missUntilDropped(t, d, "stuck")

	if got := sink.endedIDs(); !slices.Equal(got, []string{"stuck"}) {
		t.Errorf("ended = %v, want the stuck row ended", got)
	}
}

// The other way a re-seeded row leaves the watchlist: no poll answers for it
// with a verdict for a whole day, and the sweep ages it out like any pending
// entry. Its end is owed all the same.
func TestAgedOutClaimedEntryIsEnded(t *testing.T) {
	_, baseURL := newMembersFakeAPI(t)
	sink := &recordingSink{}
	d := membersDetector(t, sink, baseURL)
	d.watch.SeedClaimed("unanswered", "doki", time.Now().Add(-ytUpcomingMaxAge-time.Hour))
	// An ordinary pending frame aged out alongside it is owed nothing.
	d.watch.Seed("frame", "doki", time.Now().Add(-ytUpcomingMaxAge-time.Hour), false)

	d.youtubeDiscoverOnce()

	if d.watch.Known("unanswered") || d.watch.Known("frame") {
		t.Fatal("both entries must be aged out by the sweep")
	}
	if got := sink.endedIDs(); !slices.Equal(got, []string{"unanswered"}) {
		t.Errorf("ended = %v, want only the claimed entry ended", got)
	}
}

// The drop record carries what endOwed decides on.
func TestDropRecordCarriesTheEndFlags(t *testing.T) {
	cases := []struct {
		sawLive, endReported, owed bool
	}{
		{sawLive: false, endReported: false, owed: false},
		{sawLive: true, endReported: false, owed: true},
		{sawLive: true, endReported: true, owed: false},
	}
	for _, c := range cases {
		e := &watchEntry{VideoID: "v", SawLive: c.sawLive, EndReported: c.endReported}
		dr := e.dropRecord(dropUnreturned)
		if dr.SawLive != c.sawLive || dr.EndReported != c.endReported || dr.endOwed() != c.owed {
			t.Errorf("sawLive=%v endReported=%v: drop = %+v, endOwed = %v; want owed %v",
				c.sawLive, c.endReported, dr, dr.endOwed(), c.owed)
		}
	}
}
