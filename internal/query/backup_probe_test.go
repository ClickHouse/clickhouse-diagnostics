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

	"clickhouse-diagnostic/internal"
	"clickhouse-diagnostic/internal/collectmode"
	"clickhouse-diagnostic/internal/runlog"
	"clickhouse-diagnostic/pkg"
)

// The backup collectors run only when there is something to read: one look
// at system.tables (per replica in cloud) decides. backup_log is skipped
// when no replica has a row in it, or — cloud — when a replica has no
// backup_log at all (merge() fails there, and with it the whole read);
// system.backups is skipped only when backup_log exists everywhere and is
// empty (nothing has run). A failed look runs both, as before.
func TestExecutor_BackupProbe(t *testing.T) {
	cases := []struct {
		name, mode, probe string
		probeFails        bool
		wantLog, wantNow  bool
		reason            string
	}{
		{name: "history", mode: "onprem", probe: `{"host":"h1","tables":1,"with_rows":1}`, wantLog: true, wantNow: true},
		{name: "empty log", mode: "onprem", probe: `{"host":"h1","tables":1,"with_rows":0}`, reason: "no backup recorded"},
		{name: "no log table", mode: "gov", probe: `{"host":"h1","tables":0,"with_rows":0}`, wantNow: true, reason: "no backup recorded"},
		{name: "probe fails", mode: "onprem", probeFails: true, wantLog: true, wantNow: true},
		{name: "cloud, all replicas", mode: "cloud", probe: `{"host":"h1","tables":2,"with_rows":1}` + "\n" + `{"host":"h2","tables":1,"with_rows":0}`, wantLog: true, wantNow: true},
		{name: "cloud, one replica without the table", mode: "cloud", probe: `{"host":"h1","tables":1,"with_rows":1}` + "\n" + `{"host":"h2","tables":0,"with_rows":0}`, wantNow: true, reason: "1 of 2 replicas have no system.backup_log"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			sent := map[string]bool{}
			probes := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				q := string(b)
				mu.Lock()
				defer mu.Unlock()
				if strings.Contains(q, "system.tables") {
					probes++
					if c.mode == "cloud" != strings.Contains(q, "clusterAllReplicas") {
						t.Errorf("probe for %s: %s", c.mode, q)
					}
					if c.probeFails {
						http.Error(w, "Code: 497. DB::Exception: not enough privileges", http.StatusForbidden)
						return
					}
					_, _ = w.Write([]byte(c.probe + "\n"))
					return
				}
				for _, n := range []string{"bk_log", "bk_now", "other"} {
					if strings.Contains(q, n) {
						sent[n] = true
					}
				}
				_, _ = w.Write([]byte("{\"x\":1}\n"))
			}))
			defer srv.Close()
			host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
			dir := t.TempDir()
			qs := map[string]internal.QueryFile{}
			for n, body := range map[string]string{
				"system.backup_log_30_days.sql": "SELECT 1 AS bk_log FROM system.one",
				"system.backups.sql":            "SELECT 1 AS bk_now FROM system.one",
				"system.other.sql":              "SELECT 1 AS other FROM system.one",
			} {
				p := filepath.Join(dir, n)
				_ = os.WriteFile(p, []byte(body), 0o644)
				qs[n] = internal.QueryFile{Name: n, FullPath: p}
			}
			rec := runlog.New()
			client := pkg.NewClickHouseClient("http", host, port, "", "")
			if _, err := NewExecutor(client).WithMode(c.mode).WithRecorder(rec).ExecuteQueries(qs, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			if probes != 1 {
				t.Errorf("system.tables looked at %d times, want once", probes)
			}
			if sent["bk_log"] != c.wantLog || sent["bk_now"] != c.wantNow || !sent["other"] {
				t.Errorf("ran backup_log=%v backups=%v other=%v, want %v %v true", sent["bk_log"], sent["bk_now"], sent["other"], c.wantLog, c.wantNow)
			}
			if c.reason != "" {
				found := false
				for _, e := range rec.Entries() {
					if e.Status == "skipped" && strings.Contains(e.Extra, c.reason) {
						found = true
					}
				}
				if !found {
					t.Errorf("no skipped entry saying %q: %+v", c.reason, rec.Entries())
				}
			}
		})
	}

	// Review: the look is a query like any other. A timeout is shown to the
	// watchdog — an auto collection switches to essential, so the full-tier
	// collectors after it are skipped — and the look is not retried.
	{
		var mu sync.Mutex
		sent := map[string]bool{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			q := string(b)
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(q, "system.tables") {
				http.Error(w, "Code: 159. DB::Exception: Timeout exceeded: elapsed 30 seconds. (TIMEOUT_EXCEEDED)", http.StatusInternalServerError)
				return
			}
			for _, n := range []string{"bk_log", "bk_now", "other"} {
				if strings.Contains(q, n) {
					sent[n] = true
				}
			}
			_, _ = w.Write([]byte("{\"x\":1}\n"))
		}))
		defer srv.Close()
		host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
		dir := t.TempDir()
		qs := map[string]internal.QueryFile{}
		for n, body := range map[string]string{
			"system.backup_log_30_days.sql": "-- tier: essential\nSELECT 1 AS bk_log FROM system.one",
			"system.backups.sql":            "-- tier: essential\nSELECT 1 AS bk_now FROM system.one",
			"system.other.sql":              "SELECT 1 AS other FROM system.one",
		} {
			p := filepath.Join(dir, n)
			_ = os.WriteFile(p, []byte(body), 0o644)
			qs[n] = internal.QueryFile{Name: n, FullPath: p}
		}
		w := collectmode.NewWatchdog(0)
		client := pkg.NewClickHouseClient("http", host, port, "", "")
		if _, err := NewExecutor(client).WithMode("onprem").WithRecorder(runlog.New()).WithWatchdog(w).ExecuteQueries(qs, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if tripped, why := w.Tripped(); !tripped || !strings.Contains(why, "system.tables") {
			t.Errorf("a timed-out look did not switch the run to essential: %v %q", tripped, why)
		}
		if !sent["bk_log"] || !sent["bk_now"] || sent["other"] {
			t.Errorf("after the timeout: ran %v, want both backup collectors (essential) and not the full-tier one", sent)
		}
	}

	// No backup collector selected: system.tables is not looked at.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "system.tables") {
			t.Errorf("probe sent without a backup collector")
		}
		_, _ = w.Write([]byte("{\"x\":1}\n"))
	}))
	defer srv.Close()
	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	p := filepath.Join(t.TempDir(), "system.other.sql")
	_ = os.WriteFile(p, []byte("SELECT 1 FROM system.one"), 0o644)
	client := pkg.NewClickHouseClient("http", host, port, "", "")
	if _, err := NewExecutor(client).WithMode("onprem").WithRecorder(runlog.New()).
		ExecuteQueries(map[string]internal.QueryFile{"system.other.sql": {Name: "system.other.sql", FullPath: p}}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
}
