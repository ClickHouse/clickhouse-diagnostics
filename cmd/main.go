package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"clickhouse-diagnostic/internal"
	"clickhouse-diagnostic/internal/alert"
	"clickhouse-diagnostic/internal/bundle"
	"clickhouse-diagnostic/internal/clustercollect"
	"clickhouse-diagnostic/internal/collectmode"
	"clickhouse-diagnostic/internal/config"
	"clickhouse-diagnostic/internal/dashboard"
	"clickhouse-diagnostic/internal/hostinfo"
	"clickhouse-diagnostic/internal/keeper"
	"clickhouse-diagnostic/internal/logfiles"
	"clickhouse-diagnostic/internal/manifest"
	"clickhouse-diagnostic/internal/query"
	"clickhouse-diagnostic/internal/runlog"
	"clickhouse-diagnostic/internal/skillbundle"
	"clickhouse-diagnostic/internal/upload"
	"clickhouse-diagnostic/internal/version"
	"clickhouse-diagnostic/pkg"

	"golang.org/x/term"
)

func main() {
	// `clickhouse-diagnostic cluster …` runs this binary once per host of a
	// self-managed cluster; it never reaches the flags below.
	if len(os.Args) > 1 && os.Args[1] == "cluster" {
		os.Exit(clustercollect.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}

	// Define command line flags
	hostFlag := flag.String("host", "", "ClickHouse Host")
	portFlag := flag.String("port", "", "ClickHouse Port")
	userFlag := flag.String("user", "", "Username")
	passwordFlag := flag.String("password", "", "Password (not recommended for security reasons)")
	protocolFlag := flag.String("protocol", "", "Protocol (http or https)")
	caCertFlag := flag.String("ca-cert", "", "PEM file of the CA that signed the server's certificate (self-signed or internal CA), trusted in addition to the system roots; https only")
	insecureFlag := flag.Bool("insecure", false, "Do not verify the server's TLS certificate (encrypted, but the server is not authenticated); https only — prefer -ca-cert")
	modeFlag := flag.String("mode", "onprem", "Query mode (cloud, onprem, gov)")
	outputDirFlag := flag.String("output-dir", "./clickhouse_results", "Directory for results output")
	configDirFlag := flag.String("config-dir", "", "ClickHouse configuration directory to collect: config.xml, users.xml and their *.d/ overrides (default: /etc/clickhouse-server/). The merged configuration the server runs is collected from <path>/preprocessed_configs/ as well")
	skipConfigFlag := flag.Bool("skip-config", false, "Skip collecting configuration files")
	skipArchiveFlag := flag.Bool("skip-archive", false, "Skip creating archive of results and configuration")
	skipDashboardFlag := flag.Bool("skip-dashboard", false, "Skip generating HTML dashboard")
	skipSkillFlag := flag.Bool("skip-skill", false, "Do not write the reading guide into the bundle (skills/clickhouse-diagnostic/ and AGENTS.md: the skill an assistant follows to analyse it, reference text and one Python script, nothing collected from the server)")
	airgapFlag := flag.Bool("airgap", false, "Embed Chart.js in dashboard.html so it opens with no network access (see airgap/README.md)")
	skipAlertsFlag := flag.Bool("skip-alerts", false, "Skip evaluating alert rules")
	singleNodeFlag := flag.Bool("single-node", false, "On a SharedMergeTree cluster (cloud_mode = 1), keep -mode onprem collecting THIS node only instead of switching to cloud collection over clusterAllReplicas(default, ...)")
	alertsDirFlag := flag.String("alerts-dir", "./alerts", "Directory containing alert YAML rule files")
	saltFlag := flag.String("salt", "", "Gov-mode hashing salt (8–64 alphanumeric chars; prompts interactively if empty)")
	queryIDFlag := flag.String("query-id", "", "Run query analysis focused on this query_id (UUID)")
	normalizedHashFlag := flag.String("normalized-query-hash", "", "Run query analysis focused on this normalized_query_hash (uint64)")
	tablesFlag := flag.String("tables", "", "Comma-separated database.table list the replication-lag collectors always include "+
		"(onprem and cloud; tables with lag, Keeper or fetch trouble in the window are added automatically, up to 20 in total)")
	fromFlag := flag.String("from", "", "Start of the collection window (RFC3339 or YYYY-MM-DD). "+
		"Overrides the per-query default look-back (7 days for most log tables, 1 day for text_log). "+
		"Also sets the query-analysis window")
	toFlag := flag.String("to", "", "End of the collection window (RFC3339 or YYYY-MM-DD; default: now). "+
		"Also sets the query-analysis window")
	analysisDirFlag := flag.String("analysis-dir", "./queries.query_analysis", "Directory containing query-analysis SQL files")
	hostInfoFlag := flag.String("host-info", "auto", "Collect host OS/kernel/CPU/memory/disk/process facts: auto|on|off. "+
		"auto = on for onprem, off for cloud (the tool would profile the machine it runs on, not the managed server) "+
		"and off for gov (never collected — hostnames and command lines cannot be hashed)")
	logsFlag := flag.String("logs", "auto", "Collect ClickHouse server log files from disk: auto|on|off. "+
		"auto = on for onprem, off for cloud (logs live on the managed nodes, not locally) and off for gov")
	logsDirFlag := flag.String("logs-dir", "", "Directory holding ClickHouse server logs. Default: discovered from the server configuration's <log>/<errorlog>, falling back to /var/log/clickhouse-server")
	logsMaxMBFlag := flag.Int("logs-max-mb", 50, "Per-file size cap for collected logs, in MiB. Larger files are tail-truncated (the recent end is kept)")
	logsArchivesFlag := flag.Bool("logs-include-archives", false, "Also collect rotated log archives (*.gz, *.zst). Off by default — they are often larger than the rest of the bundle combined")
	keeperMntrFlag := flag.String("keeper-mntr", "auto", "Ask every Keeper member in system.zookeeper_connection for ruok / isro / lgif / srvr / mntr / conf / dirs "+
		"(leader or follower, Raft log position, snapshot size and settings, outstanding requests, latency, version) and write keeper/<host>_<port>.txt: auto|on|off. "+
		"auto = on for onprem and gov (the tool runs beside the cluster; gov hashes the host), off for cloud (a managed service's Keeper is not reachable)")
	collectTextLogFlag := flag.Bool("collect-text-log", false, "Collect a time-bounded slice of system.text_log. Requires --from and --to; not available in gov mode")
	textLogLevelFlag := flag.String("text-log-level", "", "Minimum severity for --collect-text-log (Fatal|Critical|Error|Warning|Notice|Information|Debug|Trace). Default: all levels")
	textLogLimitFlag := flag.Int("text-log-limit", 0, fmt.Sprintf("Row cap for --collect-text-log (default %d)", query.DefaultTextLogRowLimit))
	outputFormatFlag := flag.String("output-format", query.DefaultOutputFormat.Name,
		fmt.Sprintf("Serialisation format for query results: %s. jsonl is one self-describing "+
			"JSON object per line (grep- and jq-able); native is the ClickHouse binary format; "+
			"tsv carries names and types in its first two lines. 64-bit integers are exact in "+
			"all three", query.OutputFormatNames()))
	queryTimeoutFlag := flag.Duration("query-timeout", pkg.DefaultQueryTimeout,
		"Server-side limit for each collected query (max_execution_time). The HTTP client waits 60s longer, "+
			"so a slow query fails with a clean Code: 159 in the customer's query_log instead of a silent "+
			"client disconnect that leaves the server still executing. 0 disables both limits.")
	collectFlag := flag.String("collect", "auto", "How much to collect: auto (default) probes the server's load first and collects only the essential, cheap tables — with 1-day windows, a 30 s per-query timeout and gentle query settings — when it is struggling (slow to answer, near max_concurrent_queries or its memory limit, high load, read-only replicas), and switches to essential mid-run if queries start timing out; essential forces that; full always collects everything")
	timeBudgetFlag := flag.Duration("time-budget", 0, "Overall limit for the collectors; whatever has not run by then is skipped and listed in execution_log.txt. Default: none for a full collection, 3m for an essential one")
	uploadFlag := flag.String("upload", "", "Upload the bundle archive to the S3 location in this upload token from ClickHouse support, "+
		"or @file to read the token from a file; "+upload.EnvVar+" is read when the flag is not given. "+
		"Off unless a token is given: nothing else is ever uploaded.")
	dryRunFlag := flag.Bool("dry-run", false, "List every query the tool would execute (with the system tables each touches and an EXPLAIN ESTIMATE per SELECT) and exit. Does NOT write results or create an archive. EXPLAIN ESTIMATE is a read-only metadata query — it reports the rows/marks/parts the SELECT WOULD scan without reading any data.")

	// `clickhouse-diagnostic manifest` writes the offline security manifest
	// (internal/manifest); it lists the flags defined above.
	if len(os.Args) > 1 && os.Args[1] == "manifest" {
		os.Exit(manifest.Main(os.Args[2:], flag.CommandLine, os.Stdout, os.Stderr))
	}

	// Parse command line flags
	flag.Parse()

	// -mode defaults to onprem, so its VALUE cannot say whether the operator
	// chose onprem or simply said nothing. flag.Visit reports only the flags
	// actually present on the command line, which is the distinction
	// resolveMode needs to fail loudly on a typo while still defaulting.
	// -password is recorded the same way: an explicit -password "" prompted
	// before CLICKHOUSE_PASSWORD was read, and still must.
	modeExplicit, passwordExplicit, timeoutExplicit := false, false, false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "mode":
			modeExplicit = true
		case "password":
			passwordExplicit = true
		case "query-timeout":
			timeoutExplicit = true
		}
	})
	collectRequested, err := collectmode.Parse(*collectFlag)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}
	if *timeBudgetFlag < 0 {
		fmt.Println("Error: -time-budget cannot be negative")
		os.Exit(1)
	}

	// Initialize variables with defaults
	var (
		host           = *hostFlag
		port           = *portFlag
		username       = *userFlag
		password       = *passwordFlag
		protocol       = *protocolFlag
		mode           = *modeFlag
		outputDir      = *outputDirFlag
		configDir      = *configDirFlag
		skipConfig     = *skipConfigFlag
		skipArchive    = *skipArchiveFlag
		dryRun         = *dryRunFlag
		skipDashboard  = *skipDashboardFlag
		skipAlerts     = *skipAlertsFlag
		singleNode     = *singleNodeFlag
		alertsDir      = *alertsDirFlag
		govSalt        = *saltFlag
		queryID        = *queryIDFlag
		normalizedHash = *normalizedHashFlag
		fromStr        = *fromFlag
		toStr          = *toFlag
		analysisDir    = *analysisDirFlag
		hostInfoMode   = *hostInfoFlag
		logsMode       = *logsFlag
		logsDir        = *logsDirFlag
		logsMaxMB      = *logsMaxMBFlag
		logsArchives   = *logsArchivesFlag
		keeperMntrMode = *keeperMntrFlag
		collectTextLog = *collectTextLogFlag
		textLogLevel   = *textLogLevelFlag
		textLogLimit   = *textLogLimitFlag
	)
	// --from / --to narrow the collection window of every query that
	// declares one. Parsed before anything blocking (the password prompt,
	// the connection) so a malformed or inverted window fails immediately.
	//
	// Parsed separately from analysisOpts: analysis substitutes its own
	// event-time-centred defaults when the flags are absent, whereas the
	// collection queries fall back to the per-query defaults they declare.
	collectFrom, err := query.ParseTimeFlag(fromStr)
	if err != nil {
		fmt.Printf("Error: invalid --from: %v\n", err)
		return
	}
	collectTo, err := query.ParseTimeFlag(toStr)
	if err != nil {
		fmt.Printf("Error: invalid --to: %v\n", err)
		return
	}
	if !collectFrom.IsZero() && !collectTo.IsZero() && collectTo.Before(collectFrom) {
		fmt.Println("Error: --to is earlier than --from")
		return
	}
	// A -to left over from an earlier incident silently truncates every log
	// table at that instant while system.errors, system.parts and the other
	// point-in-time tables still describe now — so the bundle looks complete
	// and the recent hours are simply absent. One real case ran -to 2026-09-16
	// on the 24th and lost the two session losses that had happened since.
	if !collectTo.IsZero() {
		if lag := time.Since(collectTo); lag > 2*time.Hour {
			fmt.Printf("Warning: -to is %.0f hours in the past, so query_log, part_log, metric_log and "+
				"text_log all stop there. Anything after that is missing from the bundle rather than "+
				"healthy — widen -to if the problem is still live.\n", lag.Hours())
		}
	}

	outputFormat, err := query.ParseOutputFormat(*outputFormatFlag)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	// The upload token is checked before anything is collected: an expired
	// or mistyped one fails now, not after a long run.
	uploadTok, uploadSrc, err := prepareUpload(*uploadFlag, skipArchive, dryRun, os.Getenv, time.Now())
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}
	if uploadTok != nil {
		verb := "will be uploaded"
		if dryRun {
			verb = "would be uploaded (dry run: nothing is sent)"
		}
		fmt.Printf("Upload: the bundle archive %s to %s (token from %s, valid until %s)\n",
			verb, uploadTok.Destination(), uploadSrc, uploadTok.Expires.UTC().Format("2006-01-02 15:04 UTC"))
	}

	// --dry-run is read-only by definition — silence the side effects
	// that would write empty/garbage artefacts to disk.
	if dryRun {
		skipConfig = true
		skipArchive = true
	}

	// Get user input for missing parameters
	if err := getUserInput(&protocol, &host, &port, &username, &password, &mode, &configDir, skipConfig, modeExplicit, passwordExplicit); err != nil {
		// Exit NON-ZERO. A rejected mode that exits 0 is barely better than the
		// silent onprem fallback it replaces: the scripted collections this
		// protects check $?, not stdout. Nothing is deferred this early.
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}

	// Gov never collects configuration files: they embed raw hostnames —
	// <macros> shard/replica names, <remote_servers>, <zookeeper> hosts —
	// which are exactly the identifiers gov hashing protects, and an XML
	// tree cannot be hashed while remaining mergeable or comparable.
	// Unconditional, like the host-facts and log refusals below.
	if govWithholdsConfig(mode) && !skipConfig {
		skipConfig = true
		fmt.Println("Gov mode: not collecting configuration files " +
			"(they embed raw hostnames — macros, remote_servers, zookeeper — that cannot be hashed).")
	}

	// Cloud runs the tool somewhere other than the ClickHouse server, so
	// there is no local config directory to read by default. An explicit
	// -config-dir still opts in (self-hosted SharedMergeTree clusters run
	// -mode cloud from a node), which is why this is a default, not a
	// refusal like gov above.
	if cloudSkipsConfig(mode, configDir) && !skipConfig {
		skipConfig = true
		fmt.Println("Cloud mode: not collecting configuration files " +
			"(the server's config directory is not on this machine; pass -config-dir to collect one anyway).")
	}

	// Resolve the two local-filesystem collectors against the run mode.
	// Both read the machine the tool is EXECUTING on, which is only the
	// ClickHouse server in onprem deployments — hence the mode-dependent
	// default rather than a plain on/off.
	//
	// This MUST run after getUserInput: that call normalises the mode
	// (lowercasing "-mode GOV") and lets an interactive user change it at
	// the prompt. Resolving against the raw flag value allowed
	// `-mode GOV -host-info=on` to slip host facts into a gov bundle.
	skipHostInfo, err := resolveLocalCollector(hostInfoMode, mode, "host-info")
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	skipLogs, err := resolveLocalCollector(logsMode, mode, "logs")
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	// Keeper four-letter commands go over the network to the Keeper
	// members, not to the local filesystem, so they have their own resolver
	// (gov is allowed — the host is hashed; cloud is off by default because
	// a managed service's Keeper is not reachable). Same post-getUserInput
	// ordering as the two resolvers above.
	skipKeeper, keeperWarn, err := keeper.Resolve(keeperMntrMode, mode)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	if keeperWarn != "" {
		fmt.Println(keeperWarn)
	}
	if dryRun {
		// Host facts and log files are filesystem copies, not queries;
		// there is nothing meaningful to "preview", so skip them rather
		// than write files a dry run promised not to write.
		skipHostInfo = true
		skipLogs = true
	}

	// Map mode to queries directory
	queriesDir, err := getQueriesDir(mode)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}

	// Create the output folder if it doesn't exist
	if err := os.MkdirAll(outputDir, 0750); err != nil {
		fmt.Printf("Error creating output folder: %v\n", err)
		return
	}

	// Check if queries folder exists
	if _, err := os.Stat(queriesDir); os.IsNotExist(err) {
		fmt.Printf("Error: Queries folder '%s' does not exist\n", queriesDir)
		return
	}

	// Display connection information
	fmt.Printf("\nConnecting to ClickHouse at %s://%s:%s\n", protocol, host, port)
	if username != "" {
		fmt.Printf("Using authentication with user: %s\n", username)
	}
	fmt.Printf("Using query mode: %s (queries from: %s)\n", mode, queriesDir)

	// Configuration files are collected further down, alongside the other
	// on-disk collectors, because they are written into the run's results
	// directory and that does not exist until ExecuteQueries creates it.

	// Create ClickHouse client
	client := pkg.NewClickHouseClient(protocol, host, port, username, password)
	tlsNote, err := applyTLS(client, protocol, pkg.TLSOptions{CAFile: *caCertFlag, Insecure: *insecureFlag})
	if err != nil {
		// No bundle: a script checking $? must see the failure.
		fmt.Println("Error:", err)
		os.Exit(1)
	}
	if *queryTimeoutFlag < 0 {
		fmt.Println("Error: -query-timeout cannot be negative (use 0 to disable the limit).")
		return
	}
	client.SetQueryTimeout(*queryTimeoutFlag)
	// One replica that is down must not fail every clusterAllReplicas query:
	// without this the SharedMergeTree fan-out probe below fails and the run
	// silently collects one node, and in cloud mode every per-replica
	// collector errors. Queries that do not fan out are unaffected. Which
	// replicas did not answer is recorded by system.replicas_answered.
	client.SetSetting("skip_unavailable_shards", "1")
	if *queryTimeoutFlag == 0 {
		fmt.Println("Warning: -query-timeout=0 — queries run unbounded on the server and the client " +
			"waits indefinitely. A slow query will stall the collection rather than fail.")
	}

	// Check ClickHouse version
	fmt.Println("Checking ClickHouse server version...")
	versionResult, err := client.ExecuteQuery("SELECT version()")
	if err != nil {
		fmt.Printf("Error checking ClickHouse version: %v\n", err)
		return
	}

	// Parse the version string
	parser := version.NewParser()
	serverVersion, err := parser.ParseClickHouseVersion(versionResult)
	if err != nil {
		fmt.Printf("Error parsing ClickHouse version: %v\n", err)
		return
	}

	fmt.Printf("ClickHouse server version: %d.%d.%d.%d\n",
		serverVersion.Major, serverVersion.Minor, serverVersion.Patch, serverVersion.Build)

	// Without the object-listing grants a run still "succeeds": the protected
	// system tables fail with 497 and system.databases/tables/columns are
	// filtered down to nothing, so the archive is a few hundred KB that
	// describes no user data at all. Five nodes of one cluster were collected
	// that way and sent on before anyone noticed. Say it at the point where it
	// can still be fixed, not in the execution log.
	//
	// Not in dry-run: no query is really sent there (the client returns a
	// synthetic empty response), so there is nothing to conclude from it.
	if !client.IsDryRun() {
		dbCount, dbErr := client.ExecuteQuery(
			"SELECT count() FROM system.databases WHERE name NOT IN ('system','INFORMATION_SCHEMA','information_schema')",
		)
		grants := func() {
			fmt.Println("    Grant the diagnostic privileges and re-run:")
			fmt.Println("    GRANT SHOW DATABASES, SHOW TABLES, SHOW COLUMNS ON *.* TO " + username + ";")
			fmt.Println("    GRANT SELECT ON system.* TO " + username + ";")
		}
		// Three outcomes, only two of which are about privileges. A refused
		// query is a grants problem only when the server says so (Code: 497,
		// ACCESS_DENIED); a timeout, a network error or an old server's parse
		// error is not, and telling the operator to GRANT for those would send
		// them the wrong way.
		switch databaseVisibilityVerdict(dbCount, dbErr) {
		case visibilityDenied:
			fmt.Printf("Warning: user '%s' is not allowed to read system.databases (%v), so most "+
				"collectors will fail with Code: 497 and the bundle will be nearly empty.\n", username, dbErr)
			grants()
		case visibilityNone:
			fmt.Printf("Warning: user '%s' can see no databases outside system, so this bundle will "+
				"not describe any of your tables, parts or replicas — the files will be empty rather "+
				"than missing.\n", username)
			grants()
		case visibilityUnknown:
			fmt.Printf("Warning: could not check which databases user '%s' can see (%v). Collection "+
				"continues; if system.databases, system.tables and system.columns come back with 0 rows, "+
				"the diagnostic grants are the fix:\n", username, dbErr)
			fmt.Println("    GRANT SHOW DATABASES, SHOW TABLES, SHOW COLUMNS ON *.* TO " + username + ";")
			fmt.Println("    GRANT SELECT ON system.* TO " + username + ";")
		}
	}

	// Execution log: every collector with its outcome and wall time, every
	// alert rule, every phase — written into the bundle as execution_log.txt
	// so a reader can tell a failed collector from an empty table and see
	// which queries are expensive on this server.
	rec := runlog.New().WithGov(mode == "gov")

	// Who answered, and for how long has it been up. Two bundles in one
	// escalation were read against the wrong node — one collected through a
	// load balancer, one on a sibling of the host the case was about — and a
	// third described a replica restarted minutes before collection. The
	// probe is three cheap round trips; a failure (no grant, dry run) leaves
	// the header without a node line and the warnings silent.
	var identity nodeIdentity
	var serverStarted time.Time // when the server started (now − uptime at the probe)
	if !dryRun {
		identity = probeNodeIdentity(client)
		if identity.Err == nil && identity.UptimeSeconds > 0 {
			// Fixed now, while uptime is fresh: computed later, the
			// collection's own duration would move the start forward.
			serverStarted = time.Now().Add(-time.Duration(identity.UptimeSeconds) * time.Second)
		}
	}

	// SharedMergeTree clusters keep per-replica system tables; a -mode onprem
	// run there collects one node of N. The run switches to cloud collection
	// (per-replica system tables over clusterAllReplicas; shared tables such as
	// system.parts stay single-copy — see query.SharedSystemTables) while keeping this node's
	// host facts, configuration and log files — cloud mode alone never
	// collects those. effectiveMode drives the query set, the alerts and the
	// dashboard from here on; `mode` still says what the operator asked for.
	// Skipped in dry-run: that contract allows only the version / preflight /
	// EXPLAIN metadata queries to reach the server, and the probes are neither.
	effectiveMode := mode
	collectionNote := ""
	serverIsSMT := mode == "cloud"
	if mode == "onprem" && !dryRun {
		if cloudMode, err := client.ExecuteQuery("SELECT value FROM system.settings WHERE name = 'cloud_mode'"); err == nil && isSharedMergeTree(cloudMode) {
			serverIsSMT = true
			var fanoutErr error
			if !singleNode {
				_, fanoutErr = client.ExecuteQuery("SELECT count() FROM clusterAllReplicas(default, system.one)")
			}
			d := decideSMTCollection(fanoutErr, singleNode, sharedMergeTreeHint(mode, cloudMode))
			fmt.Println(d.Message)
			collectionNote = d.Note
			if d.EffectiveMode != mode {
				effectiveMode = d.EffectiveMode
				if queriesDir, err = getQueriesDir(effectiveMode); err != nil {
					fmt.Printf("Error: %v\n", err)
					os.Exit(1)
				}
				fmt.Printf("Using query mode: %s (queries from: %s)\n", effectiveMode, queriesDir)
			}
		}
	}

	// The identity warnings are derived HERE, not at the probe above, because
	// how a load-balanced endpoint reads depends on how the bundle was
	// actually collected — and that is only known after the SharedMergeTree
	// decision. A -mode onprem run that switched to cloud collection writes
	// `mode: cloud` in the header and fans the per-replica tables out, so the
	// strong onprem warning ("the bundle describes no single node") would
	// contradict its own bundle. effectiveMode is what the reader sees, so
	// effectiveMode is what decides the wording. The mixed-host warning is
	// unaffected: the hybrid really does read host facts, configuration and
	// logs from the collector machine, and nodeWarnings still says so.
	if !dryRun {
		localHostname, _ := os.Hostname()
		warnings := nodeWarnings(identity, host, localHostname, effectiveMode, !skipHostInfo || !skipLogs || !skipConfig)
		for _, w := range warnings {
			fmt.Println(w)
		}
		// The warnings name hosts; gov keeps host names out of the log. The
		// load-balancer line is a "Note:" in cloud collection and a
		// "Warning:" otherwise — see nodeWarnings — and the pre-pass reads
		// that prefix rather than the presence of the line.
		if len(warnings) > 0 && mode != "gov" {
			rec.SetMeta("warnings", strings.Join(warnings, " | "))
		}
	}

	rec.SetMeta("mode", effectiveMode)
	rec.SetMeta("server", fmt.Sprintf("%d.%d.%d.%d", serverVersion.Major, serverVersion.Minor, serverVersion.Patch, serverVersion.Build))
	if mode == "gov" {
		// The host is customer infrastructure; gov hashes host names in every
		// result file, so the log must not carry it in clear either.
		rec.SetMeta("target", fmt.Sprintf("(host redacted in gov mode) via %s", protocol))
	} else {
		rec.SetMeta("target", fmt.Sprintf("%s:%s (%s)", host, port, protocol))
		if identity.Err == nil && identity.Host != "" {
			node := identity.Host
			if identity.FQDN != "" && identity.FQDN != identity.Host {
				node += " (" + identity.FQDN + ")"
			}
			rec.SetMeta("node", node)
		}
	}
	if identity.Err == nil && identity.UptimeSeconds > 0 {
		rec.SetMeta("uptime", humanUptime(identity.UptimeSeconds))
		rec.SetMeta("uptime-seconds", fmt.Sprintf("%d s", identity.UptimeSeconds))
	}
	if collectionNote != "" {
		rec.SetMeta("collection", collectionNote)
	}
	rec.SetMeta("window", windowNote(collectFrom, collectTo, false))
	// How much to collect: the load probe decides the starting mode (auto),
	// and the watchdog can still switch a full run to essential when the
	// server starts timing out.
	decision, watch := setupCollection(client, collectRequested, *timeBudgetFlag, dryRun)
	collectLine := decision.Summary()
	if decision.Mode == collectmode.Essential {
		notes := applyEssential(client, timeoutExplicit)
		why := strings.Join(decision.Reasons, "; ")
		if why == "" {
			why = "requested with -collect essential"
		}
		watch.Trip(why)
		collectLine += " — " + strings.Join(append(notes, "1-day windows", "full-tier collectors skipped"), "; ")
		rec.SetMeta("window", windowNote(collectFrom, collectTo, true))
	}
	watch.OnTrip(func(reason string) {
		notes := applyEssential(client, timeoutExplicit)
		fmt.Printf("\nSwitching to an essential collection: %s (%s)\n", reason, strings.Join(notes, "; "))
		rec.SetMeta("collect", "started full, switched to essential: "+reason+" — "+strings.Join(append(notes, "1-day windows", "remaining full-tier collectors skipped"), "; "))
		rec.SetMeta("window", switchedWindowNote(collectFrom, collectTo))
	})
	// No Keeper session while replicated tables are read-only: the queries
	// that wait for a session are skipped, with this reason, everywhere.
	keeperDownReason := ""
	if decision.KeeperDown {
		keeperDownReason = fmt.Sprintf("the load probe saw no Keeper session while %d replicated table(s) are read-only", decision.Signals.ReadonlyReplicas)
		collectLine += " — Keeper queries skipped (no Keeper session)"
	}

	// Detached parts on a large SharedMergeTree server: list every non-shared
	// table plus the shared ones broken-part log lines name, instead of every
	// table's directory (query.DetachedScope). -collect full lists all.
	detachedScope, detachedScopeP := "", ""
	if decision.Large && serverIsSMT && collectRequested != collectmode.Full && !dryRun {
		raw, _ := client.ExecuteQueryReal(query.SignalTablesQuery(effectiveMode))
		signal := query.ParseSignalTables(raw)
		detachedScope = query.DetachedScope(true, signal, "")
		detachedScopeP = query.DetachedScope(true, signal, "p.")
		note := fmt.Sprintf("detached parts listed for non-shared tables and %d shared table(s) named in broken-part log lines (%d tables on a SharedMergeTree server; -collect full lists every table)", len(signal), decision.Signals.Tables)
		collectLine += " — " + note
		fmt.Println("Note: " + note)
	}
	fmt.Printf("Collection: %s\n", collectLine)
	rec.SetMeta("collect", collectLine)
	if b := watch.Budget(); b > 0 {
		rec.SetMeta("budget", fmt.Sprintf("%v for the collectors (-time-budget)", b))
	}
	rec.SetMeta("timeout", fmt.Sprintf("%v per query (-query-timeout; 0 = unbounded)", client.QueryTimeout()))
	rec.SetMeta("format", outputFormat.Name)
	if tlsNote != "" {
		rec.SetMeta("tls", tlsNote)
	}
	if dryRun {
		rec.SetMeta("dry-run", "yes — no query was sent to the server, durations are not meaningful")
	}

	// Query analysis is not available in gov mode: its results embed raw
	// query text, exception messages, identifiers and full DDL
	// (query_details, failed_queries, tables_for_query, text_log slices),
	// which gov-mode hashing cannot cover — the archive would leak the
	// names gov exists to protect. Refuse the flags rather than silently
	// producing an unhashed bundle. Checked before the dry-run banner so
	// an unsupported combination fails immediately.
	if mode == "gov" && (queryID != "" || normalizedHash != "") {
		fmt.Println("Error: --query-id / --normalized-query-hash are not supported in gov mode " +
			"(query-analysis output contains raw query text and identifiers that cannot be hashed)")
		return
	}

	// The replication-lag collectors read per-table log lines and part names;
	// gov has no hashed variant of them, so it refuses -tables like the
	// query-analysis flags.
	lagExplicit, err := query.ParseTablesFlag(*tablesFlag)
	if err != nil {
		fmt.Println("Error: " + err.Error())
		return
	}
	if mode == "gov" && len(lagExplicit) > 0 {
		fmt.Println("Error: -tables is not supported in gov mode (the replication-lag collectors have no gov variant)")
		return
	}

	// Same reasoning for text_log: its messages are free-form text carrying
	// raw SQL, identifiers and file paths. Hashing a log line destroys the
	// only thing that makes it useful, so gov refuses rather than shipping
	// it unhashed.
	if mode == "gov" && collectTextLog {
		fmt.Println("Error: --collect-text-log is not supported in gov mode " +
			"(log messages embed raw queries and identifiers that cannot be hashed)")
		return
	}

	// Fail fast on the required window rather than after the collection run.
	if collectTextLog && (fromStr == "" || toStr == "") {
		fmt.Println("Error: --collect-text-log requires both --from and --to " +
			"(system.text_log is high-volume; an unbounded dump would be very large " +
			"and would itself load the server)")
		return
	}

	// Say why a local collector is off, so its absence from the bundle
	// reads as a deliberate choice rather than a silent failure.
	// resolveLocalCollector already made the decision; this only reports
	// it — per collector, since one can be off while the other runs.
	if !dryRun {
		var off []string
		if skipHostInfo {
			off = append(off, "host facts")
		}
		if skipLogs {
			off = append(off, "server log files")
		}
		if len(off) > 0 {
			what := strings.Join(off, " or ")
			switch mode {
			case "gov":
				fmt.Printf("Gov mode: not collecting %s "+
					"(hostnames, mount paths, process command lines and log bodies cannot be hashed).\n", what)
			case "cloud":
				fmt.Printf("Cloud mode: not collecting %s — they would describe this machine, "+
					"not the managed service. Pass --host-info=on / --logs=on to override "+
					"when running on a self-managed node.\n", what)
			}
		}
	}

	// Dry-run: activate AFTER the version probe so version detection
	// still works, but BEFORE everything else. resolveAnalysisOpts
	// uses ExecuteQueryReal for its pre-flight lookups, which bypasses
	// the dry-run intercept — that way the derived query_id / hash
	// flow into the printed SQL instead of leaving `{query_id}`
	// markers unbound.
	if dryRun {
		fmt.Println("\n=== DRY RUN ===")
		fmt.Println("No data will be written to disk.")
		fmt.Println("No archive will be created.")
		fmt.Println("Each SELECT is printed with the system tables it would touch and an")
		fmt.Println("EXPLAIN ESTIMATE block (read-only metadata, no data parts scanned).")
		fmt.Println("Empty estimates render as `this table is empty` — that's the planner")
		fmt.Println("confirming nothing matches the query predicate.")
		fmt.Println()
		// EXPLAIN ESTIMATE is always on under --dry-run — one flag,
		// one behavior. The pre-flight queries (PreflightForX) use
		// ExecuteQueryReal to bypass the interception, so derived
		// values flow into the printed SQL.
		client.SetDryRun(os.Stdout, true)
		tmpDir, err := os.MkdirTemp("", "diag-dryrun-*")
		if err != nil {
			fmt.Printf("Error creating dry-run temp dir: %v\n", err)
			return
		}
		defer os.RemoveAll(tmpDir)
		outputDir = tmpDir
	}

	// Resolve query-analysis options up front so an invalid --query-id
	// or --normalized-query-hash fails fast, before any heavy work runs.
	// effectiveMode, not mode: after an onprem → cloud switch the --query-id /
	// --normalized-query-hash preflight must search the same scope the
	// analysis collector will read (every replica), or it can reject an id
	// that exists on another replica.
	analysisOpts, err := resolveAnalysisOpts(client, effectiveMode, queryID, normalizedHash, fromStr, toStr)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	// Gov mode requires a customer-supplied salt so hashes in the
	// support-bound artifacts cannot be reversed by a public rainbow
	// table. Prompt for it now (with no echo) if it wasn't passed via
	// --salt. Salt never leaves the operator's machine.
	//
	// In dry-run we skip the prompt and use a placeholder so the
	// printed `.sql` files still show what would substitute; nothing
	// is written and no archive is built, so the placeholder cannot
	// leak.
	if mode == "gov" && !dryRun {
		if govSalt == "" {
			s, err := promptForGovSalt()
			if err != nil {
				fmt.Printf("Error reading gov-mode salt: %v\n", err)
				return
			}
			govSalt = s
		}
		if err := internal.ValidateGovSalt(govSalt); err != nil {
			fmt.Printf("Invalid gov-mode salt: %v\n", err)
			return
		}
	} else if mode == "gov" && dryRun && govSalt == "" {
		govSalt = "DRYRUNPLACEHOLDER"
	}

	if !collectFrom.IsZero() || !collectTo.IsZero() {
		fmt.Printf("Collection window: %s\n", describeWindow(collectFrom, collectTo))
	}

	// The time budget covers the lag signal below as well as the collectors.
	watch.Start()

	// Replication-lag scope: the tables the lag collectors read (`-- needs:
	// lag_scope`, query.LagScope). One signal query, so every replica is
	// asked about the same tables; -tables adds named ones. Not in gov.
	lagScope, lagScopeLoggers := "", ""
	if effectiveMode != "gov" {
		var note string
		if dryRun {
			lagScope, lagScopeLoggers = query.DryRunLagScope, query.DryRunLagScopeLoggers
			note = "chosen at run time (dry-run shows an example table)"
		} else if essential, _ := watch.Tripped(); essential && !query.LagScopeUsedInEssential(queriesDir, serverVersion) {
			// No essential lag collector runs on this mode and server version:
			// an essential run would skip them all, so do not load the
			// server to choose tables.
			note = "none — essential collection, no essential lag collector for this mode and server version"
		} else {
			// One query per source, so a server without text_log or part_log
			// still gets its lagging-now tables. Inside the time budget and
			// seen by the watchdog, like any collector.
			cands, serr := query.RunLagSignal(effectiveMode,
				query.Vars{Mode: effectiveMode, From: collectFrom, To: collectTo},
				client.ExecuteQueryReal, watch.Observe, watch.OverBudget)
			chosen, dropped := query.ChooseLagTables(lagExplicit, cands, query.LagScopeMax)
			lagScope, lagScopeLoggers = query.LagScope(chosen), query.LagScopeLoggers(chosen)
			note = query.LagScopeNote(chosen, dropped, serr)
		}
		rec.SetMeta("lag-scope", note)
		fmt.Println("Lag scope: " + note)
	}

	// Find and execute queries - get the specific folder path
	queryManager := query.NewManager().WithOutputFormat(outputFormat).
		WithWindow(collectFrom, collectTo).WithMode(effectiveMode).WithRecorder(rec).WithWatchdog(watch).
		WithDetachedScope(detachedScope, detachedScopeP).WithKeeperDown(keeperDownReason).
		WithLagScope(lagScope, lagScopeLoggers)
	phaseStart := time.Now()
	finalOutputDir, err := queryManager.ExecuteQueries(client, queriesDir, serverVersion, outputDir, govSalt)
	rec.Phase("collectors", time.Since(phaseStart), "")
	if err != nil {
		fmt.Printf("Error executing queries: %v\n", err)
		return
	}

	// Where the server wrote its merged configuration — <path>/
	// preprocessed_configs/, path from the collected system.server_settings
	// (23.3+; the source config otherwise) — and the restart metadata the
	// merge report compares it with. Read here because Keeper and log
	// discovery below read the merged config.xml too.
	settingsRows := serverSettingsFromRun(finalOutputDir)
	preprocessedDir := ""
	if !govWithholdsConfig(mode) && !cloudSkipsConfig(mode, configDir) {
		preprocessedDir = config.PreprocessedDir(serverPathFrom(settingsRows), config.SourceFiles(configDir))
	}

	// Time-bounded system.text_log slice (opt-in, --from/--to required).
	// Runs before the dry-run summary so --dry-run previews the SQL.
	if collectTextLog {
		// collectFrom/collectTo were parsed and validated with the other
		// flags, and --collect-text-log has already insisted both are set.
		tlOpts := query.TextLogOpts{
			From:     collectFrom,
			To:       collectTo,
			Level:    textLogLevel,
			RowLimit: textLogLimit,
		}
		tlColl := query.NewTextLogCollector(client, effectiveMode).WithOutputFormat(outputFormat)
		phaseStart = time.Now()
		path, err := tlColl.Collect(tlOpts, finalOutputDir, serverVersion)
		tlStatus, tlErr := "ok", ""
		if err != nil {
			fmt.Printf("Warning: text_log collection failed: %v\n", err)
			tlStatus, tlErr = "failed", err.Error()
		} else if path != "" {
			fmt.Printf("  text_log written to %s\n", path)
		}
		rec.Record(runlog.Entry{Stage: "text_log", Name: "--collect-text-log slice", Status: tlStatus, Duration: time.Since(phaseStart), Rows: -1, Extra: filepath.Base(path), Error: tlErr})
		rec.Phase("text_log slice", time.Since(phaseStart), "")
	}

	// Query analysis bundle (only when --query-id or
	// --normalized-query-hash was set). Runs the .sql files under
	// analysisDir against the focus parameters and writes results into
	// <finalOutputDir>/query_analysis/. Runs BEFORE the dry-run summary
	// so --dry-run previews the analysis SQL too (Collect's IsDryRun
	// handling prints each file instead of writing results) — otherwise
	// "list every query the tool would execute" would omit the bundle.
	if analysisOpts.Enabled() {
		coll := query.NewAnalysisCollector(client, effectiveMode).WithOutputFormat(outputFormat)
		phaseStart = time.Now()
		written, skipped, err := coll.Collect(analysisOpts, analysisDir, finalOutputDir, serverVersion)
		qaStatus, qaErr := "ok", ""
		if err != nil {
			fmt.Printf("Warning: query analysis failed: %v\n", err)
			qaStatus, qaErr = "failed", err.Error()
		}
		rec.Record(runlog.Entry{Stage: "analysis", Name: "query_analysis/ (--query-id / --normalized-query-hash)", Status: qaStatus,
			Duration: time.Since(phaseStart), Rows: -1, Extra: fmt.Sprintf("%d files written, %d skipped", written, skipped), Error: qaErr})
		rec.Phase("query analysis", time.Since(phaseStart), "")
	}

	// Keeper's own view: the four-letter replies of the Keeper members
	// (keeper.Commands). Server-side facts no system table carries — leader
	// or follower, Raft log position, snapshot size and transfer settings,
	// outstanding requests, Keeper's own latency, version — written as
	// keeper/<host>_<port>.txt. Two sources make the member list:
	// system.zookeeper_connection names the member each configured
	// connection is ON right now (one row per connection, not per ensemble
	// member), and the server configuration's <zookeeper><node> entries name
	// the whole ensemble when the tool runs on the server. Union of both,
	// so a follower this server is not connected to is probed too — that
	// is the member a Keeper incident is usually about. An unreachable
	// member is an outcome in the file and the execution log, never a
	// failed run. Under --dry-run the members are listed and nothing is
	// contacted; the member query itself is a metadata pre-flight read like
	// the version probe, executed for real with ExecuteQueryReal and printed
	// so the dry run still shows every SELECT that reached the server.
	if !skipKeeper {
		phaseStart = time.Now()
		if dryRun {
			fmt.Printf("\n-- pre-flight (executed, metadata only): %s\n", keeper.TargetsQuery)
		}
		// With no Keeper session, system.zookeeper_connection waits for its
		// timeout instead of answering; the members then come from the
		// server configuration only — which is where a failed ensemble is
		// declared anyway.
		var raw string
		var qerr error
		if keeperDownReason == "" {
			raw, qerr = client.ExecuteQueryReal(keeper.TargetsQuery)
		} else {
			qerr = fmt.Errorf("not read: %s", keeperDownReason)
		}
		connected := keeper.ParseTargets(raw)
		configured := keeper.TargetsWithFallback(config.DiscoveryFiles(configDir, preprocessedDir), config.SourceFiles(configDir))
		targets := keeper.MergeTargets(connected, configured)
		switch {
		case qerr != nil && len(targets) == 0:
			// system.zookeeper_connection exists from 23.8; a server without
			// a <zookeeper> block has an empty one, not an error.
			fmt.Printf("Keeper facts: skipped — system.zookeeper_connection could not be read (%s)\n", firstLine(qerr.Error()))
			rec.Record(runlog.Entry{Stage: "keeper", Name: "system.zookeeper_connection", Status: "skipped",
				Duration: time.Since(phaseStart), Rows: -1, Extra: "-keeper-mntr: no member list", Error: qerr.Error()})
		case len(targets) == 0:
			fmt.Println("Keeper facts: skipped — no Keeper member in system.zookeeper_connection or the server configuration (no <zookeeper> configured)")
			rec.Record(runlog.Entry{Stage: "keeper", Name: "system.zookeeper_connection", Status: "skipped",
				Duration: time.Since(phaseStart), Rows: -1, Extra: "-keeper-mntr: no Keeper member configured"})
		case dryRun:
			fmt.Printf("\nKeeper facts (dry run): would send %s over TCP to %d member(s) and write %s/<host>_<port>.txt — contacting none now:\n",
				strings.Join(keeper.Commands, ", "), len(targets), keeper.DirName)
			for _, t := range targets {
				fmt.Printf("  %s:%s\n", keeper.Label(t.Host, govSalt), t.Port)
			}
		default:
			src := fmt.Sprintf("%d connected", len(connected))
			if extra := len(targets) - len(connected); extra > 0 {
				src += fmt.Sprintf(" + %d more from the server configuration", extra)
			}
			fmt.Printf("Collecting Keeper facts from %d member(s) (%s; %s)...\n", len(targets), src, strings.Join(keeper.Commands, " / "))
			outcomes, kerr := keeper.Collect(finalOutputDir, targets, keeper.Options{GovSalt: govSalt})
			if kerr != nil {
				fmt.Printf("Warning: Keeper facts could not be written: %v\n", kerr)
			}
			fmt.Print(keeper.Summary(outcomes))
			for _, o := range outcomes {
				extra := ""
				if o.File != "" {
					extra = keeper.DirName + "/" + filepath.Base(o.File)
				}
				rec.Record(runlog.Entry{Stage: "keeper", Name: o.Label + ":" + o.Port, Status: o.Status,
					Duration: o.Duration, Bytes: o.Bytes, Rows: -1, Extra: extra, Error: o.Err})
			}
			rec.Phase("keeper facts", time.Since(phaseStart), "")
		}
	}

	if dryRun {
		fmt.Println("\n=== DRY RUN SUMMARY ===")
		fmt.Println("Above are the queries that would be executed.")
		fmt.Println("To run for real, re-invoke without --dry-run.")
		return
	}
	// Gov mode: print + save a local mapping from real database/table
	// names to the hex(SHA256(name+salt)) form that appears in the
	// support-bound output files. Saved outside the archive folder.
	// Skipped in dry-run — the mapping is a local artefact, no point
	// producing it (the SQL itself is still printed via the
	// intercepting client when the function runs).
	if mode == "gov" && !dryRun {
		if err := internal.PrintGovNameMapping(client, outputDir, finalOutputDir, govSalt); err != nil {
			fmt.Printf("Warning: gov-mode name mapping failed: %v\n", err)
		}
	}

	// Host facts: the OS/kernel/hardware context that explains what the
	// ClickHouse system tables report. Read from /proc, /sys and /etc — so
	// it only yields anything when run ON the server, and degrades to
	// "unavailable" with a note otherwise rather than failing the run.
	// Held beyond the block so the dashboard can render the same facts that
	// land in host_info.json; nil when host-info was skipped.
	var hostReport *hostinfo.Report
	if !skipHostInfo {
		fmt.Println("Collecting host OS and hardware facts...")
		phaseStart = time.Now()
		report := hostinfo.Collect()
		rec.Phase("host facts", time.Since(phaseStart), "")
		hostReport = report
		if path, err := hostinfo.WriteJSON(finalOutputDir, report); err != nil {
			fmt.Printf("Warning: host info could not be written: %v\n", err)
		} else {
			fmt.Print(report.Summary())
			for _, n := range report.Notes {
				fmt.Printf("  note: %s\n", n)
			}
			fmt.Printf("  written to %s\n", filepath.Base(path))
		}
	}

	// ClickHouse server log files from disk. The directory is discovered
	// from the server configuration when not given explicitly, because
	// operators relocate logs far more often than anything else.
	if !skipLogs {
		fmt.Println("Collecting ClickHouse server log files...")
		phaseStart = time.Now()
		res, err := logfiles.Collect(finalOutputDir, logfiles.Options{
			Dir:             logsDir,
			ConfigDir:       configDir,
			ConfigFiles:     config.DiscoveryFiles(configDir, preprocessedDir),
			IncludeArchives: logsArchives,
			MaxBytesPerFile: int64(logsMaxMB) << 20,
		})
		if err != nil {
			fmt.Printf("Warning: log collection failed: %v\n", err)
		} else {
			fmt.Print(res.Summary())
		}
		rec.Phase("log files", time.Since(phaseStart), "")
	}

	// ClickHouse configuration files from disk. Written under the run
	// directory so the archive only ever contains configs from this host
	// and this run.
	if !skipConfig {
		configDest := filepath.Join(finalOutputDir, "configuration")
		phaseStart = time.Now()
		// An explicit *.d directory (the old default, config.d/) is one
		// override layer: the files it overrides sit in its parent, and
		// without them neither the bundle nor the merge report can say what
		// the layer changed. Collect the whole configuration around it.
		collectRoot := configDir
		if clean := filepath.Clean(configDir); strings.HasSuffix(filepath.Base(clean), ".d") {
			collectRoot = filepath.Dir(clean)
			fmt.Printf("Collecting %s with the files around it (%s)\n", configDir, collectRoot)
		}
		if err := config.NewCollector().Collect(collectRoot, configDest, false); err != nil {
			// Reading /etc/clickhouse-server/ usually needs root or the
			// clickhouse group, so an unprivileged run fails here. Warn
			// rather than fail the run — the query results are still worth
			// having — but never leave it silent.
			fmt.Printf("Warning: configuration collection failed: %v\n", err)
		}
		collectRunningConfig(configDest, collectRoot, preprocessedDir, settingsRows, serverStarted)
		rec.Phase("configuration", time.Since(phaseStart), "")
	}

	// Evaluate alert rules if not skipped
	var alertResults []alert.Result
	if !skipAlerts {
		fmt.Println("Evaluating alert rules...")
		phaseStart = time.Now()
		essentialRun, _ := watch.Tripped()
		ev := alert.NewEvaluator(client, effectiveMode).WithEssential(essentialRun).
			WithDetachedScope(detachedScope).WithKeeperDown(keeperDownReason).WithStop(watch.OverBudget)
		// The checks read JSONEachRow files; with -output-format native or
		// tsv the rules run their queries live instead.
		if outputFormat.Name == query.FormatJSONL.Name {
			ev = ev.WithBundle(bundle.Open(finalOutputDir, collectorStatus(rec)).WithWindowEnd(collectTo))
		}
		alertResults = ev.RunAll(alertsDir, serverVersion)
		rec.Phase("alerts", time.Since(phaseStart), "")
		for _, r := range alertResults {
			status := "clean"
			switch {
			case r.Skipped:
				status = "skipped"
			case r.Error != "":
				status = "failed"
			case len(r.Rows) > 0:
				status = "fired"
			}
			ruleName, ruleDir := r.File, ""
			if i := strings.LastIndex(r.File, "/"); i >= 0 {
				ruleDir, ruleName = r.File[:i], r.File[i+1:]
			}
			rec.Record(runlog.Entry{Stage: "alert", Name: ruleName, Source: ruleDir, Status: status, Duration: time.Duration(r.DurationMs) * time.Millisecond,
				Rows: -1, Extra: fmt.Sprintf("%d instance(s)%s", len(r.Rows), map[bool]string{true: "; " + r.Reason, false: ""}[r.Reason != ""]), Error: r.Error})
		}
		// "checked" counts only rules that produced an answer: both skipped
		// (table not present here) and errored (query failed) rules are
		// excluded, because reporting either as checked would imply a
		// verification that never happened. See alert.Summarize.
		evaluated, fired, errored, skipped := alert.Summarize(alertResults)
		fmt.Printf("Alert evaluation complete: %d rule(s) checked, %d fired, %d errored, %d not applicable\n",
			evaluated, fired, errored, skipped)
		if errored > 0 {
			fmt.Printf("  (%d rule(s) could not run — see the [alert] ERROR lines above; "+
				"these are NOT findings)\n", errored)
		}
	}

	// Generate HTML dashboard if not skipped.
	//
	// Not produced in gov mode: dashboard.html lands in the same archive as
	// the hashed result files, but its queries are built in Go and select
	// raw identifiers (database/table names for up to 2000 tables, disk
	// paths, users, plus server-generated text like last_exception and
	// last_error_message) — the very values the queries.gov/*.sql files
	// hash. Shipping it would defeat gov-mode hashing, so it is refused for
	// the same reason query analysis is. Hashing every dashboard panel is
	// the follow-up that would restore it.
	dashboardWritten := false
	if generate, skipReason := dashboardDecision(skipDashboard, effectiveMode); !generate {
		fmt.Println(skipReason)
	} else {
		gen := dashboard.NewGenerator(client, effectiveMode).
			WithCollection(rec.Meta("node"), rec.Meta("uptime"), rec.Meta("collection")).
			WithServerVersion(serverVersion).
			WithAnalysis(analysisOpts, analysisDir).
			WithHostInfo(hostReport).
			WithAirgap(*airgapFlag).
			WithCollectMode(collectKind(watch), rec.Meta("collect"), skippedCollectors(rec)).
			WithLastHourOnly(lastHourCollectors(rec)).
			WithDetachedScope(detachedScope).
			WithKeeperDown(keeperDownReason != "").
			WithStop(watch.OverBudget)
		// The panels read the collected JSONEachRow files; with -output-format
		// native or tsv they query the server, as before.
		if outputFormat.Name == query.FormatJSONL.Name {
			gen = gen.WithBundle(bundle.Open(finalOutputDir, collectorStatus(rec)).WithWindowEnd(collectTo)).
				WithWindow(collectFrom, collectTo)
		}
		// Write the execution log once now so the dashboard's Collected Files
		// panel indexes it; the final write below refreshes it with the
		// dashboard phase itself.
		if _, err := rec.Write(finalOutputDir); err != nil {
			fmt.Printf("Warning: execution log could not be written: %v\n", err)
		}
		phaseStart = time.Now()
		if err := gen.Generate(finalOutputDir, alertResults); err != nil {
			fmt.Printf("Warning: dashboard generation failed: %v\n", err)
			rec.Phase("dashboard", time.Since(phaseStart), "failed: "+err.Error())
		} else {
			dashboardWritten = true
			rec.Phase("dashboard", time.Since(phaseStart), "")
		}
	}

	// The dashboard is the only OTHER consumer of alertResults, so whenever it
	// isn't produced — gov mode, --skip-dashboard, or a generation failure —
	// the archive would carry no alert record at all: the rules ran, a
	// critical one may have fired, and the artifact the customer ships back
	// says nothing. Write rule-level metadata instead: name/title/severity/
	// state and the instance COUNT, never the matched rows (their columns are
	// rule-defined, so in gov mode they would carry raw identifiers).
	if !skipAlerts && !dashboardWritten && len(alertResults) > 0 {
		if err := alert.WriteSummaryJSON(finalOutputDir, alertResults, effectiveMode); err != nil {
			fmt.Printf("Warning: alert summary could not be written: %v\n", err)
		} else {
			fmt.Println("Wrote alerts_summary.json (rule outcomes and instance counts; " +
				"matched rows are never included).")
		}
	}

	// The reading guide: the skill that shipped with this binary, so whoever
	// opens the bundle needs no checkout of the repository and reads it with
	// the file names and columns of the version that collected it. Before
	// the execution log, which records it. Never fatal.
	if *skipSkillFlag {
		rec.SetMeta("skill", "not included (-skip-skill)")
	} else if res, err := skillbundle.Write(finalOutputDir); err != nil {
		fmt.Printf("Warning: the reading guide could not be written into the bundle: %v\n", err)
		rec.SetMeta("skill", "not included: "+err.Error())
	} else {
		rec.SetMeta("skill", fmt.Sprintf("%s/ (%d files, %d KiB) and AGENTS.md — the reading guide for this bundle, as shipped with the tool that collected it; nothing in it comes from the server", skillbundle.Dir, res.Files, res.Bytes/1024))
		fmt.Printf("Reading guide written: %s/ and AGENTS.md (%d files)\n", skillbundle.Dir, res.Files)
	}

	// Execution log — last, so it covers every phase above; the archive
	// then carries it. Never fatal: the results are worth having without it.
	if path, err := rec.Write(finalOutputDir); err != nil {
		fmt.Printf("Warning: execution log could not be written: %v\n", err)
	} else {
		fmt.Printf("Execution log written: %s (per-collector outcome and wall time)\n", path)
	}

	// Create archive if not skipped - use the specific folder that was created
	if !skipArchive {
		if err := createArchiveWithTimestamp(finalOutputDir); err != nil {
			// Non-zero, so a script or the cluster command does not take a
			// run without a bundle for a successful one. Nothing deferred is
			// skipped: the only defer in main is dry-run's, which never
			// reaches the archive.
			fmt.Printf("Error creating archive: %v\n", err)
			os.Exit(1)
		}
		if uploadTok != nil {
			if err := uploadArchive(uploadTok, filepath.Clean(finalOutputDir)+".tar.gz"); err != nil {
				os.Exit(upload.ExitFailed)
			}
		}
	}
}

