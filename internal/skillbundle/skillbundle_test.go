package skillbundle

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The bundle carries the skill that shipped with the binary that made it:
// every file of skills/clickhouse-diagnostic, byte for byte, and an AGENTS.md
// at the bundle root that points an assistant at it. Whoever reads the bundle
// needs neither the repository nor a matching version of it.
func TestWrite_CopiesEverySkillFileAndPointsAtIt(t *testing.T) {
	dir := t.TempDir()
	res, err := Write(dir)
	if err != nil {
		t.Fatal(err)
	}
	repo := "../../skills/clickhouse-diagnostic"
	want := 0
	err = filepath.WalkDir(repo, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want++
		rel, _ := filepath.Rel(repo, p)
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		got, err := os.ReadFile(filepath.Join(dir, Dir, rel))
		if err != nil {
			t.Errorf("%s is not in the bundle: %v", rel, err)
			return nil
		}
		if !bytes.Equal(src, got) {
			t.Errorf("%s differs from the repository copy", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want < 10 || res.Files != want {
		t.Errorf("wrote %d skill files, the repository has %d", res.Files, want)
	}
	for _, must := range []string{"SKILL.md", "references/known-patterns.md", "scripts/inspect_bundle.py"} {
		if _, err := os.Stat(filepath.Join(dir, Dir, filepath.FromSlash(must))); err != nil {
			t.Errorf("%s missing: %v", must, err)
		}
	}
	agents, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"skills/clickhouse-diagnostic/SKILL.md", "scripts/inspect_bundle.py", "Never modify", "newer"} {
		if !strings.Contains(string(agents), s) {
			t.Errorf("AGENTS.md lacks %q", s)
		}
	}
	if res.Bytes < 100_000 {
		t.Errorf("Bytes = %d: the skill is several hundred KB", res.Bytes)
	}
}

// Nothing in the copy may be executable or group/world writable: it is
// reference text inside a customer's support bundle.
func TestWrite_FileModes(t *testing.T) {
	dir := t.TempDir()
	if _, err := Write(dir); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm() != 0o644 {
			t.Errorf("%s has mode %o, want 644", p, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
