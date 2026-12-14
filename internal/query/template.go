package query

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// SharedSystemTables lists system.* tables whose contents are the same on
// every replica — both in ClickHouse Cloud (SharedMergeTree, shared storage)
// and in self-managed ReplicatedMergeTree clusters. Wrapping these with
// clusterAllReplicas duplicates every row once per replica and produces
// inflated counts / repeated alert rows.
//
// This is the single source of truth used by the alert evaluator, the
// dashboard generator, and the new query-analysis collector. If you
// add a system table to one of those code paths, update this map.
//
// Notable exception: system.dictionaries is NOT in this list even
// though the dictionary DEFINITIONS are shared via Keeper in CH Cloud.
// The reason is the runtime state columns (status, bytes_allocated,
// query_count, hit_rate) are per-replica — a dict that's been queried
// on replica A but not yet on replica B shows different status on
// each. We want to see per-pod loading state, so we let cloud mode
// wrap with clusterAllReplicas; callers add hostname() to the SELECT
// to label each row with its pod.
//
// "Shared" here refers to ROW CONTENTS, not table existence. This is
// about avoiding clusterAllReplicas row duplication when reading a
// table. It is unrelated to whether a table EXISTS on every replica —
// per-node system log tables (e.g. crash_log) may be absent on some
// replicas even though `tables` is listed here. The dashboard's
// hasTable() probe handles that separately.
var SharedSystemTables = map[string]bool{
	"columns":           true,
	"databases":         true,
	"detached_parts":    true,
	"mutations":         true,
	"parts":             true,
	"replicas":          true,
	"replication_queue": true,
	"tables":            true,
}

// SysTable returns the mode-appropriate system table reference.
// In cloud mode, per-replica tables (query_log, part_log, text_log,
// errors, …) are wrapped with clusterAllReplicas so the result spans
// every replica. Tables in SharedSystemTables are queried directly.
func SysTable(mode, table string) string {
	if strings.ToLower(mode) == "cloud" && !SharedSystemTables[table] {
		return fmt.Sprintf("clusterAllReplicas(default, system.%s)", table)
	}
	return "system." + table
}

// Vars holds the substitution values for a query template. All fields
// are optional; the Apply function only replaces placeholders whose
// matching field is non-zero.
//
// Validation is the caller's responsibility — Vars values are spliced
// directly into the SQL string. Use the package-level Validate*
// helpers (or the equivalent in cmd/main.go) before populating Vars.
type Vars struct {
	// Mode selects the ClickHouse topology — "cloud" / "onprem" / "gov".
	// Required for {sys.<table>} substitution to pick the right reference.
	Mode string

	// QueryID, when non-empty, replaces every {query_id} placeholder
	// with the quoted UUID 'xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx'.
	QueryID string

	// NormalizedQueryHash, when non-empty, replaces every
	// {normalized_query_hash} placeholder with the bare numeric value.
	NormalizedQueryHash string

	// From / To, when non-zero, replace {from} / {to} placeholders with
	// quoted ClickHouse DateTime literals in UTC.
	From time.Time
	To   time.Time

	// GovSalt, when non-empty, replaces every '%salt%' literal in the
	// SQL with the customer-supplied salt for gov-mode hashing.
	GovSalt string

	// MaxLookback, when non-zero and no From is given, caps every
	// {from:<default>} longer than it (essential collection: 1 day instead
	// of 3 or 7). An explicit From always wins.
	MaxLookback time.Duration

	// DetachedScope / DetachedScopeP fill {detached_scope} and
	// {detached_scope_p} (gov files, columns qualified with p.). Empty means
	// every table ("1"); see DetachedScope.
	DetachedScope  string
	DetachedScopeP string

	// LagScope / LagScopeLoggers fill {lag_scope} and {lag_scope_loggers}
	// (see LagScope). Empty leaves them unbound: the executor skips
	// `-- needs: lag_scope` files before binding when no table was chosen.
	LagScope        string
	LagScopeLoggers string
}