// prepareUpload finds the upload token (-upload, @file or the environment)
// and checks it: readable, an https S3 endpoint, valid long enough for a
// run. nil without a token — no upload, exactly as before the flag existed.
func prepareUpload(flagValue string, skipArchive, dryRun bool, getenv func(string) string, now time.Time) (*upload.Token, string, error) {
	tok, src, err := upload.Resolve(flagValue, getenv)
	if err != nil || tok == nil {
		return nil, "", err
	}
	if skipArchive && !dryRun {
		return nil, "", fmt.Errorf("%s: an upload token was given with -skip-archive — there would be no archive to upload", src)
	}
	if err := tok.Check(now); err != nil {
		return nil, "", fmt.Errorf("%s: %v", src, err)
	}
	return tok, src, nil
}

// uploadArchive sends the archive. A failure keeps the local bundle and says
// how to send it instead; the caller exits with upload.ExitFailed.
func uploadArchive(tok *upload.Token, archive string) error {
	name := upload.ObjectName(archive)
	fmt.Printf("Uploading %s to %s%s ...\n", filepath.Base(archive), tok.Destination(), name)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	res, err := (&upload.Uploader{}).File(ctx, tok, archive, name)
	if err != nil {
		fmt.Printf("Upload failed: %v\n", err)
		fmt.Printf("The bundle is complete on disk: %s — attach it to the support case instead.\n", archive)
		return err
	}
	fmt.Printf("Uploaded %s (%s) in %.1f s — ClickHouse support can now read it.\n", res.Key, humanBytes(res.Bytes), res.Duration.Seconds())
	return nil
}

