package query

import (
	"clickhouse-diagnostic/internal"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Replication-lag scope.
//
// The lag collectors (`-- needs: lag_scope`) read per-minute part_log,
// per-path Keeper traffic, log templates and the SharedMergeTree
// virtual-parts / outdated-parts views — affordable for a handful of tables,
// not for tens of thousands of tables on every replica. One signal query
// picks the tables with replication trouble once per run, so every replica
// is asked about the same tables; -tables adds the ones an engineer names.

// LagScopeMax caps the tables chosen automatically. Tables named with
// -tables are always kept.
const LagScopeMax = 20

// LagScopeSkipReason is logged for every lag collector when no table was chosen.
const LagScopeSkipReason = "no table with replication issues in the window — name one with -tables"

// Dry-run renderings: the reviewer sees the SQL with an illustrative table.
const (
	DryRunLagScope        = "(database, table) IN (('<database>', '<table>'))"
	DryRunLagScopeLoggers = "(startsWith(logger_name, '<database>.<table> '))"
)

// LagCandidate is one row of LagSignalQuery: a table, why it was flagged,
// how strongly, and whether it still exists.
type LagCandidate struct {
	DB, Table, Reason string
	Score             uint64
	Exists            bool
}

// LagTable is a chosen table; Reason is already rendered for the log
// ("lagging now, 3600", "log lines 412; failed fetches 3", "named with -tables").
type LagTable struct {
	DB, Table, Reason string
	Score             uint64
}

// ParseTablesFlag reads -tables: comma-separated database.table, split on
// the first dot (a table name may contain dots). Empty input is no tables.
func ParseTablesFlag(s string) ([][2]string, error) {
	var out [][2]string
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		db, tbl, ok := strings.Cut(item, ".")
		if !ok || db == "" || tbl == "" || strings.TrimSpace(db) != db || strings.TrimSpace(tbl) != tbl {
			return nil, fmt.Errorf("-tables: %q is not database.table", item)
		}
		out = append(out, [2]string{db, tbl})
	}
	return out, nil
}

// LagSignalSource is one independent source of lag candidates. Each runs
// on its own, so a missing or slow log table (text_log and part_log are
// optional on self-managed servers) does not take the others down.
type LagSignalSource struct {
	Name string // "replicas", "text_log", "part_log"
	SQL  string
}

// loggerGroupsSQL and loggerTableSQL extract a table logger's database and
// table into the columns db and tbl. ClickHouse names table loggers
// backQuoteIfNeed(db) + "." + backQuoteIfNeed(table) + " (…)", so either
// part may be backquoted with ` and \ escaped; non-table loggers give ”.
// The same expression is in text_log_lag_tables_messages.sql. BQ stands for
// a backquote, which a Go raw string cannot hold.
var loggerGroupsSQL = strings.ReplaceAll(`extractGroups(logger_name, '^(?:BQ((?:[^BQ\\\\]|\\\\.)*)BQ|([^.\\sBQ]+))\\.(?:BQ((?:[^BQ\\\\]|\\\\.)*)BQ|([^\\sBQ]+)) ') AS lg`, "BQ", "`")

const loggerTableSQL = `replaceRegexpAll(concat(lg[1], lg[2]), '\\\\(.)', '\\1') AS db,
           replaceRegexpAll(concat(lg[3], lg[4]), '\\\\(.)', '\\1') AS tbl`

// LagSignalQueries lists tables with replication trouble, one query per
// source: lagging now (system.replicas, cheap columns only — measured: no
// Keeper read), Warning-and-worse log lines from the fetch / part-update /
// restarting / queue loggers or about Keeper, and failed part downloads, in
// the window. Columns: db, tbl, reason, score, table_exists (still in
// system.tables). FORMAT TSVRaw: names are read back unescaped. Pass each
// through Apply for the window ({from:6h} unless -from/-to are given).
func LagSignalQueries(mode string) []LagSignalSource {
	src := func(t string) string {
		if mode == "cloud" {
			return "clusterAllReplicas(default, system." + t + ")"
		}
		return "system." + t
	}
	// Existence is checked where the signal was read: on every replica in
	// cloud collection, so a table present on another shard is kept.
	wrap := func(inner string) string {
		return `SELECT db, tbl, reason, toUInt64(sum(score)) AS score,
       (db, tbl) IN (SELECT database, name FROM ` + src("tables") + `) AS table_exists
FROM
(
` + inner + `
)
GROUP BY db, tbl, reason
ORDER BY table_exists DESC, score DESC
LIMIT 500
FORMAT TSVRaw`
	}
	return []LagSignalSource{
		{"replicas", wrap(`    SELECT database AS db, table AS tbl, 'lagging now' AS reason, toUInt64(max(absolute_delay)) AS score
    FROM ` + src("replicas") + `
    WHERE absolute_delay >= 60 OR is_readonly OR last_queue_update_exception != ''
    GROUP BY db, tbl`)},
		{"text_log", wrap(`    WITH ` + loggerGroupsSQL + `
    SELECT ` + loggerTableSQL + `,
           'log lines' AS reason, count() AS score
    FROM ` + src("text_log") + `
    WHERE event_date >= toDate({from:6h}, timezone()) AND event_date <= toDate({to:now}, timezone()) AND event_time > {from:6h} AND event_time <= {to:now}
      AND level IN ('Fatal', 'Critical', 'Error', 'Warning')
      AND (match(logger_name, '\\((Fetcher|PartsUpdate[A-Za-z]*|[A-Za-z]*RestartingThread|ReplicatedMergeTreeQueue|[A-Za-z]*ReplicaSet[A-Za-z]*)\\)$')
           OR message ILIKE '%Keeper%' OR message ILIKE '%Session expired%' OR message ILIKE '%fetch%')
    GROUP BY db, tbl
    HAVING db != '' AND tbl != ''`)},
		{"part_log", wrap(`    SELECT database AS db, table AS tbl, 'failed fetches' AS reason, count() AS score
    FROM ` + src("part_log") + `
    WHERE event_date >= toDate({from:6h}, timezone()) AND event_date <= toDate({to:now}, timezone()) AND event_time > {from:6h} AND event_time <= {to:now}
      AND event_type = 'DownloadPart' AND error != 0
    GROUP BY db, tbl`)},
	}
}

