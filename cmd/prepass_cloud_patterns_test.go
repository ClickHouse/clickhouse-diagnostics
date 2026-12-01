package main

import (
	"fmt"
	"strings"
	"testing"
)

// P-71: one replica cannot apply the replicated catalog state, so every DDL
// on the service times out waiting for it.
func TestInspectBundle_CatalogStateStuck(t *testing.T) {
	ver := []map[string]any{{"version": "26.7.1.1", "collected_at": "2026-10-29 12:00:00"}}
	// The exact count is the collector's column, not the hour bucket's
	// count: 3 of these 14 timeouts were the catalog's, the rest ordinary.
	ex := []map[string]any{
		{"time": "2026-10-29 10:00:00", "type": "ExceptionBeforeStart", "exception_code": 159, "count": 14, "catalog_state_timeouts": 3,
			"exception": "Code: 159. DB::Exception: Timeout exceeded: elapsed 30 seconds. (TIMEOUT_EXCEEDED)"},
		{"time": "2026-10-29 11:00:00", "type": "ExceptionBeforeStart", "exception_code": 159, "count": 9, "catalog_state_timeouts": 9,
			"exception": "Code: 159. DB::Exception: Timeout exceeded: State update to version 4712 is not finished on 1 of 2 hosts. (TIMEOUT_EXCEEDED)"},
	}
	errs := []map[string]any{
		{"hostname": "node-a", "name": "NO_SUCH_COLUMN_IN_TABLE", "code": 16, "value": "8640", "last_error_time": "2026-10-29 11:59:50", "last_error_message": "There is no column `x` in table"},
		// Review: a large count last raised two days ago is not the stuck replica.
		{"hostname": "node-c", "name": "INFINITE_LOOP", "code": 269, "value": "9000", "last_error_time": "2026-10-27 08:00:00", "last_error_message": "loop"},
		{"hostname": "node-b", "name": "NO_SUCH_COLUMN_IN_TABLE", "code": 16, "value": "2", "last_error_time": "2026-10-29 11:59:00", "last_error_message": "There is no column `y` in table"},
	}
	out := runPrepassAZL(t, map[string][]map[string]any{"system.version": ver, "system.query_log_exceptions_1_day": ex, "system.errors": errs})
	for _, want := range []string{"P-71", "12 DDL failed", "not finished on 1 of 2 hosts", "raised within 10 min of collection: node-a NO_SUCH_COLUMN_IN_TABLE ×8640 since start"} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"node-c", "node-b NO_SUCH", "23 DDL", "climbing"} {
		if strings.Contains(out, bad) {
			t.Errorf("pre-pass says %q:\n%s", bad, out)
		}
	}

	// A bundle collected before the exact count: only the sampled message.
	old := []map[string]any{{"time": "2026-10-29 11:00:00", "type": "ExceptionBeforeStart", "exception_code": 159, "count": 100,
		"exception": "Code: 159. DB::Exception: Timeout exceeded: State update to version 4712 is not finished on 1 of 2 hosts. (TIMEOUT_EXCEEDED)"}}
	out = runPrepassAZL(t, map[string][]map[string]any{"system.query_log_exceptions_1_day": old})
	if !strings.Contains(out, "sampled message; this bundle has no exact count") || strings.Contains(out, "100 DDL") {
		t.Errorf("old bundle: want the sampled wording, never the bucket's count:\n%s", out)
	}
	// With the column present and zero, a sampled match is not enough.
	zero := []map[string]any{{"time": "2026-10-29 11:00:00", "exception_code": 159, "count": 5, "catalog_state_timeouts": 0,
		"exception": "Code: 159. State update to version 1 is not finished on 1 of 2 hosts"}}
	if out := runPrepassAZL(t, map[string][]map[string]any{"system.query_log_exceptions_1_day": zero}); strings.Contains(out, "P-71") {
		t.Errorf("an exact zero is overruled by the sample:\n%s", out)
	}
}

// P-72: an access check tightened in a minor build breaks an object that
// worked: dictionaries over the cluster secret, refreshable views whose
// definer is pinned to no host, reads of dictGet ALIAS columns.
func TestInspectBundle_AccessCheckRegression(t *testing.T) {
	out := runPrepassAZL(t, map[string][]map[string]any{
		"system.dictionaries": {{"database": "db", "name": "d1", "status": "FAILED",
			"last_exception": "Code: 516. DB::Exception: Refusing to forward a query over the cluster secret: initial_user '' differs from the authenticated user. (AUTHENTICATION_FAILED)"}},
		"system.view_refreshes": {{"database": "db", "view": "rmv1", "status": "Scheduled",
			"exception": "Code: 195. DB::Exception: Received from node-b. DB::Exception: definer: Connections from 10.0.0.1 are not allowed. (IP_ADDRESS_NOT_ALLOWED)"}},
		"system.errors": {{"name": "ACCESS_DENIED", "code": 497, "value": "40", "last_error_time": "2026-10-29 11:00:00",
			"last_error_message": "user: Not enough privileges. To execute this query, it's necessary to have the grant dictGet ON db.d2"}},
	})
	for _, want := range []string{"P-72", "db.d1", "cluster secret", "db.rmv1", "IP_ADDRESS_NOT_ALLOWED", "dictGet", "version 26.7.1.1"} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
}

