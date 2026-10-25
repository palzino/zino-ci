package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var supportedExecutors = map[string]struct{}{
	"docker-compose": {},
	"openrc-build":   {},
	"systemd-build":  {},
	"git-compose":    {},
	"terraform":      {},
	"nginx-git":      {},
	"file-sync":      {},
	"build-sync":     {},
}

var certbotZone = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)

type Config struct {
	Server        ServerConfig            `yaml:"server"`
	GitHubPoller  GitHubPollerConfig      `yaml:"github_poller"`
	Auth          AuthConfig              `yaml:"auth"`
	Observability ObservabilityConfig     `yaml:"obs"`
	Email         EmailConfig             `yaml:"email"`
	Database      DatabaseConfig          `yaml:"database"`
	Hosts         map[string]Host         `yaml:"hosts"`
	Repos         map[string]Repo         `yaml:"repos"`
	Checkouts     map[string]Checkout     `yaml:"checkouts"`
	Targets       map[string]Target       `yaml:"targets"`
	RolloutGroups map[string]RolloutGroup `yaml:"rollout_groups"`
}

type ServerConfig struct {
	ListenAddress string `yaml:"listen_address"`
}

type GitHubPollerConfig struct {
	Enabled         bool   `yaml:"enabled"`
	IntervalSeconds int    `yaml:"interval_seconds"`
	TokenEnv        string `yaml:"token_env"`
}

type AuthConfig struct {
	WebhookHeader      string `yaml:"webhook_header"`
	WebhookTokenEnv    string `yaml:"webhook_token_env"`
	WebhookTokenPrefix string `yaml:"webhook_token_prefix"`
}

type ObservabilityConfig struct {
	ServiceName       string  `yaml:"service_name"`
	ServiceVersion    string  `yaml:"service_version"`
	Environment       string  `yaml:"environment"`
	OTelCollectorHost string  `yaml:"otel_collector_host"`
	OTelCollectorPort string  `yaml:"otel_collector_port"`
	TraceSampleRate   float64 `yaml:"trace_sample_rate"`
}

