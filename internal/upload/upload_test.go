package upload

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// token builds an upload token the way the support snippet does.
func token(t *testing.T, url string, fields map[string]string, expires time.Time) string {
	t.Helper()
	b, err := json.Marshal(map[string]interface{}{"url": url, "fields": fields, "expires": expires.Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	return Prefix + base64.RawURLEncoding.EncodeToString(b)
}

func goodFields() map[string]string {
	return map[string]string{
		"key": "acme/case-123/${filename}", "policy": "eyJwb2xpY3kiOjF9",
		"x-amz-algorithm": "AWS4-HMAC-SHA256", "x-amz-credential": "AKIA/20261210/eu-west-1/s3/aws4_request",
		"x-amz-date": "20261210T100000Z", "x-amz-signature": "abc123",
	}
}

func TestParse(t *testing.T) {
	exp := testNow.Add(48 * time.Hour)
	tok, err := Parse(token(t, "https://diag-acme.s3.eu-west-1.amazonaws.com/", goodFields(), exp))
	if err != nil {
		t.Fatal(err)
	}
	if got := tok.Destination(); got != "s3://diag-acme/acme/case-123/" {
		t.Errorf("destination %q", got)
	}
	if !tok.Expires.Equal(exp) {
		t.Errorf("expires %v", tok.Expires)
	}
	// Path-style endpoint: the bucket is the first path segment.
	tok, err = Parse(token(t, "https://s3.eu-west-1.amazonaws.com/diag-acme", goodFields(), exp))
	if err != nil || tok.Destination() != "s3://diag-acme/acme/case-123/" {
		t.Errorf("path style: %v %v", tok, err)
	}
	// Surrounding whitespace (pasted from a ticket) and padded base64 are fine.
	raw := token(t, "https://diag-acme.s3.eu-west-1.amazonaws.com/", goodFields(), exp)
	padded := Prefix + base64.URLEncoding.EncodeToString(mustDecode(t, strings.TrimPrefix(raw, Prefix)))
	if _, err := Parse("  " + padded + "\n"); err != nil {
		t.Errorf("padded: %v", err)
	}

	noFilename := goodFields()
	noFilename["key"] = "acme/case-123/bundle.tar.gz"
	noPolicy := goodFields()
	delete(noPolicy, "policy")
	for name, c := range map[string]struct{ tok, want string }{
		"not a token":     {"https://example.com/x", "not an upload token"},
		"bad base64":      {Prefix + "%%%", "cannot be read"},
		"bad json":        {Prefix + base64.RawURLEncoding.EncodeToString([]byte("{")), "cannot be read"},
		"http":            {token(t, "http://diag-acme.s3.eu-west-1.amazonaws.com/", goodFields(), exp), "https"},
		"not s3":          {token(t, "https://uploads.example.com/", goodFields(), exp), "not an Amazon S3 endpoint"},
		"lookalike host":  {token(t, "https://diag.s3.amazonaws.com.evil.io/", goodFields(), exp), "not an Amazon S3 endpoint"},
		"fixed key":       {token(t, "https://diag-acme.s3.eu-west-1.amazonaws.com/", noFilename, exp), "${filename}"},
		"no policy":       {token(t, "https://diag-acme.s3.eu-west-1.amazonaws.com/", noPolicy, exp), "policy"},
		"missing expires": {Prefix + base64.RawURLEncoding.EncodeToString([]byte(`{"url":"https://b.s3.amazonaws.com/","fields":{"key":"p/${filename}","policy":"x"}}`)), "expires"},
	} {
		if _, err := Parse(c.tok); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want it to mention %q", name, err, c.want)
		}
	}
}

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCheckExpiry(t *testing.T) {
	tok, _ := Parse(token(t, "https://b.s3.amazonaws.com/", goodFields(), testNow.Add(-time.Minute)))
	if err := tok.Check(testNow); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired token: %v", err)
	}
	tok, _ = Parse(token(t, "https://b.s3.amazonaws.com/", goodFields(), testNow.Add(10*time.Minute)))
	if err := tok.Check(testNow); err == nil || !strings.Contains(err.Error(), "expires in 10m") {
		t.Errorf("a token about to expire is not refused: %v", err)
	}
	tok, _ = Parse(token(t, "https://b.s3.amazonaws.com/", goodFields(), testNow.Add(3*time.Hour)))
	if err := tok.Check(testNow); err != nil {
		t.Errorf("valid token: %v", err)
	}
}

// The token comes from -upload (a value or @file), else the environment.
func TestResolve(t *testing.T) {
	tok := token(t, "https://b.s3.amazonaws.com/", goodFields(), testNow.Add(time.Hour))
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == EnvVar {
				return v
			}
			return ""
		}
	}
	if got, src, err := Resolve("", env("")); got != nil || src != "" || err != nil {
		t.Fatalf("nothing given: %v %q %v", got, src, err)
	}
	if got, src, err := Resolve(tok, env("")); got == nil || src != "-upload" || err != nil {
		t.Fatalf("flag: %v %q %v", got, src, err)
	}
	if got, src, err := Resolve("", env(tok)); got == nil || src != EnvVar || err != nil {
		t.Fatalf("env: %v %q %v", got, src, err)
	}
	p := filepath.Join(t.TempDir(), "upload.token")
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, src, err := Resolve("@"+p, env("garbage")); got == nil || src != p || err != nil {
		t.Fatalf("@file wins over the environment: %v %q %v", got, src, err)
	}
	if _, _, err := Resolve("@"+p+".missing", env("")); err == nil {
		t.Fatal("a missing @file is accepted")
	}
	if _, _, err := Resolve("", env("garbage")); err == nil || !strings.Contains(err.Error(), EnvVar) {
		t.Fatalf("a bad environment value does not name its source: %v", err)
	}
}

