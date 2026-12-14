package query

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"clickhouse-diagnostic/internal"
)

// writeFiles creates the given relative-path → content files under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func v(major, minor, patch, build int) internal.Version {
	return internal.Version{Major: major, Minor: minor, Patch: patch, Build: build}
}

// asMap keys results by file name for easy assertions.
func asMap(files []internal.QueryFile) map[string]internal.QueryFile {
	m := make(map[string]internal.QueryFile, len(files))
	for _, f := range files {
		m[f.Name] = f
	}
	return m
}

func TestFindVersionedFiles_RootOnly(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"a.sql": "SELECT 1",
		"b.sql": "SELECT 2",
	})

	files, err := FindVersionedFiles(dir, v(25, 4, 1, 0), ".sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}
	// Sorted by name for deterministic execution order.
	if files[0].Name != "a.sql" || files[1].Name != "b.sql" {
		t.Errorf("expected sorted [a.sql b.sql], got [%s %s]", files[0].Name, files[1].Name)
	}
}

func TestFindVersionedFiles_OverrideWhenServerIsNewEnough(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"a.sql":          "SELECT 'root'",
		"24.1.1.0/a.sql": "SELECT 'v24'",
	})

	files, err := FindVersionedFiles(dir, v(25, 4, 1, 0), ".sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 file after override, got %d", len(files))
	}
	if files[0].DirName != "24.1.1.0" {
		t.Errorf("expected override from 24.1.1.0, got DirName=%q", files[0].DirName)
	}
}

func TestFindVersionedFiles_IncompatibleVersionDirSkipped(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"a.sql":          "SELECT 'root'",
		"26.1.1.0/a.sql": "SELECT 'future'",
	})

	files, err := FindVersionedFiles(dir, v(25, 4, 1, 0), ".sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(files))
	}
	if files[0].DirName != "" {
		t.Errorf("expected root file (server too old for 26.1.1.0), got DirName=%q", files[0].DirName)
	}
}

func TestFindVersionedFiles_HighestCompatibleVersionWins(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"a.sql":             "SELECT 'root'",
		"23.8.1.0/a.sql":    "SELECT 'v23'",
		"25.4.1.0/a.sql":    "SELECT 'v25'",
		"26.1.1.0/a.sql":    "SELECT 'future'",
		"23.8.1.0/b.sql":    "SELECT 'b-v23'",
		"invalid-dir/c.sql": "SELECT 'not-a-version'",
		"c.sql":             "SELECT 'c-root'",
	})

	files, err := FindVersionedFiles(dir, v(25, 4, 1, 0), ".sql")
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(files)
	if len(m) != 3 {
		t.Fatalf("expected 3 unique files, got %d", len(m))
	}
	if m["a.sql"].DirName != "25.4.1.0" {
		t.Errorf("a.sql: expected 25.4.1.0 (highest compatible), got %q", m["a.sql"].DirName)
	}
	if m["b.sql"].DirName != "23.8.1.0" {
		t.Errorf("b.sql: expected 23.8.1.0 (only in version dir), got %q", m["b.sql"].DirName)
	}
	// invalid-dir is not a version directory → its file must be ignored,
	// leaving the root c.sql.
	if m["c.sql"].DirName != "" {
		t.Errorf("c.sql: expected root (invalid version dir ignored), got %q", m["c.sql"].DirName)
	}
}

