package alert

import (
	"strings"
	"testing"
	"time"

	"clickhouse-diagnostic/internal/bundle"
)

// fixtureNow is 2026-10-29 12:00:00 (system.version collected_at).
func bkVersion() []row {
	return []row{{"version": "26.7.1.1", "hostname": "h1", "timezone": "UTC", "collected_at": fixtureNow}}
}

func TestCheck_BackupFailed(t *testing.T) {
	b := fixture(t, map[string][]row{"system.version": bkVersion(), "system.backup_log_30_days": {
		{"hostname": "h1", "id": "a", "operation": "restore", "final_status": "RESTORE_FAILED", "error_code": "608", "error": "Code: 608. already contains some data",
			"start_time": "2026-10-29 09:00:00.000000", "end_time": "2026-10-29 10:00:00.000000", "duration_ms": "3600000"},
		{"hostname": "h1", "id": "b", "operation": "backup", "final_status": "BACKUP_FAILED", "error_code": "499",
			"start_time": "2026-10-27 01:00:00.000000", "end_time": "2026-10-27 02:00:00.000000", "duration_ms": "3600000"},
		{"hostname": "h1", "id": "c", "operation": "backup", "final_status": "BACKUP_CREATED",
			"start_time": "2026-10-29 03:00:00.000000", "end_time": "2026-10-29 03:30:00.000000", "duration_ms": "1800000"},
		// Gov: no text, the code and has_error.
		{"hostname": "H", "id": "d", "operation": "backup", "final_status": "BACKUP_FAILED", "error_code": "159", "has_error": 1,
			"start_time": "2026-10-29 01:00:00.000000", "end_time": "2026-10-29 02:00:00.000000", "duration_ms": "3600000"},
	}})
	rows := runCheck(t, "backup_failed", "onprem", b)
	if len(rows) != 2 || rows[0]["status"] != "RESTORE_FAILED" || rows[0]["error_code"] != int64(608) || rows[0]["duration"] != "1h0m0s" ||
		rows[1]["error_code"] != int64(159) || !strings.Contains(rows[1]["error"].(string), "not collected in gov") {
		t.Fatalf("rows: %v", rows)
	}
	c, _ := lookupCheck("go:backup_failed")
	if _, err := c(fixture(t, map[string][]row{"system.version": bkVersion()}), "onprem"); !isNotCollected(err) {
		t.Fatalf("missing file: want NotCollected, got %v", err)
	}
}

