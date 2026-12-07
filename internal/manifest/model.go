// Package manifest builds the security manifest: an offline inventory of
// everything clickhouse-diagnostic reads, sends and writes, for a customer's
// security review before the tool is run. It needs no server — it walks the
// shipped query and alert trees and the access registries the collectors
// export — and renders a summary (Markdown) and an exhaustive record (JSON).
package manifest

// SchemaVersion is bumped when a field of the JSON changes meaning or is
// removed; adding a field does not bump it.
const SchemaVersion = 1

// Manifest is the exhaustive record, serialised as security-manifest.json.
type Manifest struct {
	SchemaVersion int    `json:"schema_version"`
	Tool          string `json:"tool"`
	// InputsSHA256 identifies the query and alert files the manifest was
	// built from: sha256 over every file's path and sha256, in path order.
	InputsSHA256 string   `json:"inputs_sha256"`
	Scope        []string `json:"scope"`

	Connection    Connection      `json:"connection"`
	Grants        []Grant         `json:"grants"`
	Modes         []ModeInventory `json:"modes"`
	QueryAnalysis []ModeInventory `json:"query_analysis"`
	Alerts        []AlertRule     `json:"alerts"`
	GoQueries     []GoQuery       `json:"go_queries"`
	Filesystem    []FileAccess    `json:"filesystem"`
	Network       []NetworkAccess `json:"network"`
	EnvVars       []EnvVar        `json:"env_vars"`
	Processes     []ProcessAccess `json:"processes"`
	Outputs       []Output        `json:"outputs"`
	Redaction     Redaction       `json:"redaction"`
	Gating        []Gate          `json:"gating"`
	Flags         []Flag          `json:"flags"`
	Caveats       []string        `json:"caveats"`
}

// Connection describes how the tool reaches ClickHouse.
type Connection struct {
	Transport           string               `json:"transport"`
	DefaultPorts        map[string]string    `json:"default_ports"`
	Authentication      string               `json:"authentication"`
	CredentialSources   []string             `json:"credential_sources"`
	TLS                 []string             `json:"tls"`
	PinnedSettings      []Setting            `json:"pinned_settings"`
	ConditionalSettings []ConditionalSetting `json:"conditional_settings"`
	Timeouts            []string             `json:"timeouts"`
	ImplicitEnvironment []string             `json:"implicit_environment"`
}

// Setting is a ClickHouse query setting sent with every request.
type Setting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ConditionalSetting is sent only in some runs.
type ConditionalSetting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	When  string `json:"when"`
}

// Grant is one GRANT statement the diagnostic user needs.
type Grant struct {
	Modes     []string `json:"modes"`
	Statement string   `json:"statement"`
	Why       string   `json:"why"`
	IfMissing string   `json:"if_missing"`
}

// ModeInventory is every collector query of one mode (or of query analysis
// in one mode), with each version variant.
type ModeInventory struct {
	Mode        string      `json:"mode"`
	Directory   string      `json:"directory"`
	Description string      `json:"description"`
	Tables      []TableUse  `json:"tables"`
	Collectors  []Collector `json:"collectors"`
}

// TableUse names a system table and the collectors that read it.
type TableUse struct {
	Table      string   `json:"table"`
	Collectors []string `json:"collectors"`
}

// Collector is one query file name; the bundle file is named after it.
type Collector struct {
	Name     string    `json:"name"`
	Variants []Variant `json:"variants"`
}

// Variant is the file that runs for a range of server versions.
type Variant struct {
	File string `json:"file"`
	// AppliesFrom is the lowest server version the file runs on; the
	// oldest supported version for a root file.
	AppliesFrom string `json:"applies_from"`
	// AppliesBefore is the version a newer file (or no file) takes over;
	// empty when it is the newest.
	AppliesBefore string   `json:"applies_before,omitempty"`
	SHA256        string   `json:"sha256"`
	Tier          string   `json:"tier"`
	NeedsKeeper   bool     `json:"needs_keeper,omitempty"`
	Tables        []string `json:"tables"`
	OutputColumns []Column `json:"output_columns"`
	// RedactedColumns are scrubbed of credentials by the tool before the
	// result is written (jsonl output only).
	RedactedColumns []string `json:"redacted_columns,omitempty"`
	SQL             string   `json:"sql"`
}

