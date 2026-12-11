package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"clickhouse-diagnostic/internal/runlog"
)

func bkOp(id, op, status, code, errText, start, end string, durMs int64, size string) map[string]any {
	r := map[string]any{"hostname": "h1", "id": id, "name": "S3('bucket/" + id + "')", "operation": op, "final_status": status,
		"error_code": code, "error": errText, "start_time": start, "end_time": end, "total_size": size, "num_files": "100", "log_rows": 2}
	if durMs >= 0 {
		r["duration_ms"] = durMs
	}
	return r
}

// HC-12: what backups and restores did, from backup_log and system.backups —
// failures named by cause, stuck / slow / killed operations, a stale
// schedule, the timings, and a backup_log that does not exist yet.
func TestInspectBundle_Backups(t *testing.T) {
	ver := []map[string]any{{"version": "26.7.1.1", "hostname": "h1", "timezone": "UTC", "collected_at": "2026-10-29 12:00:00"}}
	log := []map[string]any{
		bkOp("ok1", "backup", "BACKUP_CREATED", "0", "", "2026-10-25 03:00:00.000000", "2026-10-25 03:40:00.000000", 2400000, "2000000000000"),
		bkOp("ok2", "backup", "BACKUP_CREATED", "0", "", "2026-10-26 03:00:00.000000", "2026-10-26 04:00:00.000000", 3600000, "2100000000000"),
		bkOp("t1", "backup", "BACKUP_FAILED", "159", "Code: 159. DB::Exception: Timeout exceeded: elapsed 3600001 ms, maximum: 3600000 ms. (TIMEOUT_EXCEEDED)",
			"2026-10-29 01:00:00.000000", "2026-10-29 02:00:00.000000", 3600001, "0"),
		bkOp("s1", "backup", "BACKUP_FAILED", "499", "Code: 499. DB::Exception: Message: Please reduce your request rate. (S3_ERROR)",
			"2026-10-28 13:00:00.000000", "2026-10-28 13:10:00.000000", 600000, "0"),
		bkOp("k1", "backup", "CREATING_BACKUP", "0", "", "2026-10-28 20:00:00.000000", "", -1, "0"),
		bkOp("r1", "restore", "RESTORE_FAILED", "608", "Code: 608. DB::Exception: Cannot restore the table db.t because it already contains some data.",
			"2026-10-29 08:00:00.000000", "2026-10-29 08:01:00.000000", 60000, "500000000"),
	}
	out := runPrepassAZL(t, map[string][]map[string]any{
		"system.version":            ver,
		"system.backup_log_30_days": log,
		"system.backups":            {},
		"system.settings":           {{"name": "backup_threads", "value": "4", "changed": 1}},
	})
	for _, want := range []string{
		"HC-12.1", "3 backup/restore failure(s) in the 24 h before collection",
		"159 after 1h0m0s — a max_execution_time was applied to the backup", "499 after 10m0s — throttling", "608 after 1m0s — the restore target is not empty",
		"P-76",
		"HC-12.2", "killed", "S3('bucket/k1')",
		"HC-12.3", "no successful backup since 2026-10-26 04:00:00",
		"HC-12.4", "2 successful backup(s), 2 failed, 0 running", "p50 40m0s", "max 1h0m0s",
		"backup_threads = 4",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "-56") || strings.Contains(out, "-1796") {
		t.Errorf("a start row produced a 1970 duration:\n%s", out)
	}

	// A failure that ended just before collection is only in system.backups
	// (backup_log is flushed every 7.5 s): it is counted.
	out = runPrepassAZL(t, map[string][]map[string]any{
		"system.version":            ver,
		"system.backup_log_30_days": {bkOp("ok1", "backup", "BACKUP_CREATED", "0", "", "2026-10-29 03:00:00.000000", "2026-10-29 03:00:02.000000", 2000, "10")},
		"system.backups": {{"id": "n1", "name": "S3('bucket/n1')", "status": "BACKUP_FAILED", "error_code": "598", "error": "Code: 598. Backup already exists",
			"start_time": "2026-10-29 11:59:00.000000", "end_time": "2026-10-29 11:59:00.400000"}},
	})
	if !strings.Contains(out, "1 backup/restore failure(s)") || !strings.Contains(out, "598 after 400ms") {
		t.Errorf("an unflushed failure is not counted:\n%s", out)
	}

	// Cloud: a 1 TB service backed up in seconds (server-side copies) and one
	// running now. The running one is not a failure, and a size / duration
	// "throughput" of hundreds of GiB/s is not shown.
	out = runPrepassAZL(t, map[string][]map[string]any{
		"system.version": ver,
		"system.backup_log_30_days": {
			bkOp("c1", "backup", "BACKUP_CREATED", "0", "", "2026-10-25 05:00:00.000000", "2026-10-25 05:00:03.000000", 3000, "1099687988703"),
			bkOp("c2", "backup", "CREATING_BACKUP", "0", "", "2026-10-29 11:58:00.000000", "", -1, "0"),
		},
		"system.backups": {{"id": "c2", "name": "S3('bucket/c2')", "status": "CREATING_BACKUP", "start_time": "2026-10-29 11:58:00.000000", "end_time": "", "total_size": "100000000000"}},
	})
	for _, want := range []string{"1 successful backup(s), 0 failed, 1 running", "1 running now", "server-side copies"} {
		if !strings.Contains(out, want) {
			t.Errorf("cloud backups: pre-pass lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "GiB/s") || strings.Contains(out, "TiB/s") {
		t.Errorf("cloud backups: an impossible throughput is shown:\n%s", out)
	}

	// Review: the log holds only the start row (flushed every 7.5 s) and the
	// failure is in system.backups: a failure, not a killed operation. And
	// operations still running past their limit are stuck (a restore knows
	// its size) or slow (a backup with no history, under 1 TB written).
	out = runPrepassAZL(t, map[string][]map[string]any{
		"system.version":            ver,
		"system.backup_log_30_days": {bkOp("f1", "backup", "CREATING_BACKUP", "0", "", "2026-10-29 11:00:00.000000", "", -1, "0")},
		"system.backups": {
			{"id": "f1", "name": "S3('bucket/f1')", "status": "BACKUP_FAILED", "error_code": "499", "error": "Code: 499. Access Denied",
				"start_time": "2026-10-29 11:00:00.000000", "end_time": "2026-10-29 11:30:00.000000"},
			{"id": "run", "name": "S3('bucket/run')", "status": "CREATING_BACKUP", "total_size": "100000000000",
				"start_time": "2026-10-29 06:00:00.000000", "end_time": ""},
			{"id": "rst", "name": "S3('bucket/rst')", "status": "RESTORING", "total_size": "500000000000", "num_files": "10", "files_read": "4", "bytes_read": "200000000000",
				"start_time": "2026-10-29 07:00:00.000000", "end_time": ""},
		},
	})
	for _, want := range []string{"1 backup/restore failure(s)", "499 after 30m0s", "2 backup/restore operation(s) running past their limit",
		"S3('bucket/run') slow", "S3('bucket/rst') stuck"} {
		if !strings.Contains(out, want) {
			t.Errorf("start row + end / running: pre-pass lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "killed") {
		t.Errorf("a failed backup is reported as killed:\n%s", out)
	}

	// Review round 2: system.backups keeps everything since the server
	// started — a finished operation the log does not have counts only when
	// it ended in the minutes before collection (the flush gap). And without
	// system.backups nothing is called killed: age alone does not prove it.
	out = runPrepassAZL(t, map[string][]map[string]any{
		"system.version": ver,
		"system.backup_log_30_days": {
			bkOp("ok1", "backup", "BACKUP_CREATED", "0", "", "2026-10-29 03:00:00.000000", "2026-10-29 03:10:00.000000", 600000, "10"),
		},
		"system.backups": {{"id": "old", "name": "S3('bucket/old')", "status": "BACKUP_FAILED", "error_code": "598", "error": "Code: 598. exists",
			"start_time": "2026-10-29 06:00:00.000000", "end_time": "2026-10-29 06:00:01.000000"}},
	})
	if strings.Contains(out, "failure(s) in the 24 h") || !strings.Contains(out, "1 successful backup(s), 0 failed") {
		t.Errorf("an old snapshot row was imported:\n%s", out)
	}
	out = runPrepassAZL(t, map[string][]map[string]any{
		"system.version":            ver,
		"system.backup_log_30_days": {bkOp("r1", "restore", "RESTORING", "0", "", "2026-10-29 06:00:00.000000", "", -1, "2000000000000")},
	})
	if strings.Contains(out, "killed") {
		t.Errorf("killed without system.backups:\n%s", out)
	}
	// Another failure of merge() is not "no backup_log yet".
	out = runPrepassWithLog(t, "system.backup_log_30_days.sql", "Code: 497. DB::Exception: Error while executing table function merge: not enough privileges. (ACCESS_DENIED)")
	if strings.Contains(out, "no backup_log yet") {
		t.Errorf("a 497 from merge() read as 'no backup_log yet':\n%s", out)
	}

	// Review (#84): without backup_log the in-memory list is not the
	// history — after a restart it holds only what ran since. HC-12.1 /
	// 12.3 / 12.4 are not judged, unless the log is absent because nothing
	// was ever recorded.
	snap := map[string][]map[string]any{"system.backups": {
		{"id": "f", "name": "S3('bucket/f')", "status": "BACKUP_FAILED", "error_code": "499", "error": "Code: 499. Access Denied",
			"start_time": "2026-10-29 09:00:00.000000", "end_time": "2026-10-29 09:00:05.000000"}}}
	out = runPrepassWithEntries(t, snap,
		runlog.Entry{Stage: "collector", Name: "system.backup_log_30_days.sql", Source: "24.8.1.0", Status: "failed", Rows: -1, Error: "Code: 159. Timeout exceeded"},
		runlog.Entry{Stage: "collector", Name: "system.backups.sql", Source: "24.8.1.0", Status: "ok", Rows: 1})
	if strings.Contains(out, "HC-12.1") || strings.Contains(out, "HC-12.3") || strings.Contains(out, "HC-12.4") {
		t.Errorf("history judged without backup_log:\n%s", out)
	}
	out = runPrepassWithEntries(t, snap,
		runlog.Entry{Stage: "collector", Name: "system.backup_log_30_days.sql", Source: "24.8.1.0", Status: "skipped", Rows: -1,
			Extra: "no backup recorded: system.backup_log is absent or empty on this server"},
		runlog.Entry{Stage: "collector", Name: "system.backups.sql", Source: "24.8.1.0", Status: "ok", Rows: 1})
	if !strings.Contains(out, "1 backup/restore failure(s)") {
		t.Errorf("no backup_log by design: the in-memory failure is lost:\n%s", out)
	}

	// No backup_log yet: merge() finds no table (code 36) — information,
	// never a broken collector.
	out = runPrepassWithLog(t, "system.backup_log_30_days.sql", "Code: 36. DB::Exception: Error while executing table function merge. Either there is no database, which matches regular expression `system`, or there are no tables in database `system`, which matches regular expression `^backup_log`. (BAD_ARGUMENTS)")
	if !strings.Contains(out, "no backup_log yet") || strings.Contains(out, "failed for another reason") {
		t.Errorf("a missing backup_log is not read as 'no backup yet':\n%s", out)
	}

	// The collector looked at system.tables and skipped what had nothing to
	// read: "no backups", never a gap in the evidence.
	out = runPrepassWithEntries(t, nil,
		runlog.Entry{Stage: "collector", Name: "system.backup_log_30_days.sql", Source: "24.8.1.0", Status: "skipped", Rows: -1,
			Extra: "no backup recorded: system.backup_log is absent or empty on this server"},
		runlog.Entry{Stage: "collector", Name: "system.backups.sql", Source: "24.8.1.0", Status: "ok", Rows: 0, Extra: "system.backups_20261029_120000.jsonl"})
	if !strings.Contains(out, "no backup recorded on this server") || strings.Contains(out, "HC-12.3") {
		t.Errorf("a skipped backup_log is not read as 'no backups':\n%s", out)
	}
	// Cloud: a replica without backup_log — the history was not read.
	out = runPrepassWithEntries(t, nil, runlog.Entry{Stage: "collector", Name: "system.backup_log_30_days.sql", Source: "24.8.1.0", Status: "skipped", Rows: -1,
		Extra: "1 of 3 replicas have no system.backup_log — merge() fails there, and with it the read across replicas; system.backups still shows what is running"})
	if !strings.Contains(out, "backup history not collected") {
		t.Errorf("a cloud replica without backup_log is not reported:\n%s", out)
	}
}

// runPrepassWithLog builds a bundle whose execution_log.txt (written by the
// real recorder) shows one collector failed with errText.
func runPrepassWithLog(t *testing.T, collector, errText string) string {
	t.Helper()
	return runPrepassWithEntries(t, nil, runlog.Entry{Stage: "collector", Name: collector, Source: "24.8.1.0", Status: "failed", Rows: -1, Error: errText})
}

// runPrepassWithEntries builds a bundle with these files whose
// execution_log.txt (written by the real recorder) holds these entries.
func runPrepassWithEntries(t *testing.T, files map[string][]map[string]any, entries ...runlog.Entry) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	b := filepath.Join(t.TempDir(), "clickhouse_diagnostic_20261029_120000")
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(b, "system.version_20261029_120000.jsonl"), []byte(`{"version":"26.7.1.1","timezone":"UTC","collected_at":"2026-10-29 12:00:00"}`+"\n"), 0o644)
	for name, rows := range files {
		var sb strings.Builder
		for _, r := range rows {
			line, _ := json.Marshal(r)
			sb.Write(line)
			sb.WriteByte('\n')
		}
		_ = os.WriteFile(filepath.Join(b, name+"_20261029_120000.jsonl"), []byte(sb.String()), 0o644)
	}
	rec := runlog.New()
	for _, e := range entries {
		rec.Record(e)
	}
	if _, err := rec.Write(b); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(py, "-I", "-B", filepath.Join("..", "skills", "clickhouse-diagnostic", "scripts", "inspect_bundle.py"), b).CombinedOutput()
	if err != nil {
		t.Fatalf("pre-pass failed: %v\n%s", err, out)
	}
	return string(out)
}
