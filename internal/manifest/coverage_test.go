package manifest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"clickhouse-diagnostic/pkg"
)

func buildShipped(t *testing.T) *Manifest {
	t.Helper()
	m, err := Build(Options{
		Root:        repo,
		AlertsDir:   filepath.Join(repo, "alerts"),
		AnalysisDir: filepath.Join(repo, "queries.query_analysis"),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return m
}

// Every shipped query and alert file must appear in the manifest: a file
// the version walk never selects is either dead or — worse — runs while the
// security review never saw it.
func TestBuild_CoversEveryShippedFile(t *testing.T) {
	m := buildShipped(t)
	listed := map[string]bool{}
	for _, invs := range [][]ModeInventory{m.Modes, m.QueryAnalysis} {
		for _, inv := range invs {
			for _, c := range inv.Collectors {
				for _, v := range c.Variants {
					listed[v.File] = true
				}
			}
		}
	}
	for _, r := range m.Alerts {
		listed[r.File] = true
	}
	n := 0
	for _, dir := range []string{"queries.onprem", "queries.cloud", "queries.gov", "queries.query_analysis", "alerts"} {
		err := filepath.Walk(filepath.Join(repo, dir), func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || strings.HasPrefix(info.Name(), ".") {
				return nil
			}
			if ext := filepath.Ext(p); ext != ".sql" && ext != ".yaml" {
				return nil
			}
			rel, _ := filepath.Rel(repo, p)
			n++
			if !listed[filepath.ToSlash(rel)] {
				t.Errorf("%s is shipped but not in the manifest", rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n < 150 {
		t.Fatalf("only %d shipped files checked; did the layout move?", n)
	}
}

// Each variant's range must be consistent: from < before, and the ranges
// of one collector must not overlap (one file per name per version).
func TestBuild_VariantRangesDoNotOverlap(t *testing.T) {
	m := buildShipped(t)
	for _, inv := range append(append([]ModeInventory{}, m.Modes...), m.QueryAnalysis...) {
		for _, c := range inv.Collectors {
			for i := 1; i < len(c.Variants); i++ {
				prev, cur := c.Variants[i-1], c.Variants[i]
				if prev.AppliesBefore == "" || versionLess(cur.AppliesFrom, prev.AppliesBefore) {
					t.Errorf("%s %s: %s [%s, %s) overlaps %s from %s", inv.Mode, c.Name,
						prev.File, prev.AppliesFrom, prev.AppliesBefore, cur.File, cur.AppliesFrom)
				}
			}
		}
	}
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

var (
	reSQLish   = regexp.MustCompile(`(?i)\b(FROM|JOIN)\s`)
	sysCallers = map[string]bool{"sysTable": true, "SysTable": true, "hasTable": true, "hasColumn": true}
)

// TestGoTablesCovered fails when Go code starts reading a system table that
// no go_queries entry declares: SQL built in code is invisible to the
// query-file walk, so the registry in static.go is its only record.
func TestGoTablesCovered(t *testing.T) {
	declared := map[string]bool{}
	for _, q := range goQueries() {
		for _, tb := range q.Tables {
			declared[tb] = true
		}
	}
	fset := token.NewFileSet()
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := filepath.Walk(filepath.Join(repo, dir), func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				if info.Name() == "manifest" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			check := func(table string, pos token.Pos) {
				if !declared[table] {
					t.Errorf("%s: %s is read by Go code but no go_queries entry in internal/manifest/static.go lists it",
						fset.Position(pos).String(), table)
				}
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BasicLit:
					if x.Kind != token.STRING {
						return true
					}
					s, err := strconv.Unquote(x.Value)
					if err != nil || !reSQLish.MatchString(s) {
						return true
					}
					for _, tb := range pkg.ExtractTables(s) {
						if strings.Contains(tb, " matching ") {
							continue
						}
						check(tb, x.Pos())
					}
				case *ast.CallExpr:
					name := ""
					switch fn := x.Fun.(type) {
					case *ast.Ident:
						name = fn.Name
					case *ast.SelectorExpr:
						name = fn.Sel.Name
					}
					if !sysCallers[name] {
						return true
					}
					for _, a := range x.Args {
						if lit, ok := a.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if s, err := strconv.Unquote(lit.Value); err == nil {
								check("system."+s, lit.Pos())
							}
							break
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
