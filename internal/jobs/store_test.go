package jobs

import (
	"context"
	"strings"
	"testing"
)

func TestMemoryStoreCreateAndList(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	job, err := store.Create(ctx, Job{
		Trigger: "gitea-push",
		Repo:    "ZinoHub",
		Ref:     "main",
		Status:  StatusPlanned,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if job.ID == "" {
		t.Fatal("expected job id")
	}

	items, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 job, got %d", len(items))
	}
	if items[0].ID != job.ID {
		t.Fatalf("unexpected job id %q", items[0].ID)
	}
}

func TestMemoryStoreUpdate(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	job, err := store.Create(ctx, Job{
		Trigger: "gitea-push",
		Repo:    "ZinoHub",
		Ref:     "main",
		Status:  StatusPlanned,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if _, err := store.Update(ctx, job.ID, func(job *Job) error {
		job.Status = StatusRunning
		job.Message = "execution started"
		return nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	got, ok, err := store.Get(ctx, job.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok {
		t.Fatal("expected job to exist")
	}
	if got.Status != StatusRunning {
		t.Fatalf("unexpected status %q", got.Status)
	}
	if got.Message != "execution started" {
		t.Fatalf("unexpected message %q", got.Message)
	}
}

func TestNormalizeDatabaseURLSSLModeFalse(t *testing.T) {
	got, err := normalizeDatabaseURL("postgres://zinohub:password123!@192.168.0.33:5432/zino-ci?sslmode=false")
	if err != nil {
		t.Fatalf("normalizeDatabaseURL() error = %v", err)
	}
	if !strings.Contains(got, "sslmode=disable") {
		t.Fatalf("expected sslmode=disable, got %q", got)
	}
	if !strings.Contains(got, "192.168.0.33") || !strings.Contains(got, "zino-ci") {
		t.Fatalf("unexpected normalized url %q", got)
	}
}