// RunLagSignal runs the signal sources in order through exec and returns
// their candidates, plus one joined error naming each source that failed or
// was skipped. observe sees every query's duration and error (the
// watchdog's timeout / slow-query fallback); stop is asked before each
// source (the time budget) and skips the rest once it says so.
func RunLagSignal(mode string, vars Vars, exec func(string) (string, error),
	observe func(string, time.Duration, error), stop func() bool) ([]LagCandidate, error) {
	var cands []LagCandidate
	var failed []string
	for _, src := range LagSignalQueries(mode) {
		if stop != nil && stop() {
			failed = append(failed, src.Name+": skipped, time budget spent")
			continue
		}
		start := time.Now()
		raw, err := exec(Apply(src.SQL, vars))
		if observe != nil {
			observe("lag_signal_"+src.Name, time.Since(start), err)
		}
		if err != nil {
			failed = append(failed, src.Name+": "+err.Error())
			continue
		}
		cands = append(cands, ParseLagSignal(raw)...)
	}
	if len(failed) == 0 {
		return cands, nil
	}
	return cands, errors.New(strings.Join(failed, "; "))
}

// LagScopeUsedInEssential reports whether an essential-tier `-- needs:
// lag_scope` collector in dir (a queries.<mode> tree) would run on this
// server. It follows the collection's own selection: a version directory
// newer than the server does not count, and the highest compatible variant
// of a file replaces the older ones. When it reports false, an essential
// run has no use for the lag signal and skips it.
func LagScopeUsedInEssential(dir string, serverVersion internal.Version) bool {
	f := NewFinder()
	type variant struct {
		version internal.Version
		root    bool
		body    string
	}
	best := map[string]variant{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(p), ".sql") {
			return nil
		}
		v := variant{root: filepath.Dir(p) == filepath.Clean(dir)}
		if !v.root {
			dv, perr := f.parser.ParseVersionFromDirName(filepath.Base(filepath.Dir(p)))
			if perr != nil || !f.comparer.IsGreaterOrEqual(serverVersion, dv) {
				return nil
			}
			v.version = dv
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		v.body = string(b)
		name := filepath.Base(p)
		if cur, ok := best[name]; !ok || cur.root || (!v.root && f.comparer.IsGreaterOrEqual(v.version, cur.version)) {
			best[name] = v
		}
		return nil
	})
	for _, v := range best {
		if tier, _ := ParseTier(v.body); tier == TierEssential && NeedsLagScope(v.body) {
			return true
		}
	}
	return false
}

// backQuoteIfNeed mirrors ClickHouse's: a plain identifier stays as is,
// anything else is wrapped in backquotes with ` and \ escaped.
func backQuoteIfNeed(name string) string {
	plain := name != ""
	for i, r := range name {
		if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')) {
			plain = false
			break
		}
	}
	if plain {
		return name
	}
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(name) + "`"
}

// ParseLagSignal reads LagSignalQuery's TSV; malformed rows are dropped.
func ParseLagSignal(tsv string) []LagCandidate {
	var out []LagCandidate
	for _, line := range strings.Split(strings.TrimSpace(tsv), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 5 || f[0] == "" || f[1] == "" {
			continue
		}
		n, err := strconv.ParseUint(f[3], 10, 64)
		if err != nil {
			continue
		}
		out = append(out, LagCandidate{DB: f[0], Table: f[1], Reason: f[2], Score: n, Exists: f[4] == "1"})
	}
	return out
}