// P-74: a filesystem cache larger than all MergeTree data on the server
// holds entries for parts that no longer exist.
func TestInspectBundle_FilesystemCacheDeadEntries(t *testing.T) {
	gb := func(x float64) string { return fmt.Sprint(int64(x * 1e9)) }
	bundle := func(cache float64) map[string][]map[string]any {
		return map[string][]map[string]any{
			"system.metrics": {
				{"metric": "FilesystemCacheSize", "value": gb(cache)},
				{"metric": "FilesystemCacheSizeLimit", "value": gb(120)},
				{"metric": "FilesystemCacheElements", "value": "4800000"},
			},
			"system.asynchronous_metrics": {{"metric": "TotalBytesOfMergeTreeTables", "value": gb(24)}},
		}
	}
	out := runPrepassAZL(t, bundle(94))
	// Review: the cache also holds external S3 data that
	// TotalBytesOfMergeTreeTables excludes — information, not a warning.
	for _, want := range []string{"**info** (cache)", "P-74", "filesystem cache holds 87.54 GiB", "22.35 GiB of MergeTree data", "4,800,000 elements", "external"} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
	if out := runPrepassAZL(t, bundle(20)); strings.Contains(out, "P-74") {
		t.Errorf("a cache smaller than the data is reported:\n%s", out)
	}
	// Review: no MergeTree data left at all is measured, not missing.
	none := bundle(94)
	none["system.asynchronous_metrics"] = []map[string]any{{"metric": "TotalBytesOfMergeTreeTables", "value": "0"}}
	if out := runPrepassAZL(t, none); !strings.Contains(out, "P-74") {
		t.Errorf("a 94 GB cache with no data is not reported:\n%s", out)
	}
	// And an absent metric is still not a finding.
	absent := bundle(94)
	delete(absent, "system.asynchronous_metrics")
	if out := runPrepassAZL(t, absent); strings.Contains(out, "P-74") {
		t.Errorf("reported without the data metric:\n%s", out)
	}
}

// P-73: deduplicated async inserts on a SharedMergeTree server are named as
// worth checking against a TRUNCATE / DROP PARTITION that ran before them.
func TestInspectBundle_AsyncInsertDedupHint(t *testing.T) {
	out := runPrepassAZL(t, map[string][]map[string]any{
		"system.events":   {{"event": "DuplicatedAsyncInserts", "value": "1200"}, {"event": "AsyncInsertQuery", "value": "50000"}},
		"system.settings": {{"name": "cloud_mode", "value": "1"}},
	})
	if !strings.Contains(out, "P-73") || !strings.Contains(out, "1200 async insert") {
		t.Errorf("pre-pass lacks the P-73 hint:\n%s", out)
	}
	if out := runPrepassAZL(t, map[string][]map[string]any{"system.events": {{"event": "DuplicatedAsyncInserts", "value": "0"}}}); strings.Contains(out, "P-73") {
		t.Errorf("no deduplicated inserts, but P-73 is named:\n%s", out)
	}
}

// Review: SharedMergeTree is cloud_mode = 1 or Shared* tables — never the
// collection mode. A ReplicatedMergeTree server collected with -mode cloud
// gets no P-73 hint; an onprem bundle with Shared tables and no settings does.
func TestInspectBundle_AsyncInsertDedupNeedsSMT(t *testing.T) {
	ev := []map[string]any{{"hostname": "h1", "event": "DuplicatedAsyncInserts", "value": "1200"}}
	out := runPrepassAZL(t, map[string][]map[string]any{
		"system.events": ev, "system.settings": {{"name": "cloud_mode", "value": "0"}},
		"system.replicas_answered": {{"host_name": "h1", "answered": 1}}, // a cloud-layout bundle
	})
	if strings.Contains(out, "P-73") {
		t.Errorf("cloud_mode = 0 got the SharedMergeTree hint:\n%s", out)
	}
	out = runPrepassAZL(t, map[string][]map[string]any{
		"system.events": {{"event": "DuplicatedAsyncInserts", "value": "1200"}},
		"system.tables": {{"database": "db", "name": "t", "engine": "SharedMergeTree"}},
	})
	if !strings.Contains(out, "P-73") {
		t.Errorf("Shared* tables without settings got no hint:\n%s", out)
	}
}

// Review: system.errors keeps its last message until a restart; an old
// dictGet denial is history, not an object that "now fails".
func TestInspectBundle_AccessCheckOldErrorIsHistory(t *testing.T) {
	out := runPrepassAZL(t, map[string][]map[string]any{
		"system.version": {{"version": "26.7.1.1", "collected_at": "2026-10-29 12:00:00"}},
		"system.errors": {{"name": "ACCESS_DENIED", "code": 497, "value": "40", "last_error_time": "2026-10-20 09:00:00",
			"last_error_message": "Not enough privileges. To execute this query, it's necessary to have the grant dictGet ON db.d2"}},
	})
	if strings.Contains(out, "now fail an access check") {
		t.Errorf("a 9-day-old denial is reported as a current regression:\n%s", out)
	}
	if !strings.Contains(out, "last at 2026-10-20 09:00:00") {
		t.Errorf("the old denial is not reported as history with its time:\n%s", out)
	}
}
