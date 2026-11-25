package manifest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"clickhouse-diagnostic/internal/keeper"
	"clickhouse-diagnostic/pkg"
)

// registry.go copies lists the collectors keep unexported, so the manifest
// adds no code to them. These tests read the collectors' source and fail
// when a copy no longer matches: a reviewer must never be shown a list the
// tool has stopped following.

// repo is the repository root, relative to this package.
const repo = "../.."

func parseFile(t *testing.T, rel string) (*token.FileSet, *ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join(repo, rel), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fset, f
}

// decl returns the top-level function or the value spec named name.
func decl(t *testing.T, f *ast.File, name string) ast.Node {
	t.Helper()
	for _, d := range f.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			if x.Name.Name == name {
				return x
			}
		case *ast.GenDecl:
			for _, s := range x.Specs {
				if vs, ok := s.(*ast.ValueSpec); ok {
					for i, n := range vs.Names {
						if n.Name == name {
							if i < len(vs.Values) {
								return vs.Values[i]
							}
							return vs
						}
					}
				}
			}
		}
	}
	t.Fatalf("%s not declared", name)
	return nil
}

// strings in n, in source order.
func stringLits(n ast.Node) []string {
	var out []string
	ast.Inspect(n, func(x ast.Node) bool {
		if lit, ok := x.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil {
				out = append(out, s)
			}
		}
		return true
	})
	return out
}

func firstInt(t *testing.T, n ast.Node) int {
	t.Helper()
	v := -1
	ast.Inspect(n, func(x ast.Node) bool {
		if lit, ok := x.(*ast.BasicLit); ok && lit.Kind == token.INT && v < 0 {
			v, _ = strconv.Atoi(lit.Value)
		}
		return v < 0
	})
	return v
}

func sameSet(t *testing.T, what string, got, want []string) {
	t.Helper()
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	if strings.Join(g, "\x00") != strings.Join(w, "\x00") {
		t.Errorf("%s: source has %q, registry.go has %q", what, g, w)
	}
}

func TestMirror_Collection(t *testing.T) {
	_, h := parseFile(t, "internal/collection/heuristics.go")
	sameSet(t, "sensitiveExactNames", stringLits(decl(t, h, "sensitiveExactNames")), configSensitiveNames)
	sameSet(t, "sensitiveFragments", stringLits(decl(t, h, "sensitiveFragments")), configSensitiveFragments)
	var names []string
	ast.Inspect(decl(t, h, "credentialPatterns"), func(x ast.Node) bool {
		if kv, ok := x.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "name" {
				names = append(names, stringLits(kv.Value)...)
			}
		}
		return true
	})
	if strings.Join(names, ",") != strings.Join(credentialPatternNames, ",") {
		t.Errorf("credentialPatterns: source has %q, registry.go has %q", names, credentialPatternNames)
	}
	_, r := parseFile(t, "internal/collection/sqlredact.go")
	sameSet(t, "positionalSecrets", stringLits(decl(t, r, "positionalSecrets")), sqlCredentialFunctions)
}

func TestMirror_HostInfo(t *testing.T) {
	_, h := parseFile(t, "internal/hostinfo/hostinfo.go")
	if v := firstInt(t, decl(t, h, "maxProcs")); v != hostMaxProcesses {
		t.Errorf("maxProcs = %d, registry.go has %d", v, hostMaxProcesses)
	}
	var cmdMax ast.Node
	ast.Inspect(decl(t, h, "readCmdline"), func(x ast.Node) bool {
		if vs, ok := x.(*ast.ValueSpec); ok && len(vs.Names) == 1 && vs.Names[0].Name == "max" {
			cmdMax = vs
		}
		return true
	})
	if cmdMax == nil || firstInt(t, cmdMax) != hostMaxCmdlineBytes {
		t.Errorf("readCmdline's max no longer %d", hostMaxCmdlineBytes)
	}
	if got := stringLits(decl(t, h, "reSecretArg")); len(got) != 1 || got[0] != hostSecretArg {
		t.Errorf("reSecretArg = %q, registry.go has %q", got, hostSecretArg)
	}
	_, d := parseFile(t, "internal/hostinfo/disk_unix.go")
	sameSet(t, "pseudoFS", stringLits(decl(t, d, "pseudoFS")), hostPseudoFS)
}

