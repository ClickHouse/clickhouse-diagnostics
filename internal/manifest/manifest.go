package manifest

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Options locate the shipped query and alert trees.
type Options struct {
	// Root holds queries.cloud/, queries.onprem/ and queries.gov/.
	Root        string
	AlertsDir   string
	AnalysisDir string
	// Flags is the main command's flag set, listed in the manifest. Nil
	// leaves the list empty.
	Flags *flag.FlagSet
}

var modeDescriptions = map[string]string{
	"onprem": "Self-managed server: reads the node the tool connects to.",
	"cloud":  "ClickHouse Cloud or self-hosted SharedMergeTree: per-replica tables are read through clusterAllReplicas(default, …).",
	"gov":    "Self-managed server with identifiers hashed: database, table, user and host names are salted SHA-256; DDL, paths, query and exception text are not selected.",
}

// Modes are the collection modes, in the order the manifest lists them.
var Modes = []string{"onprem", "cloud", "gov"}

// Build assembles the manifest from the trees in opts. It reads only local
// files and opens no connection.
func Build(opts Options) (*Manifest, error) {
	m := &Manifest{
		SchemaVersion: SchemaVersion,
		Tool:          "clickhouse-diagnostic",
		Scope:         scope(),
		Connection:    connection(),
		Grants:        grants(),
		GoQueries:     goQueries(),
		Filesystem:    filesystem(),
		Network:       network(),
		EnvVars:       envVars(),
		Processes:     processes(),
		Outputs:       outputs(),
		Redaction:     redaction(),
		Gating:        gating(),
		Caveats:       caveats(),
		Flags:         []Flag{},
	}
	roots := map[string]string{}
	for _, mode := range Modes {
		label := "queries." + mode
		dir := filepath.Join(opts.Root, label)
		inv, err := queryInventory(dir, label, mode, modeDescriptions[mode])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", label, err)
		}
		m.Modes = append(m.Modes, inv)
		roots[label] = dir
	}
	analysisLabel := filepath.Base(filepath.Clean(opts.AnalysisDir))
	for _, mode := range []string{"onprem", "cloud"} {
		inv, err := queryInventory(opts.AnalysisDir, analysisLabel, mode,
			"Focused bundle for one query, only with -query-id or -normalized-query-hash; refused in gov.")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", analysisLabel, err)
		}
		m.QueryAnalysis = append(m.QueryAnalysis, inv)
	}
	roots[analysisLabel] = opts.AnalysisDir
	alertsLabel := filepath.Base(filepath.Clean(opts.AlertsDir))
	alerts, err := alertInventory(opts.AlertsDir, alertsLabel)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", alertsLabel, err)
	}
	m.Alerts = alerts
	roots[alertsLabel] = opts.AlertsDir

	if m.InputsSHA256, err = inputsDigest(roots); err != nil {
		return nil, err
	}
	if opts.Flags != nil {
		opts.Flags.VisitAll(func(f *flag.Flag) {
			m.Flags = append(m.Flags, Flag{Name: "-" + f.Name, Default: f.DefValue, Usage: f.Usage})
		})
		sort.Slice(m.Flags, func(i, j int) bool { return m.Flags[i].Name < m.Flags[j].Name })
	}
	return m, nil
}

// JSON renders the exhaustive record.
func (m *Manifest) JSON() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Files are the names Write produces.
const (
	MarkdownFile = "security-manifest.md"
	JSONFile     = "security-manifest.json"
)

// Write renders both files into dir.
func (m *Manifest) Write(dir string) (mdPath, jsonPath string, err error) {
	js, err := m.JSON()
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", "", err
	}
	mdPath = filepath.Join(dir, MarkdownFile)
	jsonPath = filepath.Join(dir, JSONFile)
	if err := os.WriteFile(mdPath, []byte(m.Markdown()), 0644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(jsonPath, js, 0644); err != nil {
		return "", "", err
	}
	return mdPath, jsonPath, nil
}

// Main runs `clickhouse-diagnostic manifest`. mainFlags is the main
// command's flag set, listed in the manifest.
func Main(argv []string, mainFlags *flag.FlagSet, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manifest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: clickhouse-diagnostic manifest [flags]\n\n"+
			"Write security-manifest.md (summary for review) and security-manifest.json (every query, table,\n"+
			"column, path and connection) describing what the tool reads, sends and writes. Offline: no\n"+
			"ClickHouse connection is made. Run from the release folder (it reads queries.* and alerts/).\n\nFlags:")
		fs.PrintDefaults()
	}
	outDir := fs.String("out-dir", ".", "directory to write the two files to")
	root := fs.String("queries-root", ".", "directory holding queries.cloud/, queries.onprem/ and queries.gov/")
	alertsDir := fs.String("alerts-dir", "./alerts", "directory containing alert YAML rule files")
	analysisDir := fs.String("analysis-dir", "./queries.query_analysis", "directory containing query-analysis SQL files")
	if err := fs.Parse(argv); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "manifest: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	m, err := Build(Options{Root: *root, AlertsDir: *alertsDir, AnalysisDir: *analysisDir, Flags: mainFlags})
	if err != nil {
		fmt.Fprintf(stderr, "manifest: %v\n", err)
		return 1
	}
	md, js, err := m.Write(*outDir)
	if err != nil {
		fmt.Fprintf(stderr, "manifest: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Wrote %s\nWrote %s\n%s\n", md, js, m.summaryLine())
	return 0
}

func (m *Manifest) summaryLine() string {
	var parts []string
	for _, inv := range m.Modes {
		n := 0
		for _, c := range inv.Collectors {
			n += len(c.Variants)
		}
		parts = append(parts, fmt.Sprintf("%s: %d collectors (%d variants), %d system tables", inv.Mode, len(inv.Collectors), n, len(inv.Tables)))
	}
	return strings.Join(parts, "; ")
}