// humanBytes is a size in powers of 1024, for messages.
func humanBytes(n int64) string {
	f, units := float64(n), []string{"B", "KiB", "MiB", "GiB", "TiB"}
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// passwordEnvVar is read when -password is not given, before prompting —
// the name clickhouse-client uses. The cluster command depends on it: each
// per-host run inherits the variable, so no password is put on a command
// line, where ps would show it.
const passwordEnvVar = clustercollect.PasswordEnvVar

// resolvePassword returns the -password value when it was given, else the
// environment variable when it is set — even to the empty string, which is
// an explicit empty password. found=false means: prompt. A -password given
// as "" prompts, as it did before the variable was read, rather than letting
// another client's exported password stand in for it.
func resolvePassword(flagValue string, flagSet bool, lookup func(string) (string, bool)) (string, bool) {
	if flagSet {
		return flagValue, flagValue != ""
	}
	return lookup(passwordEnvVar)
}

// modeExplicit reports whether -mode was actually passed. The flag defaults
// to onprem, so the value alone cannot distinguish "not set" from
// "deliberately onprem", and the two must behave differently.
func getUserInput(protocol, host, port, username, password, mode, configDir *string, skipConfig, modeExplicit, passwordExplicit bool) error {
	reader := bufio.NewReader(os.Stdin)

	// Get protocol if not provided
	if *protocol == "" {
		fmt.Print("Select protocol (http/https) [default: http]: ")
		input, _ := reader.ReadString('\n')
		*protocol = strings.TrimSpace(input)
		if *protocol == "" {
			*protocol = "http"
		}
	}
	// Validate protocol value
	*protocol = strings.ToLower(*protocol)
	if *protocol != "http" && *protocol != "https" {
		fmt.Printf("Invalid protocol '%s'. Using http instead.\n", *protocol)
		*protocol = "http"
	}

	// Get host if not provided
	if *host == "" {
		fmt.Print("Enter ClickHouse Host [default: localhost]: ")
		input, _ := reader.ReadString('\n')
		*host = strings.TrimSpace(input)
		if *host == "" {
			*host = "localhost"
		}
	}

	// Get port if not provided
	if *port == "" {
		defaultPort := "8123"
		if *protocol == "https" {
			defaultPort = "8443"
		}
		fmt.Printf("Enter ClickHouse Port [default: %s]: ", defaultPort)
		input, _ := reader.ReadString('\n')
		*port = strings.TrimSpace(input)
		if *port == "" {
			*port = defaultPort
		}
	}

	// Get username if not provided
	if *username == "" {
		fmt.Print("Enter Username: ")
		input, _ := reader.ReadString('\n')
		*username = strings.TrimSpace(input)
	}

	// Get password if not provided: -password, then CLICKHOUSE_PASSWORD,
	// then the prompt.
	if *password == "" && *username != "" {
		if p, found := resolvePassword(*password, passwordExplicit, os.LookupEnv); found {
			*password = p
			fmt.Printf("Using the password from %s\n", passwordEnvVar)
		} else {
			fmt.Print("Enter Password: ")
			passwordBytes, _ := term.ReadPassword(int(syscall.Stdin))
			*password = string(passwordBytes)
			fmt.Println() // Add a newline after password input
		}
	}

	// Resolve the mode. An unparseable one is an error, never a quiet
	// downgrade to onprem — see resolveMode for why the direction matters.
	resolved, notice, err := resolveMode(*mode, modeExplicit,
		term.IsTerminal(int(syscall.Stdin)),
		func() (string, error) {
			fmt.Print("Select query mode (cloud/onprem/gov) [default: onprem]: ")
			return reader.ReadString('\n')
		})
	if err != nil {
		return err
	}
	*mode = resolved
	if notice != "" {
		fmt.Println(notice)
	}

	// Display available modes for user reference
	fmt.Printf("Available modes: %s\n", strings.Join(canonicalModes, ", "))

	// Get config directory if not provided and not skipping config
	// collection. Gov never collects configs and cloud has none on this
	// machine, so neither mode asks.
	if *configDir == "" && !skipConfig && !govWithholdsConfig(*mode) && !cloudSkipsConfig(*mode, *configDir) {
		fmt.Print("Enter ClickHouse config directory to collect [default: " + config.DefaultConfigDir + "]: ")
		input, _ := reader.ReadString('\n')
		*configDir = strings.TrimSpace(input)
		if *configDir == "" {
			*configDir = config.DefaultConfigDir
		}
	}

	return nil
}

// resolveAnalysisOpts builds the query-analysis options from the raw
// CLI flag strings. When --query-id is set without
// --normalized-query-hash, a pre-flight SELECT against system.query_log
// derives the hash and (when found) the query's event_time — the
// default time window is then centred on that event_time instead of
// "last N days from now," so a slow query from a week ago isn't missed
// by a present-time default.
func resolveAnalysisOpts(client *pkg.ClickHouseClient, mode, queryID, normalizedHash, fromStr, toStr string) (query.AnalysisOpts, error) {
	opts := query.AnalysisOpts{
		QueryID:             queryID,
		NormalizedQueryHash: normalizedHash,
	}
	if !opts.Enabled() {
		return opts, nil // neither set; analysis stays off, validation skipped
	}

	from, err := query.ParseTimeFlag(fromStr)
	if err != nil {
		return opts, fmt.Errorf("--from: %w", err)
	}
	to, err := query.ParseTimeFlag(toStr)
	if err != nil {
		return opts, fmt.Errorf("--to: %w", err)
	}
	opts.From, opts.To = from, to

	// Pre-flight: when only query_id is set, derive the hash and the
	// query's event_time. Skipped when the user already supplied the
	// hash or when no query_id was given.
	if opts.QueryID != "" && opts.NormalizedQueryHash == "" {
		hash, eventTime, err := query.PreflightForQueryID(client, mode, opts.QueryID)
		if err != nil {
			return opts, err
		}
		opts.NormalizedQueryHash = hash
		fmt.Printf("Pre-flight: query_id %s → normalized_query_hash %s (event_time %s)\n",
			opts.QueryID, hash, eventTime.Format(time.RFC3339))
		// If the user didn't pin --from/--to, center the default 3-day
		// window on the derived event_time so the slow execution is
		// definitely inside the analysis window.
		if opts.From.IsZero() && opts.To.IsZero() && !eventTime.IsZero() {
			opts.From = eventTime.Add(-36 * time.Hour)
			opts.To = eventTime.Add(12 * time.Hour)
		}
	}

	// Validate runs the default-window logic for whatever fields are
	// still empty. We need a populated window before the reverse
	// pre-flight (hash → slowest query_id) can run.
	if err := opts.Validate(time.Now().UTC()); err != nil {
		return opts, err
	}

	// Reverse pre-flight: when only --normalized-query-hash is set,
	// pick the slowest finished execution as the representative
	// query_id so the single-id queries (ProfileEvents, text_log,
	// tables-referenced …) have something to filter on. Without
	// this, hash-only mode shipped a dashboard with most cards
	// empty (the user's main complaint).
	if opts.NormalizedQueryHash != "" && opts.QueryID == "" {
		qid, eventTime, err := query.PreflightForHash(client, mode, opts.NormalizedQueryHash, opts.From, opts.To)
		if err != nil {
			return opts, err
		}
		if qid == "" {
			fmt.Printf("Pre-flight: no QueryFinish row found for normalized_query_hash %s in the window — single-id files will be skipped\n",
				opts.NormalizedQueryHash)
		} else {
			opts.QueryID = qid
			fmt.Printf("Pre-flight: normalized_query_hash %s → slowest query_id %s (event_time %s)\n",
				opts.NormalizedQueryHash, qid, eventTime.Format(time.RFC3339))
		}
	}
	return opts, nil
}

// promptForGovSalt asks the operator for the gov-mode salt without
// echoing it to the terminal. The salt is the customer's local secret
// — keeping it off the screen avoids accidental capture in screen-share
// recordings, ticket attachments, or terminal scrollback.
func promptForGovSalt() (string, error) {
	fmt.Println()
	fmt.Println("Gov mode: enter a salt used to hash database / table names in the output.")
	fmt.Println("  - 8–64 alphanumeric characters (A–Z, a–z, 0–9)")
	fmt.Println("  - Keep this value local; do NOT share it with ClickHouse support.")
	fmt.Println("  - Use the same salt across runs if you want hashes to be comparable.")
	fmt.Print("Salt: ")
	saltBytes, err := term.ReadPassword(int(syscall.Stdin))
	fmt.Println()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(saltBytes)), nil
}

