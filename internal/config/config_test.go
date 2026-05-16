package config

import (
	"os"
	"path/filepath"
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

	if got := cfg.Checkouts["marketplays-prod"].SyncMode; got != "none" {
		t.Fatalf("unexpected marketplays-prod sync_mode %q", got)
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

func TestLoadDefaultsCheckoutSyncModeToGit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	content := `
server:
  listen_address: ":8080"
auth:
  webhook_header: X-Test
  webhook_token_env: TEST_TOKEN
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
