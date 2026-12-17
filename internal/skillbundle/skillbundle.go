// Package skillbundle writes the clickhouse-diagnostic skill into a bundle.
//
// A bundle is read with the skill: its workflow, health checks, known
// patterns and the pre-pass script. Kept only in the repository, the reader
// needs a checkout — and one whose file names and columns match the tool
// version that collected the bundle. Written into the run directory, the
// bundle is self-describing: skills/clickhouse-diagnostic/ holds the skill as
// it shipped with this binary, and AGENTS.md at the bundle root points an
// assistant at it. It is reference text and one standard-library Python
// script; it holds nothing collected from the server.
package skillbundle

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"clickhouse-diagnostic/skills"
)

// Dir is where the skill lands inside the run directory.
const Dir = "skills/clickhouse-diagnostic"

const embedRoot = "clickhouse-diagnostic"

// Result is what Write put into the bundle.
type Result struct {
	Files int   // skill files, AGENTS.md not counted
	Bytes int64 // their size
}

const agentsMD = `# AGENTS.md — how to read this bundle

This folder is a ` + "`clickhouse-diagnostic`" + ` support bundle: a read-only snapshot of one ClickHouse server or service (` + "`system.*`" + ` tables, alert results, host facts, sanitised configuration, server logs).

Read and follow ` + "`skills/clickhouse-diagnostic/SKILL.md`" + ` before opening any other file. It defines the workflow (coverage → triage → health checks → patterns → summary → privacy gate) and the reference files to load as needed (` + "`skills/clickhouse-diagnostic/references/`" + `). Start with its pre-pass, which needs only Python 3 and its standard library:

` + "```bash" + `
python3 skills/clickhouse-diagnostic/scripts/inspect_bundle.py .
` + "```" + `

- The skill here is the one that shipped with the tool version that collected this bundle, so its file names and columns match. If you also have a newer copy of the skill, prefer the newer one for the health checks and known patterns, and this one for what each file contains.
- The bundle is confidential customer evidence. Analyse it locally, quote the minimum, and send nothing from it to any service. Never modify the bundle.
`

// Write copies the embedded skill to <runDir>/skills/clickhouse-diagnostic
// and writes <runDir>/AGENTS.md.
func Write(runDir string) (Result, error) {
	var res Result
	err := fs.WalkDir(skills.Files, embedRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(embedRoot, filepath.FromSlash(p))
		if err != nil {
			return err
		}
		dst := filepath.Join(runDir, filepath.FromSlash(Dir), rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := skills.Files.ReadFile(p)
		if err != nil {
			return err
		}
		if err := writeFile(dst, b); err != nil {
			return err
		}
		res.Files++
		res.Bytes += int64(len(b))
		return nil
	})
	if err != nil {
		return res, fmt.Errorf("writing the skill into the bundle: %w", err)
	}
	if err := writeFile(filepath.Join(runDir, "AGENTS.md"), []byte(agentsMD)); err != nil {
		return res, fmt.Errorf("writing AGENTS.md into the bundle: %w", err)
	}
	return res, nil
}

// writeFile writes with mode 0644 whatever the umask: reference text, not
// collected data, and never executable.
func writeFile(path string, b []byte) error {
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return err
	}
	return os.Chmod(path, 0o644)
}