type EmailConfig struct {
	Host     string `yaml:"host"`
	Port     string `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	From     string `yaml:"from"`
	To       string `yaml:"to"`
}

type DatabaseConfig struct {
	URL string `yaml:"url"`
}

type Host struct {
	Address      string   `yaml:"address"`
	Transport    string   `yaml:"transport"`
	User         string   `yaml:"user"`
	Capabilities []string `yaml:"capabilities"`
}

type Repo struct {
	Provider     string   `yaml:"provider"`
	Name         string   `yaml:"name"`
	Owner        string   `yaml:"owner"`
	PollRefs     []string `yaml:"poll_refs"`
	PollWorkflow string   `yaml:"poll_workflow"`
	AllowedRefs  []string `yaml:"allowed_refs"`
}

type Checkout struct {
	Repo     string `yaml:"repo"`
	Host     string `yaml:"host"`
	Cwd      string `yaml:"cwd"`
	SyncMode string `yaml:"sync_mode"`
}

type Target struct {
	Terraform           *Terraform          `yaml:"terraform"`
	Checkout            string              `yaml:"checkout"`
	Executor            string              `yaml:"executor"`
	Service             string              `yaml:"service"`
	Workdir             string              `yaml:"workdir"`
	WatchPaths          []string            `yaml:"watch_paths"`
	IgnorePaths         []string            `yaml:"ignore_paths"`
	AllowedRefs         []string            `yaml:"allowed_refs"`
	Steps               []string            `yaml:"steps"`
	BuildSteps          []string            `yaml:"build_steps"`
	DeploySteps         []string            `yaml:"deploy_steps"`
	ServiceControl      ServiceControl      `yaml:"service_control"`
	Files               []FileSync          `yaml:"files"`
	ConfigTestCommand   string              `yaml:"config_test_command"`
	ReloadCommand       string              `yaml:"reload_command"`
	CertbotDomainSuffix string              `yaml:"certbot_domain_suffix"`
	ComposeFile         string              `yaml:"compose_file"`
	AllowedServices     []string            `yaml:"allowed_services"`
	ServicePaths        map[string][]string `yaml:"service_paths"`
	ReconcileAllPaths   []string            `yaml:"reconcile_all_paths"`
	PreHTTP             []HTTPAction        `yaml:"pre_http"`
	PreWaitHTTP         []HTTPWait          `yaml:"pre_wait_http"`
	PostWaitHTTP        []HTTPWait          `yaml:"post_wait_http"`
	PostHTTP            []HTTPAction        `yaml:"post_http"`
	ImageBuilds         []ImageBuild        `yaml:"image_builds"`
	// SelfRestart marks a target whose deploy steps restart the zino-ci
	// process that is running the job. The engine runs it last in the job and
	// its post_wait_http checks must use expect_json_changed. The process
	// that would answer an unchanged check is the one being replaced.
	SelfRestart bool `yaml:"self_restart"`
	// SatisfiedBySelfRestart marks a target (typically a config reload) whose
	// effect is subsumed by restarting zino-ci. When a self_restart target on
	// the same checkout reaches its deploy phase in the same job, this target
	// is recorded as skipped instead of racing the restart. When no restart
	// happens in the job, it runs normally.
	SatisfiedBySelfRestart bool `yaml:"satisfied_by_self_restart"`
}

// ImageBuild builds one allowed Compose service on its checkout host, then
// pushes a commit-tagged image for deployment by immutable digest.
type ImageBuild struct {
	Service  string `yaml:"service"`
	Context  string `yaml:"context"`
	Image    string `yaml:"image"`
	Platform string `yaml:"platform"`
}

type ServiceControl struct {
	Stop         string       `yaml:"stop"`
	Start        string       `yaml:"start"`
	StopRecovery StopRecovery `yaml:"stop_recovery"`
}

// StopRecovery retries a failed service stop by restarting then stopping again.
// Useful for flaky OpenRC/start-stop-daemon "process refused to stop" failures.
type StopRecovery struct {
	Enabled      bool   `yaml:"enabled"`
	Restart      string `yaml:"restart"`
	SleepSeconds int    `yaml:"sleep_seconds"`
	MaxAttempts  int    `yaml:"max_attempts"`
}

type FileSync struct {
	Source      string `yaml:"source"`
	Destination string `yaml:"destination"`
	Mode        string `yaml:"mode"`
}

type HTTPAction struct {
	Name           string `yaml:"name"`
	Method         string `yaml:"method"`
	URL            string `yaml:"url"`
	ExpectedStatus int    `yaml:"expected_status"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
}

type HTTPWait struct {
	Name           string `yaml:"name"`
	Method         string `yaml:"method"`
	URL            string `yaml:"url"`
	ExpectedStatus int    `yaml:"expected_status"`
	ExpectJSONBool string `yaml:"expect_json_bool"`
	// ExpectJSONChanged names a top-level JSON field whose value is captured
	// from the same URL before the target deploys. The wait then succeeds only
	// once the field is present, non-empty and different, e.g. instance_id
	// for a restarted service.
	ExpectJSONChanged string `yaml:"expect_json_changed"`
	TimeoutSeconds    int    `yaml:"timeout_seconds"`
	IntervalSeconds   int    `yaml:"interval_seconds"`
	RequestTimeoutSec int    `yaml:"request_timeout_seconds"`
}

type RolloutGroup struct {
	Repo    string   `yaml:"repo"`
	Ref     string   `yaml:"ref"`
	Targets []string `yaml:"targets"`
}

