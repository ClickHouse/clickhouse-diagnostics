package manifest

import (
	"fmt"
	"sort"
	"strings"

	"clickhouse-diagnostic/internal/clustercollect"
	"clickhouse-diagnostic/internal/collection"
	"clickhouse-diagnostic/internal/collectmode"
	"clickhouse-diagnostic/internal/config"
	"clickhouse-diagnostic/internal/keeper"
	"clickhouse-diagnostic/internal/logfiles"
	"clickhouse-diagnostic/internal/query"
	"clickhouse-diagnostic/internal/upload"
	"clickhouse-diagnostic/pkg"
)

// The entries below describe code paths, not files. Every constant the
// collectors export is used directly, so a changed query, path list or
// setting changes the manifest; TestGoTablesCovered fails when Go code
// starts reading a system table no entry here declares.

func scope() []string {
	return []string{
		"Every statement sent to ClickHouse is a read-only SELECT (or EXPLAIN ESTIMATE in -dry-run), " +
			"validated before sending (no ';', no DML/DDL keyword) and sent with readonly=1.",
		"Only tables of the system database are queried; no customer table is ever selected.",
		"Some system tables describe customer data in free text (query text, exception messages, log lines, DDL). " +
			"Those columns are listed per collector with class free_text; gov mode withholds or hashes them.",
		"Configuration files, host facts and server logs are read from the local filesystem of the machine the tool " +
			"runs on, need OS read permission (not grants), and are collected by default only in onprem mode.",
		"The tool makes no network connection other than to the ClickHouse HTTP(S) endpoint and, in onprem/gov, " +
			"the Keeper members' client port. The bundle is written locally and nothing is uploaded, unless an upload token " +
			"from ClickHouse support is given (-upload, or the " + upload.EnvVar + " environment variable): then the finished " +
			".tar.gz, and nothing else, is sent in one HTTPS POST to the Amazon S3 location the token names (an *.amazonaws.com " +
			"endpoint; the token's signed policy fixes the key prefix, size limit and expiry). The local bundle is kept either way.",
	}
}

func connection() Connection {
	pinned := []Setting{}
	for _, s := range pinnedSettings {
		v := s.Value
		if s.Name == "max_execution_time" {
			v += " (-query-timeout, in seconds)"
		}
		pinned = append(pinned, Setting{Name: s.Name, Value: v})
	}
	cond := []ConditionalSetting{
		{"skip_unavailable_shards", "1", "every request: a replica that is down is left out of clusterAllReplicas instead of failing the query"},
	}
	for _, s := range gentleSettings {
		cond = append(cond, ConditionalSetting{s.Name, s.Value,
			"essential collection (-collect essential, or auto on a struggling server); dropped if the server refuses it"})
	}
	return Connection{
		Transport: "HTTP or HTTPS POST of the SQL text to the ClickHouse HTTP interface (no native TCP protocol). " +
			"One host, given by -host; the cluster subcommand reads system.clusters and runs the tool once per host.",
		DefaultPorts:   map[string]string{"http": "8123", "https": "8443"},
		Authentication: "HTTP Basic authentication header when a user name is set; credentials are never put in the URL.",
		CredentialSources: []string{
			"-user / -password flags (a password on the command line is visible to other local users; prefer the next two)",
			clustercollect.PasswordEnvVar + " environment variable",
			"interactive prompt with echo off",
			"upload token (-upload <token> or @file, or " + upload.EnvVar + "): a pre-signed S3 POST, not a ClickHouse credential; " +
				"the cluster subcommand passes it to every run in the environment only",
		},
		TLS: []string{
			"https verifies the server certificate against the system trust store",
			"-ca-cert <pem> adds a CA to the system pool; -insecure disables verification (encrypted, unauthenticated)",
			"with -ca-cert or -insecure the minimum TLS version is 1.2",
		},
		PinnedSettings:      pinned,
		ConditionalSettings: cond,
		Timeouts: []string{
			fmt.Sprintf("server-side max_execution_time %v per query by default (-query-timeout); the HTTP client waits 60 s longer", pkg.DefaultQueryTimeout),
			fmt.Sprintf("essential collection: %v per query", collectmode.EssentialQueryTimeout),
		},
		ImplicitEnvironment: []string{
			"HTTP_PROXY / HTTPS_PROXY / NO_PROXY are honoured (Go's default transport)",
			"SSL_CERT_FILE / SSL_CERT_DIR select the system trust store (Go's crypto/x509)",
		},
	}
}

