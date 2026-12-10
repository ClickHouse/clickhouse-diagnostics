package alert

import (
	"errors"
	"sort"
	"strings"
	"time"

	"clickhouse-diagnostic/internal/bundle"
)

func init() {
	RegisterCheck("backup_failed", checkBackupFailed)
	RegisterCheck("backup_stuck", checkBackupStuck)
	RegisterCheck("backup_stale", checkBackupStale)
}

const (
	backupLog  = "system.backup_log_30_days"
	backupsNow = "system.backups"

	// A backup or restore of at least backupLargeBytes is stuck after
	// backupLargeLimit, a smaller one after backupSmallLimit.
	backupLargeBytes = 1e12 // 1 TB
	backupLargeLimit = 10 * time.Hour
	backupSmallLimit = 4 * time.Hour

	backupFailedWindow = 24 * time.Hour
	backupStaleAfter   = 48 * time.Hour
	// backupFlushGap: an operation in system.backups but not in backup_log
	// counts as unflushed only if it ended this close to the window's end
	// (backup_log flushes every 7.5 s; minutes of margin for a slow flush).
	backupFlushGap = 5 * time.Minute
)

func backupStartStatus(s string) bool { return s == "CREATING_BACKUP" || s == "RESTORING" }

// backupErrorText is the error column outside gov; gov keeps only the code.
func backupErrorText(r bundle.Row) string {
	if e := r.Str("error"); e != "" {
		return e
	}
	if r.Int("has_error") == 1 {
		return "(error text not collected in gov)"
	}
	return ""
}

// backup_failed: backups and restores whose terminal status is a failure,
// ended in the 24 hours before collection, newest first.
func checkBackupFailed(b *bundle.Bundle, mode string) ([]row, error) {
	ops, err := backupOperations(b)
	if err != nil {
		return nil, err
	}
	// History is judged at the window's end: -to when given.
	now, loc, err := serverClock(b)
	if err != nil {
		return nil, err
	}
	var hits []bundle.Row
	for _, r := range ops {
		st := r.Str("final_status")
		if st != "BACKUP_FAILED" && st != "RESTORE_FAILED" {
			continue
		}
		end, ok := parseTime(r.Str("end_time"), loc)
		if !ok || now.Sub(end) > backupFailedWindow || end.After(now.Add(time.Minute)) {
			continue
		}
		hits = append(hits, r)
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Str("end_time") > hits[j].Str("end_time") })
	var out []row
	for i, r := range hits {
		if i == 50 {
			break
		}
		out = append(out, row{
			"hostname": r.Str("hostname"), "operation": r.Str("operation"), "name": r.Str("name"),
			"status": r.Str("final_status"), "error_code": r.Int("error_code"), "error": backupErrorText(r),
			"start_time": r.Str("start_time"), "end_time": r.Str("end_time"),
			"duration": backupDuration(r.Int("duration_ms")),
		})
	}
	return out, nil
}

