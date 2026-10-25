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

	"zino-ci/internal/buildinfo"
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
			// Self-deploy waits compare instance_id across the restart (ZDX-58).
			if id, _ := payload["instance_id"].(string); id == "" || id != buildinfo.Current().InstanceID {
				t.Fatalf("expected this process's instance_id in payload %#v", payload)
			}
			if started, _ := payload["started_at"].(string); started == "" {
				t.Fatalf("expected started_at in payload %#v", payload)
			}
			if _, ok := payload["build_revision"]; !ok {
				t.Fatalf("expected build_revision in payload %#v", payload)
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
				"modified": []string{"zinohub/main.go"},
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

	if len(items[0].Targets) != 1 || items[0].Targets[0] != "zinohub" {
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
	if !strings.Contains(body, "run monitor") {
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

// seedDashboardJobs creates one job per visibility-relevant shape:
// a successful deployment, a typed branch-gating rejection, a legacy
// gating rejection (kind empty, phrase in message), and an unexpected
// rejection (repo not configured).
func seedDashboardJobs(t *testing.T, store jobs.Store) {
	t.Helper()
	seed := []jobs.Job{
		{Trigger: "gitea-push", Repo: "ZinoHub", Ref: "main", Status: jobs.StatusSucceeded, Message: "deployment completed"},
		{Trigger: "gitea-push", Repo: "ZinoHub", Ref: "dev", Status: jobs.StatusFailed, Message: "1 target(s) failed: tf: terraform plan failed"},
		{Trigger: "gitea-push", Repo: "obs", Ref: "feature/x", Status: jobs.StatusRejected,
			RejectKind: jobs.RejectKindBranchGating,
			Message:    `ref "refs/heads/feature/x" is not allowed for repo "obs"`},
		{Trigger: "gitea-push", Repo: "obs", Ref: "legacy/gate", Status: jobs.StatusRejected,
			Message: `ref "refs/heads/legacy/gate" is not allowed for repo "obs"`},
		{Trigger: "gitea-push", Repo: "obs", Ref: "weird", Status: jobs.StatusRejected,
			RejectKind: jobs.RejectKindOther,
			Message:    `repo "ghost" is not configured`},
	}
	for _, job := range seed {
		if _, err := store.Create(context.Background(), job); err != nil {
			t.Fatalf("store.Create() error = %v", err)
		}
	}
}

func newDashboardServer(t *testing.T) (*Server, jobs.Store) {
	t.Helper()
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")
	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}
	store := jobs.NewMemoryStore()
	return NewServer(runtimeCfg, store, nil, nil), store
}

func TestDashboardHidesExpectedGatingRejectionsByDefault(t *testing.T) {
	server, store := newDashboardServer(t)
	seedDashboardJobs(t, store)

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// Unexpected rejections stay visible (quotes are HTML-escaped in markup)…
	if !strings.Contains(body, "is not configured") {
		t.Fatalf("unexpected rejection missing from default view")
	}
	// …while expected gating is hidden, typed or legacy.
	if strings.Contains(body, "feature/x") || strings.Contains(body, "legacy/gate") {
		t.Fatalf("branch-gating rejection visible by default")
	}
	// The nearby hidden-count note offers the reveal control.
	if !strings.Contains(body, "2 expected branch-gated pushes") || !strings.Contains(body, "show expected gating") {
		t.Fatalf("gating note missing: %s", body)
	}
	// No URL filter state: links stay plain.
	if strings.Contains(body, "?repo=") || strings.Contains(body, "?status=") {
		t.Fatalf("filter state leaked into URLs: %s", body)
	}
}

func TestDashboardRevealsGatingViaToggleOrRejectedFilter(t *testing.T) {
	cases := []struct {
		name   string
		cookie string
	}{
		{"gating toggle", "zino_prefs=gating=1"},
		{"rejected status filter", "zino_prefs=status=rejected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, store := newDashboardServer(t)
			seedDashboardJobs(t, store)

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Cookie", tc.cookie)
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, "feature/x") || !strings.Contains(body, "legacy/gate") {
				t.Fatalf("hidden gating rejections not revealed: %s", body)
			}
		})
	}
}

