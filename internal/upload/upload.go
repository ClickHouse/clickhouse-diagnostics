// Package upload sends a finished bundle archive to the S3 location ClickHouse
// support gives the customer, as an upload token: a pre-signed POST (URL,
// form fields and a signed policy) packed into one string. The customer needs
// no AWS credentials and the tool no AWS SDK: the upload is one HTTPS
// multipart POST, made only when a token is given.
//
// The token's policy, signed by support, is what S3 enforces: the key prefix
// (one customer, one case), the size limit and the expiry. Its key ends in
// ${filename}, which S3 replaces with the file name sent, so every run is
// its own object and nothing is overwritten.
package upload

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// Prefix starts every upload token; the number is the token format.
	Prefix = "chdiag-upload-v1:"
	// EnvVar holds the token when -upload is not given: it keeps the token
	// out of shell history and ps, and the cluster command passes it to
	// every host's run this way.
	EnvVar = "CLICKHOUSE_DIAG_UPLOAD"
	// minValidity is how long a token must still be valid when a run starts:
	// a collection takes minutes, and the upload comes at its end.
	minValidity = 30 * time.Minute
	attempts    = 3
	// ExitFailed is the exit status of a run whose bundle was written but
	// whose upload failed: the cluster command keeps such a bundle as ok.
	ExitFailed = 3
)

// Token is a decoded upload token.
type Token struct {
	URL     string            `json:"url"`
	Fields  map[string]string `json:"fields"`
	Expires time.Time         `json:"-"`
	host    string
	bucket  string
	raw     string
}

// Raw is the token as given, to pass to another run in the environment.
// Never print it: it is the upload credential.
func (t *Token) Raw() string { return t.raw }

// allowHost reports whether the token's host is an Amazon S3 endpoint. A
// token pointing anywhere else is refused, so a customer cannot be talked
// into sending a bundle to a look-alike service. Replaced in tests.
var allowHost = func(host string) bool {
	return strings.HasSuffix(strings.ToLower(host), ".amazonaws.com")
}

// Parse decodes and validates a token: its format, an https S3 endpoint,
// the signed fields, and a key ending in ${filename}.
func Parse(s string) (*Token, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, Prefix) {
		return nil, fmt.Errorf("not an upload token (it should start with %q)", Prefix)
	}
	body := strings.TrimRight(strings.TrimPrefix(s, Prefix), "=")
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, fmt.Errorf("the upload token cannot be read (was it copied whole?): %v", err)
	}
	var t struct {
		Token
		Expires string `json:"expires"`
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("the upload token cannot be read (was it copied whole?): %v", err)
	}
	tok := t.Token
	tok.raw = s
	if t.Expires == "" {
		return nil, errors.New("the upload token has no expires time")
	}
	if tok.Expires, err = time.Parse(time.RFC3339, t.Expires); err != nil {
		return nil, fmt.Errorf("the upload token's expires time %q is not RFC 3339", t.Expires)
	}
	u, err := url.Parse(tok.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("the upload token's URL %q is not a URL", tok.URL)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("the upload token's URL must be https, not %q", u.Scheme)
	}
	tok.host = u.Hostname()
	if !allowHost(tok.host) {
		return nil, fmt.Errorf("the upload token's URL host %q is not an Amazon S3 endpoint", tok.host)
	}
	for _, f := range []string{"key", "policy"} {
		if tok.Fields[f] == "" {
			return nil, fmt.Errorf("the upload token has no %s field", f)
		}
	}
	if !strings.HasSuffix(tok.Fields["key"], "${filename}") {
		return nil, errors.New("the upload token's key must end in ${filename}, so every run is uploaded as its own file")
	}
	// Bucket, for the destination shown to the customer: virtual-hosted
	// (<bucket>.s3.<region>.amazonaws.com) or path-style (s3.<region>…/<bucket>).
	if i := strings.Index(tok.host, ".s3"); i > 0 {
		tok.bucket = tok.host[:i]
	} else if seg := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 2); seg[0] != "" {
		tok.bucket = seg[0]
	}
	return &tok, nil
}

// Destination is where the bundle goes, as s3://bucket/prefix/.
func (t *Token) Destination() string {
	prefix := strings.TrimSuffix(t.Fields["key"], "${filename}")
	if t.bucket == "" {
		return t.host + "/" + prefix
	}
	return "s3://" + t.bucket + "/" + prefix
}

// Check refuses a token that has expired, or will before a run can finish.
func (t *Token) Check(now time.Time) error {
	left := t.Expires.Sub(now)
	if left <= 0 {
		return fmt.Errorf("the upload token expired at %s — ask ClickHouse support for a new one", t.Expires.UTC().Format(time.RFC3339))
	}
	if left < minValidity {
		return fmt.Errorf("the upload token expires in %s — too soon for a collection to finish; ask ClickHouse support for a new one", left.Round(time.Minute))
	}
	return nil
}

