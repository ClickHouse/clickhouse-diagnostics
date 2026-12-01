package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clickhouse-diagnostic/internal/runlog"
)

// A text_log collector re-run over the last hour is reported as partial
// coverage, from the execution_log.txt row the executor writes.
func TestInspectBundle_TextLogLastHourOnly(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	b := filepath.Join(t.TempDir(), "clickhouse_diagnostic_20261129_044338")
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(b, "system.version_20261129_044338.jsonl"), []byte(`{"version":"26.8.1.1"}`+"\n"), 0o644)
	rec := runlog.New()
	rec.Record(runlog.Entry{Stage: "collector", Name: "system.text_log.sql", Status: "ok", Duration: 31 * time.Second, Rows: 2000,
		Extra: "system.text_log_20261129_044338.jsonl; last hour only — the default window failed after 1 s: non-OK status: 500, body: Code: 241. DB::Exception: Query memory limit exceeded"})
	rec.Record(runlog.Entry{Stage: "collector", Name: "system.errors.sql", Status: "ok", Duration: time.Second, Rows: 10, Extra: "system.errors_20261129_044338.jsonl"})
	if _, err := rec.Write(b); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(py, "-I", "-B", filepath.Join("..", "skills", "clickhouse-diagnostic", "scripts", "inspect_bundle.py"), b).CombinedOutput()
	if err != nil {
		t.Fatalf("pre-pass failed: %v\n%s", err, out)
	}
	for _, want := range []string{"1 collector(s) cover only the last hour", "system.text_log.sql", "Code: 241"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "system.errors.sql: ") {
		t.Errorf("a full-window collector is reported as last hour only:\n%s", out)
	}
}
