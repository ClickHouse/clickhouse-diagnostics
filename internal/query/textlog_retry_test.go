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

// retryServer fails every read of a 1-day window with fail (a server too
// busy for a day of text_log) and answers a 1-hour window; it records the
// windows it was sent.
func retryServer(t *testing.T, fail string) (*pkg.ClickHouseClient, *[]string) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		q := string(b)
		mu.Lock()
		switch {
		case strings.Contains(q, "INTERVAL 1 DAY"):
			seen = append(seen, "1d")
		case strings.Contains(q, "INTERVAL 1 HOUR"):
			seen = append(seen, "1h")
		}
		mu.Unlock()
		if strings.Contains(q, "INTERVAL 1 DAY") && fail != "" {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(fail))
			return
		}
		_, _ = w.Write([]byte("{\"x\":1}\n"))
	}))
	t.Cleanup(srv.Close)
	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	return pkg.NewClickHouseClient("http", host, port, "", ""), &seen
}

func retryQueries(t *testing.T, names ...string) map[string]internal.QueryFile {
	dir := t.TempDir()
	out := map[string]internal.QueryFile{}
	for _, n := range names {
		p := filepath.Join(dir, n)
		body := "SELECT 1 FROM system.text_log WHERE event_time > {from:1d} AND event_time <= {to:now}"
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		out[n] = internal.QueryFile{Name: n, FullPath: p}
	}
	return out
}

const memErr = "Code: 241. DB::Exception: Query memory limit exceeded: would use 1.00 GiB, maximum: 1.00 GiB. (MEMORY_LIMIT_EXCEEDED)"

// The three text_log collectors that failed together on a server at its
// memory limit: when a 1-day read fails on memory or time, the collector
// is run once more over the last hour, and the log says so.
func TestExecutor_TextLogRetriesTheLastHour(t *testing.T) {
	for _, fail := range []string{memErr, "Code: 159. DB::Exception: Timeout exceeded: elapsed 30.0 seconds. (TIMEOUT_EXCEEDED)"} {
		client, seen := retryServer(t, fail)
		rec := runlog.New()
		out, err := NewExecutor(client).WithMode("onprem").WithRecorder(rec).
			ExecuteQueries(retryQueries(t, "system.text_log.sql", "system.text_log_histogram_1_day.sql", "system.text_log_keeper_1_day.sql"), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(*seen, ",") != "1d,1h,1d,1h,1d,1h" {
			t.Fatalf("windows sent: %v", *seen)
		}
		for _, e := range rec.Entries() {
			class := "MEMORY_LIMIT_EXCEEDED (241)"
			if strings.Contains(fail, "159") {
				class = "TIMEOUT_EXCEEDED (159)"
			}
			if e.Status != "ok" || !strings.Contains(e.Extra, "last hour only") || !strings.Contains(e.Extra, class) {
				t.Errorf("%s: status %q, note %q — want ok and 'last hour only' with %s", e.Name, e.Status, e.Extra, class)
			}
			// Review: Extra is not redacted in gov mode, so it carries the
			// error class only, never server text (hosts, paths, URLs).
			if strings.Contains(e.Extra, "DB::Exception") || strings.Contains(e.Extra, "Code: ") {
				t.Errorf("%s: the note carries the error text: %q", e.Name, e.Extra)
			}
		}
		if n := len(rec.Entries()); n != 3 {
			t.Errorf("one log row per collector, got %d", n)
		}
		files, _ := filepath.Glob(filepath.Join(out, "system.text_log*_*.jsonl"))
		if len(files) != 3 {
			t.Errorf("the retried collectors' files: %v", files)
		}
	}
}

// Not retried: another collector, another error, an explicit window.
func TestExecutor_TextLogRetryScope(t *testing.T) {
	client, seen := retryServer(t, memErr)
	rec := runlog.New()
	_, _ = NewExecutor(client).WithMode("onprem").WithRecorder(rec).
		ExecuteQueries(retryQueries(t, "system.query_log_by_hour_7_days.sql"), t.TempDir())
	if strings.Join(*seen, ",") != "1d" || rec.Entries()[0].Status != "failed" {
		t.Fatalf("a non-text_log collector was retried: %v %v", *seen, rec.Entries())
	}

	client, seen = retryServer(t, "Code: 60. DB::Exception: Table system.text_log does not exist. (UNKNOWN_TABLE)")
	rec = runlog.New()
	_, _ = NewExecutor(client).WithMode("onprem").WithRecorder(rec).
		ExecuteQueries(retryQueries(t, "system.text_log.sql"), t.TempDir())
	if strings.Join(*seen, ",") != "1d" || rec.Entries()[0].Status != "failed" {
		t.Fatalf("an absent table was retried: %v", *seen)
	}

	// An explicit -from / -to is the operator's window: never narrowed.
	client, seen = retryServer(t, memErr)
	rec = runlog.New()
	_, _ = NewExecutor(client).WithMode("onprem").WithRecorder(rec).WithWindow(time.Time{}, time.Now().Add(-time.Hour)).
		ExecuteQueries(retryQueries(t, "system.text_log.sql"), t.TempDir())
	if len(*seen) > 1 || rec.Entries()[0].Status != "failed" {
		t.Fatalf("an explicit window was narrowed: %v", *seen)
	}
}

// Review: the watchdog sees a first-attempt TIMEOUT (it must still switch a
// full run to essential), but not a memory failure the retry recovered —
// otherwise a slow 241 and its retry count as two slow queries in a row.
func TestExecutor_TextLogRetryWatchdog(t *testing.T) {
	for _, c := range []struct {
		fail string
		trip bool
	}{
		{memErr, false},
		{"Code: 159. DB::Exception: Timeout exceeded: elapsed 30.0 seconds. (TIMEOUT_EXCEEDED)", true},
	} {
		client, _ := retryServer(t, c.fail)
		w := collectmode.NewWatchdog(0)
		w.Start()
		_, _ = NewExecutor(client).WithMode("onprem").WithRecorder(runlog.New()).WithWatchdog(w).
			ExecuteQueries(retryQueries(t, "system.text_log.sql"), t.TempDir())
		if tripped, why := w.Tripped(); tripped != c.trip {
			t.Errorf("%.40s: tripped=%v (%s), want %v", c.fail, tripped, why, c.trip)
		}
	}
}

// Review: the switch to essential that a first-attempt timeout triggers can
// spend the rest of the time budget (its setting probes run in the trip
// callback); the budget is checked again before the retry is sent.
func TestExecutor_TextLogRetryRechecksBudgetAfterTrip(t *testing.T) {
	client, seen := retryServer(t, "Code: 159. DB::Exception: Timeout exceeded: elapsed 30.0 seconds. (TIMEOUT_EXCEEDED)")
	w := collectmode.NewWatchdog(0).WithTripBudget(time.Nanosecond) // the trip starts a budget that is already spent
	w.Start()
	rec := runlog.New()
	_, _ = NewExecutor(client).WithMode("onprem").WithRecorder(rec).WithWatchdog(w).
		ExecuteQueries(retryQueries(t, "system.text_log.sql"), t.TempDir())
	if strings.Join(*seen, ",") != "1d" {
		t.Errorf("retry sent with the budget spent: %v", *seen)
	}
	if e := rec.Entries(); len(e) != 1 || e[0].Status != "failed" || !strings.Contains(e[0].Error, "TIMEOUT_EXCEEDED") {
		t.Errorf("want the first failure recorded: %+v", e)
	}
}
