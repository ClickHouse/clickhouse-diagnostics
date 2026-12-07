package main

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"clickhouse-diagnostic/internal/manifest"
)

// docs/security-manifest.{md,json} ship in every release for customers'
// security reviews. They must describe the code being released: a PR that
// adds a query, a table, a path or a flag changes the manifest, and this
// test makes that change part of the PR's diff. It runs the real
// `clickhouse-diagnostic manifest` (main, in a child process, since it
// exits) so the flags listed are exactly the ones main defines.
func TestSecurityManifestIsCurrent(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestManifestHelperProcess$")
	cmd.Env = append(os.Environ(), "MANIFEST_HELPER_OUT="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("manifest subcommand: %v\n%s", err, out)
	}
	for _, name := range []string{manifest.MarkdownFile, manifest.JSONFile} {
		want, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join("..", "docs", name))
		if err != nil {
			t.Fatalf("docs/%s: %v — run `make manifest`", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("docs/%s is out of date — run `make manifest` and commit the result", name)
		}
	}
}

// TestManifestHelperProcess is the child of TestSecurityManifestIsCurrent.
func TestManifestHelperProcess(t *testing.T) {
	out := os.Getenv("MANIFEST_HELPER_OUT")
	if out == "" {
		return
	}
	// A fresh flag set, so the test binary's -test.* flags are not listed.
	flag.CommandLine = flag.NewFlagSet("clickhouse-diagnostic", flag.ExitOnError)
	os.Args = []string{"clickhouse-diagnostic", "manifest", "-out-dir", out,
		"-queries-root", "..", "-alerts-dir", filepath.Join("..", "alerts"),
		"-analysis-dir", filepath.Join("..", "queries.query_analysis")}
	main()
}
