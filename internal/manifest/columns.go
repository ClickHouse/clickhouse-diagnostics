package manifest

import (
	"regexp"
	"strings"
)

// projection returns the result columns of sql's outermost SELECT — the
// columns that reach the bundle. sql must already be comment-stripped. For a
// UNION the first branch names the columns. Best effort: a hand-rolled
// scanner, not a SQL parser, sized to the queries this tool ships; nil when
// no top-level SELECT … FROM is found (e.g. SELECT version()).
func projection(sql string, tables []string) []Column {
	sel := topLevelKeyword(sql, 0, "SELECT")
	if sel < 0 {
		return nil
	}
	start := sel + len("SELECT")
	end := topLevelKeyword(sql, start, "FROM")
	listEnd := end
	if listEnd < 0 {
		listEnd = len(sql)
		if f := reFormatTail.FindStringIndex(sql[start:]); f != nil {
			listEnd = start + f[0]
		}
	}
	// FROM (SELECT …): an outer column that only passes an inner one
	// through takes the inner column's class — gov hashes inside the
	// subquery and the outer SELECT names the hashed value `database`.
	var inner map[string]string
	if end >= 0 {
		rest := strings.TrimLeft(sql[end+len("FROM"):], " \t\r\n")
		if strings.HasPrefix(rest, "(") {
			off := len(sql) - len(rest)
			if closing := matchingParen(sql, off); closing > off {
				inner = map[string]string{}
				for _, c := range projection(sql[off+1:closing], tables) {
					inner[strings.ToLower(c.Name)] = c.Class
				}
			}
		}
	}
	list := strings.TrimSpace(sql[start:listEnd])
	list = reDistinct.ReplaceAllString(list, "")
	var cols []Column
	for _, item := range splitTopLevel(list) {
		item = strings.Join(strings.Fields(item), " ")
		if item == "" {
			continue
		}
		name, expr := splitAlias(item)
		c := Column{Name: name, Class: classify(name, expr, inner, tables)}
		if expr != name {
			c.Expr = expr
		}
		cols = append(cols, c)
	}
	return cols
}

var (
	reDistinct   = regexp.MustCompile(`(?is)^DISTINCT\s+`)
	reFormatTail = regexp.MustCompile(`(?is)\bFORMAT\s+\w+\s*$`)
	reBareIdent  = regexp.MustCompile("^(?:[A-Za-z_][A-Za-z0-9_]*\\.)?(?:[A-Za-z_][A-Za-z0-9_]*|`[^`]+`)$")
	reAliasTail  = regexp.MustCompile("(?is)^(.*\\S)\\s+AS\\s+([A-Za-z_][A-Za-z0-9_]*|`[^`]+`)$")
	reIdentTok   = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	reOuterFunc  = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
)

// splitAlias returns the column name and its expression. ClickHouse names an
// unaliased expression by its text; a qualified column (ql.exception) by its
// last part.
func splitAlias(item string) (name, expr string) {
	if m := reAliasTail.FindStringSubmatch(item); m != nil && balanced(m[1]) {
		return strings.Trim(m[2], "`"), m[1]
	}
	if reBareIdent.MatchString(item) {
		n := item
		if i := strings.IndexByte(n, '.'); i >= 0 && !strings.HasPrefix(n, "`") {
			n = n[i+1:]
		}
		return strings.Trim(n, "`"), item
	}
	return item, item
}

// freeTextSources are system-table columns whose values can quote customer
// SQL, DDL, log lines or error text.
var freeTextSources = map[string]bool{
	"query": true, "formatted_query": true, "exception": true, "exception_text": true,
	"last_exception": true, "message": true, "stack_trace": true, "trace_full": true,
	"create_table_query": true, "engine_full": true, "as_select": true, "source": true,
	"latest_fail_reason": true, "last_queue_update_exception": true, "last_error_message": true,
	"last_error": true, "postpone_reason": true, "error": true, "comment": true,
	"command": true, "sorting_key": true, "primary_key": true, "partition_key": true,
	"sampling_key": true, "expr": true, "expression": true, "default_expression": true,
	"ttl_expression": true, "statement": true, "query_text": true, "logger_name": true,
	"query_ids": true, "content": true,
}