func grants() []Grant {
	return []Grant{
		{
			Modes:     []string{"cloud", "onprem", "gov"},
			Statement: "GRANT SELECT ON system.* TO sys_read_only",
			Why:       "Every diagnostic query reads a system table. Nothing outside the system database is selected.",
			IfMissing: "Protected system tables fail with Code: 497 (listed in execution_log.txt).",
		},
		{
			Modes:     []string{"cloud", "onprem", "gov"},
			Statement: "GRANT SHOW DATABASES, SHOW TABLES, SHOW COLUMNS ON *.* TO sys_read_only",
			Why: "ClickHouse filters system.databases / tables / columns / parts down to objects the user holds some privilege on. " +
				"SHOW reveals object names and metadata only, never rows. Do not substitute SELECT on the data databases: " +
				"it yields the same bundle but grants read access to customer data.",
			IfMissing: "No error: the bundle silently describes only the system database. The tool warns at startup.",
		},
		{
			Modes:     []string{"cloud"},
			Statement: "GRANT REMOTE ON *.* TO sys_read_only",
			Why: "cloud mode reads per-replica tables through clusterAllReplicas(default, system.<table>). " +
				"Also used by onprem on a SharedMergeTree server to test the fan-out.",
			IfMissing: "Code: 497 … necessary to have the grant REMOTE ON *.*",
		},
		{
			Modes:     []string{"cloud"},
			Statement: "GRANT CREATE TEMPORARY TABLE ON *.* TO sys_read_only",
			Why:       "Distributed execution of clusterAllReplicas needs it. No table is created by the tool's SQL.",
			IfMissing: "Code: 497 … necessary to have the grant CREATE TEMPORARY TABLE ON *.*",
		},
	}
}

