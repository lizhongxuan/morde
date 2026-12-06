package config

import (
	"bytes"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	templatedomain "morde/server/internal/domain/template"
)

const maxCloudDSHConcurrentPerOwner = 16
const maxInteractiveModelCallReserve = 99

var workspaceSyncImagePattern = regexp.MustCompile(`^(?:[A-Za-z0-9][A-Za-z0-9._:/-]*@)?sha256:[a-f0-9]{64}$`)
var workspaceSyncRelayTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)

type Config struct {
	Instance          string            `yaml:"instance"`
	Listen            Listen            `yaml:"listen"`
	HTTP              HTTP              `yaml:"http"`
	Domains           Domains           `yaml:"domains"`
	Database          Database          `yaml:"database"`
	Security          Security          `yaml:"security"`
	Orchestrator      Orchestrator      `yaml:"orchestrator"`
	Templates         Templates         `yaml:"templates"`
	Hosts             Hosts             `yaml:"hosts"`
	Capacity          Capacity          `yaml:"capacity"`
	Reconciler        Reconciler        `yaml:"reconciler"`
	Storage           Storage           `yaml:"storage"`
	WorkspaceStorage  WorkspaceStorage  `yaml:"workspace_storage"`
	WorkspaceSyncNode WorkspaceSyncNode `yaml:"workspace_sync_node"`
	SiteStorage       SiteStorage       `yaml:"site_storage"`
	Models            Models            `yaml:"models"`
	CloudDSH          CloudDSH          `yaml:"cloud_dsh"`
	Gateway           Gateway           `yaml:"gateway"`
	MCP               MCP               `yaml:"mcp"`
	PortalWeb         PortalWeb         `yaml:"portal_web"`
	Log               Log               `yaml:"log"`
	IOSPush           IOSPush           `yaml:"ios_push"`
}

// IOSPush is opt-in and fixed to one signing environment per deployment.
type IOSPush struct {
	Enabled     bool   `yaml:"enabled"`
	Environment string `yaml:"environment"`
	TeamID      string `yaml:"team_id"`
	KeyID       string `yaml:"key_id"`
	KeyFile     string `yaml:"key_file"`
	Topic       string `yaml:"topic"`
}

type Listen struct {
	API     string `yaml:"api"`
	Gateway string `yaml:"gateway"`
	Metrics string `yaml:"metrics"`
}

type HTTP struct {
	ReadHeaderTimeout time.Duration `yaml:"read_header_timeout"`
	ReadTimeout       time.Duration `yaml:"read_timeout"`
	WriteTimeout      time.Duration `yaml:"write_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"`
	APIMaxBodyBytes   int64         `yaml:"api_max_body_bytes"`
	MCPMaxBodyBytes   int64         `yaml:"mcp_max_body_bytes"`
}

type Domains struct {
	Scheme       string `yaml:"scheme"`
	Portal       string `yaml:"portal"`
	HostSuffix   string `yaml:"host_suffix"`
	CookieSecure bool   `yaml:"cookie_secure"`
}

type Database struct {
	DSN      string `yaml:"dsn"`
	MaxConns int32  `yaml:"max_conns"`
}

type Security struct {
	DataKeyFile    string        `yaml:"data_key_file"`
	CookieKeyFile  string        `yaml:"cookie_key_file"`
	SessionTTL     time.Duration `yaml:"session_ttl"`
	TicketTTL      time.Duration `yaml:"ticket_ttl"`
	HostCookieTTL  time.Duration `yaml:"host_cookie_ttl"`
	LoginRateLimit string        `yaml:"login_rate_limit"`
}

type Orchestrator struct {
	Profiles map[string]Profile `yaml:"profiles"`
}

type Profile struct {
	Name             string        `yaml:"-"`
	BaseURL          string        `yaml:"base_url"`
	APIKey           string        `yaml:"api_key"`
	RequestTimeout   time.Duration `yaml:"request_timeout"`
	NetworkGuardPath string        `yaml:"network_guard_path"`
	// Enable only after this profile's provider and runtime enforce NetworkPolicy.
	NetworkPolicyEnabled bool `yaml:"network_policy_enabled"`
}

type Templates struct {
	Dir     string `yaml:"dir"`
	Default string `yaml:"default"`
}

type Hosts struct {
	ReadyTimeout      time.Duration `yaml:"ready_timeout"`
	ReadyPollInterval time.Duration `yaml:"ready_poll_interval"`
	RuntimePortalURL  string        `yaml:"runtime_portal_url"`
}

type Capacity struct {
	CPUMilli int64 `yaml:"cpu_milli"`
	MemMiB   int64 `yaml:"mem_mib"`
}

type Reconciler struct {
	Interval              time.Duration `yaml:"interval"`
	RenewBefore           time.Duration `yaml:"renew_before"`
	ActivityFlushInterval time.Duration `yaml:"activity_flush_interval"`
}

type Storage struct {
	Driver        string `yaml:"driver"`
	DockerHost    string `yaml:"docker_host"`
	DockerDataDir string `yaml:"docker_data_dir"`
	MinFreeBytes  int64  `yaml:"min_free_bytes"`
}

type WorkspaceStorage struct {
	RootDir           string `yaml:"root_dir"`
	MaxWorkspaceBytes int64  `yaml:"max_workspace_bytes"`
	MaxOwnerBytes     int64  `yaml:"max_owner_bytes"`
	MinFreeBytes      int64  `yaml:"min_free_bytes"`
}