// canonicalModes is the operator-facing list, in the order it is printed.
var canonicalModes = []string{"cloud", "onprem", "gov"}

// modeAliases maps every spelling we accept onto a canonical mode.
//
// gov deliberately has NO alias. It is the protective mode, and the whole
// point of this table is that a near-miss must be rejected rather than
// resolved by guesswork — a wrong guess there ships unhashed identifiers.
var modeAliases = map[string]string{
	"cloud": "cloud", "ch-cloud": "cloud", "clickhouse-cloud": "cloud",

	"onprem": "onprem", "on-prem": "onprem", "on_prem": "onprem",
	"onpremise": "onprem", "on-premise": "onprem",
	"onpremises": "onprem", "on-premises": "onprem",
	"selfhosted": "onprem", "self-hosted": "onprem", "self_hosted": "onprem",

	"gov": "gov",
}

// canonicalMode normalises a spelling to cloud/onprem/gov, or returns "" when
// it recognises nothing.
//
// The TrimSpace is load-bearing, not tidiness: `-mode " gov"` survived the old
// ToLower, failed the == "gov" comparison, and fell through to onprem.
func canonicalMode(raw string) string {
	return modeAliases[strings.ToLower(strings.TrimSpace(raw))]
}

// nearestMode returns the canonical mode within two edits of raw, or "" when
// nothing is close enough to be worth suggesting. Two edits catches the
// realistic slips ("govv", "clod", "onrem") without proposing "gov" for an
// unrelated word.
func nearestMode(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	best, bestDist := "", 3
	for _, m := range canonicalModes {
		if d := editDistance(s, m); d < bestDist {
			best, bestDist = m, d
		}
	}
	return best
}

