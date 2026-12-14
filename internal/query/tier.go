package query

import (
	"fmt"
	"regexp"
	"time"
)

// Tiers of a collector. Essential collectors are the cheap ones that decide
// most incidents: they run first in every collection, and are the only ones
// an essential collection runs (see internal/collectmode).
const (
	TierEssential = "essential"
	TierFull      = "full"
)

var reTier = regexp.MustCompile(`(?m)^\s*--\s*tier:\s*([A-Za-z]+)\s*$`)

// ParseTier reads the `-- tier: essential` header of a query file. A file
// without one is full; an unknown value is an error, so a typo cannot make
// an essential collector silently full.
func ParseTier(sql string) (string, error) {
	m := reTier.FindStringSubmatch(sql)
	if m == nil {
		return TierFull, nil
	}
	switch m[1] {
	case TierEssential, TierFull:
		return m[1], nil
	}
	return "", fmt.Errorf("unknown tier %q (want %s or %s)", m[1], TierEssential, TierFull)
}

var reNeedsKeeper = regexp.MustCompile(`(?m)^\s*--\s*needs:\s*keeper\s*$`)

// NeedsKeeper reports whether a query file declares `-- needs: keeper`: it
// waits for a live Keeper session (system.zookeeper_connection,
// database_replicas, the Keeper-backed replicas columns), so a run on a
// server with no Keeper session skips it instead of waiting for its timeout.
func NeedsKeeper(sql string) bool { return reNeedsKeeper.MatchString(sql) }

var reNeedsLagScope = regexp.MustCompile(`(?m)^\s*--\s*needs:\s*lag_scope\s*$`)

// NeedsLagScope reports whether a query file declares `-- needs: lag_scope`:
// it reads only the tables the lag signal chose ({lag_scope}), and is
// skipped when none were.
func NeedsLagScope(sql string) bool { return reNeedsLagScope.MatchString(sql) }

var reEssentialLookback = regexp.MustCompile(`(?m)^\s*--\s*essential-lookback:\s*(.*?)\s*$`)

// ParseEssentialLookback reads the `-- essential-lookback: 7d` header: in an
// essential collection, this file's default window is that duration
// instead of the essential 1 day — longer or shorter. For collectors over tables that
// stay tiny (backup_log) and whose question spans several days — a daily
// schedule judged from one run says nothing. 0 when the header is absent;
// a malformed value is an error.
func ParseEssentialLookback(sql string) (time.Duration, error) {
	m := reEssentialLookback.FindStringSubmatch(sql)
	if m == nil {
		return 0, nil
	}
	if d, ok := windowSpecDuration(m[1]); ok {
		return d, nil
	}
	return 0, fmt.Errorf("essential-lookback %q: want a duration such as 7d or 12h", m[1])
}