func TestCheck_BackupStuck(t *testing.T) {
	log := []row{
		// A 2 TB backup succeeded before: a running backup is judged as a
		// 2 TB one (10 h), whatever it has written so far.
		{"hostname": "h1", "id": "old", "operation": "backup", "final_status": "BACKUP_CREATED", "total_size": "2000000000000",
			"start_time": "2026-10-28 00:00:00.000000", "end_time": "2026-10-28 06:00:00.000000"},
		// The log stops at its start status and it is not running: killed.
		{"hostname": "h1", "id": "gone", "operation": "backup", "final_status": "CREATING_BACKUP",
			"start_time": "2026-10-29 07:00:00.000000", "end_time": ""},
		// Running (listed in system.backups): not killed.
		{"hostname": "h1", "id": "run1", "operation": "backup", "final_status": "CREATING_BACKUP",
			"start_time": "2026-10-29 01:00:00.000000", "end_time": ""},
	}
	running := []row{
		{"id": "run1", "name": "S3('b/run1')", "status": "CREATING_BACKUP", "start_time": "2026-10-29 01:00:00.000000", "total_size": "300000000000"},                                                          // 11 h → stuck (2 TB history)
		{"id": "run2", "name": "S3('b/run2')", "status": "CREATING_BACKUP", "start_time": "2026-10-29 07:00:00.000000", "total_size": "100000000000"},                                                          // 5 h < 10 h
		{"id": "r1", "name": "S3('b/x')", "status": "RESTORING", "start_time": "2026-10-29 07:00:00.000000", "total_size": "500000000000", "num_files": "10", "files_read": "4", "bytes_read": "200000000000"}, // 5 h, 500 GB → stuck
		{"id": "r2", "name": "S3('b/y')", "status": "RESTORING", "start_time": "2026-10-29 07:00:00.000000", "total_size": "3000000000000"},                                                                    // 5 h, 3 TB → fine
		{"id": "done", "name": "S3('b/z')", "status": "BACKUP_CREATED", "start_time": "2026-10-28 01:00:00.000000", "total_size": "1"},
	}
	rows := runCheck(t, "backup_stuck", "onprem", fixture(t, map[string][]row{"system.version": bkVersion(), "system.backup_log_30_days": log, "system.backups": running}))
	got := map[string]string{}
	for _, r := range rows {
		got[r["name"].(string)+"|"+r["status"].(string)] = r["state"].(string)
	}
	if len(rows) != 3 || got["S3('b/run1')|CREATING_BACKUP"] != "stuck" || got["S3('b/x')|RESTORING"] != "stuck" || got["|CREATING_BACKUP"] != "killed" {
		t.Fatalf("rows: %v", rows)
	}
	for _, r := range rows {
		if r["name"] == "S3('b/run1')" && (r["limit"] != "10h0m0s" || r["expected_size"] != "1.82 TiB") {
			t.Fatalf("run1 judged against the 2 TB history: %v", r)
		}
		if r["name"] == "S3('b/x')" && r["progress"] != "186.26 GiB / 465.66 GiB" {
			t.Fatalf("restore progress: %v", r)
		}
	}

	// Cloud: backup_log names the host by its FQDN, system.backups (hostName())
	// by its short name. The running backup on h2 is judged by h2's own
	// history (10 GB → 4 h), not by h1's 2 TB.
	rows = runCheck(t, "backup_stuck", "cloud", fixture(t, map[string][]row{"system.version": bkVersion(),
		"system.backup_log_30_days": {
			{"hostname": "h1.svc.local", "id": "a", "operation": "backup", "final_status": "BACKUP_CREATED", "total_size": "2000000000000",
				"start_time": "2026-10-28 00:00:00.000000", "end_time": "2026-10-28 06:00:00.000000"},
			{"hostname": "h2.svc.local", "id": "b", "operation": "backup", "final_status": "BACKUP_CREATED", "total_size": "10000000000",
				"start_time": "2026-10-28 00:00:00.000000", "end_time": "2026-10-28 00:10:00.000000"},
		},
		"system.backups": {
			{"hostname": "h2", "id": "c", "name": "S3('b/c')", "status": "CREATING_BACKUP", "start_time": "2026-10-29 07:00:00.000000", "total_size": "100000000000"},
		}}))
	if len(rows) != 1 || rows[0]["state"] != "stuck" || rows[0]["limit"] != "4h0m0s" {
		t.Fatalf("a cloud backup is not judged by its own host's history: %v", rows)
	}

	// No history and under 1 TB written after 4 h: slow, not stuck.
	rows = runCheck(t, "backup_stuck", "onprem", fixture(t, map[string][]row{"system.version": bkVersion(), "system.backups": {
		{"id": "n", "name": "S3('b/new')", "status": "CREATING_BACKUP", "start_time": "2026-10-29 07:00:00.000000", "total_size": "100000000000"},
	}}))
	if len(rows) != 1 || rows[0]["state"] != "slow" {
		t.Fatalf("first backup with no history: %v", rows)
	}
}

