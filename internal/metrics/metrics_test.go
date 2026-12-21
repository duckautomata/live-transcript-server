package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// lt_build_info has one series, for the version set last, whatever the
// version string holds.
func TestSetBuildInfoKeepsOneSeries(t *testing.T) {
	SetBuildInfo("v1.0.0")
	SetBuildInfo("v1.1.0")
	if got := testutil.CollectAndCount(BuildInfo); got != 1 {
		t.Errorf("lt_build_info has %d series, want 1", got)
	}
	if got := testutil.ToFloat64(BuildInfo.WithLabelValues("v1.1.0")); got != 1 {
		t.Errorf("lt_build_info{version=\"v1.1.0\"} = %v, want 1", got)
	}

	// Invalid UTF-8 would make WithLabelValues panic.
	SetBuildInfo("v\xff")
	if got := testutil.CollectAndCount(BuildInfo); got != 1 {
		t.Errorf("lt_build_info has %d series after an invalid version, want 1", got)
	}
}

// InitKey creates a channel's lt_ws_sync_* series at zero, and WSSyncFor
// resolves the same ones.
func TestInitKeyCreatesSyncSeries(t *testing.T) {
	const key = "metrics-test-key"
	InitKey(key)
	for _, result := range []string{"cached", "built", "failed"} {
		if got := testutil.ToFloat64(WSSyncs.WithLabelValues(key, result)); got != 0 {
			t.Errorf("lt_ws_sync_total{result=%q} = %v at start, want 0", result, got)
		}
	}
	if got := testutil.CollectAndCount(WSSyncs); got != 3 {
		t.Errorf("lt_ws_sync_total has %d series for one channel, want 3", got)
	}
	if got := testutil.CollectAndCount(WSSyncBuildDuration); got != 1 {
		t.Errorf("lt_ws_sync_build_duration_seconds has %d series for one channel, want 1", got)
	}

	m := WSSyncFor(key)
	if m.Cached != WSSyncs.WithLabelValues(key, "cached") || m.Built != WSSyncs.WithLabelValues(key, "built") ||
		m.Failed != WSSyncs.WithLabelValues(key, "failed") || m.BuildDuration != WSSyncBuildDuration.WithLabelValues(key) {
		t.Error("WSSyncFor resolved series other than the channel's")
	}
}