// editDistance is Levenshtein over runes, used only to suggest a mode.
func editDistance(a, b string) int {
	ar, br := []rune(a), []rune(b)
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			cur[j] = min(min(cur[j-1]+1, prev[j]+1), prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(br)]
}

// invalidModeErr names the valid modes and, when one is close, suggests it.
func invalidModeErr(raw string) error {
	if s := nearestMode(raw); s != "" {
		return fmt.Errorf("invalid mode %q — choose %s; did you mean %q?",
			strings.TrimSpace(raw), strings.Join(canonicalModes, ", "), s)
	}
	return fmt.Errorf("invalid mode %q — choose %s",
		strings.TrimSpace(raw), strings.Join(canonicalModes, ", "))
}

// resolveMode turns the -mode flag into exactly one of cloud/onprem/gov, or
// fails. It is a pure function so the policy below is testable without a
// terminal.
//
// The rule that matters is the DIRECTION of the fallback. onprem is the least
// protective of the three, so guessing it when the operator's intent did not
// parse is the one answer that can do harm: `-mode govv` used to print a
// single line and then collect an onprem bundle — unhashed database and table
// names from a run that asked for gov. With stdin closed, as in any CI job or
// scripted collection, nothing ever read that line.
//
// So an explicitly provided mode is either understood or an error. The default
// survives only where it is unambiguous: no -mode at all.
func resolveMode(raw string, explicit, interactive bool, prompt func() (string, error)) (mode, notice string, err error) {
	if explicit {
		if m := canonicalMode(raw); m != "" {
			return m, "", nil
		}
		return "", "", invalidModeErr(raw)
	}
	// Nothing was asked for and nobody is there to ask. Announce the default
	// rather than adopting it silently.
	if !interactive {
		return "onprem", "No -mode given and stdin is not a terminal; using onprem.", nil
	}
	answer, perr := prompt()
	answer = strings.TrimSpace(answer)
	if perr != nil && answer == "" {
		return "", "", fmt.Errorf("reading mode: %w", perr)
	}
	// Enter at the prompt accepts the offered default; a typo does not.
	if answer == "" {
		return "onprem", "", nil
	}
	if m := canonicalMode(answer); m != "" {
		return m, "", nil
	}
	return "", "", invalidModeErr(answer)
}