// Apply substitutes every placeholder in sql whose value is present in
// vars. Placeholders supported (case-sensitive):
//
//	{sys.<table>}             — mode-appropriate system table reference
//	{query_id}                — 'uuid' (quoted)
//	{normalized_query_hash}   — 12345 (unquoted numeric)
//	{from}, {to}              — 'YYYY-MM-DD HH:MM:SS' UTC (quoted)
//	{from:15d}, {to:now}      — the flag value if given, else the
//	                            query's own default window
//	'%salt%'                  — '<gov-salt>'
//	{lag_scope}               — (database, table) IN ((…), …)
//	{lag_scope_loggers}       — (startsWith(logger_name, 'db.t ') OR …)
//
// Placeholders whose corresponding Vars field is empty are left intact
// — the executor's empty-placeholder check then refuses to send the
// query, preventing leakage of unbound templates to the server.
func Apply(sql string, vars Vars) string {
	sql = expandSysPlaceholders(sql, vars.Mode)
	sql = expandWindowPlaceholders(sql, vars.From, vars.To, vars.MaxLookback)
	sql = strings.ReplaceAll(sql, "{detached_scope_p}", scopeOr1(vars.DetachedScopeP))
	sql = strings.ReplaceAll(sql, "{detached_scope}", scopeOr1(vars.DetachedScope))
	if vars.LagScopeLoggers != "" {
		sql = strings.ReplaceAll(sql, "{lag_scope_loggers}", vars.LagScopeLoggers)
	}
	if vars.LagScope != "" {
		sql = strings.ReplaceAll(sql, "{lag_scope}", vars.LagScope)
	}

	if vars.QueryID != "" {
		sql = strings.ReplaceAll(sql, "{query_id}", "'"+vars.QueryID+"'")
	}
	if vars.NormalizedQueryHash != "" {
		sql = strings.ReplaceAll(sql, "{normalized_query_hash}", vars.NormalizedQueryHash)
	}
	if !vars.From.IsZero() {
		sql = strings.ReplaceAll(sql, "{from}", utcLiteral(vars.From))
	}
	if !vars.To.IsZero() {
		sql = strings.ReplaceAll(sql, "{to}", utcLiteral(vars.To))
	}
	if vars.GovSalt != "" {
		sql = strings.ReplaceAll(sql, "'%salt%'", "'"+vars.GovSalt+"'")
	}
	return sql
}

// expandSysPlaceholders walks the SQL and replaces every {sys.<table>}
// occurrence with SysTable(mode, table). Hand-rolled (no regex) because
// the placeholder shape is fixed and trivial — keeps the dependency
// surface in this package small.
func expandSysPlaceholders(sql, mode string) string {
	// No mode, no expansion. Expanding with "" would quietly behave like
	// onprem — the first {sys.query_log} written into queries.cloud/ would
	// collect one replica instead of fanning out, with nothing failing.
	// Leaving the placeholder makes UnboundPlaceholders refuse the query,
	// which points at the wiring bug instead of shipping a wrong bundle.
	if strings.TrimSpace(mode) == "" {
		return sql
	}
	out := sql
	for {
		start := strings.Index(out, "{sys.")
		if start == -1 {
			return out
		}
		end := strings.Index(out[start:], "}")
		if end == -1 {
			return out
		}
		table := out[start+5 : start+end]
		out = strings.ReplaceAll(out, out[start:start+end+1], SysTable(mode, table))
	}
}

// reBoundPlaceholder matches our known placeholder shape — a name
// composed of ASCII letters, digits, dots, and underscores, between
// braces. This deliberately does NOT match the empty `{}` form, so
// ClickHouse log-format strings like
//
//	'Selected {}/{} parts by partition key, …'
//
// — which appear as literal values in some queries — are left alone.
var rePlaceholder = regexp.MustCompile(`\{[A-Za-z0-9_.]+\}`)

