package manifest

import (
	"testing"

	"clickhouse-diagnostic/pkg"
)

// The manifest tells a security reviewer which result columns carry
// customer text. A column misread as metadata hides exactly what the review
// is for, so each shape the shipped queries use is pinned here.
func TestProjection_NamesAndClasses(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want map[string]string // column name → class
	}{
		{
			name: "aliases, qualified columns, aggregates",
			sql: `SELECT toStartOfHour(event_time) AS time, ql.user, leftUTF8(any(query), 500) as query,
			      any(ql.exception) AS exception, uniqExact(ql.exception) AS distinct_exceptions,
			      count() AS c, ` + "`move_ttl_info.expression`" + `
			      FROM system.query_log AS ql`,
			want: map[string]string{
				"time": ClassMetadata, "user": ClassIdentifier, "query": ClassFreeText,
				"exception": ClassFreeText, "distinct_exceptions": ClassMetadata, "c": ClassMetadata,
				"move_ttl_info.expression": ClassFreeText,
			},
		},
		{
			name: "AS inside a call is not the alias",
			sql:  `SELECT CAST(database AS String), toString(rows) AS r FROM system.parts`,
			want: map[string]string{"CAST(database AS String)": ClassIdentifier, "r": ClassMetadata},
		},
		{
			name: "predicates and fixed labels are metadata",
			sql: `SELECT exception != '' AS has_exception, toUInt8(database IN ('system')) AS is_system,
			      multiIf(message LIKE '%a%', 'a', message LIKE '%b%', 'b', 'other') AS marker,
			      if(message = '', 'none', message) AS passthrough
			      FROM system.text_log`,
			want: map[string]string{
				"has_exception": ClassMetadata, "is_system": ClassMetadata, "marker": ClassMetadata,
				"passthrough": ClassFreeText,
			},
		},
		{
			name: "gov: hashed in the subquery, passed through by name",
			sql: `SELECT time, tables_salted AS tables, database, user, count FROM (
			        SELECT event_time AS time, hex(SHA256(concat(tables, '%salt%'))) AS tables_salted,
			               hex(SHA256(concat(splitByChar('.', tables)[1], '%salt%'))) AS database,
			               hex(SHA256(concat(user, '%salt%'))) AS user, count() AS count
			        FROM system.query_log)`,
			want: map[string]string{
				"time": ClassMetadata, "tables": ClassHashed, "database": ClassHashed,
				"user": ClassHashed, "count": ClassMetadata,
			},
		},
		{
			name: "error is text only where it holds a message",
			sql:  `SELECT error, any(exception) AS exception FROM system.part_log`,
			want: map[string]string{"error": ClassMetadata, "exception": ClassFreeText},
		},
		{
			name: "backups: the error is a message, the destination an identifier, the code a number",
			sql: `SELECT b.name, b.base_backup_name, leftUTF8(b.error, 500) AS error,
			      toUInt32OrZero(extract(b.error, 'Code: ([0-9]+)')) AS error_code FROM system.backups AS b`,
			want: map[string]string{"name": ClassIdentifier, "base_backup_name": ClassIdentifier,
				"error": ClassFreeText, "error_code": ClassMetadata},
		},
		{
			name: "backup_log through merge(): the error is a message",
			sql:  `SELECT leftUTF8(bl.error, 500) AS error FROM merge(system, '^backup_log') AS bl`,
			want: map[string]string{"error": ClassFreeText},
		},
		{
			name: "WITH, DISTINCT and string literals containing keywords",
			sql: `WITH 5 AS n SELECT DISTINCT 'a, FROM b' AS lit, name FROM system.settings
			      UNION ALL SELECT 'x', 'y' FROM system.one`,
			want: map[string]string{"lit": ClassMetadata, "name": ClassIdentifier},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code := stripComments(tc.sql)
			cols := projection(code, pkg.ExtractTables(code))
			got := map[string]string{}
			for _, c := range cols {
				got[c.Name] = c.Class
			}
			if len(got) != len(tc.want) {
				t.Errorf("got %d columns %v, want %d %v", len(got), got, len(tc.want), tc.want)
			}
			for n, cls := range tc.want {
				if got[n] != cls {
					t.Errorf("column %q: class %q, want %q", n, got[n], cls)
				}
			}
		})
	}
}

func TestProjection_NoFrom(t *testing.T) {
	cols := projection("SELECT version() AS v, hostName() AS hostname", nil)
	if len(cols) != 2 || cols[1].Class != ClassIdentifier {
		t.Fatalf("got %+v", cols)
	}
}