// getQueriesDir maps the mode to the corresponding queries directory.
func getQueriesDir(mode string) (string, error) {
	switch canonicalMode(mode) {
	case "cloud":
		return "./queries.cloud", nil
	case "onprem":
		return "./queries.onprem", nil
	case "gov":
		return "./queries.gov", nil
	}
	// Unreachable once resolveMode has run — which is exactly why it must not
	// guess. This used to fall back to ./queries.onprem, making it the second
	// place an unrecognised mode could quietly become an unhashed collection.
	return "", fmt.Errorf("unrecognised mode %q — cannot choose a queries directory", mode)
}

// createArchiveWithTimestamp archives the run directory into
// <output-dir>/<run-dir-name>.tar.gz, next to the directory it packs. It used
// to write <run-dir-name>.tar.gz to the current directory: the run directory
// is named by the second the run started, so two runs started in the same
// second overwrote each other's archive even with different -output-dir
// values, and the loss was silent.
func createArchiveWithTimestamp(specificDir string) error {
	archiveName := filepath.Clean(specificDir) + ".tar.gz"
	// One directory: configuration/ now lives inside the run directory
	// along with every other artefact, so there is nothing else to add.
	return internal.CreateArchive(archiveName, specificDir)
}

// resolveLocalCollector decides whether to run one of the two collectors
// that read the LOCAL filesystem (host facts, server log files), returning
// skip=true when it should not run.
//
// The default is mode-dependent because these collectors describe the
// machine the tool executes on:
//
//   - onprem — that machine IS the ClickHouse server, so collect (on).
//   - cloud  — ClickHouse Cloud is managed and reached over the network, so
//     the local /proc and /var/log describe the operator's laptop or
//     bastion. Collecting them would put confidently wrong data in a
//     support archive, which is worse than collecting nothing (off).
//   - gov    — never, at any setting: hostnames, mount paths, process
//     command lines and log bodies are exactly what gov hashing protects,
//     and none of them can be hashed while staying useful.
//
// "on" forces collection anyway (e.g. cloud mode against a self-managed
// node), except in gov where the refusal is absolute.
func resolveLocalCollector(setting, mode, name string) (skip bool, err error) {
	// Normalise the mode here as well as at the call site. The caller is
	// expected to pass the post-getUserInput value, but this function
	// gates a gov privacy guarantee — it must not depend on every future
	// caller remembering that ("GOV" once slipped past the == "gov" check).
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch strings.ToLower(strings.TrimSpace(setting)) {
	case "off":
		return true, nil
	case "on":
		if mode == "gov" {
			return true, fmt.Errorf("--%s=on is not allowed in gov mode "+
				"(host facts and log bodies contain identifiers that cannot be hashed)", name)
		}
		if mode == "cloud" {
			fmt.Printf("Warning: --%s=on in cloud mode collects facts about the machine "+
				"running this tool, not the managed ClickHouse nodes.\n", name)
		}
		return false, nil
	case "auto", "":
		return mode != "onprem", nil
	default:
		return true, fmt.Errorf("--%s must be auto, on or off (got %q)", name, setting)
	}
}

