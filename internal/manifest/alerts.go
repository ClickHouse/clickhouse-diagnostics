package manifest

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"clickhouse-diagnostic/internal/alert"
)

// alertInventory lists every alert rule variant in dir. Tables are read
// from the onprem expansion of the query; cloud reads the same tables
// through clusterAllReplicas.
func alertInventory(dir, label string) ([]AlertRule, error) {
	all, names, err := variants(dir, ".yaml")
	if err != nil {
		return nil, err
	}
	var out []AlertRule
	for _, name := range names {
		for _, rv := range all[name] {
			var def alert.Definition
			if err := yaml.Unmarshal([]byte(rv.content), &def); err != nil {
				return nil, fmt.Errorf("%s/%s: %w", label, rv.rel, err)
			}
			r := AlertRule{
				Name:          def.Name,
				Title:         def.Title,
				Severity:      def.Severity,
				File:          label + "/" + rv.rel,
				AppliesFrom:   rv.from,
				AppliesBefore: rv.before,
				SHA256:        rv.sha,
				Modes:         def.Modes,
				Tier:          def.Tier,
				Needs:         def.Needs,
				Check:         def.Check,
				Source:        def.Source,
				Tables:        tablesOf(def.Query, "onprem"),
				Query:         strings.TrimSpace(def.Query),
			}
			if len(r.Modes) == 0 {
				r.Modes = []string{"cloud", "onprem", "gov"}
			}
			if r.Severity == "" {
				r.Severity = alert.SeverityWarning
			}
			if def.Check != "" {
				r.SendsSQL = "only with -output-format native or tsv; with the default jsonl the rule is " +
					"evaluated in Go over the collected files named in source and sends nothing"
			} else {
				r.SendsSQL = "yes: the query runs on the server"
			}
			inv := map[string]bool{}
			for _, q := range def.Investigate {
				for _, t := range tablesOf(q.Query, "onprem") {
					inv[t] = true
				}
			}
			r.InvestigateTables = sortedKeys(inv)
			if len(r.InvestigateTables) == 0 {
				r.InvestigateTables = nil
			}
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out, nil
}
