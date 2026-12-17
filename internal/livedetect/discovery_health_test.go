package livedetect

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"live-transcript-server/internal/config"
)

// discoveryChannels configures n YouTube channels, named chc, chd, ... in the
// order discovery visits them, each with an empty uploads playlist on api.
func discoveryChannels(api *membersFakeAPI, n int) []config.ChannelConfig {
	var channels []config.ChannelConfig
	for i := range n {
		letter := string(rune('c' + i))
		id := "UC" + strings.Repeat(letter, 22)
		channels = append(channels, config.ChannelConfig{Name: "ch" + letter, YouTubeChannelId: id})
		api.setPlaylist(UploadsPlaylistID(id))
	}
	return channels
}

// The production incident: a network outage just after startup failed one
// pass's reads for all six channels, and because each channel counted as a
// failure, that single pass crossed failuresBeforeAlert and sent a "leg down"
// alert. The threshold is meant to count consecutive passes.
func TestDiscoveryUploadsFailuresCountOncePerPass(t *testing.T) {
	api, baseURL := newMembersFakeAPI(t)
	channels := discoveryChannels(api, 6)
	for _, c := range channels {
		api.failPlaylist(UploadsPlaylistID(c.YouTubeChannelId), http.StatusInternalServerError, `{}`)
	}
	d := membersDetectorFor(t, &recordingSink{}, baseURL, channels)

	for pass := 1; pass <= failuresBeforeAlert; pass++ {
		d.youtubeDiscoverOnce()
		h := membersHealth(d, MechanismYouTubeDiscover)
		if h.failures != pass {
			t.Fatalf("after pass %d: failures=%d, want one per pass", pass, h.failures)
		}
		if wantAlert := pass >= failuresBeforeAlert; h.alerted != wantAlert {
			t.Fatalf("after pass %d: alerted=%v, want %v", pass, h.alerted, wantAlert)
		}
	}
	h := membersHealth(d, MechanismYouTubeDiscover)
	if !strings.Contains(h.lastErr, "6 uploads playlists could not be read; the first: uploads playlist for chc") {
		t.Errorf("lastErr = %q, want the pass summarised and the first channel named", h.lastErr)
	}
}

// A failure outranks the channels that were read. When every channel's
// success reset the count, a channel whose uploads could never be read was
// blind to a surprise go-live without ever raising an alert.
func TestDiscoveryOneBrokenChannelIsNotMaskedByTheRest(t *testing.T) {
	api, baseURL := newMembersFakeAPI(t)
	api.failPlaylist(UploadsPlaylistID(membersDoki), http.StatusInternalServerError, `{}`)
	d := membersDetector(t, &recordingSink{}, baseURL)

	for range failuresBeforeAlert {
		d.youtubeDiscoverOnce()
	}
	h := membersHealth(d, MechanismYouTubeDiscover)
	if h.failures != failuresBeforeAlert || !h.alerted {
		t.Errorf("failures=%d alerted=%v, want %d consecutive failures and an alert",
			h.failures, h.alerted, failuresBeforeAlert)
	}
	if !h.lastSuccess.IsZero() {
		t.Errorf("a pass with a failed channel was recorded as a success at %v", h.lastSuccess)
	}
	if !strings.Contains(h.lastErr, "uploads playlist for doki") {
		t.Errorf("lastErr = %q, want it to name the channel", h.lastErr)
	}
	if n := api.count(UploadsPlaylistID(membersMint)); n != failuresBeforeAlert {
		t.Errorf("mint was read %d times, want every pass despite doki failing", n)
	}

	// Once doki answers again the leg recovers.
	api.mu.Lock()
	delete(api.failures, UploadsPlaylistID(membersDoki))
	api.mu.Unlock()
	d.youtubeDiscoverOnce()
	if h := membersHealth(d, MechanismYouTubeDiscover); h.failures != 0 || h.alerted {
		t.Errorf("after a clean pass: failures=%d alerted=%v, want recovered", h.failures, h.alerted)
	}
}

// The pass shares one deadline. In the incident the first read or two used it
// up, and every channel after them failed on the spot without reaching
// YouTube, yet each still booked a quota unit and logged a failure. The pass
// now stops instead and leaves those channels to the next one.
func TestDiscoveryStopsWhenThePassRunsOutOfTime(t *testing.T) {
	api, _ := newMembersFakeAPI(t)
	channels := discoveryChannels(api, 3)
	slow := UploadsPlaylistID(channels[0].YouTubeChannelId)

	var slowReads atomic.Int32
	var hang atomic.Bool
	hang.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() && r.URL.Query().Get("playlistId") == slow {
			slowReads.Add(1)
			// Hold the read until the client gives up on it.
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		api.serve(w, r)
	}))
	t.Cleanup(srv.Close)

	d := membersDetectorFor(t, &recordingSink{}, srv.URL, channels)
	d.discoveryPassTimeout = 200 * time.Millisecond

	start := time.Now()
	s := d.youtubeDiscoverOnce()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the pass took %v, want it bounded by its deadline", elapsed)
	}

	if !s.TimedOut {
		t.Error("summary.TimedOut = false, want the pass reported as out of time")
	}
	if slowReads.Load() != 1 {
		t.Errorf("the slow playlist was read %d times, want 1", slowReads.Load())
	}
	for _, c := range channels[1:] {
		if n := api.count(UploadsPlaylistID(c.YouTubeChannelId)); n != 0 {
			t.Errorf("%s was asked for %d times after the deadline, want 0", c.Name, n)
		}
	}
	if s.UnitsSpent != 1 || s.Failures != 1 || s.PlaylistsRead != 0 {
		t.Errorf("summary = %+v, want one unit and one failure, for the read that hit the deadline", s)
	}
	if spent := d.gov.Snapshot(time.Now()).UnitsSpent; spent != 1 {
		t.Errorf("governor booked %d units, want 1: channels never asked for must cost nothing", spent)
	}
	h := membersHealth(d, MechanismYouTubeDiscover)
	if h.failures != 1 || !strings.Contains(h.lastErr, "uploads playlist for chc") {
		t.Errorf("failures=%d lastErr=%q, want the one read that hit the deadline", h.failures, h.lastErr)
	}
	if m := membersHealth(d, MechanismYouTubeMembersDiscover); m.failures != 0 {
		t.Errorf("members-only leg charged with %d failures for reads never made", m.failures)
	}

	// The next pass, with time to spare, reads every channel.
	d.discoveryPassTimeout = ytDiscoveryPassTimeout
	hang.Store(false)
	s = d.youtubeDiscoverOnce()
	if s.TimedOut || s.Failures != 0 {
		t.Errorf("second pass summary = %+v, want a clean pass", s)
	}
	if h := membersHealth(d, MechanismYouTubeDiscover); h.failures != 0 {
		t.Errorf("after a clean pass: failures=%d, want recovered", h.failures)
	}
}