// describeWindow renders the resolved --from / --to window for the
// operator, spelling out which end fell back to the query's own default
// so a half-specified window is not mistaken for a full one.
// defaultWindows is what a query's own {from:<default>} covers in a full run.
const defaultWindows = "7 days for most log tables, 3 days for part_log and metric_log_coordination, 1 day for text_log and zookeeper_log"

// crashLogNote: system.crash_log has no time window in any run — every
// crash the table retains is collected (gov: the latest 100) — so no window
// on this line may be read as covering it.
const crashLogNote = "crash_log is not windowed (every retained crash)"

// windowNote is the window: line of execution_log.txt — what the collectors
// actually covered. An essential collection caps every default look-back to
// EssentialLookback, counted back from now (query.expandWindowPlaceholders);
// an explicit -from always wins.
func windowNote(from, to time.Time, essential bool) string {
	if !from.IsZero() || !essential {
		if from.IsZero() && to.IsZero() {
			return "each query's own default look-back (" + defaultWindows + "); " + crashLogNote
		}
		return describeWindow(from, to) + "; " + crashLogNote
	}
	return cappedWindow(to) + " for every time-windowed log table (essential collection; -collect full uses each query's own default look-back); " + crashLogNote
}

// cappedWindow is the essential window: EssentialLookback back from now,
// closed at -to when it was given.
func cappedWindow(to time.Time) string {
	last := fmt.Sprintf("the last %.0f hours", collectmode.EssentialLookback.Hours())
	if to.IsZero() {
		return last
	}
	return last + " (from now) → " + to.UTC().Format("2006-01-02 15:04:05 UTC")
}