func TestDashboardAppliesCookieFilters(t *testing.T) {
	server, store := newDashboardServer(t)
	seedDashboardJobs(t, store)

	t.Run("repo filter", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", "zino_prefs=repo=ZinoHub")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		body := rec.Body.String()
		if !strings.Contains(body, "ZinoHub") || strings.Contains(body, "<td>obs</td>") {
			t.Fatalf("repo filter not applied: %s", body)
		}
		if !strings.Contains(body, "showing 1–2 of 2") {
			t.Fatalf("page info wrong for repo filter: %s", body)
		}
	})

	t.Run("ref substring filter", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", "zino_prefs=ref=main")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		body := rec.Body.String()
		if !strings.Contains(body, "ZinoHub") {
			t.Fatalf("ref filter dropped matching job: %s", body)
		}
		if strings.Contains(body, "weird") {
			t.Fatalf("ref filter kept non-matching job: %s", body)
		}
	})

	t.Run("status filter", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", "zino_prefs=status=failed")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		body := rec.Body.String()
		if !strings.Contains(body, "<code>dev</code>") {
			t.Fatalf("failed job not shown for status filter: %s", body)
		}
		if strings.Contains(body, ">weird<") {
			t.Fatalf("status filter kept rejected job: %s", body)
		}
	})

	t.Run("theme selection", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", "zino_prefs=theme=barbie")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), `data-theme="barbie"`) {
			t.Fatalf("theme cookie not applied: %s", rec.Body.String())
		}
	})

	t.Run("stale page clamps into range", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", "zino_prefs=page=99")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), "showing 1–3 of 3") {
			t.Fatalf("page did not clamp to 1: %s", rec.Body.String())
		}
	})

	t.Run("malformed cookie falls back to defaults", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", "zino_prefs=theme%3D%3A%3Abad|page=notanumber|status=nope")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("unexpected status %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `data-theme="neostyle"`) {
			t.Fatalf("malformed cookie did not fall back to default theme")
		}
	})
}

func TestJobsAPIReturnsRejectedJobs(t *testing.T) {
	server, store := newDashboardServer(t)
	seedDashboardJobs(t, store)

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/jobs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var payload []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if len(payload) != 5 {
		t.Fatalf("API must return every job including rejected ones, got %d", len(payload))
	}
}

func TestWebhookRecordsRejectionKind(t *testing.T) {
	cases := []struct {
		name         string
		repo         string
		ref          string
		wantKind     string
		wantResponse bool
	}{
		{"branch gating is expected", "obs", "refs/heads/hotfix-search", jobs.RejectKindBranchGating, true},
		{"unconfigured repo is unexpected", "ghost-repo", "refs/heads/main", jobs.RejectKindOther, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, store := newDashboardServer(t)
			runtimeCfg := server.runtime.Snapshot()
			body := map[string]any{
				"ref": tc.ref,
				"repository": map[string]any{
					"name": tc.repo,
				},
				"commits": []map[string]any{
					{"modified": []string{"docker-compose.yml"}},
				},
			}
			payload, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/webhooks/gitea", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(runtimeCfg.Config.Auth.WebhookHeader, "Bearer test-token")
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
			}
			var response map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if response["status"] != string(jobs.StatusRejected) {
				t.Fatalf("unexpected response status %#v", response["status"])
			}
			if response["reject_kind"] != tc.wantKind {
				t.Fatalf("reject_kind = %#v, want %q", response["reject_kind"], tc.wantKind)
			}

			items, err := store.List(context.Background())
			if err != nil {
				t.Fatalf("store.List() error = %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("expected 1 stored job, got %d", len(items))
			}
			if got := items[0].RejectionKind(); got != tc.wantKind {
				t.Fatalf("stored RejectionKind() = %q, want %q", got, tc.wantKind)
			}
		})
	}
}

