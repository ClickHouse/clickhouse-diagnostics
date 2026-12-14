package query

import (
	"clickhouse-diagnostic/internal"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestParseTablesFlag(t *testing.T) {
	got, err := ParseTablesFlag(" db.t1, db2.my.table ,,db3.o'b ")
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{{"db", "t1"}, {"db2", "my.table"}, {"db3", "o'b"}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %v want %v", i, got[i], want[i])
		}
	}
	for _, bad := range []string{"nodot", ".t", "db.", "db .t"} {
		if _, err := ParseTablesFlag(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
	if got, err := ParseTablesFlag(""); err != nil || got != nil {
		t.Errorf("empty: %v %v", got, err)
	}
}

func TestLagSignalQueries_IndependentSources(t *testing.T) {
	tables := map[string]string{"replicas": "system.replicas", "text_log": "system.text_log", "part_log": "system.part_log"}
	for _, mode := range []string{"onprem", "cloud"} {
		srcs := LagSignalQueries(mode)
		if len(srcs) != 3 {
			t.Fatalf("%s: want 3 sources, got %d", mode, len(srcs))
		}
		for _, src := range srcs {
			own, ok := tables[src.Name]
			if !ok {
				t.Fatalf("unexpected source %q", src.Name)
			}
			// A missing or slow log table must not take the others down:
			// each source reads only its own table (plus system.tables).
			for name, other := range tables {
				if name != src.Name && strings.Contains(src.SQL, other) {
					t.Errorf("%s/%s also reads %s", mode, src.Name, other)
				}
			}
			if !strings.Contains(src.SQL, own) || !strings.Contains(src.SQL, "system.tables") {
				t.Errorf("%s/%s must read %s and system.tables", mode, src.Name, own)
			}
			if (mode == "cloud") != strings.Contains(src.SQL, "clusterAllReplicas(default, "+own+")") {
				t.Errorf("%s/%s: wrong fan-out:\n%s", mode, src.Name, src.SQL)
			}
			// TSV escapes ' and \ in names; ParseLagSignal reads raw fields.
			if !strings.HasSuffix(strings.TrimSpace(src.SQL), "FORMAT TSVRaw") {
				t.Errorf("%s/%s must end with FORMAT TSVRaw", mode, src.Name)
			}
			if err := ValidateQueryContent(Apply(src.SQL, Vars{Mode: mode})); err != nil {
				t.Errorf("%s/%s fails the safety check: %v", mode, src.Name, err)
			}
			if u := UnboundPlaceholders(Apply(src.SQL, Vars{Mode: mode})); len(u) > 0 {
				t.Errorf("%s/%s unbound: %v", mode, src.Name, u)
			}
		}
	}
}

func TestBackQuoteIfNeed(t *testing.T) {
	for in, want := range map[string]string{
		"events": "events", "_t1": "_t1", "my-table": "`my-table`", "my.table": "`my.table`",
		"1abc": "`1abc`", "a b": "`a b`", "a`b": "`a\\`b`", `a\b`: "`a\\\\b`", "o'b": "`o'b`",
	} {
		if got := backQuoteIfNeed(in); got != want {
			t.Errorf("backQuoteIfNeed(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLagScopeLoggers_QuotedNames(t *testing.T) {
	// ClickHouse names table loggers with backQuoteIfNeed(db).backQuoteIfNeed(t).
	got := LagScopeLoggers([]LagTable{{DB: "db", Table: "my-table"}, {DB: "my-db", Table: "o'b"}})
	for _, want := range []string{"startsWith(logger_name, 'db.`my-table` ')", "startsWith(logger_name, '`my-db`.`o\\'b` ')"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s\nmissing %s", got, want)
		}
	}
}

func TestParseLagSignal(t *testing.T) {
	tsv := "db\tt\tlagging now\t3600\t1\nbad line\ndb\tgone\tlog lines\t12\t0\n\t\tx\t1\t1\n"
	got := ParseLagSignal(tsv)
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0] != (LagCandidate{"db", "t", "lagging now", 3600, true}) || got[1].Exists {
		t.Errorf("got %+v", got)
	}
}

func TestChooseLagTables_RankCapDedupe(t *testing.T) {
	explicit := [][2]string{{"x", "named"}}
	cands := []LagCandidate{
		{"a", "logs", "log lines", 500, true},
		{"a", "logs", "failed fetches", 7, true},
		{"b", "lag", "lagging now", 60, true},
		{"b", "lag2", "lagging now", 3600, true},
		{"x", "named", "lagging now", 99, true},
		{"c", "gone", "log lines", 9999, false},
	}
	chosen, dropped := ChooseLagTables(explicit, cands, 20)
	var names []string
	for _, c := range chosen {
		names = append(names, c.DB+"."+c.Table)
	}
	if got := strings.Join(names, ","); got != "x.named,b.lag2,b.lag,a.logs" {
		t.Fatalf("order %s", got)
	}
	if chosen[0].Reason != "named with -tables" || chosen[3].Reason != "log lines 500; failed fetches 7" || chosen[3].Score != 507 {
		t.Errorf("reasons %+v", chosen)
	}
	if dropped != 1 {
		t.Errorf("dropped %d", dropped)
	}
	var many []LagCandidate
	for i := 0; i < 30; i++ {
		many = append(many, LagCandidate{"d", string(rune('a'+i)) + "t", "log lines", uint64(i), true})
	}
	var ex [][2]string
	for i := 0; i < 22; i++ {
		ex = append(ex, [2]string{"e", string(rune('a'+i)) + "t"})
	}
	chosen, _ = ChooseLagTables(ex, many, 20)
	if len(chosen) != 22 {
		t.Errorf("explicit tables must all be kept beyond the cap: %d", len(chosen))
	}
	chosen, _ = ChooseLagTables(nil, many, 20)
	if len(chosen) != 20 || chosen[0].Score != 29 {
		t.Errorf("auto cap: %d first %+v", len(chosen), chosen[0])
	}
}

func TestLagScope_Rendering(t *testing.T) {
	if LagScope(nil) != "" || LagScopeLoggers(nil) != "" {
		t.Fatal("empty list must render empty")
	}
	tb := []LagTable{{DB: "db", Table: "t"}, {DB: "d'b", Table: `x\y`}}
	if got, want := LagScope(tb), `(database, table) IN (('db', 't'), ('d\'b', 'x\\y'))`; got != want {
		t.Errorf("scope\n got %s\nwant %s", got, want)
	}
	if got, want := LagScopeLoggers(tb), "(startsWith(logger_name, 'db.t ') OR startsWith(logger_name, '`d\\'b`.`x\\\\\\\\y` '))"; got != want {
		t.Errorf("loggers\n got %s\nwant %s", got, want)
	}
}

func TestLagScopeNote(t *testing.T) {
	if got := LagScopeNote(nil, 0, nil); got != "none — lag collectors skipped" {
		t.Errorf("got %q", got)
	}
	tb := []LagTable{{"db", "t", "lagging now, 3600", 3600}, {"db", "u", "log lines 4", 4}}
	got := LagScopeNote(tb, 2, nil)
	for _, want := range []string{"2 table(s)", "db.t (lagging now, 3600)", "db.u (log lines 4)", "2 automatically found table(s) no longer exist"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q missing %q", got, want)
		}
	}
	got = LagScopeNote(tb[:1], 0, errors.New("text_log: Code: 60. UNKNOWN_TABLE"))
	if !strings.Contains(got, "signal source failed (text_log: Code: 60") || !strings.Contains(got, "db.t") {
		t.Errorf("got %q", got)
	}
}

func TestApply_LagScope(t *testing.T) {
	sql := "SELECT 1 FROM system.part_log WHERE {lag_scope} AND {lag_scope_loggers}"
	got := Apply(sql, Vars{Mode: "onprem", LagScope: "(database, table) IN (('d', 't'))", LagScopeLoggers: "(startsWith(logger_name, 'd.t '))"})
	if strings.Contains(got, "{lag_scope") {
		t.Fatalf("unbound: %s", got)
	}
	left := Apply(sql, Vars{Mode: "onprem"})
	if u := UnboundPlaceholders(left); len(u) != 2 {
		t.Fatalf("empty scope must stay unbound, got %v", u)
	}
}

// Measured on 26.6 SharedMergeTree (aggregated_zookeeper_log, component
// StorageSharedMergeTree::getStatus): reading either of these system.replicas
// columns sends about 4 Keeper requests per table per replica — 3.2 million
// on a 27 000-table, 30-replica cluster. is_parts_update_leader,
// merge_coordinator_replica, absolute_delay and the queue columns send none.
// A file that reads them must be limited to the lag scope.
func TestKeeperCostlyReplicaColumnsNeedLagScope(t *testing.T) {
	costly := []string{"virtual_parts_last_update_delay", "outdated_parts_in_keeper"}
	for _, path := range realRepoSQLFiles(t) {
		var code []string
		for _, line := range strings.Split(readFileForTest(t, path), "\n") {
			if i := strings.Index(line, "--"); i >= 0 {
				line = line[:i]
			}
			code = append(code, line)
		}
		body := strings.Join(code, "\n")
		if !strings.Contains(body, "system.replicas") {
			continue
		}
		for _, c := range costly {
			if strings.Contains(body, c) && !NeedsKeeper(readFileForTest(t, path)) {
				t.Errorf("%s reads system.replicas.%s* without `-- needs: keeper` — "+
					"it must be skipped when Keeper is down", path, c)
			}
			if strings.Contains(body, c) && !NeedsLagScope(readFileForTest(t, path)) {
				t.Errorf("%s reads system.replicas.%s* without `-- needs: lag_scope` — "+
					"about 4 Keeper requests per table per replica", path, c)
			}
		}
	}
}

// text_log_lag_tables_messages filters on the database and table it parses
// from logger_name; it must parse them as the signal does, backquoted names
// included, or a table like db.`my-table` is chosen and then never matched.
func TestTextLogLagMessagesUsesLoggerExtraction(t *testing.T) {
	want := strings.TrimSuffix(loggerGroupsSQL, " AS lg")
	n := 0
	for _, path := range realRepoSQLFiles(t) {
		if !strings.HasSuffix(path, "system.text_log_lag_tables_messages.sql") {
			continue
		}
		n++
		body := readFileForTest(t, path)
		if !strings.Contains(body, want) || !strings.Contains(body, "concat(lg[3], lg[4])") {
			t.Errorf("%s does not use the shared logger-name extraction", path)
		}
	}
	if n != 2 {
		t.Fatalf("want the cloud and onprem files, found %d", n)
	}
}

// Lagging tables rank by delay alone: seconds of delay and counts of log
// lines are different units, and a chatty table that barely lags must not
// push a stuck one out of the cap.
func TestChooseLagTables_LaggingRankByDelay(t *testing.T) {
	cands := []LagCandidate{
		{"db", "chatty", "lagging now", 61, true},
		{"db", "chatty", "log lines", 100000, true},
		{"db", "stuck", "lagging now", 5000, true},
	}
	chosen, _ := ChooseLagTables(nil, cands, 1)
	if len(chosen) != 1 || chosen[0].Table != "stuck" {
		t.Fatalf("want the 5000 s table, got %+v", chosen)
	}
}

// Every lag file and signal source that bounds event_date from below must
// bound it from above too, or a historical -to still opens every later
// daily partition.
func TestLagQueries_BoundEventDateBothWays(t *testing.T) {
	check := func(name, sql string) {
		lo := regexp.MustCompile(`event_date\s*>=`).FindAllStringIndex(sql, -1)
		hi := regexp.MustCompile(`event_date\s*<=`).FindAllStringIndex(sql, -1)
		if len(lo) != len(hi) {
			t.Errorf("%s: %d lower event_date bounds, %d upper", name, len(lo), len(hi))
		}
	}
	for _, mode := range []string{"onprem", "cloud"} {
		for _, s := range LagSignalQueries(mode) {
			check(mode+"/signal "+s.Name, s.SQL)
		}
	}
	for _, path := range realRepoSQLFiles(t) {
		if strings.Contains(filepath.Base(path), "lag_") || strings.Contains(filepath.Base(path), "_lag") {
			check(path, readFileForTest(t, path))
		}
	}
}

// part_log_propagation_lag_tables follows the core engineers' query: parts
// created in the window, downloads (and restarts) read until 3 h after its
// end — never past now — so a part created near the end still finds its
// downloads. The default window is 2 h: a 30-replica cluster logs ~1.7 M
// DownloadPart events an hour.
func TestPropagationLag_WindowAndLateDownloads(t *testing.T) {
	body := readFileForTest(t, "../../queries.cloud/system.part_log_propagation_lag_tables.sql")
	if strings.Contains(body, "{from:6h}") || !strings.Contains(body, "{from:2h}") {
		t.Error("default window must be 2 h")
	}
	late := "{to:now} + toIntervalHour(3)"
	cte := func(name, next string) string {
		i := strings.Index(body, name+" AS")
		j := strings.Index(body, next)
		if i < 0 || j < i {
			t.Fatalf("CTE %s not found", name)
		}
		return body[i:j]
	}
	for name, c := range map[string]string{
		"restarts":  cte("restarts", "created AS"),
		"downloads": cte("downloads", "\nSELECT"),
	} {
		// Two plain bounds, not least(): with -to the first is
		// DateTime('UTC') and now() is in the server timezone.
		if strings.Contains(c, "least(") || !strings.Contains(c, "event_time <= "+late+" AND event_time <= now()") ||
			!strings.Contains(c, "event_date <= toDate("+late+", timezone())") {
			t.Errorf("%s must read until %s, never past now()", name, late)
		}
	}
	if c := cte("downloads", "\nSELECT"); !strings.Contains(c, "error = 0") {
		t.Error("downloads must leave out failed fetches (error = 0)")
	}
	if c := cte("created", "downloads AS"); strings.Contains(c, "toIntervalHour") || !strings.Contains(c, "event_time <= {to:now}") {
		t.Error("created must stay inside the window")
	}
}

// The signal step reports each source to the watchdog and stops when the
// time budget is spent: it runs before the collectors, but inside -time-budget.
func TestRunLagSignal_ObservesAndStops(t *testing.T) {
	var ran, observed []string
	exec := func(sql string) (string, error) {
		for _, s := range LagSignalQueries("onprem") {
			if Apply(s.SQL, Vars{Mode: "onprem"}) == sql {
				ran = append(ran, s.Name)
				if s.Name == "replicas" {
					return "db\tt\tlagging now\t120\t1\n", nil
				}
			}
		}
		return "", errors.New("Code: 159. TIMEOUT_EXCEEDED")
	}
	observe := func(name string, _ time.Duration, _ error) { observed = append(observed, name) }
	calls := 0
	stop := func() bool { calls++; return calls > 2 } // budget spent before the third source
	cands, err := RunLagSignal("onprem", Vars{Mode: "onprem"}, exec, observe, stop)
	if strings.Join(ran, ",") != "replicas,text_log" {
		t.Errorf("ran %v", ran)
	}
	if strings.Join(observed, ",") != "lag_signal_replicas,lag_signal_text_log" {
		t.Errorf("observed %v", observed)
	}
	if len(cands) != 1 || cands[0].Table != "t" {
		t.Errorf("cands %+v", cands)
	}
	if err == nil || !strings.Contains(err.Error(), "text_log: Code: 159") || !strings.Contains(err.Error(), "TIMEOUT_EXCEEDED; part_log: skipped, time budget spent") {
		t.Errorf("err %v", err)
	}
}

// A table name holding a word the safety validator refuses (it scans string
// literals too) must not make every scoped collector fail: such a name is
// rendered as unhex('…'), everything else stays a readable literal.
func TestLagScope_KeywordNamesPassValidation(t *testing.T) {
	tb := []LagTable{{DB: "db", Table: "update-history"}, {DB: "db", Table: "events"}}
	for _, sql := range []string{
		"SELECT 1 FROM system.part_log WHERE " + LagScope(tb),
		"SELECT 1 FROM system.text_log WHERE " + LagScopeLoggers(tb),
	} {
		if err := ValidateQueryContent(sql); err != nil {
			t.Errorf("refused: %v\n%s", err, sql)
		}
		if !strings.Contains(sql, "unhex('") || !strings.Contains(sql, "'events'") && !strings.Contains(sql, "'db.events '") {
			t.Errorf("want unhex for the keyword name only:\n%s", sql)
		}
	}
	if got := LagScope(tb[:1]); !strings.Contains(got, "unhex('7570646174652d686973746f7279')") {
		t.Errorf("got %s", got)
	}
}

// Cloud signal sources check existence on every replica, and rank existing
// tables first so dropped ones cannot fill the 500-row cap.
func TestLagSignalQueries_ExistenceAcrossReplicasFirst(t *testing.T) {
	for _, mode := range []string{"onprem", "cloud"} {
		want := "SELECT database, name FROM system.tables"
		if mode == "cloud" {
			want = "SELECT database, name FROM clusterAllReplicas(default, system.tables)"
		}
		for _, s := range LagSignalQueries(mode) {
			if !strings.Contains(s.SQL, want) {
				t.Errorf("%s/%s: existence check must be %q", mode, s.Name, want)
			}
			if !strings.Contains(s.SQL, "ORDER BY table_exists DESC, score DESC") {
				t.Errorf("%s/%s: existing tables must sort first", mode, s.Name)
			}
		}
	}
}

// An essential run only uses the lag scope if some essential-tier lag
// collector would actually run on this server: version directories newer
// than the server do not count, and a newer variant of a file replaces the
// older one, as in the collection itself.
func TestLagScopeUsedInEssential(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	v := func(major, minor int) internal.Version {
		return internal.Version{Major: major, Minor: minor, Patch: 1, Build: 1}
	}
	write("system.a.sql", "-- needs: lag_scope\nSELECT 1")
	write("system.b.sql", "-- tier: essential\nSELECT 1")
	if LagScopeUsedInEssential(dir, v(99, 1)) {
		t.Error("no essential lag collector yet")
	}
	write("26.6.1.0/system.c.sql", "-- tier: essential\n-- needs: lag_scope\nSELECT 1")
	if !LagScopeUsedInEssential(dir, v(26, 6)) {
		t.Error("26.6 server runs the 26.6 essential lag collector")
	}
	if LagScopeUsedInEssential(dir, v(26, 5)) {
		t.Error("26.5 server never runs the 26.6 directory")
	}
	// A newer variant replaces the older file of the same name.
	write("system.d.sql", "-- tier: essential\n-- needs: lag_scope\nSELECT 1")
	write("26.6.1.0/system.d.sql", "-- needs: lag_scope\nSELECT 1")
	if !LagScopeUsedInEssential(dir, v(26, 5)) {
		t.Error("26.5 server runs the essential root system.d.sql")
	}
	if err := os.Remove(filepath.Join(dir, "26.6.1.0/system.c.sql")); err != nil {
		t.Fatal(err)
	}
	if LagScopeUsedInEssential(dir, v(26, 7)) {
		t.Error("on 26.7 the full-tier 26.6 system.d.sql replaces the essential root one")
	}

	if LagScopeUsedInEssential("../../queries.onprem", v(99, 1)) {
		t.Error("onprem ships no essential lag collector today")
	}
	if !LagScopeUsedInEssential("../../queries.cloud", v(26, 6)) || LagScopeUsedInEssential("../../queries.cloud", v(26, 5)) {
		t.Error("cloud essential lag collectors exist from 26.6 only")
	}
}

// A name with braces would be read as an unbound placeholder (or expanded
// as one) after substitution; it is rendered as unhex('…') too.
func TestLagScope_BraceNamesAreNotPlaceholders(t *testing.T) {
	tb := []LagTable{{DB: "db", Table: "events_{tenant}"}, {DB: "db", Table: "w_{to:now}"}}
	for _, tmpl := range []string{"SELECT 1 WHERE {lag_scope}", "SELECT 1 WHERE {lag_scope_loggers}"} {
		got := Apply(tmpl, Vars{Mode: "onprem", LagScope: LagScope(tb), LagScopeLoggers: LagScopeLoggers(tb)})
		if u := UnboundPlaceholders(got); len(u) > 0 {
			t.Errorf("unbound %v in %s", u, got)
		}
		if strings.Contains(got, "{") || strings.Contains(got, "now()") {
			t.Errorf("brace name leaked or was expanded: %s", got)
		}
	}
}

// Cross-shard: Keeper paths come from every replica, and each download is
// matched to the latest creation of that part name before it (ASOF), not
// to the earliest anywhere — part names repeat across shards.
func TestLagCollectors_CrossShard(t *testing.T) {
	zk := readFileForTest(t, "../../queries.cloud/26.3.1.0/system.aggregated_zookeeper_log_lag_tables.sql")
	if !strings.Contains(zk, "FROM clusterAllReplicas(default, system.replicas)") || !strings.Contains(zk, "groupUniqArray(") {
		t.Error("cloud Keeper paths must be gathered across replicas")
	}
	pr := readFileForTest(t, "../../queries.cloud/system.part_log_propagation_lag_tables.sql")
	if !strings.Contains(pr, "ASOF INNER JOIN created AS c") || !strings.Contains(pr, "d.downloaded_at >= c.created_at") {
		t.Error("downloads must ASOF-join the latest earlier creation")
	}
	if strings.Contains(pr, "min(event_time) AS created_at") {
		t.Error("created must keep each creation, not the earliest across shards")
	}
}