// TestFindVersionedFiles_TieredLadder mirrors the real
// queries.query_analysis/query_details.sql ladder (root → 23.8.1.0 →
// 23.9.1.0 → 23.11.1.0) plus the asynchronous_insert_log pattern of a
// file that exists ONLY in a version dir and must vanish for older
// servers.
func TestFindVersionedFiles_TieredLadder(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"query_details.sql":           "SELECT 'baseline'",
		"23.8.1.0/query_details.sql":  "SELECT 'plus query_cache_usage'",
		"23.9.1.0/query_details.sql":  "SELECT 'plus peak_threads_usage'",
		"23.11.1.0/query_details.sql": "SELECT 'plus hostname column'",
		// No root counterpart — like system.asynchronous_insert_log
		// (the table itself only exists from 22.10).
		"22.10.1.0/async_log.sql": "SELECT 'table exists from 22.10'",
	})

	cases := []struct {
		server        internal.Version
		wantDetails   string // expected DirName for query_details.sql
		wantAsyncSeen bool
	}{
		{v(22, 8, 1, 0), "", false},
		{v(22, 10, 1, 0), "", true},
		{v(23, 8, 5, 0), "23.8.1.0", true},
		{v(23, 10, 1, 0), "23.9.1.0", true},
		{v(25, 4, 1, 0), "23.11.1.0", true},
	}
	for _, tc := range cases {
		files, err := FindVersionedFiles(dir, tc.server, ".sql")
		if err != nil {
			t.Fatal(err)
		}
		m := asMap(files)
		if got := m["query_details.sql"].DirName; got != tc.wantDetails {
			t.Errorf("server %d.%d: query_details from %q, want %q",
				tc.server.Major, tc.server.Minor, got, tc.wantDetails)
		}
		if _, seen := m["async_log.sql"]; seen != tc.wantAsyncSeen {
			t.Errorf("server %d.%d: async_log seen=%v, want %v",
				tc.server.Major, tc.server.Minor, seen, tc.wantAsyncSeen)
		}
	}
}