// ChooseLagTables ranks: named tables first, then tables lagging now by
// delay alone, then the rest by summed signal count; one entry per table with its
// reasons joined. Tables that no longer exist are counted in dropped, not
// chosen. max caps the total; named tables are all kept even beyond it.
func ChooseLagTables(explicit [][2]string, cands []LagCandidate, max int) ([]LagTable, int) {
	type agg struct {
		LagTable
		lagging bool
		delay   uint64 // seconds, from "lagging now"; ranks lagging tables
		reasons []string
	}
	seen := map[[2]string]bool{}
	var chosen []LagTable
	for _, e := range explicit {
		if !seen[e] {
			seen[e] = true
			chosen = append(chosen, LagTable{DB: e[0], Table: e[1], Reason: "named with -tables"})
		}
	}
	byKey := map[[2]string]*agg{}
	var keys [][2]string
	gone := map[[2]string]bool{}
	for _, c := range cands {
		k := [2]string{c.DB, c.Table}
		if seen[k] {
			continue
		}
		if !c.Exists {
			gone[k] = true
			continue
		}
		a := byKey[k]
		if a == nil {
			a = &agg{LagTable: LagTable{DB: c.DB, Table: c.Table}}
			byKey[k] = a
			keys = append(keys, k)
		}
		if c.Reason == "lagging now" {
			a.lagging = true
			a.delay = c.Score
			a.reasons = append([]string{fmt.Sprintf("lagging now, %d", c.Score)}, a.reasons...)
		} else {
			a.reasons = append(a.reasons, fmt.Sprintf("%s %d", c.Reason, c.Score))
		}
		a.Score += c.Score
	}
	sort.SliceStable(keys, func(i, j int) bool {
		a, b := byKey[keys[i]], byKey[keys[j]]
		if a.lagging != b.lagging {
			return a.lagging
		}
		// Delay is seconds and the other signals are counts: lagging
		// tables rank by delay alone, the rest by their summed counts.
		if a.lagging {
			return a.delay > b.delay
		}
		return a.Score > b.Score
	})
	// The cap is the total: automatic picks fill the slots the named
	// tables leave, and named tables are never cut.
	for _, k := range keys {
		if len(chosen) >= max {
			break
		}
		a := byKey[k]
		a.Reason = strings.Join(a.reasons, "; ")
		chosen = append(chosen, a.LagTable)
	}
	return chosen, len(gone)
}

// scopeLiteral renders a name as a SQL string literal, or as unhex('…')
// when the literal would hold a word the safety validator refuses (it scans
// string literals too): a table called update-history must not make every
// scoped collector fail. The same for a name with braces (events_{tenant}),
// which the runner would read as an unbound placeholder or expand as one.
func scopeLiteral(s string) string {
	lit := sqlString(s)
	if strings.ContainsAny(s, "{}") || ValidateQueryContent("SELECT "+lit) != nil {
		return "unhex('" + hex.EncodeToString([]byte(s)) + "')"
	}
	return lit
}

// LagScope is the {lag_scope} predicate; "" when no table was chosen.
func LagScope(tables []LagTable) string {
	if len(tables) == 0 {
		return ""
	}
	lits := make([]string, 0, len(tables))
	for _, t := range tables {
		lits = append(lits, fmt.Sprintf("(%s, %s)", scopeLiteral(t.DB), scopeLiteral(t.Table)))
	}
	return "(database, table) IN (" + strings.Join(lits, ", ") + ")"
}

// LagScopeLoggers is the {lag_scope_loggers} prefilter on text_log's
// LowCardinality logger_name, quoted as ClickHouse quotes logger names
// (backQuoteIfNeed). The trailing space keeps db.t from matching
// db.t2 (table loggers are "db.t (uuid)(Class)" or "db.t (Class)").
func LagScopeLoggers(tables []LagTable) string {
	if len(tables) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tables))
	for _, t := range tables {
		parts = append(parts, "startsWith(logger_name, "+scopeLiteral(backQuoteIfNeed(t.DB)+"."+backQuoteIfNeed(t.Table)+" ")+")")
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

// LagScopeNote is the execution_log "lag-scope:" line.
func LagScopeNote(tables []LagTable, dropped int, signalErr error) string {
	var b strings.Builder
	if len(tables) == 0 {
		b.WriteString("none — lag collectors skipped")
	} else {
		fmt.Fprintf(&b, "%d table(s) — ", len(tables))
		for i, t := range tables {
			if i > 0 {
				b.WriteString("; ")
			}
			fmt.Fprintf(&b, "%s.%s (%s)", t.DB, t.Table, t.Reason)
		}
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "; %d automatically found table(s) no longer exist", dropped)
	}
	if signalErr != nil {
		msg := strings.Join(strings.Fields(signalErr.Error()), " ")
		if len(msg) > 120 {
			msg = msg[:120]
		}
		fmt.Fprintf(&b, "; signal source failed (%s) — the other sources and -tables used", msg)
	}
	return b.String()
}