func Load(path string) (*Config, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && path == "config.yml" {
			payload, err = os.ReadFile("config.yml")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(payload, &cfg); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}

	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

func (c *Config) WebhookToken() (string, error) {
	value := strings.TrimSpace(os.Getenv(c.Auth.WebhookTokenEnv))
	if value == "" {
		return "", fmt.Errorf("environment variable %s is required to do webhook auth", c.Auth.WebhookTokenEnv)
	}

	return value, nil
}

// GitHubToken is optional for public repos. Private repos require a token with
// Contents: read access, supplied through the service environment.
func (c *Config) GitHubToken() string {
	return strings.TrimSpace(os.Getenv(c.GitHubPoller.TokenEnv))
}

func (c *Config) WebhookTokenMatches(headerValue, token string) bool {
	headerValue = strings.TrimSpace(headerValue)
	token = strings.TrimSpace(token)

	if headerValue == "" || token == "" {
		return false
	}

	if headerValue == token {
		return true
	}

	prefix := strings.TrimSpace(c.Auth.WebhookTokenPrefix)
	return prefix != "" && headerValue == prefix+" "+token
}

// CollectorEndpoint resolves the OTLP HTTP endpoint. OTEL_EXPORTER_OTLP_ENDPOINT
// is the spec-standard name and wins; OTEL_COLLECTOR_ENDPOINT is the legacy alias
// kept for existing deploys, and the YAML otel_collector_host/port is the last
// resort. Empty means OTel export is disabled.
func (o ObservabilityConfig) CollectorEndpoint() string {
	for _, key := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_COLLECTOR_ENDPOINT"} {
		if ep := strings.TrimSpace(os.Getenv(key)); ep != "" {
			return normalizeOTLPEndpoint(ep)
		}
	}
	host := strings.TrimSpace(o.OTelCollectorHost)
	if host == "" {
		return ""
	}
	port := cmp.Or(strings.TrimSpace(o.OTelCollectorPort), "4319")
	return host + ":" + port
}

// normalizeOTLPEndpoint accepts a host:port or a full URL and returns host:port.
// Exporters append their own /v1/<signal> path, so any path suffix is dropped.
func normalizeOTLPEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
	if i := strings.IndexByte(raw, '/'); i >= 0 {
		raw = raw[:i]
	}
	return raw
}

func (c *Config) applyDefaults() {
	if c.GitHubPoller.IntervalSeconds == 0 {
		c.GitHubPoller.IntervalSeconds = 60
	}
	if c.GitHubPoller.TokenEnv == "" {
		c.GitHubPoller.TokenEnv = "ZINO_GITHUB_TOKEN"
	}
	if c.Server.ListenAddress == "" {
		c.Server.ListenAddress = ":8080"
	}
	if c.Observability.ServiceName == "" {
		c.Observability.ServiceName = "zino-ci"
	}
	if c.Observability.ServiceVersion == "" {
		c.Observability.ServiceVersion = "1.0.0"
	}
	if c.Observability.Environment == "" {
		c.Observability.Environment = "prod"
	}
	if c.Observability.TraceSampleRate == 0 {
		c.Observability.TraceSampleRate = 1.0
	}

	for name, checkout := range c.Checkouts {
		if strings.TrimSpace(checkout.SyncMode) == "" {
			checkout.SyncMode = "git"
		}
		c.Checkouts[name] = checkout
	}

	for name, target := range c.Targets {
		if !target.ServiceControl.StopRecovery.Enabled {
			continue
		}
		if target.ServiceControl.StopRecovery.SleepSeconds <= 0 {
			target.ServiceControl.StopRecovery.SleepSeconds = 3
		}
		if target.ServiceControl.StopRecovery.MaxAttempts <= 0 {
			target.ServiceControl.StopRecovery.MaxAttempts = 1
		}
		if strings.TrimSpace(target.ServiceControl.StopRecovery.Restart) == "" && strings.TrimSpace(target.Service) != "" {
			switch target.Executor {
			case "openrc-build":
				target.ServiceControl.StopRecovery.Restart = "service " + strings.TrimSpace(target.Service) + " restart"
			case "systemd-build":
				target.ServiceControl.StopRecovery.Restart = "systemctl restart " + strings.TrimSpace(target.Service)
			}
		}
		c.Targets[name] = target
	}
}