type WorkspaceSyncNode struct {
	Enabled                                  bool     `yaml:"enabled"`
	ProjectUploadEnabled                     bool     `yaml:"project_upload_enabled"`
	AgentWorkspaceHostMountEnabled           bool     `yaml:"agent_workspace_host_mount_enabled"`
	AgentWorkspaceLiveDirectorySourceEnabled bool     `yaml:"agent_workspace_live_directory_source_enabled"`
	DataRoot                                 string   `yaml:"data_root"`
	ImageDigest                              string   `yaml:"image_digest"`
	RelayImageDigest                         string   `yaml:"relay_image_digest"`
	RelayPublicAddress                       string   `yaml:"relay_public_address"`
	RelayBindAddress                         string   `yaml:"relay_bind_address"`
	RelayToken                               string   `yaml:"relay_token"`
	RelayStateRoot                           string   `yaml:"relay_state_root"`
	StateRoot                                string   `yaml:"state_root"`
	WorkspaceRoot                            string   `yaml:"workspace_root"`
	QuotaSocketRoot                          string   `yaml:"quota_socket_root"`
	RelayContainerName                       string   `yaml:"relay_container_name"`
	ProtectedStorageRoots                    []string `yaml:"protected_storage_roots"`
}

func (c *WorkspaceSyncNode) setDefaults() {
	*c = WorkspaceSyncNode{
		Enabled: true, ProjectUploadEnabled: true,
		AgentWorkspaceHostMountEnabled: true, AgentWorkspaceLiveDirectorySourceEnabled: true,
	}
}

type SiteStorage struct {
	RootDir         string `yaml:"root_dir"`
	MaxReleaseBytes int64  `yaml:"max_release_bytes"`
	MaxOwnerBytes   int64  `yaml:"max_owner_bytes"`
	MinFreeBytes    int64  `yaml:"min_free_bytes"`
}

type Models struct {
	AllowedHosts                 []string           `yaml:"allowed_hosts"`
	ProxyURL                     string             `yaml:"proxy_url"`
	ProjectRates                 []ProjectModelRate `yaml:"project_rates"`
	GPT6LunaMaxReasoning         bool               `yaml:"gpt6_luna_max_reasoning"`
	InteractiveModelCallReserve  int                `yaml:"interactive_model_call_reserve"`
	OutputBudgetAdmissionEnabled bool               `yaml:"output_budget_admission_enabled"`
	OutputBudgetShadow           OutputBudgetShadow `yaml:"output_budget_shadow"`
}

func (c *Models) setDefaults() {
	c.InteractiveModelCallReserve = 1
}

// OutputBudgetShadow carries a reviewed per-route output-budget strategy.
// When Enabled is false, a populated Routes table remains inert for Task
// admission and shadow metrics, but can supply the explicit long_form goal.
type OutputBudgetShadow struct {
	Enabled         bool                      `yaml:"enabled"`
	SampleRate      float64                   `yaml:"sample_rate"`
	StrategyVersion string                    `yaml:"strategy_version"`
	Routes          []OutputBudgetShadowRoute `yaml:"routes"`
}

type OutputBudgetShadowRoute struct {
	BaseURL string                    `yaml:"base_url"`
	Model   string                    `yaml:"model"`
	Stages  []OutputBudgetShadowStage `yaml:"stages"`
}

type OutputBudgetShadowStage struct {
	Stage         string `yaml:"stage"`
	GoalTokens    int64  `yaml:"goal_tokens"`
	MinimumTokens int64  `yaml:"minimum_tokens"`
}

type ProjectModelRate struct {
	ModelID                string `yaml:"model_id"`
	Provider               string `yaml:"provider"`
	Model                  string `yaml:"model"`
	Currency               string `yaml:"currency"`
	Version                int64  `yaml:"version"`
	InputMicrosPerMillion  int64  `yaml:"input_micros_per_million"`
	OutputMicrosPerMillion int64  `yaml:"output_micros_per_million"`
}

func (r ProjectModelRate) Snapshot() project.RateSnapshot {
	return project.RateSnapshot{ModelID: r.ModelID, Provider: r.Provider, Model: r.Model, Currency: r.Currency,
		Version: r.Version, InputMicrosPerMillion: r.InputMicrosPerMillion, OutputMicrosPerMillion: r.OutputMicrosPerMillion}
}

type CloudDSH struct {
	Enabled               bool          `yaml:"enabled"`
	OutputCaptureEnabled  bool          `yaml:"output_capture_enabled"`
	MaxConcurrentRoutes   int           `yaml:"max_concurrent_routes"`
	MaxConcurrentTasks    int           `yaml:"max_concurrent_tasks"`
	MaxConcurrentPerOwner int           `yaml:"max_concurrent_tasks_per_owner"`
	DockerHost            string        `yaml:"docker_host"`
	Image                 string        `yaml:"image"`
	NodePath              string        `yaml:"node_path"`
	ScriptPath            string        `yaml:"script_path"`
	SupervisorID          string        `yaml:"supervisor_id"`
	SupervisorKeyFile     string        `yaml:"supervisor_key_file"`
	GuardianSocket        string        `yaml:"guardian_socket"`
	GuardianPublicKeyFile string        `yaml:"guardian_public_key_file"`
	BuiltinSearch         BuiltinSearch `yaml:"builtin_search"`
}

func (c *CloudDSH) setDefaults() {
	*c = CloudDSH{
		Enabled: true, MaxConcurrentRoutes: 16, MaxConcurrentTasks: 4, MaxConcurrentPerOwner: 4,
		BuiltinSearch: BuiltinSearch{Enabled: true, MaxConcurrent: 4},
	}
}

type BuiltinSearch struct {
	Enabled       bool   `yaml:"enabled"`
	NodePath      string `yaml:"node_path"`
	ScriptPath    string `yaml:"script_path"`
	SearxngURL    string `yaml:"searxng_url"`
	MaxConcurrent int    `yaml:"max_concurrent"`
}

