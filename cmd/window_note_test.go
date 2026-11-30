package main

import (
	"strings"
	"testing"
	"time"
)

// The window: line of execution_log.txt must say what the run collected.
// An essential collection caps every default look-back to 24 hours; it
// used to print the full-run defaults (7 days for most log tables).
func TestWindowNote(t *testing.T) {
	to := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	from := to.Add(-48 * time.Hour)
	cases := []struct {
		name          string
		from, to      time.Time
		essential     bool
		want, notWant string
	}{
		{"full, defaults", time.Time{}, time.Time{}, false, "7 days for most log tables", "24 hours"},
		{"essential, defaults", time.Time{}, time.Time{}, true, "the last 24 hours for every time-windowed log table", "7 days for most"},
		// Review: crash_log has no window in any run — never "24 hours" for it.
		{"essential, crash_log", time.Time{}, time.Time{}, true, "crash_log is not windowed (every retained crash)", ""},
		{"full, crash_log", time.Time{}, time.Time{}, false, "crash_log is not windowed (every retained crash)", ""},
		{"essential, -to only", time.Time{}, to, true, "the last 24 hours (from now) → 2026-11-30 12:00:00 UTC", "default start"},
		{"full, -to only", time.Time{}, to, false, "each query's own default start → 2026-11-30 12:00:00 UTC", "24 hours"},
		// An explicit -from always wins, essential or not.
		{"essential, -from", from, to, true, "2026-11-28 12:00:00 UTC → 2026-11-30 12:00:00 UTC", "24 hours"},
	}
	for _, c := range cases {
		got := windowNote(c.from, c.to, c.essential)
		if !strings.Contains(got, c.want) || (c.notWant != "" && strings.Contains(got, c.notWant)) {
			t.Errorf("%s: got %q, want it to contain %q and not %q", c.name, got, c.want, c.notWant)
		}
	}
	// A full run switched to essential mid-run: both halves are named.
	if got := switchedWindowNote(time.Time{}, time.Time{}); !strings.Contains(got, "zookeeper_log) until the switch to essential") || !strings.Contains(got, "the last 24 hours after it") {
		t.Errorf("switched: %q", got)
	}
	// Review: a switched run with -to keeps the end bound on both sides.
	if got := switchedWindowNote(time.Time{}, to); !strings.Contains(got, "default start → 2026-11-30 12:00:00 UTC until the switch") ||
		!strings.Contains(got, "the last 24 hours (from now) → 2026-11-30 12:00:00 UTC after it") {
		t.Errorf("switched with -to: %q", got)
	}
	if got := switchedWindowNote(from, to); strings.Contains(got, "switch") {
		t.Errorf("an explicit -from is unchanged by the switch: %q", got)
	}
}
