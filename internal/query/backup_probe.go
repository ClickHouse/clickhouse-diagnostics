package query

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The backup collectors run only when there is something to read. One look
// at system.tables (per replica in cloud), made the first time one of them
// is due, decides:
//   - system.backup_log_30_days is skipped when no replica has a row in
//     backup_log — no backup was ever recorded, or the table does not exist
//     (it is created by the first backup, or by SYSTEM FLUSH LOGS). In cloud
//     it is also skipped when some replica has no backup_log at all: merge()
//     fails there, and with it the read across every replica (636);
//   - system.backups is skipped only when backup_log exists on every replica
//     and is empty: nothing has run since it was created. With no backup_log
//     it still runs — the log may be disabled in the config, and then the
//     in-memory list is the only source.
//
// If the look itself fails, both run as they would without it.
const (
	backupLogCollector = "system.backup_log_30_days.sql"
	backupsCollector   = "system.backups.sql"
)

// backupLogState is what system.tables says about backup_log.
type backupLogState struct {
	replicas, withTable, withRows int
	err                           error
}

func (e *Executor) backupProbeSQL() string {
	from := "system.tables"
	if strings.EqualFold(e.mode, "cloud") {
		from = "clusterAllReplicas(default, system.tables)"
	}
	// Every replica answers with one row, matching tables or not; total_rows
	// is read from metadata, nothing is scanned. A NULL total_rows (an engine
	// that does not report it) counts as rows.
	return "SELECT hostName() AS host, " +
		"toUInt32(countIf(match(name, '^backup_log'))) AS tables, " +
		"toUInt32(countIf(match(name, '^backup_log') AND ifNull(total_rows, 1) > 0)) AS with_rows " +
		"FROM " + from + " WHERE database = 'system' GROUP BY host FORMAT JSONEachRow"
}

// backupLog runs the look once per executor.
func (e *Executor) backupLog() backupLogState {
	if e.bkState != nil {
		return *e.bkState
	}
	st := backupLogState{}
	// Timed and shown to the watchdog like a collector: a timeout switches
	// an auto collection to essential.
	started := time.Now()
	out, err := e.client.ExecuteQuery(e.backupProbeSQL())
	e.watch.Observe("backup look (system.tables)", time.Since(started), err)
	if err != nil {
		st.err = err
	} else {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line == "" {
				continue
			}
			var r struct {
				Tables   int `json:"tables"`
				WithRows int `json:"with_rows"`
			}
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				st.err = fmt.Errorf("reading system.tables: %w", err)
				break
			}
			st.replicas++
			if r.Tables > 0 {
				st.withTable++
			}
			if r.WithRows > 0 {
				st.withRows++
			}
		}
		if st.err == nil && st.replicas == 0 {
			st.err = fmt.Errorf("system.tables returned no rows")
		}
	}
	if st.err != nil {
		fmt.Printf("Could not tell whether backups ran (%v): running the backup collectors\n", st.err)
	}
	e.bkState = &st
	return st
}

// backupSkip is why a backup collector is not run, or "" to run it.
func (e *Executor) backupSkip(name string) string {
	if name != backupLogCollector && name != backupsCollector {
		return ""
	}
	if e.client.IsDryRun() {
		return ""
	}
	st := e.backupLog()
	if st.err != nil {
		return ""
	}
	where := "on this server"
	if st.replicas > 1 {
		where = "on any replica"
	}
	switch name {
	case backupLogCollector:
		if st.withRows == 0 {
			return "no backup recorded: system.backup_log is absent or empty " + where
		}
		if st.withTable < st.replicas {
			return fmt.Sprintf("%d of %d replicas have no system.backup_log — merge() fails there, and with it the read across replicas; system.backups still shows what is running",
				st.replicas-st.withTable, st.replicas)
		}
	case backupsCollector:
		if st.withRows == 0 && st.withTable == st.replicas {
			return "no backup recorded: system.backup_log exists and is empty " + where + ", so nothing has run since it was created"
		}
	}
	return ""
}