func goQueries() []GoQuery {
	gq := func(id, loc, when string, dry bool, sql, purpose string, tables ...string) GoQuery {
		if tables == nil {
			tables = tablesOf(sql, "onprem")
		}
		sort.Strings(tables)
		return GoQuery{ID: id, Location: loc, When: when, DryRun: dry, Tables: tables, SQL: strings.TrimSpace(sql), Purpose: purpose}
	}
	return []GoQuery{
		gq("server_version", "cmd/main.go", "every run", true,
			"SELECT version()", "pick the query variants for the server version", []string{}...),
		gq("database_visibility", "cmd/main.go", "every run except -dry-run", false,
			"SELECT count() FROM system.databases WHERE name NOT IN ('system','INFORMATION_SCHEMA','information_schema')",
			"warn when the SHOW grants are missing"),
		gq("cloud_mode_probe", "cmd/main.go", "onprem, except -dry-run", false,
			"SELECT value FROM system.settings WHERE name = 'cloud_mode'",
			"detect a self-hosted SharedMergeTree cluster"),
		gq("fanout_probe", "cmd/main.go", "onprem on a SharedMergeTree server (cloud_mode = 1), unless -single-node", false,
			"SELECT count() FROM clusterAllReplicas(default, system.one)",
			"check clusterAllReplicas works before switching to cloud collection"),
		gq("node_identity", "cmd/node_identity.go", "every run except -dry-run", false,
			"SELECT hostName(), FQDN(), toString(uptime()) FORMAT TSV",
			"label the bundle with the node that answered (on a fresh connection)", []string{}...),
		gq("ping", "cmd/collect_mode.go, internal/collectmode/probe.go", "load probe and each essential setting, except -dry-run", false,
			"SELECT 1", "measure responsiveness; check a setting is accepted", []string{}...),
		gq("load_probe", "internal/collectmode/probe.go", "-collect auto (default), except -dry-run", false,
			collectmode.ProbeQuery, "decide whether to run an essential (light) collection"),
		gq("load_limits", "internal/collectmode/probe.go", "-collect auto, 23.3 and newer", false,
			collectmode.LimitsQuery, "limits the load ratios are measured against"),
		gq("detached_signal_tables", "internal/query/detached_scope.go", "large SharedMergeTree server, unless -collect full", false,
			query.SignalTablesQuery("onprem"),
			"limit the detached_parts scan to tables named in recent broken-part log lines (cloud: through clusterAllReplicas)"),
		gq("lag_signal_replicas", "internal/query/lag_scope.go", "onprem and cloud, except -dry-run", false,
			query.LagSignalQueries("onprem")[0].SQL,
			"choose up to 20 tables with replication trouble for the lag collectors: tables lagging now (cloud: through clusterAllReplicas)"),
		gq("lag_signal_text_log", "internal/query/lag_scope.go", "onprem and cloud, except -dry-run", false,
			query.LagSignalQueries("onprem")[1].SQL,
			"… tables whose fetch, part-update or Keeper loggers warned in the window"),
		gq("lag_signal_part_log", "internal/query/lag_scope.go", "onprem and cloud, except -dry-run", false,
			query.LagSignalQueries("onprem")[2].SQL,
			"… tables with failed part downloads in the window"),
		gq("keeper_targets", "internal/keeper/fourletter.go", "-keeper-mntr on (default in onprem and gov), 23.8 and newer", true,
			keeper.TargetsQuery, "list the Keeper members to send four-letter words to"),
		gq("query_analysis_preflight", "internal/query/analysis.go", "-query-id or -normalized-query-hash (not gov)", true,
			"SELECT … FROM {sys.query_log} WHERE query_id = … / normalized_query_hash = …",
			"resolve the focus query's hash, event time and slowest query_id", "system.query_log"),
		gq("text_log_slice", "internal/query/textlog.go", "-collect-text-log with -from and -to (not gov)", false,
			"SELECT event_time_microseconds AS ts, hostName() AS hostname, level, thread_id, logger_name, message, "+
				"[message_format_string,] source_file, source_line, query_id FROM {sys.text_log} "+
				"WHERE event_time BETWEEN <from> AND <to> [AND level <= <level>] ORDER BY event_time_microseconds LIMIT <text-log-limit>",
			"server log lines for a time window; message is free text", "system.text_log"),
		gq("gov_name_mapping", "internal/gov_mapping.go", "gov, except -dry-run", false,
			"SELECT database, name AS table, hex(SHA256(concat(database, '<salt>'))) AS database_hash, "+
				"hex(SHA256(concat(name, '<salt>'))) AS table_hash FROM system.tables "+
				"WHERE database NOT IN ('system','information_schema','INFORMATION_SCHEMA') ORDER BY database, name FORMAT TSV",
			"write the hash → name mapping CSV that stays with the customer, outside the archive"),
		gq("alert_table_presence", "internal/alert/alert.go", "cloud, when a live alert rule fails with UNKNOWN_TABLE", false,
			"SELECT count() AS c FROM clusterAllReplicas(default, system.tables) WHERE <database and name of the missing table>",
			"tell a missing table apart from a typo"),
		gq("cluster_discovery", "internal/clustercollect/collect.go", "cluster subcommand", false,
			clustercollect.DiscoveryQuery, "list the hosts to collect from"),
		gq("dashboard_live", "internal/dashboard/generator.go, internal/dashboard/schema_graph.go",
			"only with -output-format native or tsv (the default jsonl builds the dashboard from the collected files); never in gov", false,
			"about 60 SELECTs built per panel, each probing the schema first (system.columns, system.tables, system.functions)",
			"render dashboard.html and schema_graph.html directly from the server",
			DashboardLiveTables...),
		gq("dry_run_estimate", "pkg/clickhouse.go", "-dry-run, once per SELECT", true,
			"EXPLAIN ESTIMATE <query>", "report rows/parts/marks a query would read, reading no data", []string{}...),
	}
}

// DashboardLiveTables are the system tables the dashboard and schema graph
// query when they are built from the server rather than the bundle.
var DashboardLiveTables = []string{
	"system.asynchronous_insert_log", "system.clusters", "system.columns", "system.crash_log",
	"system.data_skipping_indices", "system.detached_parts", "system.dictionaries", "system.disks", "system.distribution_queue",
	"system.error_log", "system.errors", "system.functions", "system.metric_log", "system.mutations",
	"system.part_log", "system.parts", "system.query_log", "system.replicas", "system.replication_queue",
	"system.server_settings", "system.settings", "system.tables", "system.text_log", "system.view_refreshes",
	"system.zookeeper_connection",
}

