package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"clickhouse-diagnostic/internal"
	"clickhouse-diagnostic/internal/collection"
	"clickhouse-diagnostic/internal/query"
	"clickhouse-diagnostic/internal/version"
	"clickhouse-diagnostic/pkg"
)

// Floor is the oldest server version the tool supports (docs/versions.md);
// a root file applies from here.
var Floor = internal.Version{Major: 22, Minor: 8, Patch: 0, Build: 0}

// rawVariant is one file and the server versions it is selected for.
type rawVariant struct {
	name         string // file name: the collector
	rel          string // path below the scanned directory, slash-separated
	from, before string
	sha          string
	content      string
}

// breakpoints are the server versions at which the selection can change:
// the floor and every version subdirectory of dir.
func breakpoints(dir string) ([]internal.Version, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	p := version.NewParser()
	c := version.NewComparer()
	out := []internal.Version{Floor}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		v, err := p.ParseVersionFromDirName(e.Name())
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return c.IsLess(out[i], out[j]) })
	dedup := out[:0]
	for _, v := range out {
		if len(dedup) == 0 || !c.IsEqual(dedup[len(dedup)-1], v) {
			dedup = append(dedup, v)
		}
	}
	return dedup, nil
}

// variants runs the tool's own file selection (query.FindVersionedFiles) at
// every breakpoint of dir and returns, per collector, the file chosen over
// each version range. This is exactly what a run against a server of that
// version would load.
func variants(dir, ext string) (map[string][]*rawVariant, []string, error) {
	bps, err := breakpoints(dir)
	if err != nil {
		return nil, nil, err
	}
	open := map[string]*rawVariant{}
	all := map[string][]*rawVariant{}
	for _, bp := range bps {
		files, err := findQuiet(dir, bp, ext)
		if err != nil {
			return nil, nil, err
		}
		seen := map[string]bool{}
		for _, f := range files {
			seen[f.Name] = true
			rel := filepath.ToSlash(f.Path)
			if cur := open[f.Name]; cur != nil {
				if cur.rel == rel {
					continue
				}
				cur.before = versionString(bp)
			}
			raw, err := os.ReadFile(f.FullPath)
			if err != nil {
				return nil, nil, err
			}
			sum := sha256.Sum256(raw)
			v := &rawVariant{name: f.Name, rel: rel, from: versionString(bp),
				sha: hex.EncodeToString(sum[:]), content: string(raw)}
			open[f.Name] = v
			all[f.Name] = append(all[f.Name], v)
		}
		for name, cur := range open {
			if !seen[name] {
				cur.before = versionString(bp)
				delete(open, name)
			}
		}
	}
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	return all, names, nil
}

func versionString(v internal.Version) string {
	return fmt.Sprintf("%d.%d.%d.%d", v.Major, v.Minor, v.Patch, v.Build)
}

// queryInventory builds the inventory of one query directory expanded for
// mode. label prefixes each file path (the directory's name in the release).
func queryInventory(dir, label, mode, description string) (ModeInventory, error) {
	inv := ModeInventory{Mode: mode, Directory: label, Description: description}
	all, names, err := variants(dir, ".sql")
	if err != nil {
		return inv, err
	}
	tableUse := map[string]map[string]bool{}
	for _, name := range names {
		coll := Collector{Name: strings.TrimSuffix(name, ".sql")}
		for _, rv := range all[name] {
			tier, err := query.ParseTier(rv.content)
			if err != nil {
				return inv, fmt.Errorf("%s/%s: %w", label, rv.rel, err)
			}
			sql := query.Apply(rv.content, query.Vars{Mode: mode})
			code := stripComments(sql)
			v := Variant{
				File:            label + "/" + rv.rel,
				AppliesFrom:     rv.from,
				AppliesBefore:   rv.before,
				SHA256:          rv.sha,
				Tier:            tier,
				NeedsKeeper:     query.NeedsKeeper(rv.content),
				Tables:          nonNil(pkg.ExtractTables(code)),
				OutputColumns:   nil,
				RedactedColumns: collection.SensitiveCollectorFields[name],
				SQL:             strings.TrimSpace(sql),
			}
			v.OutputColumns = projection(code, v.Tables)
			for _, t := range v.Tables {
				if tableUse[t] == nil {
					tableUse[t] = map[string]bool{}
				}
				tableUse[t][coll.Name] = true
			}
			coll.Variants = append(coll.Variants, v)
		}
		inv.Collectors = append(inv.Collectors, coll)
	}
	inv.Tables = tableUses(tableUse)
	return inv, nil
}

func tableUses(m map[string]map[string]bool) []TableUse {
	out := make([]TableUse, 0, len(m))
	for t, cs := range m {
		out = append(out, TableUse{Table: t, Collectors: sortedKeys(cs)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Table < out[j].Table })
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// tablesOf lists the system tables sql reads once {sys.*} is expanded for
// mode, ignoring comments.
func tablesOf(sql, mode string) []string {
	return nonNil(pkg.ExtractTables(stripComments(query.Apply(sql, query.Vars{Mode: mode}))))
}

// inputsDigest is sha256 over "<path>\x00<sha256>\n" for every file below
// roots, in path order — the identity of the manifest's inputs.
func inputsDigest(roots map[string]string) (string, error) {
	var lines []string
	for label, dir := range roots {
		err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || strings.HasPrefix(info.Name(), ".") {
				return nil
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(raw)
			lines = append(lines, label+"/"+filepath.ToSlash(rel)+"\x00"+hex.EncodeToString(sum[:])+"\n")
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// findQuiet is query.FindVersionedFiles with its "Skipping …" notes, which
// it prints to stdout for every file above the version asked for, sent to
// the null device: the manifest asks for every version on purpose. The
// manifest is single-threaded, so swapping os.Stdout is safe here.
func findQuiet(dir string, v internal.Version, ext string) ([]internal.QueryFile, error) {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return query.FindVersionedFiles(dir, v, ext)
	}
	defer null.Close()
	stdout := os.Stdout
	os.Stdout = null
	defer func() { os.Stdout = stdout }()
	return query.FindVersionedFiles(dir, v, ext)
}
