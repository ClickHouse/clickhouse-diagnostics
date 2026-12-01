package main

import (
	"fmt"
	"strings"
	"testing"
)

// P-71: one replica cannot apply the replicated catalog state, so every DDL
// on the service times out waiting for it.
func TestInspectBundle_CatalogStateStuck(t *testing.T) {
	ex := []map[string]any{
		{"time": "2026-10-29 10:00:00", "type": "ExceptionBeforeStart", "exception_code": 159, "count": 14,
			"exception": "Code: 159. DB::Exception: Timeout exceeded: State update to version 4711 is not finished on 1 of 2 hosts. (TIMEOUT_EXCEEDED)"},
		{"time": "2026-10-29 11:00:00", "type": "ExceptionBeforeStart", "exception_code": 159, "count": 9,
			"exception": "Code: 159. DB::Exception: Timeout exceeded: State update to version 4712 is not finished on 1 of 2 hosts. (TIMEOUT_EXCEEDED)"},
		{"time": "2026-10-29 11:00:00", "type": "ExceptionWhileProcessing", "exception_code": 159, "count": 3,
			"exception": "Code: 159. DB::Exception: Timeout exceeded: elapsed 30 seconds. (TIMEOUT_EXCEEDED)"},
	}
	errs := []map[string]any{
		{"hostname": "node-a", "name": "NO_SUCH_COLUMN_IN_TABLE", "code": 16, "value": "8640", "last_error_time": "2026-10-29 11:59:50", "last_error_message": "There is no column `x` in table"},
		{"hostname": "node-b", "name": "NO_SUCH_COLUMN_IN_TABLE", "code": 16, "value": "2", "last_error_time": "2026-10-27 08:00:00", "last_error_message": "There is no column `y` in table"},
	}
	out := runPrepassAZL(t, map[string][]map[string]any{"system.query_log_exceptions_1_day": ex, "system.errors": errs})
	for _, want := range []string{"P-71", "23 DDL", "not finished on 1 of 2 hosts", "node-a NO_SUCH_COLUMN_IN_TABLE ×8640"} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "node-b NO_SUCH") {
		t.Errorf("a host with 2 old errors is named as the stuck replica:\n%s", out)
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
	for _, want := range []string{"P-74", "filesystem cache holds 87.54 GiB", "22.35 GiB of MergeTree data", "4,800,000 elements"} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
	if out := runPrepassAZL(t, bundle(20)); strings.Contains(out, "P-74") {
		t.Errorf("a cache smaller than the data is reported:\n%s", out)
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
