package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
)

func TestWebhookCreatesPlannedJob(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	store, err := jobs.NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatalf("jobs.NewStore() error = %v", err)
	}

	server := NewServer(cfg, "test-token", store, nil)
	body := map[string]any{
		"ref": "refs/heads/main",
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
	req.Header.Set(cfg.Auth.WebhookHeader, "Bearer test-token")

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	items := store.List()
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
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	store, err := jobs.NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatalf("jobs.NewStore() error = %v", err)
	}

	if _, err := store.Create(jobs.Job{
		Trigger: "gitea-push",
		Repo:    "ZinoHub",
		Ref:     "main",
		Status:  jobs.StatusPlanned,
	}); err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	server := NewServer(cfg, "test-token", store, nil)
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