// TestFindVersionedFiles_RealRepoDirs guards the SHIPPED trees, not
// synthetic ones: every query/alert directory must resolve cleanly, and
// every version-directory override must have a root twin — except the
// documented version-only files (tables that don't exist below their
// gate). This is the CI check that a rung added in one mode but renamed,
// or a version dir with a typo, can't land silently.
func TestFindVersionedFiles_RealRepoDirs(t *testing.T) {
	// Files that intentionally exist ONLY in version directories, keyed by
	// "<dir>/<file>" so the exemption stays as narrow as its reason: the
	// asynchronous_insert_log table was added in 22.10, so onprem/gov have
	// no root file — but cloud DOES (it never runs anything that old), and
	// there the exemption must not apply.
	versionOnly := map[string]bool{
		"queries.onprem/system.asynchronous_insert_log_7_days.sql": true,
		"queries.gov/system.asynchronous_insert_log_7_days.sql":    true,
		// system.server_settings was added in 23.3, so onprem/gov (floor
		// 22.8) have no root variant. Cloud is excluded for exactly the
		// reason given above: its floor is 23.5, so it carries a root file
		// and must keep failing this check if that file ever goes missing.
		"queries.onprem/system.server_settings.sql": true,
		"queries.gov/system.server_settings.sql":    true,
		// system.zookeeper_connection was added in 23.8, system.blob_storage_log
		// in 23.11 and system.error_log in 24.8 — all newer than every mode's
		// floor (22.8 onprem/gov, 23.5 cloud), so no mode has a root variant:
		// a root file would be selected on a server without the table and
		// fail with UNKNOWN_TABLE instead of being skipped.
		"queries.onprem/system.zookeeper_connection.sql":    true,
		"queries.gov/system.zookeeper_connection.sql":       true,
		"queries.cloud/system.zookeeper_connection.sql":     true,
		"queries.onprem/system.blob_storage_log_7_days.sql": true,
		"queries.gov/system.blob_storage_log_7_days.sql":    true,
		"queries.cloud/system.blob_storage_log_7_days.sql":  true,
		"queries.onprem/system.error_log_7_days.sql":        true,
		"queries.gov/system.error_log_7_days.sql":           true,
		"queries.cloud/system.error_log_7_days.sql":         true,
		// system.view_refreshes arrived with refreshable materialized views in
		// 23.12 — newer than every floor, so no mode has a root variant.
		"queries.onprem/system.view_refreshes.sql": true,
		"queries.gov/system.view_refreshes.sql":    true,
		"queries.cloud/system.view_refreshes.sql":  true,
		// system.distribution_queue is collected from 23.3, where
		// last_exception_time arrived; older servers skip it. Not on cloud:
		// inserts there are synchronous, so there is no async queue to read.
		"queries.onprem/system.distribution_queue.sql": true,
		"queries.gov/system.distribution_queue.sql":    true,
		// system.backups (base_backup_name, ProfileEvents) and system.backup_log
		// are collected from 23.12, the floor agreed for the backup collectors;
		// older servers skip them.
		"queries.onprem/system.backups.sql":            true,
		"queries.gov/system.backups.sql":               true,
		"queries.cloud/system.backups.sql":             true,
		"queries.onprem/system.backup_log_30_days.sql": true,
		"queries.gov/system.backup_log_30_days.sql":    true,
		"queries.cloud/system.backup_log_30_days.sql":  true,
		// system.database_replicas arrived in 25.9; it replaces
		// system.clusters.is_active, which made the server ask every
		// Replicated-database replica for its status.
		"queries.onprem/system.database_replicas.sql": true,
		"queries.gov/system.database_replicas.sql":    true,
		"queries.cloud/system.database_replicas.sql":  true,
		// system.aggregated_zookeeper_log arrived in 25.9, `component` in 26.2
		// and `is_subrequest` in 26.3. Before 26.3 sub-requests share buckets
		// with standalone requests and carry the whole Multi's latency, so the
		// system.background_schedule_pool_log arrived in 25.12 (with
		// system.background_schedule_pool); older servers skip the collector.
		"queries.onprem/system.background_schedule_pool_log_by_type_1_day.sql": true,
		"queries.gov/system.background_schedule_pool_log_by_type_1_day.sql":    true,
		"queries.cloud/system.background_schedule_pool_log_by_type_1_day.sql":  true,
		// three collectors exist from 26.3 only and older servers skip them.
		"queries.onprem/system.aggregated_zookeeper_log_by_hour_2_days.sql":  true,
		"queries.gov/system.aggregated_zookeeper_log_by_hour_2_days.sql":     true,
		"queries.cloud/system.aggregated_zookeeper_log_by_hour_2_days.sql":   true,
		"queries.onprem/system.aggregated_zookeeper_log_by_minute_1_day.sql": true,
		"queries.gov/system.aggregated_zookeeper_log_by_minute_1_day.sql":    true,
		"queries.cloud/system.aggregated_zookeeper_log_by_minute_1_day.sql":  true,
		"queries.onprem/system.aggregated_zookeeper_log_paths_1_day.sql":     true,
		"queries.gov/system.aggregated_zookeeper_log_paths_1_day.sql":        true,
		"queries.cloud/system.aggregated_zookeeper_log_paths_1_day.sql":      true,
		// SharedMergeTree lag collectors. The VirtualParts*/PartsUpdate*
		// metric_log columns and the system.replicas SMT columns were checked
		// on 26.6; older servers skip them. Cloud only: onprem SMT clusters
		// switch to cloud collection.
		"queries.cloud/system.metric_log_smt_discovery_1_day.sql": true,
		"queries.cloud/system.replicas_smt_state.sql":             true,
		"queries.cloud/system.replicas_smt_lag_tables.sql":        true,
		// system.virtual_parts and the SMT outdated/condemned tables were
		// checked on 26.6; the per-table Keeper collector needs
		// aggregated_zookeeper_log with component and is_subrequest (26.3).
		"queries.cloud/system.virtual_parts_vs_parts_lag_tables.sql":    true,
		"queries.cloud/system.smt_outdated_condemned_lag_tables.sql":    true,
		"queries.cloud/system.aggregated_zookeeper_log_lag_tables.sql":  true,
		"queries.onprem/system.aggregated_zookeeper_log_lag_tables.sql": true,
		// text_log.message_format_string is 23.1+, newer than the onprem floor.
		"queries.onprem/system.text_log_lag_tables_messages.sql": true,
		"queries.onprem/system.text_log_by_template_1_day.sql":   true,
		// system.zookeeper_connection.xid arrived in 24.3; the rule reads it
		// and has no root twin on purpose — on an older server the check is
		// not applicable, not failed.
		"alerts/keeper_xid_renewal_due.yaml": true,
		// Their sources, system.backups and system.backup_log_30_days, are
		// collected from 23.12 only.
		"alerts/backup_failed.yaml": true,
		"alerts/backup_stuck.yaml":  true,
		"alerts/backup_stale.yaml":  true,
		// Its source, system.distribution_queue, is collected from 23.3 only.
		"alerts/distribution_queue_backlog.yaml": true,
	}
	dirs := map[string]string{
		"../../queries.onprem":         ".sql",
		"../../queries.gov":            ".sql",
		"../../queries.cloud":          ".sql",
		"../../queries.query_analysis": ".sql",
		"../../alerts":                 ".yaml",
	}
	high := internal.Version{Major: 99, Minor: 1, Patch: 1, Build: 1}
	for dir, ext := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				t.Skipf("%s not present", dir)
			}
			files, err := FindVersionedFiles(dir, high, ext)
			if err != nil {
				t.Fatalf("resolution failed: %v", err)
			}
			if len(files) == 0 {
				t.Fatal("resolved zero files")
			}
			// Every override must shadow a root twin (same base name)
			// unless it's a documented version-only file.
			for _, f := range files {
				if f.DirName == "" || versionOnly[filepath.Base(dir)+"/"+f.Name] {
					continue
				}
				if _, err := os.Stat(filepath.Join(dir, f.Name)); err != nil {
					t.Errorf("override %s/%s has no root twin — renamed override becomes a separate file", f.DirName, f.Name)
				}
			}
		})
	}
}