func TestJobDetailBannersAndTargetOutcomes(t *testing.T) {
	server, store := newDashboardServer(t)
	ctx := context.Background()

	failed, err := store.Create(ctx, jobs.Job{
		Trigger: "gitea-push", Repo: "ZinoHub", Ref: "main",
		Status: jobs.StatusFailed, Message: "1 target(s) failed: tf: terraform plan failed (exit 1); sensitive output suppressed",
		Targets: []string{"tf"}, Steps: []jobs.Step{{Name: "terraform", Status: jobs.StepFailed}},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}
	rejected, err := store.Create(ctx, jobs.Job{
		Trigger: "gitea-push", Repo: "obs", Ref: "feature/x",
		Status: jobs.StatusRejected, RejectKind: jobs.RejectKindBranchGating,
		Message: `ref "refs/heads/feature/x" is not allowed for repo "obs"`,
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}
	recorded, err := store.Create(ctx, jobs.Job{
		Trigger: "gitea-push", Repo: "ZinoHub", Ref: "main", Status: jobs.StatusSucceeded,
		Targets:       []string{"alpha", "beta"},
		TargetResults: []jobs.TargetResult{{Target: "alpha", Status: jobs.TargetSucceeded}},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}
	legacy, err := store.Create(ctx, jobs.Job{
		Trigger: "gitea-push", Repo: "ZinoHub", Ref: "dev", Status: jobs.StatusSucceeded,
		Targets: []string{"alpha"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	t.Run("failed job shows deployment fault banner", func(t *testing.T) {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+failed.ID, nil))
		body := rec.Body.String()
		if !strings.Contains(body, "banner-fault") || !strings.Contains(body, "deployment fault") {
			t.Fatalf("failed banner missing: %s", body)
		}
		if !strings.Contains(body, `class="cmd-stamp refused"`) {
			t.Fatalf("failed stamp missing: %s", body)
		}
	})

	t.Run("rejected job shows rejection banner without fault styling", func(t *testing.T) {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+rejected.ID, nil))
		body := rec.Body.String()
		if !strings.Contains(body, "webhook rejected") || !strings.Contains(body, "no deployment attempted") {
			t.Fatalf("rejection banner missing: %s", body)
		}
		if !strings.Contains(body, "banner-rejected") || strings.Contains(body, `banner-fault">`) {
			t.Fatalf("rejection must not use fault styling: %s", body)
		}
	})

	t.Run("recorded target outcomes render per target", func(t *testing.T) {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+recorded.ID, nil))
		body := rec.Body.String()
		if !strings.Contains(body, "target outcomes") {
			t.Fatalf("outcomes section missing: %s", body)
		}
		if !strings.Contains(body, `status-succeeded">succeeded</span> <code>alpha</code>`) {
			t.Fatalf("alpha outcome missing: %s", body)
		}
		if !strings.Contains(body, `status-unknown">unknown</span> <code>beta</code>`) {
			t.Fatalf("beta must surface as unknown: %s", body)
		}
	})

	t.Run("legacy job without results stays conservative", func(t *testing.T) {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+legacy.ID, nil))
		body := rec.Body.String()
		if !strings.Contains(body, "were not recorded for this job") {
			t.Fatalf("legacy conservative note missing: %s", body)
		}
	})

	t.Run("detail page applies theme and wrap cookies", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/jobs/"+recorded.ID, nil)
		req.Header.Set("Cookie", "zino_prefs=theme=candy|wrap=0")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		body := rec.Body.String()
		// console-raw must sit on the <body> tag; the stylesheet mentions the
		// class too, so match the body-class context specifically.
		if !strings.Contains(body, `data-theme="candy"`) || !strings.Contains(body, "crt-flicker console-raw") {
			t.Fatalf("detail cookies not applied: %s", body)
		}
	})
}

func TestRepoDropdownKeepsOtherReposWhenFiltered(t *testing.T) {
	server, store := newDashboardServer(t)
	for _, j := range []jobs.Job{
		{Repo: "alpha", Ref: "main", Status: jobs.StatusSucceeded},
		{Repo: "beta", Ref: "feature", Status: jobs.StatusRejected, RejectKind: jobs.RejectKindBranchGating},
	} {
		if _, err := store.Create(t.Context(), j); err != nil {
			t.Fatal(err)
		}
	}
	for _, selected := range []string{"alpha", "beta"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", "zino_prefs=repo="+selected+"|ref=main|status=failed")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatal(rec.Body.String())
		}
		html := rec.Body.String()
		for _, repo := range []string{"alpha", "beta"} {
			option := `<option value="` + repo + `"`
			if repo == selected {
				option += ` selected`
			}
			option += `>` + repo + `</option>`
			if !strings.Contains(html, option) {
				t.Fatalf("selected %s: missing option %s", selected, option)
			}
		}
	}
}