func TestObjectName(t *testing.T) {
	a := ObjectName("/x/clickhouse_results/clickhouse_diagnostic_20261210_120000.tar.gz")
	b := ObjectName("/x/clickhouse_results/clickhouse_diagnostic_20261210_120000.tar.gz")
	re := regexp.MustCompile(`^clickhouse_diagnostic_20261210_120000_[0-9a-f]{6}\.tar\.gz$`)
	if !re.MatchString(a) || !re.MatchString(b) || a == b {
		t.Errorf("names %q %q: want the bundle name with a distinct random suffix", a, b)
	}
}

// fakeS3 answers a POST object request the way S3 does, after checking the
// form: every token field, then the file part last, with Content-Length set.
type fakeS3 struct {
	mu       sync.Mutex
	statuses []int // per attempt; the last one repeats
	body     string
	attempts int
	got      map[string]string
	filename string
	data     []byte
	length   int64
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	f.length = r.ContentLength
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Method != http.MethodPost || err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	f.got = map[string]string{}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		b, _ := io.ReadAll(p)
		if p.FormName() == "file" {
			f.filename, f.data = p.FileName(), b
			if _, more := mr.NextPart(); more != io.EOF {
				http.Error(w, "file is not the last field", 400)
				return
			}
			break
		}
		f.got[p.FormName()] = string(b)
	}
	st := f.statuses[len(f.statuses)-1]
	if f.attempts <= len(f.statuses) {
		st = f.statuses[f.attempts-1]
	}
	if st == http.StatusNoContent {
		w.Header().Set("ETag", `"d41d8cd98f00b204"`)
	}
	w.WriteHeader(st)
	_, _ = io.WriteString(w, f.body)
}

func uploadTo(t *testing.T, f *fakeS3) (Result, error, string) {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	prev := allowHost
	allowHost = func(string) bool { return true }
	t.Cleanup(func() { allowHost = prev })
	tok, err := Parse(token(t, srv.URL+"/", goodFields(), testNow.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "clickhouse_diagnostic_20261210_120000.tar.gz")
	if err := os.WriteFile(p, []byte("bundle bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	u := &Uploader{Client: srv.Client(), Backoff: time.Millisecond}
	res, err := u.File(context.Background(), tok, p, "clickhouse_diagnostic_20261210_120000_abc123.tar.gz")
	return res, err, p
}

func TestUpload(t *testing.T) {
	f := &fakeS3{statuses: []int{http.StatusNoContent}}
	res, err, _ := uploadTo(t, f)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range goodFields() {
		if f.got[k] != v {
			t.Errorf("field %s = %q, want %q", k, f.got[k], v)
		}
	}
	if f.filename != "clickhouse_diagnostic_20261210_120000_abc123.tar.gz" || string(f.data) != "bundle bytes" || f.length <= 0 {
		t.Errorf("file part %q %q, content length %d", f.filename, f.data, f.length)
	}
	if res.Key != "acme/case-123/clickhouse_diagnostic_20261210_120000_abc123.tar.gz" || res.Bytes != int64(len("bundle bytes")) || res.ETag != `"d41d8cd98f00b204"` {
		t.Errorf("result %+v", res)
	}
}

// A server error or a dropped connection is retried; a refusal is not.
func TestUploadRetries(t *testing.T) {
	f := &fakeS3{statuses: []int{500, 503, http.StatusNoContent}}
	if _, err, _ := uploadTo(t, f); err != nil || f.attempts != 3 {
		t.Fatalf("attempts %d, err %v", f.attempts, err)
	}
	f = &fakeS3{statuses: []int{500}}
	if _, err, _ := uploadTo(t, f); err == nil || f.attempts != 3 {
		t.Fatalf("gave up after %d attempts, err %v", f.attempts, err)
	}
	f = &fakeS3{statuses: []int{403}, body: `<Error><Code>AccessDenied</Code><Message>Invalid according to Policy: Policy expired.</Message></Error>`}
	if _, err, _ := uploadTo(t, f); err == nil || f.attempts != 1 {
		t.Fatalf("a refusal was retried: %d, %v", f.attempts, err)
	}
}

// S3's refusals in plain words.
func TestUploadErrors(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"expired":   {403, `<Error><Code>AccessDenied</Code><Message>Invalid according to Policy: Policy expired.</Message></Error>`, "upload token has expired"},
		"too large": {400, `<Error><Code>EntityTooLarge</Code><Message>Your proposed upload exceeds the maximum allowed size</Message><ProposedSize>99</ProposedSize><MaxSizeAllowed>10</MaxSizeAllowed></Error>`, "larger than the upload token allows"},
		"policy":    {403, `<Error><Code>AccessDenied</Code><Message>Invalid according to Policy: Policy Condition failed: ["starts-with", "$key", "acme/"]</Message></Error>`, "does not allow this upload"},
		"other":     {403, `<Error><Code>SignatureDoesNotMatch</Code><Message>The request signature we calculated does not match</Message></Error>`, "SignatureDoesNotMatch"},
	} {
		f := &fakeS3{statuses: []int{c.status}, body: c.body}
		_, err, _ := uploadTo(t, f)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}