// switchedWindowNote is the window: line of a full run that switched to
// essential mid-run: the collectors before the switch used their defaults,
// the ones after it at most EssentialLookback — both closed at -to when it
// was given. An explicit -from is unchanged by the switch.
func switchedWindowNote(from, to time.Time) string {
	if !from.IsZero() {
		return describeWindow(from, to) + "; " + crashLogNote
	}
	before := "each query's own default look-back (" + defaultWindows + ")"
	if !to.IsZero() {
		before = describeWindow(from, to)
	}
	return before + " until the switch to essential, " + cappedWindow(to) + " after it; " + crashLogNote
}

func describeWindow(from, to time.Time) string {
	const layout = "2006-01-02 15:04:05 UTC"
	switch {
	case from.IsZero():
		return "each query's own default start → " + to.UTC().Format(layout)
	case to.IsZero():
		return from.UTC().Format(layout) + " → now"
	default:
		return from.UTC().Format(layout) + " → " + to.UTC().Format(layout)
	}
}

// govWithholdsConfig reports whether configuration collection must be
// withheld for this mode. Separate and mode-normalising for the same
// reason as resolveLocalCollector: it gates a gov privacy guarantee, and
// "-mode GOV" once slipped a collector past a bare == "gov" comparison.
func govWithholdsConfig(mode string) bool {
	return strings.ToLower(strings.TrimSpace(mode)) == "gov"
}

// cloudSkipsConfig reports whether cloud mode should skip configuration
// collection: it does when no -config-dir was given, because the tool is
// not running on the ClickHouse server and the default path would only
// produce a "directory does not exist" notice. An explicit -config-dir is
// honoured, the same opt-in that -host-info=on / -logs=on give the other
// local-filesystem collectors in cloud mode. Normalises the mode itself
// for the same reason resolveLocalCollector does.
func cloudSkipsConfig(mode, configDir string) bool {
	return strings.ToLower(strings.TrimSpace(mode)) == "cloud" && strings.TrimSpace(configDir) == ""
}

// dashboardDecision reports whether to build dashboard.html, and why not when
// the answer is no. Extracted from the call site purely so the gov refusal is
// testable: it is a disclosure rule, and an inline switch is one careless
// refactor away from silently shipping a gov dashboard.
//
// Gov mode NEVER gets a dashboard. Its panels are built in Go and select raw
// identifiers — database and table names for up to 2000 tables, disk paths,
// users, and server-generated text like last_exception and last_error_message —
// which are exactly the values queries.gov/*.sql hashes. The file lands in the
// same support-bound archive as those hashed results, so shipping it would
// defeat the hashing. Hashing every panel is the follow-up that would restore
// it; until then the answer is no.
func dashboardDecision(skipDashboard bool, mode string) (generate bool, skipReason string) {
	// An explicit --skip-dashboard is reported first: a user who asked to skip
	// it should be told their flag was honoured, not that gov policy withheld
	// it. Same outcome either way.
	if skipDashboard {
		return false, "Skipping HTML dashboard (--skip-dashboard)."
	}
	// Normalise here as well as at the call site, for the same reason
	// resolveLocalCollector does: this gates a disclosure rule and must not
	// depend on every future caller having already lowercased the mode
	// ("GOV" once slipped past a == "gov" check elsewhere in this file).
	if strings.ToLower(strings.TrimSpace(mode)) == "gov" {
		return false, "Skipping HTML dashboard in gov mode: its panels select raw identifiers " +
			"(table names, disk paths, users, exception text) that cannot be hashed, and the " +
			"dashboard is part of the support-bound archive."
	}
	return true, ""
}

// Outcomes of the pre-collection visibility probe (SELECT count() FROM
// system.databases WHERE name NOT IN (system, …)).
type visibilityVerdict int

const (
	visibilityOK      visibilityVerdict = iota // at least one user database is visible
	visibilityNone                             // query ran, count is 0: SELECT on system.* without the SHOW grants
	visibilityDenied                           // the server refused the query itself with Code: 497 / ACCESS_DENIED
	visibilityUnknown                          // any other error: network, timeout, a server that could not parse it
)

// databaseVisibilityVerdict classifies the probe. Only an explicit access
// denial is a grants problem; every other error means the check could not be
// made, which is a different message with different advice.
func databaseVisibilityVerdict(count string, err error) visibilityVerdict {
	if err != nil {
		if isAccessDenied(err) {
			return visibilityDenied
		}
		return visibilityUnknown
	}
	if strings.TrimSpace(count) == "0" {
		return visibilityNone
	}
	return visibilityOK
}

// isAccessDenied recognises ClickHouse's privilege error in the HTTP client's
// error text: "Code: 497. DB::Exception: …: Not enough privileges. … (ACCESS_DENIED)".
func isAccessDenied(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Code: 497") || strings.Contains(msg, "ACCESS_DENIED")
}

// collectorStatus says, per collector without a file, why: the alert checks
// report "not applicable: skipped (reason)" instead of a clean result.
func collectorStatus(rec *runlog.Recorder) map[string]bundle.Status {
	out := map[string]bundle.Status{}
	for _, e := range rec.Entries() {
		if e.Stage != "collector" || (e.Status != "skipped" && e.Status != "failed") {
			continue
		}
		// A table this server does not have (text_log disabled, crash_log on
		// a server that never crashed) is not a failure: "not collected",
		// like a collector gated by version.
		if e.Status == "failed" && strings.Contains(e.Error, "UNKNOWN_TABLE") {
			continue
		}
		reason := e.Extra
		if e.Status == "failed" && e.Error != "" {
			reason = e.Error
		}
		out[strings.TrimSuffix(e.Name, ".sql")] = bundle.Status{State: e.Status, Reason: reason}
	}
	return out
}

// serverSettingsFromRun reads the collected system.server_settings (23.3+)
// for the merge report; nil without it (older server, other output format).
func serverSettingsFromRun(runDir string) []config.ServerSetting {
	rows, err := bundle.Open(runDir, nil).Rows("system.server_settings")
	if err != nil {
		return nil
	}
	out := make([]config.ServerSetting, 0, len(rows))
	for _, r := range rows {
		out = append(out, config.ServerSetting{Name: r.Str("name"), Value: r.Str("value"),
			ChangeableWithoutRestart: r.Str("changeable_without_restart")})
	}
	return out
}

func serverPathFrom(settings []config.ServerSetting) string {
	for _, s := range settings {
		if s.Name == "path" {
			return s.Value
		}
	}
	return ""
}

// collectRunningConfig adds the configuration the server actually runs —
// the merged config.xml and users.xml in preprocessed_configs/, sanitised
// like every other file — and the merge report comparing it with the
// sources collected beside it.
func collectRunningConfig(configDest, sourceRoot, preprocessedDir string, settings []config.ServerSetting, started time.Time) {
	if preprocessedDir == "" {
		return
	}
	// config.xml and users.xml are rewritten on separate reloads: each
	// group is judged against its own merged file.
	written := map[string]time.Time{}
	for _, g := range []string{"config", "users"} {
		if fi, err := os.Stat(filepath.Join(preprocessedDir, g+".xml")); err == nil {
			written[g] = fi.ModTime()
		}
	}
	if len(written) == 0 {
		fmt.Printf("Merged configuration not collected: %s has no readable config.xml / users.xml\n", preprocessedDir)
	} else if err := config.NewCollector().Collect(preprocessedDir, filepath.Join(configDest, "preprocessed"), false); err != nil {
		fmt.Printf("Warning: merged configuration not collected: %v\n", err)
	}
	if _, err := os.Stat(configDest); err != nil {
		return // nothing collected at all: no report
	}
	// The copies are new files: the originals' times say what changed
	// since the server started.
	times := map[string]time.Time{}
	for _, f := range config.SourceFiles(sourceRoot) {
		if fi, err := os.Stat(f); err == nil {
			if rel, err := filepath.Rel(sourceRoot, f); err == nil {
				times[rel] = fi.ModTime()
			}
		}
	}
	report := config.MergeReport(configDest, settings, written, started, times)
	if err := os.WriteFile(filepath.Join(configDest, "merge_report.txt"), []byte(report), 0600); err != nil {
		fmt.Printf("Warning: merge report not written: %v\n", err)
		return
	}
	fmt.Printf("Configuration merge report: %s\n", filepath.Join(configDest, "merge_report.txt"))
}

// applyTLS sets -ca-cert / -insecure on the client and returns the
// execution log's tls: note ("" when neither was given). Over plain http
// they mean nothing and are ignored with a note; -insecure wins over
// -ca-cert and is warned about, since the server is then not authenticated.
func applyTLS(client *pkg.ClickHouseClient, protocol string, o pkg.TLSOptions) (string, error) {
	if o == (pkg.TLSOptions{}) {
		return "", nil
	}
	if protocol != "https" {
		fmt.Println("Note: -ca-cert and -insecure apply to https only; ignored with -protocol " + protocol + ".")
		return "", nil
	}
	if o.Insecure && o.CAFile != "" {
		fmt.Println("Note: -insecure skips verification, so -ca-cert is not used.")
	}
	if err := client.SetTLS(o); err != nil {
		return "", err
	}
	if o.Insecure {
		fmt.Println("Warning: -insecure — the server's TLS certificate is NOT verified: the connection is " +
			"encrypted but anyone in the path could impersonate the server. Prefer -ca-cert <file>.")
		return "certificate verification disabled (-insecure)", nil
	}
	return "server certificate verified against the system roots and -ca-cert", nil
}