type PortalWeb struct {
	Dir string `yaml:"dir"`
}

type Log struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

var durationKeys = map[string]struct{}{
	"read_header_timeout": {}, "read_timeout": {}, "write_timeout": {}, "idle_timeout": {}, "shutdown_timeout": {},
	"session_ttl": {}, "ticket_ttl": {}, "host_cookie_ttl": {},
	"request_timeout": {}, "ready_timeout": {}, "ready_poll_interval": {},
	"upstream_cache_ttl": {}, "credential_cache_ttl": {}, "interval": {}, "renew_before": {}, "activity_flush_interval": {},
	"ttl": {}, "idleTimeout": {},
}

func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	return parseConfig(os.ExpandEnv(string(data)))
}

func parseConfig(data string) (Config, error) {
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(data), &node); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if err := convertDurations(&node, ""); err != nil {
		return Config{}, fmt.Errorf("config.%w", err)
	}
	encoded, err := yaml.Marshal(&node)
	if err != nil {
		return Config{}, fmt.Errorf("encode config: %w", err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(encoded))
	decoder.KnownFields(true)
	var cfg Config
	cfg.CloudDSH.setDefaults()
	cfg.MCP.setDefaults()
	cfg.Models.setDefaults()
	cfg.WorkspaceSyncNode.setDefaults()
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if strings.TrimSpace(cfg.WorkspaceSyncNode.WorkspaceRoot) == "" && filepath.IsAbs(cfg.WorkspaceStorage.RootDir) {
		cfg.WorkspaceSyncNode.WorkspaceRoot = filepath.Join(filepath.Dir(filepath.Clean(cfg.WorkspaceStorage.RootDir)), "workspace-current")
	}
	if strings.TrimSpace(cfg.WorkspaceSyncNode.DataRoot) == "" && filepath.IsAbs(cfg.WorkspaceStorage.RootDir) {
		cfg.WorkspaceSyncNode.DataRoot = filepath.Dir(filepath.Clean(cfg.WorkspaceStorage.RootDir))
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func convertDurations(node *yaml.Node, path string) error {
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			if err := convertDurations(child, path); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		for i := 0; i < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			field := key.Value
			if path != "" {
				field = path + "." + field
			}
			if _, ok := durationKeys[key.Value]; ok {
				_, err := time.ParseDuration(value.Value)
				if err != nil || value.Kind != yaml.ScalarNode {
					return fmt.Errorf("%s must be a duration", field)
				}
				value.Tag = "!!str"
				continue
			}
			if err := convertDurations(value, field); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, child := range node.Content {
			if err := convertDurations(child, path); err != nil {
				return err
			}
		}
	}
	return nil
}

var rateLimitPattern = regexp.MustCompile(`^[1-9][0-9]*/min$`)
var cloudDSHImagePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[a-f0-9]{64}$`)
var cloudDSHSupervisorIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var outputBudgetShadowVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

const maxOutputBudgetShadowTokens int64 = 2_000_000

var outputBudgetShadowStages = [...]string{
	"short_answer", "tool_step", "subtask", "summary", "long_form", "text_continuation",
}

func (strategy OutputBudgetShadow) validate(admissionEnabled ...bool) error {
	adaptiveAdmissionEnabled := len(admissionEnabled) == 1 && admissionEnabled[0]
	hasStrategyConfig := strategy.StrategyVersion != "" || len(strategy.Routes) > 0
	if !strategy.Enabled && !adaptiveAdmissionEnabled && !hasStrategyConfig {
		return nil
	}
	if strategy.Enabled {
		if math.IsNaN(strategy.SampleRate) || math.IsInf(strategy.SampleRate, 0) || strategy.SampleRate <= 0 || strategy.SampleRate > 1 {
			return fmt.Errorf("sample_rate must be greater than 0 and at most 1 when shadow is enabled")
		}
	} else if math.IsNaN(strategy.SampleRate) || math.IsInf(strategy.SampleRate, 0) || strategy.SampleRate < 0 || strategy.SampleRate > 1 {
		return fmt.Errorf("sample_rate must be between 0 and 1")
	}
	if !outputBudgetShadowVersionPattern.MatchString(strategy.StrategyVersion) || strings.TrimSpace(strategy.StrategyVersion) != strategy.StrategyVersion {
		return fmt.Errorf("strategy_version is invalid")
	}
	if len(strategy.Routes) == 0 {
		return fmt.Errorf("routes must contain at least one exact HTTPS model route")
	}

	seenRoutes := make(map[string]struct{}, len(strategy.Routes))
	for _, route := range strategy.Routes {
		parsed, err := url.Parse(route.BaseURL)
		if err != nil || strings.TrimSpace(route.BaseURL) != route.BaseURL || parsed == nil || !strings.EqualFold(parsed.Scheme, "https") ||
			parsed.Opaque != "" || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" ||
			parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" || strings.Contains(route.BaseURL, "#") {
			return fmt.Errorf("routes must use an exact HTTPS base_url without userinfo, query, or fragment")
		}
		if strings.TrimSpace(route.Model) == "" || strings.TrimSpace(route.Model) != route.Model {
			return fmt.Errorf("routes must define a non-empty exact model")
		}
		routeKey := strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host) + strings.TrimRight(parsed.EscapedPath(), "/") + "\x00" + route.Model
		if _, exists := seenRoutes[routeKey]; exists {
			return fmt.Errorf("routes contain a duplicate exact base_url and model")
		}
		seenRoutes[routeKey] = struct{}{}
		if len(route.Stages) != len(outputBudgetShadowStages) {
			return fmt.Errorf("route %q must define all six supported stages exactly once", route.Model)
		}
		seenStages := make(map[string]struct{}, len(route.Stages))
		for _, stage := range route.Stages {
			if !containsOutputBudgetShadowStage(stage.Stage) {
				return fmt.Errorf("route %q contains an unsupported stage %q", route.Model, stage.Stage)
			}
			if _, exists := seenStages[stage.Stage]; exists {
				return fmt.Errorf("route %q contains a duplicate stage %q", route.Model, stage.Stage)
			}
			if stage.MinimumTokens < 1 || stage.MinimumTokens > stage.GoalTokens || stage.GoalTokens < 1 || stage.GoalTokens > maxOutputBudgetShadowTokens {
				return fmt.Errorf("route %q stage %q requires 1 <= minimum_tokens <= goal_tokens <= %d",
					route.Model, stage.Stage, maxOutputBudgetShadowTokens)
			}
			seenStages[stage.Stage] = struct{}{}
		}
		for _, stage := range outputBudgetShadowStages {
			if _, exists := seenStages[stage]; !exists {
				return fmt.Errorf("route %q is missing stage %q", route.Model, stage)
			}
		}
	}
	return nil
}

func containsOutputBudgetShadowStage(value string) bool {
	for _, stage := range outputBudgetShadowStages {
		if value == stage {
			return true
		}
	}
	return false
}

func (c Config) validate() error {
	if c.IOSPush.Enabled && ((c.IOSPush.Environment != "sandbox" && c.IOSPush.Environment != "production") ||
		!filepath.IsAbs(c.IOSPush.KeyFile) || c.IOSPush.TeamID == "" || c.IOSPush.KeyID == "" || c.IOSPush.Topic == "") {
		return fmt.Errorf("ios_push requires sandbox/production, an absolute key_file, team_id, key_id and topic")
	}
	if c.CloudDSH.BuiltinSearch.Enabled {
		search := c.CloudDSH.BuiltinSearch
		parsed, err := url.Parse(search.SearxngURL)
		validEndpoint := false
		if err == nil {
			port, portErr := strconv.Atoi(parsed.Port())
			validEndpoint = portErr == nil && port > 0 && port <= 65535 && parsed.Scheme == "http" &&
				parsed.Hostname() == "127.0.0.1" && parsed.Host == net.JoinHostPort("127.0.0.1", parsed.Port()) && parsed.User == nil &&
				parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == "" && parsed.Opaque == ""
		}
		if !c.CloudDSH.Enabled || !filepath.IsAbs(search.NodePath) || filepath.Clean(search.NodePath) != search.NodePath ||
			!filepath.IsAbs(search.ScriptPath) || filepath.Clean(search.ScriptPath) != search.ScriptPath || search.MaxConcurrent < 1 || search.MaxConcurrent > 16 ||
			!validEndpoint {
			return fmt.Errorf("config.cloud_dsh.builtin_search requires an enabled runtime, fixed executable paths, a loopback SearXNG URL and valid concurrency")
		}
	}
	if strings.TrimSpace(c.Instance) == "" {
		return fmt.Errorf("config.instance is required")
	}
	for name, address := range map[string]string{"listen.api": c.Listen.API, "listen.gateway": c.Listen.Gateway, "listen.metrics": c.Listen.Metrics} {
		if err := validateListenAddress(address); err != nil {
			return fmt.Errorf("config.%s: %w", name, err)
		}
	}
	for _, field := range []struct {
		name  string
		value time.Duration
	}{
		{"http.read_header_timeout", c.HTTP.ReadHeaderTimeout},
		{"http.read_timeout", c.HTTP.ReadTimeout},
		{"http.write_timeout", c.HTTP.WriteTimeout},
		{"http.idle_timeout", c.HTTP.IdleTimeout},
		{"http.shutdown_timeout", c.HTTP.ShutdownTimeout},
	} {
		if field.value <= 0 {
			return fmt.Errorf("config.%s must be positive", field.name)
		}
	}
	if c.HTTP.APIMaxBodyBytes <= 0 || c.HTTP.MCPMaxBodyBytes <= 0 {
		return fmt.Errorf("config.http request body limits must be positive")
	}
	if c.Domains.Scheme != "http" && c.Domains.Scheme != "https" {
		return fmt.Errorf("config.domains.scheme must be http or https")
	}
	if c.Domains.Portal == "" || c.Domains.HostSuffix == "" {
		return fmt.Errorf("config.domains.portal and domains.host_suffix are required")
	}
	if strings.TrimSpace(c.Database.DSN) == "" {
		return fmt.Errorf("config.database.dsn is required")
	}
	if c.Database.MaxConns <= 0 {
		return fmt.Errorf("config.database.max_conns must be positive")
	}
	if c.Security.DataKeyFile == "" || c.Security.CookieKeyFile == "" {
		return fmt.Errorf("config.security key file paths are required")
	}
	for _, field := range []struct {
		name  string
		value time.Duration
	}{
		{"security.session_ttl", c.Security.SessionTTL},
		{"security.ticket_ttl", c.Security.TicketTTL},
		{"security.host_cookie_ttl", c.Security.HostCookieTTL},
	} {
		if field.value <= 0 {
			return fmt.Errorf("config.%s must be positive", field.name)
		}
	}
	if !rateLimitPattern.MatchString(c.Security.LoginRateLimit) {
		return fmt.Errorf("config.security.login_rate_limit is invalid")
	}
	if len(c.Models.AllowedHosts) == 0 {
		return fmt.Errorf("config.models.allowed_hosts must not be empty")
	}
	if c.Models.InteractiveModelCallReserve < 0 || c.Models.InteractiveModelCallReserve > maxInteractiveModelCallReserve {
		return fmt.Errorf("config.models.interactive_model_call_reserve must be between 0 and %d", maxInteractiveModelCallReserve)
	}
	seenModelHosts := make(map[string]struct{}, len(c.Models.AllowedHosts))
	for _, value := range c.Models.AllowedHosts {
		host := strings.ToLower(strings.TrimSpace(value))
		if !validModelOutboundHost(host) {
			return fmt.Errorf("config.models.allowed_hosts contains an invalid DNS name")
		}
		if _, exists := seenModelHosts[host]; exists {
			return fmt.Errorf("config.models.allowed_hosts contains a duplicate host")
		}
		seenModelHosts[host] = struct{}{}
	}
	seenProjectRates := make(map[string]struct{}, len(c.Models.ProjectRates))
	for _, rate := range c.Models.ProjectRates {
		if !domain.ValidModelConnectionID(rate.ModelID) || rate.Snapshot().Validate() != nil {
			return fmt.Errorf("config.models.project_rates contains an invalid rate")
		}
		if _, exists := seenProjectRates[rate.ModelID]; exists {
			return fmt.Errorf("config.models.project_rates contains a duplicate model_id")
		}
		seenProjectRates[rate.ModelID] = struct{}{}
	}
	if err := c.Models.OutputBudgetShadow.validate(c.Models.OutputBudgetAdmissionEnabled); err != nil {
		return fmt.Errorf("config.models.output_budget_shadow: %w", err)
	}
	if len(c.Orchestrator.Profiles) == 0 {
		return fmt.Errorf("config.orchestrator.profiles must not be empty")
	}
	profiles := make([]string, 0, len(c.Orchestrator.Profiles))
	for name, profile := range c.Orchestrator.Profiles {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("config.orchestrator.profiles contains an empty name")
		}
		if strings.TrimSpace(profile.NetworkGuardPath) == "" || !filepath.IsAbs(profile.NetworkGuardPath) {
			return fmt.Errorf("config.orchestrator.profiles.%s.network_guard_path must be an absolute path", name)
		}
		parsed, err := url.Parse(profile.BaseURL)
		portText := ""
		if err == nil && parsed != nil {
			portText = parsed.Port()
		}
		port, portErr := strconv.Atoi(portText)
		if err != nil || parsed == nil || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" || portErr != nil || port < 1 || port > 65535 || (parsed.Path != "" && parsed.Path != "/") || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" || strings.Contains(profile.BaseURL, "#") {
			return fmt.Errorf("config.orchestrator.profiles.%s.base_url must be an http URL to 127.0.0.1 with an explicit port", name)
		}
		if profile.APIKey == "" || profile.RequestTimeout <= 0 {
			return fmt.Errorf("config.orchestrator.profiles.%s api_key and positive request_timeout are required", name)
		}
		profiles = append(profiles, name)
	}
	sort.Strings(profiles)
	if c.Templates.Dir == "" || c.Templates.Default == "" {
		return fmt.Errorf("config.templates.dir and templates.default are required")
	}
	if c.Hosts.ReadyTimeout <= 0 || c.Hosts.ReadyPollInterval <= 0 {
		return fmt.Errorf("config.hosts readiness durations must be positive")
	}
	if c.Capacity.CPUMilli <= 0 || c.Capacity.MemMiB <= 0 {
		return fmt.Errorf("config.capacity limits must be positive")
	}
	if c.Reconciler.Interval <= 0 || c.Reconciler.RenewBefore <= 0 || c.Reconciler.ActivityFlushInterval <= 0 {
		return fmt.Errorf("config.reconciler durations must be positive")
	}
	if c.Storage.Driver != "docker" {
		return fmt.Errorf("config.storage.driver must be docker")
	}
	if c.Storage.Driver == "docker" {
		if c.Storage.DockerHost == "" {
			return fmt.Errorf("config.storage.docker_host is required for docker storage")
		}
		if strings.TrimSpace(c.Storage.DockerDataDir) == "" || !filepath.IsAbs(c.Storage.DockerDataDir) {
			return fmt.Errorf("config.storage.docker_data_dir must be an absolute path")
		}
		if c.Storage.MinFreeBytes <= 0 {
			return fmt.Errorf("config.storage.min_free_bytes must be positive")
		}
	}
	if c.CloudDSH.Enabled {
		if c.CloudDSH.MaxConcurrentRoutes < 1 || c.CloudDSH.MaxConcurrentRoutes > 16 ||
			c.CloudDSH.MaxConcurrentTasks < 1 || c.CloudDSH.MaxConcurrentTasks > 64 ||
			c.CloudDSH.MaxConcurrentPerOwner < 1 || c.CloudDSH.MaxConcurrentPerOwner > c.CloudDSH.MaxConcurrentTasks ||
			c.CloudDSH.MaxConcurrentPerOwner > maxCloudDSHConcurrentPerOwner {
			return fmt.Errorf("config.cloud_dsh concurrency limits must be positive and per-owner may not exceed the global limit")
		}
		dshSocket, dshSocketOK := localDockerSocketPath(c.CloudDSH.DockerHost)
		storageSocket, storageSocketOK := localDockerSocketPath(c.Storage.DockerHost)
		if !dshSocketOK || !storageSocketOK || resolvePath(dshSocket) == resolvePath(storageSocket) {
			return fmt.Errorf("config.cloud_dsh.docker_host must use a separate Docker endpoint")
		}
		if !cloudDSHImagePattern.MatchString(c.CloudDSH.Image) {
			return fmt.Errorf("config.cloud_dsh.image must pin an image by sha256 digest")
		}
		for _, field := range []struct {
			name  string
			value string
		}{
			{"node_path", c.CloudDSH.NodePath}, {"script_path", c.CloudDSH.ScriptPath},
			{"supervisor_key_file", c.CloudDSH.SupervisorKeyFile}, {"guardian_public_key_file", c.CloudDSH.GuardianPublicKeyFile},
			{"guardian_socket", c.CloudDSH.GuardianSocket},
		} {
			if !filepath.IsAbs(field.value) || filepath.Clean(field.value) != field.value || field.value == string(filepath.Separator) {
				return fmt.Errorf("config.cloud_dsh.%s must be an absolute clean path", field.name)
			}
		}
		if !cloudDSHSupervisorIDPattern.MatchString(c.CloudDSH.SupervisorID) {
			return fmt.Errorf("config.cloud_dsh.supervisor_id is invalid")
		}
	}
	if strings.TrimSpace(c.WorkspaceStorage.RootDir) == "" || !filepath.IsAbs(c.WorkspaceStorage.RootDir) || filepath.Clean(c.WorkspaceStorage.RootDir) == string(filepath.Separator) {
		return fmt.Errorf("config.workspace_storage.root_dir must be an absolute non-root path")
	}
	if c.WorkspaceStorage.MaxWorkspaceBytes <= 0 || c.WorkspaceStorage.MaxOwnerBytes <= 0 || c.WorkspaceStorage.MinFreeBytes <= 0 {
		return fmt.Errorf("config.workspace_storage quotas and min_free_bytes must be positive")
	}
	if c.WorkspaceSyncNode.AgentWorkspaceLiveDirectorySourceEnabled != c.WorkspaceSyncNode.AgentWorkspaceHostMountEnabled {
		return fmt.Errorf("config.workspace_sync_node.agent_workspace_live_directory_source_enabled and agent_workspace_host_mount_enabled must be enabled together")
	}
	workspaceRoot := filepath.Clean(c.WorkspaceStorage.RootDir)
	dockerRoot := filepath.Clean(c.Storage.DockerDataDir)
	if pathsOverlap(workspaceRoot, dockerRoot) {
		return fmt.Errorf("config.workspace_storage.root_dir must be separate from config.storage.docker_data_dir")
	}
	if strings.TrimSpace(c.WorkspaceSyncNode.WorkspaceRoot) == "" || !filepath.IsAbs(c.WorkspaceSyncNode.WorkspaceRoot) ||
		filepath.Clean(c.WorkspaceSyncNode.WorkspaceRoot) != c.WorkspaceSyncNode.WorkspaceRoot || c.WorkspaceSyncNode.WorkspaceRoot == string(filepath.Separator) {
		return fmt.Errorf("config.workspace_sync_node.workspace_root must be an absolute clean non-root path")
	}
	currentRoot := filepath.Clean(c.WorkspaceSyncNode.WorkspaceRoot)
	if strings.TrimSpace(c.SiteStorage.RootDir) == "" || !filepath.IsAbs(c.SiteStorage.RootDir) || filepath.Clean(c.SiteStorage.RootDir) == string(filepath.Separator) {
		return fmt.Errorf("config.site_storage.root_dir must be an absolute non-root path")
	}
	for _, protected := range []struct {
		name string
		path string
	}{{"config.workspace_storage.root_dir", workspaceRoot}, {"config.storage.docker_data_dir", dockerRoot},
		{"config.site_storage.root_dir", c.SiteStorage.RootDir}, {"config.gateway.workbench_dir", c.Gateway.WorkbenchDir}, {"config.portal_web.dir", c.PortalWeb.Dir}} {
		if protected.path != "" && pathsOverlap(currentRoot, protected.path) {
			return fmt.Errorf("config.workspace_sync_node.workspace_root must be separate from %s", protected.name)
		}
	}
	dataRoot := filepath.Clean(c.WorkspaceSyncNode.DataRoot)
	if strings.TrimSpace(c.WorkspaceSyncNode.DataRoot) == "" || !filepath.IsAbs(c.WorkspaceSyncNode.DataRoot) || dataRoot == string(filepath.Separator) || dataRoot != c.WorkspaceSyncNode.DataRoot {
		return fmt.Errorf("config.workspace_sync_node.data_root must be an absolute clean non-root path")
	}
	sharedDataRoots := []struct {
		name string
		path string
	}{{"workspace blocks", workspaceRoot}, {"workspace current", currentRoot}}
	seenDataRoots := make(map[string]string, 4)
	for _, root := range sharedDataRoots {
		if filepath.Dir(root.path) != dataRoot {
			return fmt.Errorf("config.workspace_sync_node.data_root must be the direct parent of %s", root.name)
		}
		if previous, exists := seenDataRoots[root.path]; exists {
			return fmt.Errorf("config.workspace_sync_node data roots must be separate: %s and %s", previous, root.name)
		}
		seenDataRoots[root.path] = root.name
	}
	for _, protected := range []struct {
		name string
		path string
	}{{"config.storage.docker_data_dir", dockerRoot}, {"config.site_storage.root_dir", c.SiteStorage.RootDir},
		{"config.gateway.workbench_dir", c.Gateway.WorkbenchDir}, {"config.portal_web.dir", c.PortalWeb.Dir}} {
		if protected.path != "" && pathsOverlap(dataRoot, protected.path) {
			return fmt.Errorf("config.workspace_sync_node.data_root must be separate from %s", protected.name)
		}
	}
	for i, root := range c.WorkspaceSyncNode.ProtectedStorageRoots {
		if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == string(filepath.Separator) {
			return fmt.Errorf("config.workspace_sync_node.protected_storage_roots[%d] must be an absolute clean non-root path", i)
		}
		if pathsOverlap(dataRoot, root) {
			return fmt.Errorf("config.workspace_sync_node.data_root must be separate from protected storage roots")
		}
	}
	if c.WorkspaceSyncNode.Enabled {
		if _, ok := localDockerSocketPath(c.Storage.DockerHost); !ok {
			return fmt.Errorf("config.workspace_sync_node requires config.storage.docker_host to use a Unix socket")
		}
		if !workspaceSyncImagePattern.MatchString(c.WorkspaceSyncNode.ImageDigest) {
			return fmt.Errorf("config.workspace_sync_node.image_digest must pin an image by sha256 digest")
		}
		if !workspaceSyncImagePattern.MatchString(c.WorkspaceSyncNode.RelayImageDigest) {
			return fmt.Errorf("config.workspace_sync_node.relay_image_digest must pin an image by sha256 digest")
		}
		if !validWorkspaceSyncRelayAddress(c.WorkspaceSyncNode.RelayPublicAddress) {
			return fmt.Errorf("config.workspace_sync_node.relay_public_address must be a public IPv4 address on port 22067")
		}
		bindIP := net.ParseIP(c.WorkspaceSyncNode.RelayBindAddress)
		if strings.TrimSpace(c.WorkspaceSyncNode.RelayBindAddress) != c.WorkspaceSyncNode.RelayBindAddress || strings.Contains(c.WorkspaceSyncNode.RelayBindAddress, ":") || bindIP == nil || bindIP.To4() == nil ||
			!bindIP.IsGlobalUnicast() || bindIP.IsLoopback() || bindIP.IsLinkLocalUnicast() {
			return fmt.Errorf("config.workspace_sync_node.relay_bind_address must be a usable host IPv4 address")
		}
		if !workspaceSyncRelayTokenPattern.MatchString(c.WorkspaceSyncNode.RelayToken) {
			return fmt.Errorf("config.workspace_sync_node.relay_token must be a 32 to 128 character URL-safe secret")
		}
		for _, field := range []struct {
			name  string
			value string
		}{{"relay_state_root", c.WorkspaceSyncNode.RelayStateRoot}, {"state_root", c.WorkspaceSyncNode.StateRoot},
			{"workspace_root", c.WorkspaceSyncNode.WorkspaceRoot}, {"quota_socket_root", c.WorkspaceSyncNode.QuotaSocketRoot}} {
			if strings.TrimSpace(field.value) == "" || !filepath.IsAbs(field.value) || filepath.Clean(field.value) != field.value || field.value == string(filepath.Separator) {
				return fmt.Errorf("config.workspace_sync_node.%s must be an absolute clean non-root path", field.name)
			}
		}
		if !cloudDSHSupervisorIDPattern.MatchString(c.WorkspaceSyncNode.RelayContainerName) {
			return fmt.Errorf("config.workspace_sync_node.relay_container_name is invalid")
		}
		syncStateRoot := filepath.Clean(c.WorkspaceSyncNode.StateRoot)
		syncWorkspaceRoot := filepath.Clean(c.WorkspaceSyncNode.WorkspaceRoot)
		syncQuotaSocketRoot := filepath.Clean(c.WorkspaceSyncNode.QuotaSocketRoot)
		syncRelayStateRoot := filepath.Clean(c.WorkspaceSyncNode.RelayStateRoot)
		if pathsOverlap(syncStateRoot, syncWorkspaceRoot) || pathsOverlap(syncRelayStateRoot, syncStateRoot) || pathsOverlap(syncRelayStateRoot, syncWorkspaceRoot) ||
			pathsOverlap(syncQuotaSocketRoot, syncStateRoot) || pathsOverlap(syncQuotaSocketRoot, syncWorkspaceRoot) || pathsOverlap(syncQuotaSocketRoot, syncRelayStateRoot) {
			return fmt.Errorf("config.workspace_sync_node roots must be separate")
		}
		dataRoots := append(sharedDataRoots, []struct {
			name string
			path string
		}{{"node state", syncStateRoot}, {"relay state", syncRelayStateRoot}}...)
		for _, root := range dataRoots[2:] {
			if filepath.Dir(root.path) != dataRoot {
				return fmt.Errorf("config.workspace_sync_node.data_root must be the direct parent of %s", root.name)
			}
			if previous, exists := seenDataRoots[root.path]; exists {
				return fmt.Errorf("config.workspace_sync_node data roots must be separate: %s and %s", previous, root.name)
			}
			seenDataRoots[root.path] = root.name
		}
		for i, root := range c.WorkspaceSyncNode.ProtectedStorageRoots {
			if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == string(filepath.Separator) {
				return fmt.Errorf("config.workspace_sync_node.protected_storage_roots[%d] must be an absolute clean non-root path", i)
			}
			for _, syncRoot := range []string{syncStateRoot, syncWorkspaceRoot, syncRelayStateRoot, syncQuotaSocketRoot} {
				if pathsOverlap(root, syncRoot) {
					return fmt.Errorf("config.workspace_sync_node.protected_storage_roots[%d] must be separate from Workspace sync roots", i)
				}
			}
		}
		for _, root := range []struct {
			name string
			path string
		}{{"relay_state_root", syncRelayStateRoot}, {"state_root", syncStateRoot}, {"workspace_root", syncWorkspaceRoot}, {"quota_socket_root", syncQuotaSocketRoot}} {
			for _, protected := range []struct {
				name string
				path string
			}{{"config.workspace_storage.root_dir", workspaceRoot}, {"config.storage.docker_data_dir", dockerRoot}, {"config.site_storage.root_dir", c.SiteStorage.RootDir}, {"config.gateway.workbench_dir", c.Gateway.WorkbenchDir}, {"config.portal_web.dir", c.PortalWeb.Dir}} {
				if protected.path != "" && pathsOverlap(root.path, protected.path) {
					return fmt.Errorf("config.workspace_sync_node.%s must be separate from %s", root.name, protected.name)
				}
			}
		}
	}
	if strings.TrimSpace(c.SiteStorage.RootDir) == "" || !filepath.IsAbs(c.SiteStorage.RootDir) || filepath.Clean(c.SiteStorage.RootDir) == string(filepath.Separator) {
		return fmt.Errorf("config.site_storage.root_dir must be an absolute non-root path")
	}
	if c.SiteStorage.MaxReleaseBytes <= 0 || c.SiteStorage.MaxOwnerBytes <= 0 || c.SiteStorage.MinFreeBytes <= 0 {
		return fmt.Errorf("config.site_storage.max_release_bytes, max_owner_bytes and min_free_bytes must be positive")
	}
	siteRoot := filepath.Clean(c.SiteStorage.RootDir)
	for _, protected := range []struct {
		name string
		path string
	}{
		{"config.workspace_storage.root_dir", workspaceRoot},
		{"config.storage.docker_data_dir", dockerRoot},
		{"config.gateway.workbench_dir", c.Gateway.WorkbenchDir},
		{"config.portal_web.dir", c.PortalWeb.Dir},
	} {
		if protected.path != "" && pathsOverlap(siteRoot, protected.path) {
			return fmt.Errorf("config.site_storage.root_dir must be separate from %s", protected.name)
		}
	}
	if err := c.Gateway.validate(); err != nil {
		return fmt.Errorf("config.gateway: %w", err)
	}
	if err := c.MCP.validate(); err != nil {
		return fmt.Errorf("config.mcp: %w", err)
	}
	if c.PortalWeb.Dir == "" {
		return fmt.Errorf("config.portal_web.dir is required")
	}
	if c.Log.Level != "debug" && c.Log.Level != "info" && c.Log.Level != "warn" && c.Log.Level != "error" {
		return fmt.Errorf("config.log.level must be debug, info, warn, or error")
	}
	if c.Log.Format != "json" && c.Log.Format != "console" {
		return fmt.Errorf("config.log.format must be json or console")
	}
	return nil
}

func localDockerSocketPath(endpoint string) (string, bool) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "unix" || parsed.Host != "" || parsed.User != nil || parsed.Opaque != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || !filepath.IsAbs(parsed.Path) || filepath.Clean(parsed.Path) != parsed.Path || parsed.Path == string(filepath.Separator) {
		return "", false
	}
	return parsed.Path, true
}

func pathsOverlap(a, b string) bool {
	return containsPath(a, b) || containsPath(b, a) || containsPath(resolvePath(a), resolvePath(b)) || containsPath(resolvePath(b), resolvePath(a))
}

func containsPath(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func resolvePath(value string) string {
	value = filepath.Clean(value)
	if !filepath.IsAbs(value) {
		if absolute, err := filepath.Abs(value); err == nil {
			value = absolute
		}
	}
	original := value
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(value)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(value)
		if parent == value {
			return original
		}
		suffix = append(suffix, filepath.Base(value))
		value = parent
	}
}

func validModelOutboundHost(host string) bool {
	if host == "" || len(host) > 253 || !strings.Contains(host, ".") || net.ParseIP(host) != nil || strings.ContainsAny(host, ":/@?#*\\") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' {
				return false
			}
		}
	}
	return true
}

func validateListenAddress(address string) error {
	host, portText, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return fmt.Errorf("must be host:port")
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("must bind to 127.0.0.1")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	return nil
}

func validWorkspaceSyncRelayAddress(address string) bool {
	host, portText, err := net.SplitHostPort(address)
	ip := net.ParseIP(host)
	if err != nil || strings.Contains(host, ":") || ip == nil || ip.To4() == nil {
		return false
	}
	port, err := strconv.Atoi(portText)
	return err == nil && port == 22067 && ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() &&
		!ip.IsUnspecified() && !ip.IsMulticast() && !ip.IsLinkLocalUnicast()
}

func LoadTemplates(dir string, profiles map[string]Profile) (map[string]templatedomain.Template, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read templates: %w", err)
	}
	profileNames := make([]string, 0, len(profiles))
	for name := range profiles {
		profileNames = append(profileNames, name)
	}
	sort.Strings(profileNames)
	result := make(map[string]templatedomain.Template)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read template %s: %w", entry.Name(), err)
		}
		var node yaml.Node
		if err := yaml.Unmarshal([]byte(os.ExpandEnv(string(data))), &node); err != nil {
			return nil, fmt.Errorf("parse template %s: %w", entry.Name(), err)
		}
		if err := convertDurations(&node, ""); err != nil {
			return nil, fmt.Errorf("template %s: template %w", entry.Name(), err)
		}
		encoded, err := yaml.Marshal(&node)
		if err != nil {
			return nil, fmt.Errorf("encode template %s: %w", entry.Name(), err)
		}
		decoder := yaml.NewDecoder(bytes.NewReader(encoded))
		decoder.KnownFields(true)
		var tmpl templatedomain.Template
		if err := decoder.Decode(&tmpl); err != nil {
			return nil, fmt.Errorf("parse template %s: %w", entry.Name(), err)
		}
		if err := tmpl.Validate(profileNames); err != nil {
			return nil, fmt.Errorf("template %s: %w", entry.Name(), err)
		}
		if _, exists := result[tmpl.ID]; exists {
			return nil, fmt.Errorf("duplicate template id %q", tmpl.ID)
		}
		result[tmpl.ID] = tmpl
	}
	return result, nil
}
