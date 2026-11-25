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