// Resolve finds the token: -upload's value, or the file it names after @,
// else the environment. nil, "", nil when none is given — no upload.
// source names where it came from, for messages.
func Resolve(flagValue string, getenv func(string) string) (tok *Token, source string, err error) {
	value, source := flagValue, "-upload"
	switch {
	case strings.HasPrefix(flagValue, "@"):
		source = strings.TrimPrefix(flagValue, "@")
		b, err := os.ReadFile(source)
		if err != nil {
			return nil, source, fmt.Errorf("reading the upload token: %v", err)
		}
		value = string(b)
	case flagValue == "":
		value, source = getenv(EnvVar), EnvVar
		if strings.TrimSpace(value) == "" {
			return nil, "", nil
		}
	}
	tok, err = Parse(value)
	if err != nil {
		return nil, source, fmt.Errorf("%s: %v", source, err)
	}
	return tok, source, nil
}

// ObjectName is the name a bundle archive is uploaded under: its own name
// with a random suffix, so two runs that started in the same second (the
// cluster command's hosts) never overwrite each other.
func ObjectName(archive string) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	base := strings.TrimSuffix(filepath.Base(archive), ".tar.gz")
	return base + "_" + hex.EncodeToString(b) + ".tar.gz"
}

// Result is one finished upload.
type Result struct {
	Key      string
	Bytes    int64
	ETag     string
	Duration time.Duration
}

// Uploader sends archives. The zero value uses a client that honours
// HTTPS_PROXY / NO_PROXY.
type Uploader struct {
	Client  *http.Client
	Backoff time.Duration // before the second attempt; doubled after
}

// File uploads path as name. A server error or a dropped connection is
// tried again (three attempts); a refusal from S3 is not, and is explained.
func (u *Uploader) File(ctx context.Context, t *Token, path, name string) (Result, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return Result{}, err
	}
	client := u.Client
	if client == nil {
		client = &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	}
	backoff := u.Backoff
	if backoff == 0 {
		backoff = 2 * time.Second
	}
	res := Result{Key: strings.Replace(t.Fields["key"], "${filename}", name, 1), Bytes: fi.Size()}
	start := time.Now()
	for i := 1; ; i++ {
		var retry bool
		res.ETag, retry, err = u.post(ctx, client, t, path, name, fi.Size())
		if err == nil || !retry || i == attempts {
			break
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
	res.Duration = time.Since(start)
	return res, err
}

// post sends one multipart POST: the token's fields, then the file, which S3
// requires to be last. The body is streamed from disk with its length set
// (S3 refuses chunked uploads).
func (u *Uploader) post(ctx context.Context, client *http.Client, t *Token, path, name string, size int64) (etag string, retry bool, err error) {
	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	for k, v := range t.Fields {
		if err := mw.WriteField(k, v); err != nil {
			return "", false, err
		}
	}
	if _, err := mw.CreateFormFile("file", name); err != nil {
		return "", false, err
	}
	prefix := append([]byte(nil), head.Bytes()...)
	head.Reset()
	if err := mw.Close(); err != nil {
		return "", false, err
	}
	trailer := append([]byte(nil), head.Bytes()...) // "\r\n--<boundary>--\r\n"

	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.URL, io.MultiReader(bytes.NewReader(prefix), f, bytes.NewReader(trailer)))
	if err != nil {
		return "", false, err
	}
	req.ContentLength = int64(len(prefix)) + size + int64(len(trailer))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := client.Do(req)
	if err != nil {
		var ne net.Error
		return "", ctx.Err() == nil && (errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF)), fmt.Errorf("sending the bundle: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.Header.Get("ETag"), false, nil
	}
	return "", resp.StatusCode >= 500, explain(resp.StatusCode, body)
}

// explain turns S3's XML error into what the customer should do.
func explain(status int, body []byte) error {
	var e struct {
		Code           string `xml:"Code"`
		Message        string `xml:"Message"`
		ProposedSize   string `xml:"ProposedSize"`
		MaxSizeAllowed string `xml:"MaxSizeAllowed"`
	}
	_ = xml.Unmarshal(body, &e)
	switch {
	case e.Code == "AccessDenied" && strings.Contains(e.Message, "Policy expired"):
		return errors.New("S3 refused the upload: the upload token has expired — ask ClickHouse support for a new one")
	case e.Code == "EntityTooLarge":
		return fmt.Errorf("S3 refused the upload: the bundle (%s bytes) is larger than the upload token allows (%s bytes) — ask support for a token with a larger limit, or collect less (-collect essential, -logs off)", e.ProposedSize, e.MaxSizeAllowed)
	case e.Code == "AccessDenied" && strings.Contains(e.Message, "Invalid according to Policy"):
		return fmt.Errorf("S3 refused the upload: the upload token does not allow this upload (%s) — ask ClickHouse support for a new token", e.Message)
	case e.Code != "":
		return fmt.Errorf("S3 refused the upload: HTTP %d %s: %s", status, e.Code, e.Message)
	}
	return fmt.Errorf("S3 refused the upload: HTTP %d", status)
}