func TestCheck_BackupStale(t *testing.T) {
	op := func(id, st, end string) row {
		return row{"hostname": "h1", "id": id, "operation": "backup", "final_status": st, "end_time": end}
	}
	rows := runCheck(t, "backup_stale", "onprem", fixture(t, map[string][]row{"system.version": bkVersion(), "system.backup_log_30_days": {
		op("1", "BACKUP_CREATED", "2026-10-26 03:00:00.000000"),
		op("2", "BACKUP_FAILED", "2026-10-27 03:10:00.000000"),
		op("3", "BACKUP_FAILED", "2026-10-28 03:10:00.000000"),
	}}))
	if len(rows) != 1 || rows[0]["last_success"] != "2026-10-26 03:00:00" || rows[0]["failed_since"] != int64(2) || rows[0]["age"] != "81h0m0s" {
		t.Fatalf("stale: %v", rows)
	}
	if rows := runCheck(t, "backup_stale", "onprem", fixture(t, map[string][]row{"system.version": bkVersion(), "system.backup_log_30_days": {
		op("1", "BACKUP_CREATED", "2026-10-29 03:00:00.000000"),
	}})); len(rows) != 0 {
		t.Fatalf("a success 9 h ago is stale: %v", rows)
	}
	// Only restores in the window: no schedule to judge.
	if rows := runCheck(t, "backup_stale", "onprem", fixture(t, map[string][]row{"system.version": bkVersion(), "system.backup_log_30_days": {
		{"hostname": "h1", "id": "r", "operation": "restore", "final_status": "RESTORED", "end_time": "2026-10-20 03:00:00.000000"},
	}})); len(rows) != 0 {
		t.Fatalf("restores only: %v", rows)
	}
}

// Review on the lab: backup_log is flushed every 7.5 s, so an operation that
// ended just before collection is only in system.backups. Its terminal row
// counts as history for failures and staleness.
func TestCheck_BackupOpsIncludeUnflushed(t *testing.T) {
	b := fixture(t, map[string][]row{"system.version": bkVersion(),
		"system.backup_log_30_days": {
			{"hostname": "h1", "id": "old", "operation": "backup", "final_status": "BACKUP_CREATED",
				"start_time": "2026-10-25 03:00:00.000000", "end_time": "2026-10-25 03:30:00.000000", "duration_ms": "1800000"},
		},
		"system.backups": {
			{"id": "new_fail", "name": "S3('b/n')", "status": "BACKUP_FAILED", "error": "Code: 598. DB::Exception: Backup already exists",
				"error_code": "598", "start_time": "2026-10-29 11:58:00.000000", "end_time": "2026-10-29 11:58:01.000000"},
			{"id": "new_ok", "name": "S3('b/m')", "status": "BACKUP_CREATED", "total_size": "10",
				"start_time": "2026-10-29 11:59:00.000000", "end_time": "2026-10-29 11:59:30.000000"},
			// Also in the log: counted once.
			{"id": "old", "name": "S3('b/o')", "status": "BACKUP_CREATED", "start_time": "2026-10-25 03:00:00.000000", "end_time": "2026-10-25 03:30:00.000000"},
		},
	})
	if rows := runCheck(t, "backup_failed", "onprem", b); len(rows) != 1 || rows[0]["error_code"] != int64(598) || rows[0]["duration"] != "1s" {
		t.Fatalf("unflushed failure: %v", rows)
	}
	if rows := runCheck(t, "backup_stale", "onprem", b); len(rows) != 0 {
		t.Fatalf("a success 30 s before collection, only in system.backups, is stale: %v", rows)
	}
}