// TestRealRepoLadders_Monotonic automates the check the SQL review has been
// doing by hand every round: as the server version rises, a file's selected
// column set must never SHRINK. A rung that forgets a column its lower rung
// had silently drops data on newer servers — and only on newer servers,
// which is exactly the case nobody runs locally.
//
// Column sets are approximated by the aliases/bare columns each file
// projects; that's coarse but sufficient to catch a dropped column, which is
// the failure mode.
func TestRealRepoLadders_Monotonic(t *testing.T) {
	ladders := []internal.Version{
		{Major: 22, Minor: 8, Patch: 1}, {Major: 22, Minor: 11, Patch: 1},
		{Major: 23, Minor: 4, Patch: 1}, {Major: 23, Minor: 11, Patch: 1},
		{Major: 24, Minor: 2, Patch: 1}, {Major: 25, Minor: 4, Patch: 1},
	}
	// No placeholder exemption: a lower rung that stands in a literal
	// ('n/a' AS size_uncompressed) still aliases it to the real output name,
	// so the higher rung keeps the same name and the set never shrinks. That
	// convention is what makes this check simple — enforce it rather than
	// carve an exception. (An earlier version had a regex here that could
	// never match, because projectedColumns returns output NAMES, not
	// expressions.)
	type seen struct {
		cols map[string]bool
		ver  internal.Version
		dir  string
	}
	for _, dir := range []string{"../../queries.onprem", "../../queries.gov", "../../queries.cloud", "../../queries.query_analysis"} {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				t.Skipf("%s not present", dir)
			}
			prev := map[string]seen{} // file → what the previously-selected rung projected
			for _, v := range ladders {
				files, err := FindVersionedFiles(dir, v, ".sql")
				if err != nil {
					t.Fatalf("%d.%d: %v", v.Major, v.Minor, err)
				}
				for _, f := range files {
					raw, err := os.ReadFile(f.FullPath)
					if err != nil {
						t.Fatal(err)
					}
					cur := projectedColumns(string(raw))
					p, had := prev[f.Name]
					if had {
						for col := range p.cols {
							if !cur[col] {
								t.Errorf("%s: column %q was projected by the rung selected at %d.%d (%s) "+
									"but is missing from the rung selected at %d.%d (%s) — ladder must not shrink",
									f.Name, col,
									p.ver.Major, p.ver.Minor, rungLabel(p.dir),
									v.Major, v.Minor, rungLabel(f.DirName))
							}
						}
					}
					prev[f.Name] = seen{cols: cur, ver: v, dir: f.DirName}
				}
			}
		})
	}
}

// rungLabel names a rung for failure messages ("root" when the file came
// from the directory root rather than a version subdirectory).
func rungLabel(dirName string) string {
	if dirName == "" {
		return "root"
	}
	return dirName + "/"
}

