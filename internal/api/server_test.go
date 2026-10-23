package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/mcpserver"
	"zino-ci/internal/poller"
)

func TestHealthReturnsServiceStatus(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()

	server := NewServer(runtimeCfg, store, nil, nil)

	for _, path := range []string{"/health", "/healthz"} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()

			server.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
			}

			var payload map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("json.Unmarshal() error = %v body=%s", err, rec.Body.String())
			}

			if payload["service"] != "zino-ci" {
				t.Fatalf("unexpected service %#v", payload["service"])
			}
			if payload["status"] != "ok" {
				t.Fatalf("unexpected status %#v", payload["status"])
			}
			if payload["version"] == "" {
				t.Fatalf("expected version in payload %#v", payload)
			}
			if payload["config_loaded_at"] == "" {
				t.Fatalf("expected config_loaded_at in payload %#v", payload)
			}
			if _, ok := payload["uptime_seconds"]; !ok {
				t.Fatalf("expected uptime_seconds in payload %#v", payload)
			}
			checks, ok := payload["checks"].(map[string]any)
			if !ok || checks["config"] != "ok" {
				t.Fatalf("expected checks.config=ok in payload %#v", payload)
			}
			if checks["jobs"] != "ok" {
				t.Fatalf("expected checks.jobs=ok in payload %#v", payload)
			}
		})
	}
}

func TestWebhookCreatesPlannedJob(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()

	server := NewServer(runtimeCfg, store, nil, nil)
	body := map[string]any{
		"ref": "refs/heads/main-release",
		"repository": map[string]any{
			"name": "ZinoHub",
		},
		"commits": []map[string]any{
			{
				"modified": []string{"stack/downloading/x-downloader-api/main.go"},
			},
		},
	}

	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/webhooks/gitea", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(runtimeCfg.Snapshot().Config.Auth.WebhookHeader, "Bearer test-token")

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	items, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("store.List() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 job, got %d", len(items))
	}

	if items[0].Status != jobs.StatusPlanned {
		t.Fatalf("unexpected status %q", items[0].Status)
	}

	if len(items[0].Targets) != 1 || items[0].Targets[0] != "x-downloader-api" {
		t.Fatalf("unexpected targets %#v", items[0].Targets)
	}
}

func TestDashboardRendersStoredJobs(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()

	if _, err := store.Create(context.Background(), jobs.Job{
		Trigger: "gitea-push",
		Repo:    "ZinoHub",
		Ref:     "main",
		Status:  jobs.StatusPlanned,
	}); err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	server := NewServer(runtimeCfg, store, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	if !strings.Contains(body, "Zino CI Run History") {
		t.Fatalf("dashboard title missing: %s", body)
	}
	if !strings.Contains(body, "ZinoHub") {
		t.Fatalf("dashboard repo missing: %s", body)
	}
}

func TestConfigReloadRejectsInvalidConfigAndKeepsCurrent(t *testing.T) {
	t.Setenv("TEST_TOKEN", "test-token")

	configPath := filepath.Join(t.TempDir(), "config.yml")
	validConfig := `
server:
  listen_address: ":8080"
auth:
  webhook_header: Authorization
  webhook_token_env: TEST_TOKEN
  webhook_token_prefix: Bearer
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
	if err := os.WriteFile(configPath, []byte(validConfig), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	runtimeCfg, err := config.LoadRuntime(configPath)
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()

	server := NewServer(runtimeCfg, store, nil, nil)

	if err := os.WriteFile(configPath, []byte("not: [valid"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/config/reload", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	snapshot := runtimeCfg.Snapshot()
	if got := len(snapshot.Config.Targets); got != 1 {
		t.Fatalf("expected runtime to keep last good config, got %d targets", got)
	}
}

func TestMCPEndpointRoutedWithoutAuth(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	mcpSrv := mcpserver.New(jobs.NewMemoryStore(), "test", nil)
	server := NewServer(runtimeCfg, jobs.NewMemoryStore(), nil, mcpserver.Handler(mcpSrv))

	// A bare GET is answered by the MCP handler itself (405: stateless mode
	// has no session streams), not by routing (404) or auth (401): read-only
	// and unauthenticated by design.
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 from MCP handler, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPollerAPIReportsStatus(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()
	p := poller.New(runtimeCfg, store, nil, nil)
	server := NewServer(runtimeCfg, store, nil, nil, p)

	req := httptest.NewRequest(http.MethodGet, "/api/poller", nil)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v body=%s", err, rec.Body.String())
	}

	if payload["enabled"] != true {
		t.Fatalf("unexpected enabled %#v", payload["enabled"])
	}
	if payload["interval_seconds"] != float64(60) {
		t.Fatalf("unexpected interval_seconds %#v", payload["interval_seconds"])
	}
}

func TestPollerAPIWithoutPollerReportsDisabled(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()
	server := NewServer(runtimeCfg, store, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/poller", nil)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v body=%s", err, rec.Body.String())
	}

	if payload["enabled"] != false {
		t.Fatalf("unexpected enabled %#v", payload["enabled"])
	}
}

func TestIndexRendersPollCountdownWhenEnabled(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()
	p := poller.New(runtimeCfg, store, nil, nil)
	server := NewServer(runtimeCfg, store, nil, nil, p)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	for _, want := range []string{`id="poll-countdown"`, "data-next=", "github poll"} {
		if !strings.Contains(body, want) {
			t.Fatalf("index body missing %q", want)
		}
	}

	// Without a poller the countdown element must be absent.
	plain := NewServer(runtimeCfg, store, nil, nil)
	rec2 := httptest.NewRecorder()
	plain.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec2.Code, rec2.Body.String())
	}
	if strings.Contains(rec2.Body.String(), "data-next=") {
		t.Fatal("index body rendered countdown without a poller")
	}
}
