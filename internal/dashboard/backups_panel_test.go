package dashboard

import (
	"testing"

	"clickhouse-diagnostic/internal/bundle"
)

// The Backups section reads backup_log (one row per operation) and
// system.backups (running, and terminal operations backup_log has not
// flushed yet). One row per operation, newest first; days counted by status;
// the summary names the last success and what is running.
func TestBackupsPanel(t *testing.T) {
	log := []bundle.Row{
		{"hostname": "h1", "id": "a", "name": "S3('b/a')", "operation": "backup", "final_status": "BACKUP_CREATED",
			"start_time": "2026-10-27 03:00:00.000000", "end_time": "2026-10-27 03:40:00.000000", "duration_ms": "2400000", "total_size": "1000000000000"},
		{"hostname": "h1", "id": "b", "name": "S3('b/b')", "operation": "backup", "final_status": "BACKUP_FAILED", "error_code": "159",
			"error": "Code: 159. Timeout", "start_time": "2026-10-28 03:00:00.000000", "end_time": "2026-10-28 04:00:00.000000", "duration_ms": "3600000"},
		{"hostname": "h1", "id": "k", "name": "S3('b/k')", "operation": "backup", "final_status": "CREATING_BACKUP",
			"start_time": "2026-10-28 20:00:00.000000", "end_time": ""},
	}
	now := []bundle.Row{
		{"id": "r", "name": "S3('b/r')", "status": "RESTORING", "start_time": "2026-10-29 09:00:00.000000", "end_time": "",
			"total_size": "500000000000", "num_files": "100", "files_read": "40", "bytes_read": "200000000000"},
		// Ended after backup_log's last flush: only here.
		{"id": "c", "name": "S3('b/c')", "status": "BACKUP_CREATED", "start_time": "2026-10-29 03:00:00.000000",
			"end_time": "2026-10-29 03:30:00.000000", "total_size": "1100000000000"},
	}
	p := backupsPanel(log, now)
	ops := p["operations"].(rows)
	var order []string
	for _, r := range ops {
		order = append(order, r["id"].(string)+":"+r["status"].(string))
	}
	if want := "r:RESTORING c:BACKUP_CREATED k:killed b:BACKUP_FAILED a:BACKUP_CREATED"; join(order) != want {
		t.Fatalf("operations %q, want %q", join(order), want)
	}
	if ops[1]["duration_s"] != 1800.0 || ops[4]["duration_s"] != 2400.0 || ops[3]["error_code"] != int64(159) {
		t.Fatalf("durations / codes: %v", ops)
	}
	if ops[0]["progress"] != "40 %" {
		t.Fatalf("restore progress: %v", ops[0])
	}
	s := p["summary"].(map[string]interface{})
	if s["last_success"] != "2026-10-29 03:30:00" || s["backups"] != 4 || s["restores"] != 1 || s["failed"] != 1 || s["running"] != 1 || s["killed"] != 1 {
		t.Fatalf("summary: %v", s)
	}
	days := p["days"].(rows)
	if len(days) != 4 || days[0]["day"] != "2026-10-27" {
		t.Fatalf("days: %v", days)
	}
	if got := backupsPanel(nil, nil); len(got["operations"].(rows)) != 0 {
		t.Fatalf("empty: %v", got)
	}
}