func filesystem() []FileAccess {
	var out []FileAccess
	add := func(f FileAccess) { out = append(out, f) }

	add(FileAccess{Area: "tool data", Path: "./queries.cloud/, ./queries.onprem/, ./queries.gov/, ./queries.query_analysis/ (-analysis-dir), ./alerts/ (-alerts-dir)",
		Access: "read", Purpose: "the shipped SQL and alert rules", When: "every run (relative to the working directory)"})

	cfgWhen := "onprem by default; cloud only with -config-dir; never in gov; off with -skip-config or -dry-run"
	exts := strings.Join(configExtensions, " ")
	add(FileAccess{Area: "configuration", Path: config.DefaultConfigDir + " (-config-dir)", Access: "list, read",
		Purpose: "server configuration: top-level files and the *.d/ override directories (config.d, users.d, conf.d, …); other subdirectories are skipped",
		When:    cfgWhen, Limits: "only files ending in " + exts + "; TLS keys, certificates and dhparam are never read",
		Redaction: "XML and YAML are parsed and every value under a sensitive name is replaced with REMOVED, then the credential " +
			"heuristics run over the text; a file that fails to parse is skipped. Files that are neither XML nor YAML " +
			"(e.g. key=value .conf) are copied unchanged. Symlinked files are followed."})
	add(FileAccess{Area: "configuration", Path: "<path>/preprocessed_configs/ (<path> from system.server_settings or config.xml, default " + config.DefaultDataPath + ")",
		Access: "list, read", Purpose: "the merged configuration the server actually runs; also used to discover log directories and Keeper members",
		When: cfgWhen, Limits: "same extension filter", Redaction: "same as the configuration directory"})

	hiWhen := "onprem by default (-host-info auto); cloud only with -host-info on (describes the machine the tool runs on); never in gov or -dry-run"
	for _, p := range hostReadPaths {
		add(FileAccess{Area: "host facts", Path: p.Path, Access: p.Access, Purpose: p.Purpose, When: hiWhen})
	}
	out[len(out)-1].Limits = "mounts of type " + strings.Join(hostPseudoFS, ", ") + " and fuse.* are skipped"
	for i := range out {
		if out[i].Path == "/proc/<pid>/cmdline" {
			out[i].Limits = fmt.Sprintf("top %d processes by RSS are kept; command lines cut to %d bytes", hostMaxProcesses, hostMaxCmdlineBytes)
			out[i].Redaction = "ClickHouse arguments matching " + hostSecretArg + " have their value replaced with [redacted]"
		}
	}

	logWhen := "onprem by default (-logs auto); cloud only with -logs on; never in gov or -dry-run"
	add(FileAccess{Area: "server logs", Path: "-logs-dir, else the directories of <log>/<errorlog> in the server configuration, plus " + logfiles.DefaultLogDir,
		Access: "list, read", Purpose: "ClickHouse server and error logs", When: logWhen,
		Limits: fmt.Sprintf("non-recursive; regular files only, opened without following symlinks; *%s always, *%s only with -logs-include-archives; "+
			"each file tail-truncated to -logs-max-mb (default %d MiB); no time window and no total cap",
			strings.Join(logSuffixes, ", *"), strings.Join(archiveSuffixes, ", *"), logDefaultMaxMB),
		Redaction: "none: log lines are copied as written by the server"})

	add(FileAccess{Area: "TLS", Path: "-ca-cert <file>", Access: "read", Purpose: "extra CA certificate", When: "only when given"})
	add(FileAccess{Area: "TLS", Path: "system trust store", Access: "read", Purpose: "verify the server certificate", When: "https"})
	return out
}