// identifierSources name customer objects, users, hosts or paths.
var identifierSources = map[string]bool{
	"database": true, "table": true, "tables": true, "databases": true, "name": true,
	"user": true, "initial_user": true, "current_user": true, "host": true, "hostname": true,
	"host_name": true, "host_address": true, "address": true, "fqdn": true, "path": true,
	"data_path": true, "data_paths": true, "metadata_path": true, "replica_path": true,
	"zookeeper_path": true, "replica_name": true, "cluster": true, "disk_name": true,
	"disk": true, "target_database": true, "target_table": true, "dependencies_database": true,
	"dependencies_table": true, "partition": true, "partition_id": true, "part_name": true,
	"new_part_name": true, "source_replica": true, "initiator_host": true, "client_hostname": true,
	"os_user": true, "http_user_agent": true, "address_port": true, "storage_policy": true,
	"policy_name": true, "volume_name": true, "dictionary": true, "view": true, "remote_file_path": true,
	"local_path": true, "bucket": true, "uuid": true, "query_id": true, "initial_query_id": true,
	"mutation_id": true, "entry": true, "projections": true, "parts_to_do_names": true,
	"database_shard_name": true, "database_replica_name": true, "table_uuid": true,
	"source_file": true, "logger": true, "component": true, "base_backup_name": true,
}

// countingFuncs turn any input into a number, so the text does not reach
// the bundle. min/max/any are deliberately absent: over a string column they
// return the text itself.
var countingFuncs = map[string]bool{
	"count": true, "countif": true, "countdistinct": true, "uniq": true, "uniqexact": true,
	"uniqcombined": true, "uniqhll12": true, "length": true, "lengthutf8": true, "empty": true,
	"notempty": true, "sum": true, "sumif": true, "avg": true,
	"isnull": true, "isnotnull": true, "has": true, "position": true, "like": true,
	"match": true, "cityhash64": true, "siphash64": true, "tostartofinterval": true,
	"tostartofminute": true, "tostartofhour": true, "todate": true, "todatetime": true,
	"datediff": true, "quantile": true, "quantiles": true, "toint64": true, "touint64": true,
	"tofloat64": true, "touint32orzero": true,
}

// freeTextOnlyIn narrows a free-text source column name to the tables where
// it holds text: `error` is a message in blob_storage_log, backups and
// backup_log (read through merge(), which ExtractTables names by its
// pattern) but an error code (or its name) in part_log, error_log and
// zookeeper_log.
var freeTextOnlyIn = map[string][]string{
	"error": {"system.blob_storage_log", "system.backups", "system.* matching '^backup_log'"},
}

var classRank = map[string]int{ClassMetadata: 0, ClassHashed: 1, ClassIdentifier: 2, ClassFreeText: 3}

// classify decides what kind of value a result column carries, from its
// expression and the source columns it mentions. inner maps the column
// names of a FROM (SELECT …) subquery to their classes; tables are the
// tables the query reads.
func classify(name, expr string, inner map[string]string, tables []string) string {
	low := strings.ToLower(expr)
	if strings.Contains(low, "sha256(") || strings.Contains(low, "%salt%") {
		return ClassHashed
	}
	if isPredicate(expr) || isLabelSwitch(expr) {
		return ClassMetadata
	}
	if m := reOuterFunc.FindStringSubmatch(strings.TrimSpace(expr)); m != nil && countingFuncs[strings.ToLower(m[1])] && expr != name {
		return ClassMetadata
	}
	toks := identTokens(expr)
	resolved := false
	best := ClassMetadata
	for _, t := range toks {
		cls, ok := inner[t]
		if ok {
			resolved = true
		} else {
			cls = sourceClass(t, tables)
		}
		if classRank[cls] > classRank[best] {
			best = cls
		}
	}
	if !resolved {
		if cls := sourceClass(strings.ToLower(name), tables); classRank[cls] > classRank[best] {
			best = cls
		}
	}
	return best
}

// sourceClass classifies one source column name.
func sourceClass(col string, tables []string) string {
	if freeTextSources[col] {
		only, narrowed := freeTextOnlyIn[col]
		if !narrowed || overlaps(tables, only) {
			return ClassFreeText
		}
	}
	if identifierSources[col] {
		return ClassIdentifier
	}
	return ClassMetadata
}

