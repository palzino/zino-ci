package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadCurrentConfig(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if got := cfg.Auth.WebhookHeader; got != "Authorization" {
		t.Fatalf("unexpected webhook header %q", got)
	}

	if got := cfg.Targets["completed-download-script"].Executor; got != "build-sync" {
		t.Fatalf("unexpected completed-download-script executor %q", got)
	}

	if got := cfg.Checkouts["zinodex-prod"].SyncMode; got != "none" {
		t.Fatalf("unexpected zinodex-prod sync_mode %q", got)
	}

	zinohub := cfg.Targets["zinohub"]
	if !zinohub.ServiceControl.StopRecovery.Enabled {
		t.Fatal("expected zinohub stop_recovery.enabled")
	}
	if got := zinohub.ServiceControl.StopRecovery.Restart; got != "service zinohub restart" {
		t.Fatalf("unexpected zinohub stop_recovery.restart %q", got)
	}
	if zinohub.ServiceControl.StopRecovery.SleepSeconds != 3 {
		t.Fatalf("unexpected zinohub stop_recovery.sleep_seconds %d", zinohub.ServiceControl.StopRecovery.SleepSeconds)
	}

	obs := cfg.Targets["obs-prometheus"]
	if len(obs.ServicePaths) == 0 {
		t.Fatal("expected obs-prometheus.service_paths")
	}
	if got := obs.ServicePaths["loki"]; len(got) != 1 || got[0] != "loki/**" {
		t.Fatalf("unexpected obs-prometheus.service_paths.loki %#v", got)
	}
	if got := obs.ServicePaths["telegram-agent"]; len(got) != 1 || got[0] != "telegram-agent/**" {
		t.Fatalf("unexpected obs-prometheus.service_paths.telegram-agent %#v", got)
	}
	if _, mapped := obs.ServicePaths["mcp-grafana"]; mapped {
		t.Fatal("mcp-grafana should stay allowed without a service_paths mapping")
	}
	if !slices.Contains(obs.AllowedServices, "telegram-agent") {
		t.Fatal("expected telegram-agent in obs-prometheus.allowed_services")
	}
	if len(obs.AllowedServices) < 13 {
		t.Fatalf("expected expanded obs allowed_services, got %d", len(obs.AllowedServices))
	}
}

func TestCertbotConfigValidation(t *testing.T) {
	for _, suffix := range []string{"*.palvir.dev", ".palvir.dev", "palvir.dev.", "palvir", "palvir..dev", "PALVIR.DEV", "bad_zone.dev"} {
		t.Run(suffix, func(t *testing.T) {
			cfg, err := Load(filepath.Join("..", "..", "config.yml"))
			if err != nil {
				t.Fatal(err)
			}
			target := cfg.Targets["nginx-reload"]
			target.CertbotDomainSuffix = suffix
			cfg.Targets["nginx-reload"] = target
			if err := cfg.Validate(); err == nil {
				t.Fatalf("accepted invalid suffix %q", suffix)
			}
		})
	}
	cfg, err := Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := cfg.Checkouts["nginx-proxy"]
	checkout.SyncMode = "none"
	cfg.Checkouts["nginx-proxy"] = checkout
	if err := cfg.Validate(); err == nil {
		t.Fatal("accepted certbot without git sync")
	}
}

func TestWebhookTokenMatchesSupportsBearerPrefix(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if !cfg.WebhookTokenMatches("Bearer token-123", "token-123") {
		t.Fatal("expected bearer-prefixed token to match")
	}
}

func TestLoadRejectsUnknownCheckout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	content := `
server:
  listen_address: ":8080"
auth:
  webhook_header: X-Test
  webhook_token_env: TEST_TOKEN
database:
  url: postgres://zinohub:password@127.0.0.1:5432/zino-ci?sslmode=disable
hosts:
  h1:
    address: 127.0.0.1
    transport: ssh
    user: root
repos:
  r1:
    provider: gitea
    name: r1
    allowed_refs: [main]
checkouts:
  c1:
    repo: r1
    host: h1
    cwd: /tmp/repo
targets:
  t1:
    checkout: missing
    executor: docker-compose
    workdir: /tmp/repo
    watch_paths: ["**"]
    steps: ["docker-compose up -d"]
`

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if _, err := Load(path); err == nil {
		t.Fatal("Load() expected error, got nil")
	}
}