func (c *Config) Validate() error {
	var problems []string
	problems = append(problems, c.validateGitHubPoller()...)

	if strings.TrimSpace(c.Server.ListenAddress) == "" {
		problems = append(problems, "server.listen_address is required")
	}

	if strings.TrimSpace(c.Auth.WebhookHeader) == "" {
		problems = append(problems, "auth.webhook_header is required")
	}

	if strings.TrimSpace(c.Auth.WebhookTokenEnv) == "" {
		problems = append(problems, "auth.webhook_token_env is required")
	}

	if strings.TrimSpace(c.Database.URL) == "" {
		problems = append(problems, "database.url is required")
	}

	if c.Observability.TraceSampleRate < 0 || c.Observability.TraceSampleRate > 1 {
		problems = append(problems, "obs.trace_sample_rate must be between 0 and 1")
	}

	if len(c.Hosts) == 0 {
		problems = append(problems, "at least one host is required")
	}
	for name, host := range c.Hosts {
		if strings.TrimSpace(host.Address) == "" {
			problems = append(problems, fmt.Sprintf("hosts.%s.address is required", name))
		}
		if strings.TrimSpace(host.Transport) == "" {
			problems = append(problems, fmt.Sprintf("hosts.%s.transport is required", name))
		}
		if strings.TrimSpace(host.User) == "" {
			problems = append(problems, fmt.Sprintf("hosts.%s.user is required", name))
		}
	}

	if len(c.Repos) == 0 {
		problems = append(problems, "at least one repo is required")
	}
	for name, repo := range c.Repos {
		if strings.TrimSpace(repo.Provider) == "" {
			problems = append(problems, fmt.Sprintf("repos.%s.provider is required", name))
		}
		if strings.TrimSpace(repo.Name) == "" {
			problems = append(problems, fmt.Sprintf("repos.%s.name is required", name))
		}
		if len(repo.AllowedRefs) == 0 {
			problems = append(problems, fmt.Sprintf("repos.%s.allowed_refs must not be empty", name))
		}
	}

	if len(c.Checkouts) == 0 {
		problems = append(problems, "at least one checkout is required")
	}
	for name, checkout := range c.Checkouts {
		if _, ok := c.Repos[checkout.Repo]; !ok {
			problems = append(problems, fmt.Sprintf("checkouts.%s.repo references unknown repo %q", name, checkout.Repo))
		}
		if _, ok := c.Hosts[checkout.Host]; !ok {
			problems = append(problems, fmt.Sprintf("checkouts.%s.host references unknown host %q", name, checkout.Host))
		}
		if strings.TrimSpace(checkout.Cwd) == "" {
			problems = append(problems, fmt.Sprintf("checkouts.%s.cwd is required", name))
		}
		switch checkout.SyncMode {
		case "git", "none":
		default:
			problems = append(problems, fmt.Sprintf("checkouts.%s.sync_mode %q is not supported", name, checkout.SyncMode))
		}
	}

	if len(c.Targets) == 0 {
		problems = append(problems, "at least one target is required")
	}
	for name, target := range c.Targets {
		problems = append(problems, validateImageBuilds(name, target, c.Checkouts[target.Checkout])...)
		problems = append(problems, validateTerraform(name, target, c.Checkouts[target.Checkout])...)
		if _, ok := c.Checkouts[target.Checkout]; !ok {
			problems = append(problems, fmt.Sprintf("targets.%s.checkout references unknown checkout %q", name, target.Checkout))
		}
		if target.CertbotDomainSuffix != "" && target.Executor != "nginx-git" {
			problems = append(problems, fmt.Sprintf("targets.%s.certbot_domain_suffix requires nginx-git", name))
		}
		if _, ok := supportedExecutors[target.Executor]; !ok {
			problems = append(problems, fmt.Sprintf("targets.%s.executor %q is not supported", name, target.Executor))
		}
		if len(target.WatchPaths) == 0 {
			problems = append(problems, fmt.Sprintf("targets.%s.watch_paths must not be empty", name))
		}
		problems = append(problems, validateHTTPActions(name, "pre_http", target.PreHTTP)...)
		problems = append(problems, validateHTTPActions(name, "post_http", target.PostHTTP)...)
		problems = append(problems, validateHTTPWaits(name, "pre_wait_http", target.PreWaitHTTP)...)
		problems = append(problems, validateHTTPWaits(name, "post_wait_http", target.PostWaitHTTP)...)

		switch target.Executor {
		case "docker-compose":
			if strings.TrimSpace(target.Workdir) == "" {
				problems = append(problems, fmt.Sprintf("targets.%s.workdir is required for docker-compose", name))
			}
			if len(target.Steps) == 0 {
				problems = append(problems, fmt.Sprintf("targets.%s.steps must not be empty for docker-compose", name))
			}
		case "openrc-build":
			problems = append(problems, validateBuildTarget(name, target, "openrc-build")...)
			problems = append(problems, validateServiceControl(name, target, false)...)
		case "systemd-build":
			problems = append(problems, validateBuildTarget(name, target, "systemd-build")...)
			problems = append(problems, validateServiceControl(name, target, true)...)
		case "git-compose":
			if strings.TrimSpace(target.ComposeFile) == "" {
				problems = append(problems, fmt.Sprintf("targets.%s.compose_file is required for git-compose", name))
			}
			if len(target.AllowedServices) == 0 {
				problems = append(problems, fmt.Sprintf("targets.%s.allowed_services must not be empty for git-compose", name))
			}
			problems = append(problems, validateGitComposeServicePaths(name, target)...)
		case "nginx-git":
			if suffix := target.CertbotDomainSuffix; suffix != "" {
				valid := certbotZone.MatchString(suffix) && len(suffix) <= 253
				for label := range strings.SplitSeq(suffix, ".") {
					valid = valid && len(label) <= 63
				}
				if !valid {
					problems = append(problems, fmt.Sprintf("targets.%s.certbot_domain_suffix must be a DNS zone such as palvir.dev", name))
				}
				if !c.Checkouts[target.Checkout].RequiresSync() {
					problems = append(problems, fmt.Sprintf("targets.%s certbot requires git checkout sync", name))
				}
			}
			if strings.TrimSpace(target.ConfigTestCommand) == "" {
				problems = append(problems, fmt.Sprintf("targets.%s.config_test_command is required for nginx-git", name))
			}
			if strings.TrimSpace(target.ReloadCommand) == "" {
				problems = append(problems, fmt.Sprintf("targets.%s.reload_command is required for nginx-git", name))
			}
		case "file-sync":
			if len(target.Files) == 0 {
				problems = append(problems, fmt.Sprintf("targets.%s.files must not be empty for file-sync", name))
			}
			for i, file := range target.Files {
				if strings.TrimSpace(file.Source) == "" {
					problems = append(problems, fmt.Sprintf("targets.%s.files[%d].source is required", name, i))
				}
				if strings.TrimSpace(file.Destination) == "" {
					problems = append(problems, fmt.Sprintf("targets.%s.files[%d].destination is required", name, i))
				}
			}
		case "build-sync":
			if strings.TrimSpace(target.Workdir) == "" {
				problems = append(problems, fmt.Sprintf("targets.%s.workdir is required for build-sync", name))
			}
			if len(target.BuildSteps) == 0 {
				problems = append(problems, fmt.Sprintf("targets.%s.build_steps must not be empty for build-sync", name))
			}
			if len(target.Files) == 0 {
				problems = append(problems, fmt.Sprintf("targets.%s.files must not be empty for build-sync", name))
			}
			for i, file := range target.Files {
				if strings.TrimSpace(file.Source) == "" {
					problems = append(problems, fmt.Sprintf("targets.%s.files[%d].source is required", name, i))
				}
				if strings.TrimSpace(file.Destination) == "" {
					problems = append(problems, fmt.Sprintf("targets.%s.files[%d].destination is required", name, i))
				}
			}
		}
	}

	problems = append(problems, c.validateSelfRestart()...)

	for name, group := range c.RolloutGroups {
		if _, ok := c.Repos[group.Repo]; !ok {
			problems = append(problems, fmt.Sprintf("rollout_groups.%s.repo references unknown repo %q", name, group.Repo))
		}
		if strings.TrimSpace(group.Ref) == "" {
			problems = append(problems, fmt.Sprintf("rollout_groups.%s.ref is required", name))
		}
		if len(group.Targets) == 0 {
			problems = append(problems, fmt.Sprintf("rollout_groups.%s.targets must not be empty", name))
		}
		for _, targetName := range group.Targets {
			if _, ok := c.Targets[targetName]; !ok {
				problems = append(problems, fmt.Sprintf("rollout_groups.%s.targets references unknown target %q", name, targetName))
			}
		}
	}

	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}

	return nil
}

