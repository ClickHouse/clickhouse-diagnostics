package query

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"clickhouse-diagnostic/internal"
	"clickhouse-diagnostic/internal/collectmode"
	"clickhouse-diagnostic/internal/runlog"
	"clickhouse-diagnostic/pkg"
)

func TestParseEssentialLookback(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"-- tier: essential\n-- essential-lookback: 7d\nSELECT 1": 7 * 24 * time.Hour,
		"-- essential-lookback: 12h\nSELECT 1":                    12 * time.Hour,
		"SELECT 1":                                                0,
	} {
		got, err := ParseEssentialLookback(in)
		if err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseEssentialLookback("-- essential-lookback: 7 days\nSELECT 1"); err == nil {
		t.Error("a malformed value was accepted")
	}
}

// An essential run caps every default window to 1 day; a collector that
// declares `-- essential-lookback: 7d` keeps 7 days (its table is tiny and
// a daily schedule needs more than one run to judge). A full run keeps the
// file's own default.
func TestExecutor_EssentialLookbackHeader(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		q := string(b)
		mu.Lock()
		for _, n := range []string{"with_header", "without_header", "short_header"} {
			if strings.Contains(q, n) {
				seen[n] = q
			}
		}
		mu.Unlock()
		_, _ = w.Write([]byte("{\"x\":1}\n"))
	}))
	defer srv.Close()
	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	dir := t.TempDir()
	files := map[string]string{
		"with_header.sql":    "-- tier: essential\n-- essential-lookback: 7d\nSELECT 1 AS with_header FROM system.one WHERE now() > {from:30d}",
		"without_header.sql": "-- tier: essential\nSELECT 1 AS without_header FROM system.one WHERE now() > {from:30d}",
		"short_header.sql":   "-- tier: essential\n-- essential-lookback: 12h\nSELECT 1 AS short_header FROM system.one WHERE now() > {from:30d}",
	}
	qs := map[string]internal.QueryFile{}
	for n, body := range files {
		p := filepath.Join(dir, n)
		_ = os.WriteFile(p, []byte(body), 0o644)
		qs[n] = internal.QueryFile{Name: n, FullPath: p}
	}
	run := func(essential bool) {
		w := collectmode.NewWatchdog(0)
		if essential {
			w.Trip("test")
		}
		client := pkg.NewClickHouseClient("http", host, port, "", "")
		if _, err := NewExecutor(client).WithMode("onprem").WithRecorder(runlog.New()).WithWatchdog(w).ExecuteQueries(qs, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	run(true)
	if !strings.Contains(seen["with_header"], "INTERVAL 168 HOUR") || !strings.Contains(seen["without_header"], "INTERVAL 24 HOUR") {
		t.Errorf("essential: with header %q, without %q", seen["with_header"], seen["without_header"])
	}
	// A declared window shorter than the 1-day cap is kept too (review).
	if !strings.Contains(seen["short_header"], "INTERVAL 12 HOUR") {
		t.Errorf("essential: a 12h header gave %q", seen["short_header"])
	}
	run(false)
	if !strings.Contains(seen["with_header"], "INTERVAL 30 DAY") {
		t.Errorf("full run narrowed the file's own window: %q", seen["with_header"])
	}
}
