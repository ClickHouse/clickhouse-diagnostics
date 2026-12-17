// Package skills carries the clickhouse-diagnostic skill inside the binary,
// so every bundle can ship the reading guide that matches the tool that
// collected it (internal/skillbundle writes it into the run directory).
package skills

import "embed"

// Files is skills/clickhouse-diagnostic: SKILL.md, references/ and scripts/.
//
//go:embed clickhouse-diagnostic
var Files embed.FS