func (c Checkout) RequiresSync() bool {
	return c.SyncMode != "none"
}

func validateBuildTarget(name string, target Target, executor string) []string {
	var problems []string

	if strings.TrimSpace(target.Service) == "" {
		problems = append(problems, fmt.Sprintf("targets.%s.service is required for %s", name, executor))
	}
	if strings.TrimSpace(target.Workdir) == "" {
		problems = append(problems, fmt.Sprintf("targets.%s.workdir is required for %s", name, executor))
	}
	if len(target.BuildSteps) == 0 {
		problems = append(problems, fmt.Sprintf("targets.%s.build_steps must not be empty for %s", name, executor))
	}
	if len(target.DeploySteps) == 0 {
		problems = append(problems, fmt.Sprintf("targets.%s.deploy_steps must not be empty for %s", name, executor))
	}

	return problems
}

func validateServiceControl(name string, target Target, required bool) []string {
	var problems []string

	hasStop := strings.TrimSpace(target.ServiceControl.Stop) != ""
	hasStart := strings.TrimSpace(target.ServiceControl.Start) != ""
	recovery := target.ServiceControl.StopRecovery

	if required || hasStop || hasStart || recovery.Enabled {
		if !hasStop {
			problems = append(problems, fmt.Sprintf("targets.%s.service_control.stop is required", name))
		}
		if !hasStart {
			problems = append(problems, fmt.Sprintf("targets.%s.service_control.start is required", name))
		}
	}

	if recovery.Enabled {
		if strings.TrimSpace(recovery.Restart) == "" {
			problems = append(problems, fmt.Sprintf("targets.%s.service_control.stop_recovery.restart is required when stop_recovery.enabled is true", name))
		}
		if recovery.SleepSeconds < 0 {
			problems = append(problems, fmt.Sprintf("targets.%s.service_control.stop_recovery.sleep_seconds must be >= 0", name))
		}
		if recovery.MaxAttempts < 0 {
			problems = append(problems, fmt.Sprintf("targets.%s.service_control.stop_recovery.max_attempts must be >= 0", name))
		}
	}

	return problems
}