func TestLoadRejectsGitComposeServicePathOutsideAllowlist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	content := `
server:
  listen_address: ":8080"
auth:
  webhook_header: X-Test
  webhook_token_env: TEST_TOKEN
database:
  url: postgres://zinohub:password@127.0.0.1:5432/zino-ci?sslmode=disable
hosts:
  h1:
    address: 127.0.0.1
    transport: ssh
    user: root
repos:
  r1:
    provider: gitea
    name: r1
    allowed_refs: [main]
checkouts:
  c1:
    repo: r1
    host: h1
    cwd: /tmp/repo
targets:
  t1:
    checkout: c1
    executor: git-compose
    watch_paths: ["loki/**"]
    compose_file: docker-compose.yml
    allowed_services: [loki]
    service_paths:
      prometheus: [prometheus/**]
`

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if _, err := Load(path); err == nil {
		t.Fatal("Load() expected error, got nil")
	}
}

func TestLoadDefaultsCheckoutSyncModeToGit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	content := `
server:
  listen_address: ":8080"
auth:
  webhook_header: X-Test
  webhook_token_env: TEST_TOKEN
database:
  url: postgres://zinohub:password@127.0.0.1:5432/zino-ci?sslmode=disable
hosts:
  h1:
    address: 127.0.0.1
    transport: ssh
    user: root
repos:
  r1:
    provider: gitea
    name: r1
    allowed_refs: [main]
checkouts:
  c1:
    repo: r1
    host: h1
    cwd: /tmp/repo
targets:
  t1:
    checkout: c1
    executor: docker-compose
    workdir: /tmp/repo
    watch_paths: ["**"]
    steps: ["docker-compose up -d"]
`

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if got := cfg.Checkouts["c1"].SyncMode; got != "git" {
		t.Fatalf("unexpected default sync_mode %q", got)
	}
}

// TestNormalizeOTLPEndpoint accepts host:port or a full URL and returns
// host:port; exporters append their own /v1/<signal> path.
func TestNormalizeOTLPEndpoint(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"http://192.168.0.243:4319", "192.168.0.243:4319"},
		{"https://collector:4318", "collector:4318"},
		{"https://collector:4318/v1/traces", "collector:4318"},
		{"http://collector:4319/", "collector:4319"},
		{"192.168.0.243:4319", "192.168.0.243:4319"},
		{"", ""},
	}

	for _, tc := range tests {
		if got := normalizeOTLPEndpoint(tc.in); got != tc.want {
			t.Fatalf("normalizeOTLPEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCollectorEndpoint(t *testing.T) {
	tests := []struct {
		name         string
		otlpEndpoint string // OTEL_EXPORTER_OTLP_ENDPOINT
		legacyEnv    string // OTEL_COLLECTOR_ENDPOINT
		yamlHost     string
		yamlPort     string
		want         string
	}{
		{"spec env wins", "http://collector:4319", "http://other:9999", "yamlhost", "1234", "collector:4319"},
		{"legacy env alias", "", "https://collector:4318", "yamlhost", "1234", "collector:4318"},
		{"env path suffix dropped", "http://collector:4319/v1/traces/", "", "", "", "collector:4319"},
		{"bare host:port env", "192.168.0.243:4319", "", "", "", "192.168.0.243:4319"},
		{"yaml host default port", "", "", "192.168.0.243", "", "192.168.0.243:4319"},
		{"yaml host and port", "", "", "collector", "4320", "collector:4320"},
		{"empty disables", "", "", "", "", ""},
		{"port without host disables", "", "", "", "4319", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tc.otlpEndpoint)
			t.Setenv("OTEL_COLLECTOR_ENDPOINT", tc.legacyEnv)

			obs := ObservabilityConfig{OTelCollectorHost: tc.yamlHost, OTelCollectorPort: tc.yamlPort}
			if got := obs.CollectorEndpoint(); got != tc.want {
				t.Fatalf("CollectorEndpoint() = %q, want %q", got, tc.want)
			}
		})
	}
}