// UnboundPlaceholders returns any named {…} placeholders left in sql
// after Apply. Used by the executor as a safety check: if a required
// value (e.g. {query_id}) was never bound, the SQL would reach the
// server with a literal '{query_id}' and either parse-error or — worse
// — return zero rows silently. Better to refuse the query.
//
// Empty `{}` braces (the ClickHouse log-format placeholder) are
// ignored. '%salt%' is intentionally NOT flagged here: any .sql file
// under queries.gov/ contains it as a marker and the executor only
// substitutes when GovSalt is set (gov mode), so its presence after
// Apply is expected and not an error in non-gov modes.
func UnboundPlaceholders(sql string) []string {
	// Scan with comments stripped. Query files legitimately mention
	// ClickHouse macros in prose — queries.gov/system.replication_queue.sql
	// explains that replica_name "is conventionally the {replica} macro" —
	// and flagging those would refuse a query over a comment. The stripped
	// copy is used for detection only; the SQL sent is untouched.
	scan := reLineComment.ReplaceAllString(reBlockComment.ReplaceAllString(sql, " "), " ")

	matches := rePlaceholder.FindAllString(scan, -1)
	// A window placeholder whose default spec is malformed (e.g.
	// {from:7dd}) is left untouched by expandWindowPlaceholders. It does
	// not match rePlaceholder because of the colon, so report it here —
	// otherwise a typo would reach the server as a literal brace.
	matches = append(matches, reWindowLeftover.FindAllString(scan, -1)...)
	if len(matches) == 0 {
		return nil
	}
	// Stable de-dup so identical unbound placeholders don't repeat
	// in the operator-facing warning.
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if _, ok := seen[m]; ok {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	return out
}

// reWindowPlaceholder matches a time-window placeholder that carries its
// own default: {from:15d}, {from:12h}, {to:now}.
//
// Each collection query used to hard-code its window as a literal. The
// default now lives with the query rather than being flattened to one
// global value, because the cost of a wide scan differs sharply per
// table — text_log keeps a 1-day default where the other log tables use
// 7, and a future query needing a longer or shorter reach can say so
// without affecting the rest. --from / --to override all of them at once.
var reWindowPlaceholder = regexp.MustCompile(`\{(from|to):([A-Za-z0-9]+)\}`)

// reWindowLeftover finds a window placeholder that expandWindowPlaceholders
// declined to replace, i.e. one whose default spec is malformed. Reported
// by UnboundPlaceholders so the executor refuses the query instead of
// sending a literal brace to the server.
var reWindowLeftover = regexp.MustCompile(`\{(?:from|to):[^{}]*\}`)

// windowDefaultSQL turns a placeholder's default spec into SQL.
//
//	now  -> now()
//	15d  -> now() - INTERVAL 15 DAY
//	12h  -> now() - INTERVAL 12 HOUR
//	30m  -> now() - INTERVAL 30 MINUTE
//
// Returns ok=false for anything else, which leaves the placeholder in
// place to be caught as unbound rather than silently widening a window.
func windowDefaultSQL(spec string) (string, bool) {
	if spec == "now" {
		return "now()", true
	}
	if len(spec) < 2 {
		return "", false
	}
	n, unit := spec[:len(spec)-1], spec[len(spec)-1]
	for _, c := range n {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	if n == "" || strings.TrimLeft(n, "0") == "" {
		return "", false // a zero-length window is never intended
	}
	var interval string
	switch unit {
	case 'd':
		interval = "DAY"
	case 'h':
		interval = "HOUR"
	case 'm':
		interval = "MINUTE"
	default:
		return "", false
	}
	return fmt.Sprintf("now() - INTERVAL %s %s", n, interval), true
}

// utcLiteral renders a flag-supplied timestamp as SQL. The timezone is
// spelled out because ClickHouse parses a BARE string literal in the
// DateTime column's timezone — the server's, not UTC. On a server with
// <timezone>America/New_York</timezone>, a bare '2026-03-01 10:30:00'
// lands five hours away from the UTC instant the operator asked for,
// and nothing fails: the window is silently shifted. Verified live:
// bare vs explicit differ by exactly the zone offset.
func utcLiteral(t time.Time) string {
	return "toDateTime('" + t.UTC().Format("2006-01-02 15:04:05") + "', 'UTC')"
}

// expandWindowPlaceholders replaces {from:<default>} / {to:<default>}
// with the flag value when one was supplied, and with the query's own
// default otherwise. The substituted flag value is a quoted UTC literal,
// matching the bare {from} / {to} form used by query analysis.
func expandWindowPlaceholders(sql string, from, to time.Time, maxLookback time.Duration) string {
	return reWindowPlaceholder.ReplaceAllStringFunc(sql, func(match string) string {
		g := reWindowPlaceholder.FindStringSubmatch(match)
		name, spec := g[1], g[2]

		bound := from
		if name == "to" {
			bound = to
		}
		if !bound.IsZero() {
			return utcLiteral(bound)
		}
		if name == "from" && maxLookback > 0 {
			if d, ok := windowSpecDuration(spec); ok && d > maxLookback {
				return fmt.Sprintf("now() - INTERVAL %d HOUR", int64((maxLookback+time.Hour-1)/time.Hour))
			}
		}
		if def, ok := windowDefaultSQL(spec); ok {
			return def
		}
		return match // malformed — leave it for UnboundPlaceholders
	})
}

// windowSpecDuration is the length of a {from:<spec>} default (15d, 12h,
// 30m); ok=false for "now" or a malformed spec.
func windowSpecDuration(spec string) (time.Duration, bool) {
	if _, ok := windowDefaultSQL(spec); !ok || spec == "now" {
		return 0, false
	}
	n, err := strconv.ParseInt(spec[:len(spec)-1], 10, 64)
	if err != nil {
		return 0, false
	}
	switch spec[len(spec)-1] {
	case 'd':
		return time.Duration(n) * 24 * time.Hour, true
	case 'h':
		return time.Duration(n) * time.Hour, true
	case 'm':
		return time.Duration(n) * time.Minute, true
	}
	return 0, false
}

func scopeOr1(s string) string {
	if s == "" || s == "1" {
		return "1"
	}
	return "(" + s + ")"
}