func validateGitComposeServicePaths(targetName string, target Target) []string {
	if len(target.ServicePaths) == 0 {
		return nil
	}

	allowed := make(map[string]struct{}, len(target.AllowedServices))
	for _, service := range target.AllowedServices {
		allowed[service] = struct{}{}
	}

	var problems []string
	for service, patterns := range target.ServicePaths {
		prefix := fmt.Sprintf("targets.%s.service_paths.%s", targetName, service)
		if _, ok := allowed[service]; !ok {
			problems = append(problems, fmt.Sprintf("%s is not in allowed_services", prefix))
		}
		if len(patterns) == 0 {
			problems = append(problems, prefix+" must not be empty")
			continue
		}
		for i, pattern := range patterns {
			if strings.TrimSpace(pattern) == "" {
				problems = append(problems, fmt.Sprintf("%s[%d] must not be empty", prefix, i))
			}
		}
	}
	for i, pattern := range target.ReconcileAllPaths {
		if strings.TrimSpace(pattern) == "" {
			problems = append(problems, fmt.Sprintf("targets.%s.reconcile_all_paths[%d] must not be empty", targetName, i))
		}
	}
	return problems
}

func validateHTTPActions(targetName, field string, actions []HTTPAction) []string {
	var problems []string
	for i, action := range actions {
		prefix := fmt.Sprintf("targets.%s.%s[%d]", targetName, field, i)
		if strings.TrimSpace(action.URL) == "" {
			problems = append(problems, prefix+".url is required")
		}
		if method := strings.ToUpper(strings.TrimSpace(action.Method)); method != "" && method != "GET" && method != "POST" {
			problems = append(problems, fmt.Sprintf("%s.method %q is not supported", prefix, action.Method))
		}
		if action.ExpectedStatus < 0 {
			problems = append(problems, prefix+".expected_status must be positive")
		}
		if action.TimeoutSeconds < 0 {
			problems = append(problems, prefix+".timeout_seconds must be positive")
		}
	}
	return problems
}