func overlaps(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

var (
	reCastWrap   = regexp.MustCompile(`(?i)^(?:touint8|toint8|tobool|not)\s*\(`)
	reComparison = regexp.MustCompile(`(?i)(!=|<>|<=|>=|[^-<>!]=|[^-]>|<|\bIN\b|\bLIKE\b|\bILIKE\b|\bIS\s+(?:NOT\s+)?NULL\b|\bAND\b|\bOR\b)`)
)

// isPredicate reports whether expr is a comparison or boolean test
// (exception != ”, database IN (…)): it yields 0/1, not the operands.
func isPredicate(expr string) bool {
	e := strings.TrimSpace(expr)
	for reCastWrap.MatchString(e) {
		open := strings.IndexByte(e, '(')
		closing := matchingParen(e, open)
		if closing != len(e)-1 {
			break
		}
		e = strings.TrimSpace(e[open+1 : closing])
	}
	return reComparison.MatchString(depthZero(e))
}

// isLabelSwitch reports whether expr is if()/multiIf() whose every result is
// a literal: the value is one of a fixed set of labels, whatever the
// conditions read.
func isLabelSwitch(expr string) bool {
	e := strings.TrimSpace(expr)
	m := reOuterFunc.FindStringSubmatch(e)
	if m == nil {
		return false
	}
	fn := strings.ToLower(m[1])
	if fn != "if" && fn != "multiif" {
		return false
	}
	open := strings.IndexByte(e, '(')
	closing := matchingParen(e, open)
	if closing != len(e)-1 {
		return false
	}
	args := splitTopLevel(e[open+1 : closing])
	if len(args) < 3 || len(args)%2 == 0 {
		return false
	}
	for i := 1; i < len(args); i += 2 {
		if !isLiteral(args[i]) {
			return false
		}
	}
	return isLiteral(args[len(args)-1])
}

var reLiteral = regexp.MustCompile(`^(?:'(?:[^'\\]|\\.|'')*'|-?[0-9]+(?:\.[0-9]+)?|NULL)$`)

func isLiteral(s string) bool { return reLiteral.MatchString(strings.TrimSpace(s)) }

// depthZero returns s with every parenthesised, bracketed or quoted span
// blanked, leaving only its top level.
func depthZero(s string) string {
	var b strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\'', '"', '`':
			end := skipQuoted(s, i)
			b.WriteString(strings.Repeat(" ", end-i+1))
			i = end
			continue
		case '(', '[':
			depth++
			b.WriteByte(' ')
			continue
		case ')', ']':
			depth--
			b.WriteByte(' ')
			continue
		}
		if depth == 0 {
			b.WriteByte(c)
		} else {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// matchingParen returns the index of the ')' closing the '(' at open, or -1.
func matchingParen(s string, open int) int {
	if open < 0 || open >= len(s) || s[open] != '(' {
		return -1
	}
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '`':
			i = skipQuoted(s, i)
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// identTokens lists the lower-cased identifiers of expr outside string
// literals, with any table qualifier (ql.exception) dropped.
func identTokens(expr string) []string {
	var b strings.Builder
	inStr := false
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if inStr {
			if c == '\\' {
				i++
			} else if c == '\'' {
				inStr = false
			}
			b.WriteByte(' ')
			continue
		}
		if c == '\'' {
			inStr = true
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(c)
	}
	var out []string
	for _, t := range reIdentTok.FindAllString(b.String(), -1) {
		out = append(out, strings.ToLower(t))
	}
	return out
}

// topLevelKeyword returns the index of the first whole-word keyword at
// parenthesis depth 0, outside literals and quoted identifiers, at or after
// from; -1 when absent.
func topLevelKeyword(s string, from int, kw string) int {
	depth := 0
	for i := from; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\'', '"', '`':
			i = skipQuoted(s, i)
			continue
		case '(', '[':
			depth++
			continue
		case ')', ']':
			depth--
			continue
		}
		if depth == 0 && isWordAt(s, i, kw) {
			return i
		}
	}
	return -1
}

func isWordAt(s string, i int, kw string) bool {
	if i+len(kw) > len(s) || !strings.EqualFold(s[i:i+len(kw)], kw) {
		return false
	}
	if i > 0 && isIdent(s[i-1]) {
		return false
	}
	return i+len(kw) == len(s) || !isIdent(s[i+len(kw)])
}

func isIdent(c byte) bool {
	return c == '_' || c == '.' || (c >= '0' && c <= '9') || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

// skipQuoted returns the index of the quote closing the one at i.
func skipQuoted(s string, i int) int {
	q := s[i]
	for k := i + 1; k < len(s); k++ {
		if s[k] == '\\' {
			k++
			continue
		}
		if s[k] == q {
			if k+1 < len(s) && s[k+1] == q {
				k++
				continue
			}
			return k
		}
	}
	return len(s) - 1
}

// splitTopLevel splits a projection list on commas at depth 0.
func splitTopLevel(s string) []string {
	var out []string
	depth, last := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '`':
			i = skipQuoted(s, i)
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[last:i])
				last = i + 1
			}
		}
	}
	return append(out, s[last:])
}

// balanced reports whether s closes every parenthesis it opens, so an AS
// inside a call (CAST(x AS String)) is not taken for the column alias.
func balanced(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '`':
			i = skipQuoted(s, i)
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		}
	}
	return depth == 0
}