// projectedColumns extracts the output column names a query projects: the
// alias when one is present, otherwise the bare column. Comments, the FROM
// clause onward, and aggregate internals are ignored.
func projectedColumns(sql string) map[string]bool {
	out := map[string]bool{}
	reAlias := regexp.MustCompile(`(?i)\sAS\s+` + "`?" + `([A-Za-z_][A-Za-z0-9_.]*)` + "`?" + `\s*,?$`)
	reBare := regexp.MustCompile("^`?([A-Za-z_][A-Za-z0-9_.]*)`?,$")
	for _, line := range strings.Split(sql, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "--") {
			continue
		}
		up := strings.ToUpper(s)
		if strings.HasPrefix(up, "FROM ") || strings.HasPrefix(up, "WHERE ") ||
			strings.HasPrefix(up, "GROUP BY") || strings.HasPrefix(up, "ORDER BY") ||
			strings.HasPrefix(up, "FORMAT ") || strings.HasPrefix(up, "LIMIT ") {
			continue
		}
		if m := reAlias.FindStringSubmatch(s); m != nil {
			out[m[1]] = true
			continue
		}
		if m := reBare.FindStringSubmatch(s); m != nil {
			out[m[1]] = true
		}
	}
	return out
}

func TestFindVersionedFiles_ExtensionFilter(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"rule.yaml":          "name: x",
		"RULE2.YAML":         "name: y",
		"readme.md":          "# docs",
		"query.sql":          "SELECT 1",
		"25.4.1.0/rule.yaml": "name: x-new",
	})

	files, err := FindVersionedFiles(dir, v(25, 4, 1, 0), ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(files)
	if len(m) != 2 {
		t.Fatalf("expected 2 yaml files, got %d: %v", len(m), m)
	}
	if m["rule.yaml"].DirName != "25.4.1.0" {
		t.Errorf("rule.yaml: expected 25.4.1.0 override, got %q", m["rule.yaml"].DirName)
	}
	if _, ok := m["RULE2.YAML"]; !ok {
		t.Error("extension match should be case-insensitive")
	}
}

// Unpacking the release on macOS and copying the folder to a server leaves an
// AppleDouble "._name" beside every file and directory. Nothing downstream
// filters by extension — manager.go executes whatever the walk returns — so
// before the walk skipped dotfiles, "._system.parts.sql" was sent to the
// server and rejected, and "._replica_readonly.yaml" failed to parse with
// "yaml: control characters are not allowed". One real bundle reported 47 of
// 84 collectors failed and 15 of 15 alert rules unparseable for this reason,
// which buried the three genuine failures.
func TestFindVersionedFiles_SkipsAppleDoubleAndDotfiles(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"system.parts.sql":            "SELECT 1",
		"._system.parts.sql":          "\x00\x05\x16\x07AppleDouble",
		".DS_Store":                   "\x00\x00\x00\x01",
		"._23.5.1.0":                  "\x00\x05\x16\x07AppleDouble",
		"23.5.1.0/system.parts.sql":   "SELECT 2",
		"23.5.1.0/._system.parts.sql": "\x00\x05\x16\x07AppleDouble",
		"._24.8.1.0/system.parts.sql": "SELECT 3",
	})

	files, err := FindVersionedFiles(dir, v(25, 4, 1, 0), ".sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasPrefix(filepath.Base(f.Name), ".") || strings.Contains(f.Path, string(filepath.Separator)+".") || strings.HasPrefix(f.Path, ".") {
			t.Errorf("dotfile leaked into results: name=%q path=%q", f.Name, f.Path)
		}
	}
	// The one real versioned override wins over the one real root file.
	if len(files) != 1 {
		t.Fatalf("want 1 selected file, got %d: %+v", len(files), files)
	}
	if got := files[0].DirName; got != "23.5.1.0" {
		t.Errorf("want the 23.5.1.0 override, got DirName=%q path=%q", got, files[0].Path)
	}
}

// The walk must not skip rootDir itself when the caller passes a relative or
// dot-prefixed directory — "." and "./queries.onprem" are both legitimate.
func TestFindCompatibleQueries_DotRootDirStillWalked(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.sql": "SELECT 1"})

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	for _, root := range []string{".", "./"} {
		files, err := NewFinder().FindCompatibleQueries(root, v(25, 4, 1, 0))
		if err != nil {
			t.Fatalf("rootDir %q: %v", root, err)
		}
		if len(files) != 1 {
			t.Errorf("rootDir %q: want 1 file, got %d: %+v", root, len(files), files)
		}
	}
}
