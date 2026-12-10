package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"clickhouse-diagnostic/internal/upload"
)

func uploadToken(t *testing.T, expires time.Time) string {
	t.Helper()
	b, _ := json.Marshal(map[string]interface{}{
		"url":     "https://diag-acme.s3.eu-west-1.amazonaws.com/",
		"fields":  map[string]string{"key": "acme/case-1/${filename}", "policy": "p", "x-amz-signature": "s"},
		"expires": expires.Format(time.RFC3339),
	})
	return upload.Prefix + base64.RawURLEncoding.EncodeToString(b)
}

// The upload is off unless a token is given, and a token is checked before
// anything is collected.
func TestPrepareUpload(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	noEnv := func(string) string { return "" }
	good := uploadToken(t, now.Add(24*time.Hour))

	if tok, _, err := prepareUpload("", false, false, noEnv, now); tok != nil || err != nil {
		t.Fatalf("no token: %v %v", tok, err)
	}
	tok, src, err := prepareUpload(good, false, false, noEnv, now)
	if err != nil || tok == nil || src != "-upload" || tok.Destination() != "s3://diag-acme/acme/case-1/" {
		t.Fatalf("token: %v %q %v", tok, src, err)
	}
	env := func(k string) string {
		if k == upload.EnvVar {
			return good
		}
		return ""
	}
	if tok, src, err := prepareUpload("", false, false, env, now); tok == nil || src != upload.EnvVar || err != nil {
		t.Fatalf("environment: %v %q %v", tok, src, err)
	}
	if _, _, err := prepareUpload(good, true, false, noEnv, now); err == nil || !strings.Contains(err.Error(), "-skip-archive") {
		t.Fatalf("-skip-archive with a token: %v", err)
	}
	if tok, _, err := prepareUpload(good, true, true, noEnv, now); tok == nil || err != nil {
		t.Fatalf("-dry-run (which skips the archive) checks the token: %v %v", tok, err)
	}
	if _, _, err := prepareUpload(uploadToken(t, now.Add(-time.Hour)), false, false, noEnv, now); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired token: %v", err)
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{512: "512.0 B", 1536: "1.5 KiB", 52428800: "50.0 MiB"} {
		if got := humanBytes(n); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
}