// Column is one column of a query's result: what reaches the bundle.
type Column struct {
	Name  string `json:"name"`
	Expr  string `json:"expr,omitempty"`
	Class string `json:"class"`
}

// Column classes.
const (
	ClassFreeText   = "free_text"  // may quote customer SQL, DDL, log text or error text
	ClassIdentifier = "identifier" // names a database, table, user, host or path
	ClassHashed     = "hashed"     // salted SHA-256 of an identifier (gov)
	ClassMetadata   = "metadata"   // counters, sizes, timestamps, settings, states
)

// AlertRule is one alert rule file.
type AlertRule struct {
	Name          string   `json:"name"`
	Title         string   `json:"title"`
	Severity      string   `json:"severity"`
	File          string   `json:"file"`
	AppliesFrom   string   `json:"applies_from"`
	AppliesBefore string   `json:"applies_before,omitempty"`
	SHA256        string   `json:"sha256"`
	Modes         []string `json:"modes"`
	Tier          string   `json:"tier,omitempty"`
	Needs         string   `json:"needs,omitempty"`
	Check         string   `json:"check,omitempty"`
	Source        []string `json:"source,omitempty"`
	SendsSQL      string   `json:"sends_sql"`
	Tables        []string `json:"tables"`
	// InvestigateTables are read by the follow-up queries shown to the
	// customer in the dashboard; the tool never runs them.
	InvestigateTables []string `json:"investigate_tables,omitempty"`
	Query             string   `json:"query"`
}

// GoQuery is SQL built in the tool's code rather than shipped as a file.
type GoQuery struct {
	ID       string   `json:"id"`
	Location string   `json:"location"`
	When     string   `json:"when"`
	DryRun   bool     `json:"sent_in_dry_run"`
	Tables   []string `json:"tables"`
	SQL      string   `json:"sql,omitempty"`
	Purpose  string   `json:"purpose"`
}

// FileAccess is a local path the tool reads.
type FileAccess struct {
	Area      string `json:"area"`
	Path      string `json:"path"`
	Access    string `json:"access"`
	Purpose   string `json:"purpose"`
	When      string `json:"when"`
	Limits    string `json:"limits,omitempty"`
	Redaction string `json:"redaction,omitempty"`
}

// NetworkAccess is a connection the tool (or the dashboard) opens.
type NetworkAccess struct {
	Destination string `json:"destination"`
	Protocol    string `json:"protocol"`
	Port        string `json:"port"`
	Initiator   string `json:"initiator"`
	When        string `json:"when"`
	Sends       string `json:"sends"`
}

// EnvVar is an environment variable the tool reads.
type EnvVar struct {
	Name     string `json:"name"`
	Explicit bool   `json:"explicit"`
	Purpose  string `json:"purpose"`
}

// ProcessAccess is a process the tool starts.
type ProcessAccess struct {
	Command     string `json:"command"`
	When        string `json:"when"`
	Environment string `json:"environment"`
}

// Output is a file the tool writes.
type Output struct {
	Path      string `json:"path"`
	Mode      string `json:"mode,omitempty"`
	InArchive bool   `json:"in_archive"`
	Contents  string `json:"contents"`
	When      string `json:"when"`
}

// Redaction lists what the tool removes or hashes before writing.
type Redaction struct {
	ConfigSensitiveNames     []string            `json:"config_sensitive_names"`
	ConfigSensitiveFragments []string            `json:"config_sensitive_fragments"`
	CredentialPatterns       []string            `json:"credential_patterns"`
	SQLCredentialFunctions   []string            `json:"sql_credential_functions"`
	CollectorColumns         map[string][]string `json:"collector_columns"`
	ProcessArgPattern        string              `json:"process_arg_pattern"`
	Gov                      []string            `json:"gov"`
	Notes                    []string            `json:"notes"`
}

// Gate is one area of collection and the modes and flags that switch it.
type Gate struct {
	Area   string `json:"area"`
	Cloud  string `json:"cloud"`
	Onprem string `json:"onprem"`
	Gov    string `json:"gov"`
	Flags  string `json:"flags"`
}

// Flag is one command-line flag of the main command.
type Flag struct {
	Name    string `json:"name"`
	Default string `json:"default"`
	Usage   string `json:"usage"`
}