// Review: backup_log is flushed every 7.5 s, so it can hold an operation's
// start row while system.backups already has its end. The end wins: the
// operation is failed or done, never killed. Operations are told apart by
// host and id — an ON CLUSTER backup has one id on every replica — with the
// host compared by its short name (backup_log: FQDN, system.backups:
// hostName(); an onprem system.backups row has none, one node).
func TestCheck_BackupTerminalBeatsStartRow(t *testing.T) {
	start := func(host, id string) row {
		return row{"hostname": host, "id": id, "operation": "backup", "final_status": "CREATING_BACKUP",
			"start_time": "2026-10-29 11:00:00.000000", "end_time": ""}
	}
	// Onprem: start row in the log, the failure only in system.backups.
	b := fixture(t, map[string][]row{"system.version": bkVersion(),
		"system.backup_log_30_days": {start("h1", "f")},
		"system.backups": {{"id": "f", "name": "S3('b/f')", "status": "BACKUP_FAILED", "error_code": "499", "error": "Code: 499. Access Denied",
			"start_time": "2026-10-29 11:00:00.000000", "end_time": "2026-10-29 11:30:00.000000"}},
	})
	if rows := runCheck(t, "backup_failed", "onprem", b); len(rows) != 1 || rows[0]["error_code"] != int64(499) || rows[0]["duration"] != "30m0s" {
		t.Fatalf("a failure behind a start row is lost: %v", rows)
	}
	if rows := runCheck(t, "backup_stuck", "onprem", b); len(rows) != 0 {
		t.Fatalf("a failed backup is reported as killed: %v", rows)
	}

	// Cloud, ON CLUSTER: one id on two replicas. h1 finished (only in
	// system.backups), h2 is still running; neither is killed, and h1's end
	// does not stand in for h2.
	b = fixture(t, map[string][]row{"system.version": bkVersion(),
		"system.backup_log_30_days": {start("h1.svc.local", "oc"), start("h2.svc.local", "oc")},
		"system.backups": {
			{"hostname": "h1", "id": "oc", "name": "S3('b/oc')", "status": "BACKUP_CREATED", "total_size": "10",
				"start_time": "2026-10-29 11:00:00.000000", "end_time": "2026-10-29 11:05:00.000000"},
			{"hostname": "h2", "id": "oc", "name": "S3('b/oc')", "status": "CREATING_BACKUP", "total_size": "10",
				"start_time": "2026-10-29 11:00:00.000000", "end_time": ""},
		},
	})
	if rows := runCheck(t, "backup_stuck", "cloud", b); len(rows) != 0 {
		t.Fatalf("ON CLUSTER backup: %v", rows)
	}
	// h3 never finished and is not running: killed, on h3 only.
	b = fixture(t, map[string][]row{"system.version": bkVersion(),
		"system.backup_log_30_days": {start("h1.svc.local", "oc"), start("h3.svc.local", "oc")},
		"system.backups": {{"hostname": "h1", "id": "oc", "name": "S3('b/oc')", "status": "CREATING_BACKUP",
			"start_time": "2026-10-29 11:00:00.000000", "end_time": ""}},
	})
	if rows := runCheck(t, "backup_stuck", "cloud", b); len(rows) != 1 || rows[0]["state"] != "killed" || rows[0]["hostname"] != "h3.svc.local" {
		t.Fatalf("killed on h3: %v", rows)
	}
}

// Review: a host with no successful backup in the window does not borrow
// another host's: the "" (any host) history is for onprem rows, which carry
// no hostname.
func TestCheck_BackupStuckNoBorrowedHistory(t *testing.T) {
	rows := runCheck(t, "backup_stuck", "cloud", fixture(t, map[string][]row{"system.version": bkVersion(),
		"system.backup_log_30_days": {
			{"hostname": "h1.svc.local", "id": "a", "operation": "backup", "final_status": "BACKUP_CREATED", "total_size": "2000000000000",
				"start_time": "2026-10-28 00:00:00.000000", "end_time": "2026-10-28 06:00:00.000000"},
		},
		"system.backups": {
			{"hostname": "h3", "id": "c", "name": "S3('b/c')", "status": "CREATING_BACKUP", "start_time": "2026-10-29 07:00:00.000000", "total_size": "100000000000"},
		}}))
	if len(rows) != 1 || rows[0]["state"] != "slow" || rows[0]["limit"] != "4h0m0s" {
		t.Fatalf("h3 judged by h1's 2 TB: %v", rows)
	}
}

// fixtureWith is fixture with collector statuses (skipped / failed and why).
func fixtureWith(t *testing.T, files map[string][]row, status map[string]bundle.Status) *bundle.Bundle {
	t.Helper()
	b := fixture(t, files)
	return bundle.Open(b.Dir(), status)
}