var reAbsPath = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)

// Every absolute path literal in the host-facts reader must be a listed
// path or the directory prefix of one.
func TestMirror_HostPathsCoverSource(t *testing.T) {
	n := 0
	for _, rel := range []string{"internal/hostinfo/hostinfo.go", "internal/hostinfo/disk_unix.go"} {
		fset, f := parseFile(t, rel)
		ast.Inspect(f, func(x ast.Node) bool {
			lit, ok := x.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil || !reAbsPath.MatchString(s) {
				return true
			}
			n++
			for _, p := range hostReadPaths {
				if p.Path == s || strings.HasPrefix(p.Path, strings.TrimSuffix(s, "/")+"/") {
					return true
				}
			}
			t.Errorf("%s: %q is read but not in hostReadPaths (internal/manifest/registry.go)", fset.Position(lit.Pos()), s)
			return true
		})
	}
	if n < 20 {
		t.Fatalf("only %d path literals found; did the reader move?", n)
	}
}

func TestMirror_ConfigAndLogs(t *testing.T) {
	_, c := parseFile(t, "internal/config/files.go")
	sameSet(t, "IsConfigFile extensions", stringLits(decl(t, c, "IsConfigFile")), configExtensions)
	_, l := parseFile(t, "internal/logfiles/logfiles.go")
	sameSet(t, "wanted() suffixes", stringLits(decl(t, l, "wanted")), append(append([]string{}, logSuffixes...), archiveSuffixes...))
	if v := firstInt(t, decl(t, l, "defaultMaxBytes")); v != logDefaultMaxMB {
		t.Errorf("defaultMaxBytes = %d MiB, registry.go has %d", v, logDefaultMaxMB)
	}
}

func TestMirror_GentleSettings(t *testing.T) {
	_, f := parseFile(t, "cmd/collect_mode.go")
	var want []string
	for _, s := range gentleSettings {
		want = append(want, s.Name, s.Value)
	}
	if got := stringLits(decl(t, f, "gentleSettings")); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("gentleSettings: source has %q, registry.go has %q", got, want)
	}
}

func TestMirror_StripComments(t *testing.T) {
	_, f := parseFile(t, "internal/query/validator.go")
	for name, re := range map[string]*regexp.Regexp{"reBlockComment": reBlockComment, "reLineComment": reLineComment} {
		if got := stringLits(decl(t, f, name)); len(got) != 1 || got[0] != re.String() {
			t.Errorf("%s = %q, registry.go has %q", name, got, re.String())
		}
	}
}

// The words the manifest promises are never sent must not be in the list
// the tool sends.
func TestMirror_KeeperNeverSent(t *testing.T) {
	sent := map[string]bool{}
	for _, c := range keeper.Commands {
		sent[c] = true
	}
	for _, c := range keeperNeverSent {
		if sent[c] {
			t.Errorf("%q is in keeper.Commands but the manifest says it is never sent", c)
		}
	}
}

// The URL settings are checked by behaviour: what the client actually puts
// in the request, byte for byte.
func TestMirror_PinnedSettings(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RawQuery
		_, _ = w.Write([]byte("1\n"))
	}))
	defer srv.Close()
	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	if _, err := pkg.NewClickHouseClient("http", host, port, "", "").ExecuteQuery("SELECT 1"); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, s := range pinnedSettings {
		want = append(want, s.Name+"="+s.Value)
	}
	if got != strings.Join(want, "&") {
		t.Errorf("request settings\n got %q\nwant %q (registry.go)", got, strings.Join(want, "&"))
	}
}