// backup_stuck: an operation running longer than its size allows — 10 h for
// 1 TB or more, 4 h below — and operations that were killed: their log ends
// in a start status and they are no longer running.
//
// A RESTORE knows its full size from the start (total_size is the backup's).
// A running BACKUP reports what it has written so far, so its expected size
// is the larger of that and the largest successful backup the same host made
// in the window; with no such history and under 1 TB written, a backup past
// 4 h is reported as slow rather than stuck.
func checkBackupStuck(b *bundle.Bundle, mode string) ([]row, error) {
	// Running and killed both need the in-memory list: without it nothing
	// can be called either (a 2 TB restore 5 h in is within its limit, and
	// age alone does not prove it was killed) — not applicable.
	running, err := b.Rows(backupsNow)
	if err != nil {
		return nil, err
	}
	// The history only sets the size a running backup is judged by, and
	// shows the killed ones; without it, both are simply not known.
	ops, _ := backupOperations(b)
	now, loc, err := collectedAt(b)
	if err != nil {
		return nil, err
	}
	// Largest successful backup per host in the window: the expected size
	// of a running one.
	// Keyed by short host name: backup_log carries the FQDN, a cloud
	// system.backups row hostName(). "" holds the largest over every host,
	// for onprem / gov running rows only, which carry no hostname (one
	// node): a cloud host never borrows another host's history.
	history := map[string]uint64{}
	for _, r := range ops {
		if r.Str("final_status") != "BACKUP_CREATED" {
			continue
		}
		for _, k := range []string{shortHost(r.Str("hostname")), ""} {
			if v, ok := history[k]; !ok || r.Uint("total_size") > v {
				history[k] = r.Uint("total_size")
			}
		}
	}
	host := func(r bundle.Row) string {
		if h := r.Str("hostname"); h != "" {
			return h
		}
		return serverHost(b)
	}
	var out []row
	for _, r := range running {
		st := r.Str("status")
		if !backupStartStatus(st) {
			continue
		}
		start, ok := parseTime(r.Str("start_time"), loc)
		if !ok {
			continue
		}
		elapsed := now.Sub(start)
		size, known := r.Uint("total_size"), st == "RESTORING"
		if st == "CREATING_BACKUP" {
			hist, has := history[shortHost(r.Str("hostname"))]
			if has && hist > size {
				size = hist
			}
			known = has || size >= backupLargeBytes
		}
		limit := backupSmallLimit
		if float64(size) >= backupLargeBytes {
			limit = backupLargeLimit
		}
		if elapsed <= limit {
			continue
		}
		state := "stuck"
		if !known {
			state = "slow"
		}
		out = append(out, row{
			"hostname": host(r), "state": state, "status": st, "name": r.Str("name"),
			"start_time": r.Str("start_time"), "elapsed": elapsed.Round(time.Minute).String(),
			"limit": limit.String(), "expected_size": formatReadableSize(float64(size)),
			"progress": progressText(r),
		})
	}
	// Killed: the log stops at a start status and system.backups does not
	// know the operation at all — it is lost on restart, which is what ends
	// such an operation (a restart, a crash, a pod drain). One it knows
	// either runs or ended after the window's end (-to).
	known := map[string]bool{}
	for _, r := range running {
		if h := r.Str("hostname"); h != "" {
			known[opKey(h, r.Str("id"))] = true
		} else {
			known["|"+r.Str("id")] = true
		}
	}
	for _, r := range ops {
		if !backupStartStatus(r.Str("final_status")) || known[opKey(r.Str("hostname"), r.Str("id"))] || known["|"+r.Str("id")] {
			continue
		}
		out = append(out, row{
			"hostname": host(r), "state": "killed", "status": r.Str("final_status"), "name": r.Str("name"),
			"start_time": r.Str("start_time"), "elapsed": "-", "limit": "-",
			"expected_size": formatReadableSize(float64(r.Uint("total_size"))), "progress": progressText(r),
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["start_time"].(string) < out[j]["start_time"].(string) })
	if len(out) > 50 {
		out = out[:50]
	}
	return out, nil
}

// shortHost is a host name up to its first dot.
func shortHost(h string) string {
	if i := strings.IndexByte(h, '.'); i > 0 {
		return h[:i]
	}
	return h
}

func progressText(r bundle.Row) string {
	if n := r.Uint("num_files"); n > 0 && r.Uint("files_read") > 0 {
		return formatReadableSize(float64(r.Uint("bytes_read"))) + " / " + formatReadableSize(float64(r.Uint("total_size")))
	}
	return formatReadableSize(float64(r.Uint("total_size"))) + " written"
}

// backup_stale: backups ran in the window, but none succeeded in the 48
// hours before collection. One row: the last success and what happened since.
func checkBackupStale(b *bundle.Bundle, mode string) ([]row, error) {
	ops, err := backupOperations(b)
	if err != nil {
		return nil, err
	}
	now, loc, err := serverClock(b)
	if err != nil {
		return nil, err
	}
	var last time.Time
	var lastName string
	backups, failedSince := 0, 0
	for _, r := range ops {
		if r.Str("operation") != "backup" {
			continue
		}
		backups++
		if r.Str("final_status") == "BACKUP_CREATED" {
			if end, ok := parseTime(r.Str("end_time"), loc); ok && end.After(last) {
				last, lastName = end, r.Str("name")
			}
		}
	}
	if backups == 0 || (!last.IsZero() && now.Sub(last) <= backupStaleAfter) {
		return nil, nil
	}
	for _, r := range ops {
		if r.Str("operation") == "backup" && r.Str("final_status") == "BACKUP_FAILED" {
			if end, ok := parseTime(r.Str("end_time"), loc); ok && end.After(last) {
				failedSince++
			}
		}
	}
	lastText, age := "none in the window", "-"
	if !last.IsZero() {
		lastText, age = last.Format("2006-01-02 15:04:05"), now.Sub(last).Round(time.Hour).String()
	}
	return []row{{"last_success": lastText, "last_success_name": lastName, "age": age,
		"backups_in_window": int64(backups), "failed_since": int64(failedSince)}}, nil
}

// backupOperations is one row per operation in the log-shaped columns of
// system.backup_log_30_days, completed by system.backups: backup_log is
// flushed every 7.5 s, so an operation that ended just before collection
// is only in the in-memory list — either entirely, or with just its start
// row in the log. Its end wins over a start row (the operation failed or
// finished; it was not killed) and is added when the log lacks it.
//
// An operation is its host and id: an ON CLUSTER backup has one id on
// every replica. Hosts compare by short name (backup_log carries the FQDN,
// a cloud system.backups row hostName()); an onprem / gov system.backups row
// has no hostname (one node) and matches by id.
// The error is the log's; both files missing is the log's NotCollected.
func backupOperations(b *bundle.Bundle) ([]bundle.Row, error) {
	ops, errLog := b.Rows(backupLog)
	now, errNow := b.Rows(backupsNow)
	// Without the history the checks cannot say "clean" — unless there is
	// none by design: the collector skipped backup_log because no backup was
	// ever recorded, and then the in-memory list is all there is.
	if errLog != nil && (errNow != nil || !nothingRecorded(errLog)) {
		return nil, errLog
	}
	windowEnd, loc, err := serverClock(b)
	if err != nil {
		return nil, err
	}
	out := append([]bundle.Row{}, ops...)
	byKey, byID := map[string]int{}, map[string][]int{}
	for i, r := range ops {
		byKey[opKey(r.Str("hostname"), r.Str("id"))] = i
		byID[r.Str("id")] = append(byID[r.Str("id")], i)
	}
	for _, r := range now {
		st := r.Str("status")
		if backupStartStatus(st) {
			continue
		}
		// An end after the window's end (-to) is outside what was asked.
		ended, ok := parseTime(r.Str("end_time"), loc)
		if !ok || ended.After(windowEnd) {
			continue
		}
		idx := -1
		if h := r.Str("hostname"); h != "" {
			if i, ok := byKey[opKey(h, r.Str("id"))]; ok {
				idx = i
			}
		} else if l := byID[r.Str("id")]; len(l) > 0 {
			idx = l[0]
		}
		// One the log does not have at all is either unflushed — it ended
		// in the minutes before the window's end — or older than the window:
		// system.backups keeps everything since the server started.
		if idx < 0 && errLog == nil && windowEnd.Sub(ended) > backupFlushGap {
			continue
		}
		term := bundle.Row{}
		for k, v := range r {
			term[k] = v
		}
		op := "backup"
		if strings.HasPrefix(st, "RESTORE") {
			op = "restore"
		}
		term["operation"], term["final_status"] = op, st
		if start, ok := parseTime(r.Str("start_time"), loc); ok {
			term["duration_ms"] = ended.Sub(start).Milliseconds()
		}
		switch {
		case idx < 0:
			out = append(out, term)
		case backupStartStatus(out[idx].Str("final_status")):
			merged := bundle.Row{}
			for k, v := range out[idx] {
				merged[k] = v
			}
			for k, v := range term {
				if k != "hostname" {
					merged[k] = v
				}
			}
			out[idx] = merged
		}
	}
	return out, nil
}

// nothingRecorded: the collector skipped backup_log because no backup was
// ever recorded on the server (the table absent or empty everywhere).
func nothingRecorded(err error) bool {
	var nc *bundle.NotCollected
	return errors.As(err, &nc) && nc.State == "skipped" && strings.HasPrefix(nc.Reason, "no backup recorded")
}

// opKey names one operation on one host.
func opKey(host, id string) string { return shortHost(host) + "|" + id }

// backupDuration reads a duration in ms the way a person would: seconds
// under a minute (a lab backup takes milliseconds), whole seconds above.
func backupDuration(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d < time.Second {
		return d.String()
	}
	return d.Round(time.Second).String()
}