// Review round 2.
func TestCheck_BackupEvidenceAndWindow(t *testing.T) {
	op := func(id, st, start, end string) row {
		return row{"hostname": "h1", "id": id, "operation": "backup", "final_status": st, "start_time": start, "end_time": end, "error_code": "499"}
	}
	// -to three days before collection: the 24 h and 48 h count back from it.
	b := fixture(t, map[string][]row{"system.version": bkVersion(),
		"system.backup_log_30_days": {
			op("f", "BACKUP_FAILED", "2026-10-26 10:00:00.000000", "2026-10-26 11:00:00.000000"),
			op("ok", "BACKUP_CREATED", "2026-10-26 02:00:00.000000", "2026-10-26 03:00:00.000000"),
		},
		"system.backups": {}}).WithWindowEnd(time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC))
	if rows := runCheck(t, "backup_failed", "onprem", b); len(rows) != 1 {
		t.Errorf("-to: a failure 1 h before the window's end is lost: %v", rows)
	}
	if rows := runCheck(t, "backup_stale", "onprem", b); len(rows) != 0 {
		t.Errorf("-to: a success 9 h before the window's end is stale: %v", rows)
	}

	// system.backups holds everything since the server started: a finished
	// operation the log does not have is added only when it ended in the
	// minutes before the window's end (backup_log's flush gap) — older ones
	// are outside the window, not unflushed.
	b = fixture(t, map[string][]row{"system.version": bkVersion(),
		"system.backup_log_30_days": {op("ok", "BACKUP_CREATED", "2026-10-29 02:00:00.000000", "2026-10-29 03:00:00.000000")},
		"system.backups": {
			{"id": "old", "status": "BACKUP_FAILED", "error_code": "598", "start_time": "2026-10-29 01:00:00.000000", "end_time": "2026-10-29 01:00:01.000000"},
			{"id": "new", "status": "BACKUP_FAILED", "error_code": "598", "start_time": "2026-10-29 11:58:00.000000", "end_time": "2026-10-29 11:58:30.000000"},
		}})
	if rows := runCheck(t, "backup_failed", "onprem", b); len(rows) != 1 || rows[0]["start_time"] != "2026-10-29 11:58:00.000000" {
		t.Errorf("snapshot rows outside the flush gap were added: %v", rows)
	}

	// No backup_log for another reason than "no backup recorded" (a cloud
	// replica without it, a timeout): failed and stale cannot say clean.
	partial := map[string]bundle.Status{"system.backup_log_30_days": {State: "skipped", Reason: "1 of 2 replicas have no system.backup_log"}}
	b = fixtureWith(t, map[string][]row{"system.version": bkVersion(), "system.backups": {}}, partial)
	for _, c := range []string{"go:backup_failed", "go:backup_stale"} {
		check, _ := lookupCheck(c)
		if _, err := check(b, "cloud"); !isNotCollected(err) {
			t.Errorf("%s without the history: want not applicable, got %v", c, err)
		}
	}
	// "no backup recorded": the snapshot is all there is, and it counts.
	none := map[string]bundle.Status{"system.backup_log_30_days": {State: "skipped", Reason: "no backup recorded: system.backup_log is absent or empty on this server"}}
	b = fixtureWith(t, map[string][]row{"system.version": bkVersion(), "system.backups": {
		{"id": "x", "status": "BACKUP_FAILED", "error_code": "318", "start_time": "2026-10-29 09:00:00.000000", "end_time": "2026-10-29 09:00:01.000000"}}}, none)
	if rows := runCheck(t, "backup_failed", "onprem", b); len(rows) != 1 {
		t.Errorf("no backup_log by design: the snapshot's failure is lost: %v", rows)
	}

	// Without system.backups nothing can be called running or killed: a
	// 2 TB restore 5 h in is within its limit, not killed.
	b = fixtureWith(t, map[string][]row{"system.version": bkVersion(), "system.backup_log_30_days": {
		{"hostname": "h1", "id": "r", "operation": "restore", "final_status": "RESTORING", "total_size": "2000000000000",
			"start_time": "2026-10-29 07:00:00.000000", "end_time": ""}}},
		map[string]bundle.Status{"system.backups": {State: "failed", Reason: "Code: 159. Timeout"}})
	check, _ := lookupCheck("go:backup_stuck")
	if rows, err := check(b, "onprem"); !isNotCollected(err) {
		t.Errorf("stuck without system.backups: want not applicable, got %v %v", rows, err)
	}
}