func network() []NetworkAccess {
	return []NetworkAccess{
		{Destination: "ClickHouse server (-host)", Protocol: "HTTP or HTTPS", Port: "-port (default 8123 / 8443)", Initiator: "tool",
			When: "every run", Sends: "read-only SELECT statements; the user name and password (Basic auth)"},
		{Destination: "every Keeper member from system.zookeeper_connection and the <zookeeper> section of the server configuration",
			Protocol: "plain TCP, one connection per command (3 s dial, 10 s read)", Port: "the member's client port (default " + keeper.DefaultPort + ")",
			Initiator: "tool", When: "-keeper-mntr on: default in onprem and gov, off in cloud; -dry-run lists the members and contacts none",
			Sends: "the four-letter words " + strings.Join(keeper.Commands, ", ") + " (read-only). Never sent: " + strings.Join(keeperNeverSent, ", ")},
		{Destination: "each host listed in system.clusters", Protocol: "HTTP or HTTPS", Port: "-port", Initiator: "tool (cluster subcommand)",
			When: "cluster -collect-from here", Sends: "the same SELECTs as a normal run, from this machine"},
		{Destination: "https://cdn.jsdelivr.net (Chart.js 4.4.3)", Protocol: "HTTPS", Port: "443",
			Initiator: "the browser that opens dashboard.html, not the tool", When: "unless -airgap, which embeds Chart.js instead",
			Sends: "an ordinary script request; no bundle content"},
	}
}

func envVars() []EnvVar {
	return []EnvVar{
		{Name: clustercollect.PasswordEnvVar, Explicit: true, Purpose: "ClickHouse password when -password is not given (required by the cluster subcommand)"},
		{Name: "HTTP_PROXY, HTTPS_PROXY, NO_PROXY", Purpose: "proxy for the ClickHouse connection (Go default transport)"},
		{Name: "SSL_CERT_FILE, SSL_CERT_DIR", Purpose: "system trust store location"},
		{Name: "TMPDIR", Purpose: "-dry-run's scratch directory, removed afterwards"},
	}
}

func processes() []ProcessAccess {
	return []ProcessAccess{
		{Command: "the clickhouse-diagnostic binary itself, once per host, sequentially",
			When: "cluster subcommand with -collect-from here; each-node only prints the commands",
			Environment: "inherits the full environment, including " + clustercollect.PasswordEnvVar +
				"; remote hosts get -host-info off -logs off -skip-config"},
		{Command: "none other", When: "the tool runs no shell command and no external program", Environment: ""},
	}
}

func outputs() []Output {
	run := "<output-dir>/clickhouse_diagnostic_<YYYYMMDD_HHMMSS>/"
	return []Output{
		{Path: run, Mode: "0750", InArchive: true, Contents: "the run directory", When: "every run except -dry-run"},
		{Path: run + "<collector>_<ts>.jsonl|.native|.tsv", Mode: "0600", InArchive: true, Contents: "one file per collector query: its output columns", When: "every run"},
		{Path: run + "query_analysis/", Mode: "0600", InArchive: true, Contents: "focus-query analysis results, including query text", When: "-query-id / -normalized-query-hash"},
		{Path: run + "text_log_<ts>.*", Mode: "0600", InArchive: true, Contents: "system.text_log slice", When: "-collect-text-log"},
		{Path: run + "configuration/ (+ preprocessed/, merge_report.txt)", Mode: "0600", InArchive: true, Contents: "sanitised configuration files", When: "configuration collected"},
		{Path: run + "host_info.json", Mode: "0600", InArchive: true, Contents: "OS, CPU, memory, disks, top processes, kernel tunables, cgroup limits", When: "host facts collected"},
		{Path: run + "logs/", Mode: "0600", InArchive: true, Contents: "copied server logs", When: "logs collected"},
		{Path: run + "keeper/<member>_<port>.txt", Mode: "0600", InArchive: true, Contents: "Keeper four-letter-word replies (gov: hashed member, addresses and paths removed)", When: "-keeper-mntr"},
		{Path: run + "alerts_summary.json", Mode: "0600", InArchive: true, Contents: "rule outcomes and instance counts, never matched rows", When: "alerts ran and no dashboard was written (always in gov)"},
		{Path: run + "dashboard.html, schema_graph.html", Mode: "0640", InArchive: true, Contents: "self-contained HTML views of the collected data (schema graph includes DDL)", When: "not gov, not -skip-dashboard"},
		{Path: run + "execution_log.txt", Mode: "0600", InArchive: true, Contents: "per-collector status, timing and server error messages", When: "every run"},
		{Path: run + "skills/clickhouse-diagnostic/, AGENTS.md", Mode: "0644", InArchive: true, Contents: "the reading guide for the bundle: the clickhouse-diagnostic skill as shipped with the binary (markdown references and one standard-library Python script) and a pointer to it; nothing collected from the server", When: "every run except -skip-skill"},
		{Path: "<output-dir>/clickhouse_diagnostic_<ts>.tar.gz", Mode: "0600", InArchive: false, Contents: "the bundle to send; with an upload token, also uploaded as <token prefix>/clickhouse_diagnostic_<ts>_<6 hex>.tar.gz", When: "unless -skip-archive or -dry-run"},
		{Path: "<output-dir>/clickhouse_diagnostic_<ts>_gov_name_mapping.csv", Mode: "0600", InArchive: false,
			Contents: "database/table name → hash mapping; stays with the customer", When: "gov"},
		{Path: "cluster_bundles_<ts>/s<N>r<M>_<host>/run.log, summary.txt", Mode: "0600 / 0644", InArchive: false, Contents: "per-host run logs of the cluster subcommand", When: "cluster subcommand"},
	}
}

