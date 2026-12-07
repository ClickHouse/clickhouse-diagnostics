package manifest

import "regexp"

// Mirrors of lists the collectors keep unexported. The manifest must not
// change the collectors, so it carries its own copy; sync_test.go reads the
// collectors' source and fails when a copy here no longer matches.

// hostPath is one local path host_info.json is built from. Path may contain
// <pid> (any process), <server-pid> (the ClickHouse server only), <mount>
// (each non-pseudo mount point) or <cgroup> (the server's cgroup path).
type hostPath struct{ Path, Access, Purpose string }

// hostReadPaths mirrors the paths internal/hostinfo reads.
var hostReadPaths = []hostPath{
	{"/proc", "stat", "detect a Linux host"},
	{"/proc/sys/kernel/osrelease", "read", "kernel version"},
	{"/proc/version", "read", "kernel build string"},
	{"/etc/os-release", "read", "distribution name and version"},
	{"/usr/lib/os-release", "read", "distribution name and version (fallback)"},
	{"/proc/uptime", "read", "host uptime"},
	{"/proc/cpuinfo", "read", "CPU model, core count and selected CPU flags"},
	{"/proc/loadavg", "read", "load average"},
	{"/proc/meminfo", "read", "memory and swap totals"},
	{"/proc", "list", "enumerate processes to find the top consumers by RSS"},
	{"/proc/<pid>/stat", "read", "process name, state and RSS (every process)"},
	{"/proc/<pid>/cmdline", "read", "command line: argv[0] only for non-ClickHouse processes; ClickHouse arguments with secret-looking names redacted"},
	{"/sys/kernel/mm/transparent_hugepage/enabled", "read", "THP setting"},
	{"/sys/kernel/mm/transparent_hugepage/defrag", "read", "THP defrag setting"},
	{"/proc/sys/vm/swappiness", "read", "kernel tunable"},
	{"/proc/sys/vm/overcommit_memory", "read", "kernel tunable"},
	{"/proc/sys/vm/max_map_count", "read", "kernel tunable"},
	{"/proc/sys/fs/nr_open", "read", "kernel tunable"},
	{"/proc/sys/fs/file-max", "read", "kernel tunable"},
	{"/proc/<server-pid>/limits", "read", "ClickHouse open-files and process limits"},
	{"/proc/<server-pid>/cgroup", "read", "ClickHouse cgroup path"},
	{"/sys/fs/cgroup/<cgroup>/memory.max", "read", "cgroup v2 memory limit (walks up the tree)"},
	{"/sys/fs/cgroup/<cgroup>/cpu.max", "read", "cgroup v2 CPU limit (walks up the tree)"},
	{"/sys/fs/cgroup/memory/<cgroup>/memory.limit_in_bytes", "read", "cgroup v1 memory limit"},
	{"/sys/fs/cgroup/cpu/<cgroup>/cpu.cfs_quota_us", "read", "cgroup v1 CPU quota"},
	{"/sys/fs/cgroup/memory.max", "read", "cgroup v2 memory limit (fallback)"},
	{"/sys/fs/cgroup/memory/memory.limit_in_bytes", "read", "cgroup v1 memory limit (fallback)"},
	{"/sys/fs/cgroup/cpu.max", "read", "cgroup v2 CPU limit (fallback)"},
	{"/sys/fs/cgroup/cpu/cpu.cfs_quota_us", "read", "cgroup v1 CPU quota (fallback)"},
	{"/proc/mounts", "read", "mount table"},
	{"/etc/mtab", "read", "mount table (fallback)"},
	{"<mount>", "stat", "mount point exists"},
	{"<mount>", "statfs", "capacity and free space of each real filesystem"},
}

// Mirrors of internal/hostinfo.
var (
	hostMaxProcesses    = 25  // maxProcs
	hostMaxCmdlineBytes = 300 // readCmdline's max
	hostSecretArg       = `(?i)^--?[^=]*(password|secret|token|credential|access[-_]?key|api[-_]?key)[^=]*`
	hostPseudoFS        = []string{
		"autofs", "binfmt_misc", "bpf", "cgroup", "cgroup2", "configfs", "debugfs", "devpts", "devtmpfs",
		"efivarfs", "fuse.gvfsd-fuse", "fusectl", "hugetlbfs", "mqueue", "nsfs", "proc", "pstore", "ramfs",
		"rpc_pipefs", "securityfs", "selinuxfs", "squashfs", "sysfs", "tracefs",
	}
)

// Mirror of config.IsConfigFile's extensions.
var configExtensions = []string{".xml", ".yaml", ".yml", ".conf"}

// Mirrors of internal/logfiles: wanted() and defaultMaxBytes.
var (
	logSuffixes     = []string{".log"}
	archiveSuffixes = []string{".gz", ".zst"}
	logDefaultMaxMB = 50
)

// keeperNeverSent are the four-letter words internal/keeper documents as
// never sent: the first eight have side effects, the rest list client
// addresses or sessions.
var keeperNeverSent = []string{"csnp", "rqld", "ydld", "rcvr", "srst", "crst", "rclc", "clrs", "stat", "cons", "dump", "wchc", "wchp"}

// Mirror of pkg.ClickHouseClient's URL settings, in order.
// max_execution_time carries -query-timeout in seconds (default 240).
var pinnedSettings = []Setting{
	{"readonly", "1"},
	{"output_format_json_quote_64bit_integers", "1"},
	{"max_execution_time", "240"},
	{"cancel_http_readonly_queries_on_client_close", "1"},
	{"enable_http_compression", "1"},
}

// Mirror of cmd/collect_mode.go gentleSettings.
var gentleSettings = []Setting{
	{"max_threads", "2"},
	{"max_memory_usage", "1073741824"},
	{"priority", "10"},
}

// Mirrors of internal/collection: sensitiveExactNames, sensitiveFragments,
// credentialPatterns (names) and positionalSecrets (keys).
var (
	configSensitiveNames = []string{
		"account_key", "account_name", "client_id", "connection_string", "role_arn",
		"role_session_name", "session_token", "storage_account_url", "tenant_id",
	}
	configSensitiveFragments = []string{
		"password", "passwd", "secret", "credential", "token", "private_key", "privatekey",
		"api_key", "apikey", "access_key", "accesskey", "service_account",
	}
	credentialPatternNames = []string{
		"pem_private_key", "url_basic_auth", "aws_access_key_id", "aws_temp_access_key_id", "jwt",
		"bcrypt_hash", "long_hex", "long_base64", "keyword_value_eq", "keyword_value_quoted",
	}
	sqlCredentialFunctions = []string{
		"azure", "azureblobstorage", "azurequeue", "cosn", "deltalake", "deltalakecluster",
		"externaldistributed", "gcs", "hudi", "hudicluster", "iceberg", "icebergcluster", "icebergs3",
		"icebergs3cluster", "materializedmysql", "materializedpostgresql", "mongodb", "mysql", "oss",
		"postgresql", "redis", "remote", "remotesecure", "s3", "s3cluster", "s3queue",
	}
)

// stripComments mirrors the comment regexes of internal/query/validator.go.
var (
	reBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	reLineComment  = regexp.MustCompile(`(?m)--[^\n]*$`)
)

func stripComments(sql string) string {
	return reLineComment.ReplaceAllString(reBlockComment.ReplaceAllString(sql, " "), " ")
}