func validateHTTPWaits(targetName, field string, waits []HTTPWait) []string {
	var problems []string
	for i, wait := range waits {
		prefix := fmt.Sprintf("targets.%s.%s[%d]", targetName, field, i)
		if strings.TrimSpace(wait.URL) == "" {
			problems = append(problems, prefix+".url is required")
		}
		if method := strings.ToUpper(strings.TrimSpace(wait.Method)); method != "" && method != "GET" && method != "POST" {
			problems = append(problems, fmt.Sprintf("%s.method %q is not supported", prefix, wait.Method))
		}
		if wait.ExpectedStatus < 0 {
			problems = append(problems, prefix+".expected_status must be positive")
		}
		if wait.TimeoutSeconds < 0 {
			problems = append(problems, prefix+".timeout_seconds must be positive")
		}
		if wait.IntervalSeconds < 0 {
			problems = append(problems, prefix+".interval_seconds must be positive")
		}
		if wait.RequestTimeoutSec < 0 {
			problems = append(problems, prefix+".request_timeout_seconds must be positive")
		}
		if strings.TrimSpace(wait.ExpectJSONChanged) != "" && field != "post_wait_http" {
			problems = append(problems, prefix+".expect_json_changed is only supported in post_wait_http")
		}
	}
	return problems
}

// validateSelfRestart enforces the self-deploy contract (ZDX-58): a restart
// target must not be satisfiable by the process it replaces, and a target
// satisfied by a restart must have a restart to be satisfied by.
func (c *Config) validateSelfRestart() []string {
	var problems []string
	restartCheckouts := map[string]bool{}
	for _, target := range c.Targets {
		if target.SelfRestart {
			restartCheckouts[target.Checkout] = true
		}
	}
	for name, target := range c.Targets {
		if target.SelfRestart {
			if target.Executor != "openrc-build" && target.Executor != "systemd-build" {
				problems = append(problems, fmt.Sprintf("targets.%s.self_restart requires openrc-build or systemd-build", name))
			}
			if target.SatisfiedBySelfRestart {
				problems = append(problems, fmt.Sprintf("targets.%s cannot set both self_restart and satisfied_by_self_restart", name))
			}
			for i, wait := range target.PostWaitHTTP {
				if strings.TrimSpace(wait.ExpectJSONChanged) == "" {
					problems = append(problems, fmt.Sprintf("targets.%s.post_wait_http[%d].expect_json_changed is required for a self_restart target; otherwise the process being replaced satisfies it", name, i))
				}
			}
		}
		if target.SatisfiedBySelfRestart && !target.SelfRestart && !restartCheckouts[target.Checkout] {
			problems = append(problems, fmt.Sprintf("targets.%s.satisfied_by_self_restart requires a self_restart target on checkout %q", name, target.Checkout))
		}
	}
	return problems
}