func redaction() Redaction {
	cols := map[string][]string{}
	for k, v := range collection.SensitiveCollectorFields {
		cols[strings.TrimSuffix(k, ".sql")] = v
	}
	return Redaction{
		ConfigSensitiveNames:     configSensitiveNames,
		ConfigSensitiveFragments: configSensitiveFragments,
		CredentialPatterns:       credentialPatternNames,
		SQLCredentialFunctions:   sqlCredentialFunctions,
		CollectorColumns:         cols,
		ProcessArgPattern:        hostSecretArg,
		Gov: []string{
			"database, table, user and host names are written as hex(SHA256(concat(name, salt))); the salt never leaves the machine",
			"DDL, paths, query text and exception text columns are not selected",
			"configuration files, host facts, server logs, the dashboard, query analysis and -collect-text-log are refused",
			"Keeper replies: member host hashed, ip:port lines dropped, paths and non-plain conf values removed",
			"alerts write counts only (alerts_summary.json)",
		},
		Notes: []string{
			"the SQL credential masking of collector columns applies to jsonl output only; native and tsv results " +
				"are written as the server returned them, with a warning",
			"outside gov, query_log query and exception text (cut to 500 characters), text_log messages and query-analysis results " +
				"are not redacted",
		},
	}
}

func gating() []Gate {
	return []Gate{
		{"system-table queries", "yes, through clusterAllReplicas for per-replica tables", "yes", "yes, identifiers hashed", "-collect auto|essential|full, -time-budget, -from/-to"},
		{"alert rules", "evaluated over collected files", "same", "same; counts only", "-skip-alerts, -alerts-dir"},
		{"configuration files", "only with -config-dir", "yes", "never", "-config-dir, -skip-config"},
		{"host facts", "only with -host-info on", "yes", "never", "-host-info auto|on|off"},
		{"server logs", "only with -logs on", "yes", "never", "-logs auto|on|off, -logs-dir, -logs-max-mb, -logs-include-archives"},
		{"Keeper four-letter words", "only with -keeper-mntr on", "yes", "yes, member hashed", "-keeper-mntr auto|on|off"},
		{"query analysis", "on request", "on request", "refused", "-query-id, -normalized-query-hash, -from, -to"},
		{"text_log slice", "on request", "on request", "refused", "-collect-text-log, -text-log-level, -text-log-limit"},
		{"dashboard", "yes", "yes", "never", "-skip-dashboard, -airgap"},
		{"archive", "yes", "yes", "yes, mapping CSV kept outside", "-skip-archive"},
		{"-dry-run", "prints every SELECT and its EXPLAIN ESTIMATE; writes nothing", "same", "same", "-dry-run"},
	}
}

func caveats() []string {
	return []string{
		"Output columns and their classes are derived from the SQL by a scanner, not a SQL parser: they are a review aid. " +
			"The sql field of each variant is authoritative.",
		"Columns are classified conservatively: free_text where a value can quote customer SQL, DDL, log or error text; " +
			"identifier where it names a database, table, user, host or path.",
		"Variants are listed for every supported server version (22.8 and newer); a run loads exactly one variant per collector, " +
			"chosen by the server's version. Run -dry-run against the server for the exact list.",
		"The dashboard's live queries (non-jsonl output only) are summarised as one entry; they read the tables listed there.",
	}
}
