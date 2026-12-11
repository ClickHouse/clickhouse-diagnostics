package dashboard

import (
	"regexp"
	"strings"
	"testing"
	"time"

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
	p := backupsPanel(log, now, true, "", "")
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
	if got := backupsPanel(nil, nil, true, "", ""); len(got["operations"].(rows)) != 0 {
		t.Fatalf("empty: %v", got)
	}
}

// Review fixes:
//   - backup_log can hold only an operation's start row (flushed every
//     7.5 s) while system.backups has its end: the end is shown, not killed;
//   - an operation is its host and id — an ON CLUSTER backup has one id on
//     every replica — with hosts compared by short name;
//   - system.backups lists everything since the server started: a finished
//     operation older than the window is not shown.
func TestBackupsPanel_StartRowsReplicasWindow(t *testing.T) {
	start := func(host, id string) bundle.Row {
		return bundle.Row{"hostname": host, "id": id, "name": "S3('b/" + id + "')", "operation": "backup", "final_status": "CREATING_BACKUP",
			"start_time": "2026-10-29 11:00:00.000000", "end_time": ""}
	}
	log := []bundle.Row{start("h1.svc.local", "oc"), start("h2.svc.local", "oc"), start("h3.svc.local", "oc")}
	now := []bundle.Row{
		{"hostname": "h1", "id": "oc", "name": "S3('b/oc')", "status": "BACKUP_FAILED", "error_code": "499",
			"start_time": "2026-10-29 11:00:00.000000", "end_time": "2026-10-29 11:30:00.000000"},
		{"hostname": "h2", "id": "oc", "name": "S3('b/oc')", "status": "CREATING_BACKUP", "total_size": "10",
			"start_time": "2026-10-29 11:00:00.000000", "end_time": ""},
		// Since the restart, but before the window: not shown.
		{"hostname": "h1", "id": "old", "name": "S3('b/old')", "status": "BACKUP_CREATED",
			"start_time": "2026-09-01 03:00:00.000000", "end_time": "2026-09-01 03:30:00.000000"},
		// Only here, inside the window: shown.
		{"hostname": "h2", "id": "new", "name": "S3('b/new')", "status": "BACKUP_CREATED",
			"start_time": "2026-10-29 11:50:00.000000", "end_time": "2026-10-29 11:55:00.000000"},
	}
	p := backupsPanel(log, now, true, "2026-09-29 12:00:00", "")
	got := map[string]string{}
	for _, o := range p["operations"].(rows) {
		got[o["hostname"].(string)+"|"+o["id"].(string)] = o["status"].(string)
	}
	want := map[string]string{"h1.svc.local|oc": "BACKUP_FAILED", "h2.svc.local|oc": "CREATING_BACKUP", "h3.svc.local|oc": "killed", "h2|new": "BACKUP_CREATED"}
	if len(got) != len(want) {
		t.Fatalf("operations %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	s := p["summary"].(map[string]interface{})
	if s["failed"] != 1 || s["running"] != 1 || s["killed"] != 1 {
		t.Errorf("summary: %v", s)
	}
}

// The panel banner: a backup collector that had nothing to read ("no
// backup recorded"), or no backup_log yet (code 36 before v0.12), is not a
// skipped panel; any other failure of the history is.
func TestFromFiles_BackupBanner(t *testing.T) {
	for _, c := range []struct {
		name   string
		status map[string]bundle.Status
		banner bool
	}{
		{"nothing to read", map[string]bundle.Status{
			"system.backup_log_30_days": {State: "skipped", Reason: "no backup recorded: system.backup_log is absent or empty on this server"},
			"system.backups":            {State: "skipped", Reason: "no backup recorded: system.backup_log exists and is empty on this server, so nothing has run since it was created"}}, false},
		{"no backup_log yet", map[string]bundle.Status{
			"system.backup_log_30_days": {State: "failed", Reason: "Code: 36. DB::Exception: Error while executing table function merge. Either there is no database, which matches regular expression `system`, or there are no tables in database `system`, which matches regular expression `^backup_log`. (BAD_ARGUMENTS)"}}, false},
		{"another merge() failure", map[string]bundle.Status{
			"system.backup_log_30_days": {State: "failed", Reason: "Code: 497. DB::Exception: Error while executing table function merge: not enough privileges. (ACCESS_DENIED)"}}, true},
		{"history timed out", map[string]bundle.Status{
			"system.backup_log_30_days": {State: "failed", Reason: "Code: 159. Timeout exceeded"}}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := NewGenerator(nil, "onprem").WithBundle(bundle.Open(runDir(t, map[string][]frow{}), c.status))
			g.collectFromFiles()
			found := false
			for _, s := range g.skippedPanels {
				if strings.Contains(s, "backup") {
					found = true
				}
			}
			if found != c.banner {
				t.Errorf("banner %v, want %v: %v", found, c.banner, g.skippedPanels)
			}
		})
	}
}

// Review: the panel's window is the collector's. It starts at -from, else
// at the collection time less 30 days — 10 in an essential run, with or
// without -to (the collector counts back from now, not from -to) — and ends
// at the window's end: a finished operation after -to is not shown and
// cannot be the last success.
func TestBackupsPanel_WindowIsTheCollectors(t *testing.T) {
	now := []bundle.Row{
		{"hostname": "h1", "id": "early", "status": "BACKUP_CREATED", "start_time": "2026-10-20 03:00:00.000000", "end_time": "2026-10-20 03:10:00.000000"},
		{"hostname": "h1", "id": "late", "status": "BACKUP_CREATED", "start_time": "2026-10-28 03:00:00.000000", "end_time": "2026-10-28 03:10:00.000000"},
		{"hostname": "h1", "id": "run", "status": "CREATING_BACKUP", "start_time": "2026-10-29 11:00:00.000000", "end_time": ""},
	}
	p := backupsPanel(nil, now, true, "2026-10-19 12:00:00", "2026-10-26 12:00:00")
	var ids []string
	for _, o := range p["operations"].(rows) {
		ids = append(ids, o["id"].(string))
	}
	if strings.Join(ids, ",") != "run,early" {
		t.Errorf("operations %v, want the running one and the one inside the window", ids)
	}
	// Started before -to, ended after it: at the window's end it was
	// running — not finished, not killed.
	q := backupsPanel([]bundle.Row{{"hostname": "h1", "id": "late", "operation": "backup", "final_status": "CREATING_BACKUP",
		"start_time": "2026-10-26 11:00:00.000000", "end_time": ""}},
		[]bundle.Row{{"hostname": "h1", "id": "late", "status": "BACKUP_CREATED", "start_time": "2026-10-26 11:00:00.000000", "end_time": "2026-10-26 13:00:00.000000"}},
		true, "2026-10-19 12:00:00", "2026-10-26 12:00:00")
	if ops := q["operations"].(rows); len(ops) != 1 || ops[0]["status"] != "CREATING_BACKUP" {
		t.Errorf("an operation that ended after -to: %v", ops)
	}
	if s := p["summary"].(map[string]interface{}); s["last_success"] != "2026-10-20 03:10:00" {
		t.Errorf("last success %v — a backup after -to was taken", s["last_success"])
	}

	to := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	g := NewGenerator(nil, "onprem").WithCollectMode("essential", "requested", nil)
	g.WithWindow(time.Time{}, to)
	if got := g.backupWindow("2026-10-29 12:00:00", "UTC"); got.since != "2026-10-19 12:00:00" || got.until != "2026-10-26 12:00:00" {
		t.Errorf("essential with -to: %+v, want since = collection less 10 days, until = -to", got)
	}
	g = NewGenerator(nil, "onprem")
	if got := g.backupWindow("2026-10-29 12:00:00", "UTC"); got.since != "2026-09-29 12:00:00" || got.until != "2026-10-29 12:00:00" {
		t.Errorf("full: %+v", got)
	}
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	g.WithWindow(from, time.Time{})
	if got := g.backupWindow("2026-10-29 12:00:00", "UTC"); got.since != "2026-10-01 00:00:00" {
		t.Errorf("-from: %+v", got)
	}
}

// Review: the sidebar lists the sections in the order the page shows them,
// so the scroll-spy highlight and a click move the same way.
func TestTemplate_NavFollowsSections(t *testing.T) {
	links := regexp.MustCompile(`<a href="#(sec-[a-z0-9-]+)"`).FindAllStringSubmatch(htmlTemplate, -1)
	last, lastID := -1, ""
	for _, l := range links {
		i := strings.Index(htmlTemplate, `<section id="`+l[1]+`"`)
		if i < 0 {
			continue
		}
		if i < last {
			t.Errorf("sidebar lists %s after %s, but the page shows it before", l[1], lastID)
		}
		last, lastID = i, l[1]
	}
}

// Review: -from / -to bound the window even when the collection time is
// unknown (system.version not collected); and without system.backups an
// unfinished operation is unknown, not killed — it may still be running.
func TestBackupsPanel_PartialEvidence(t *testing.T) {
	g := NewGenerator(nil, "onprem")
	g.WithWindow(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	if got := g.backupWindow("", "UTC"); got.since != "2026-10-01 00:00:00" || got.until != "2026-10-02 00:00:00" {
		t.Errorf("explicit bounds without a collection time: %+v", got)
	}
	log := []bundle.Row{{"hostname": "h1", "id": "r", "operation": "restore", "final_status": "RESTORING",
		"start_time": "2026-10-29 07:00:00.000000", "end_time": ""}}
	p := backupsPanel(log, nil, false, "", "")
	ops := p["operations"].(rows)
	if len(ops) != 1 || ops[0]["status"] != "unknown" {
		t.Fatalf("without system.backups: %v", ops)
	}
	s := p["summary"].(map[string]interface{})
	if s["killed"] != 0 || s["running"] != 0 || s["unknown"] != 1 {
		t.Errorf("summary: %v", s)
	}
	if p := backupsPanel(log, nil, true, "", ""); p["operations"].(rows)[0]["status"] != "killed" {
		t.Errorf("with an empty system.backups the operation was killed (lost on restart)")
	}
}
