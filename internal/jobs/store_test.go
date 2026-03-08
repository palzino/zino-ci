package jobs

import (
	"path/filepath"
	"testing"
)

func TestStorePersistsJobs(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "jobs.json")
	store, err := NewStore(storePath)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}

	job, err := store.Create(Job{
		Trigger: "gitea-push",
		Repo:    "ZinoHub",
		Ref:     "main",
		Status:  StatusPlanned,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	reloaded, err := NewStore(storePath)
	if err != nil {
		t.Fatalf("NewStore() reload error = %v", err)
	}

	got, ok := reloaded.Get(job.ID)
	if !ok {
		t.Fatalf("Get(%q) = not found", job.ID)
	}

	if got.Repo != "ZinoHub" {
		t.Fatalf("unexpected repo %q", got.Repo)
	}
}

func TestStoreUpdateMutatesPersistedJob(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "jobs.json")
	store, err := NewStore(storePath)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}

	job, err := store.Create(Job{
		Trigger: "gitea-push",
		Repo:    "ZinoHub",
		Ref:     "main",
		Status:  StatusPlanned,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if _, err := store.Update(job.ID, func(job *Job) error {
		job.Status = StatusRunning
		job.Steps = append(job.Steps, Step{Name: "step", Status: StepSucceeded})
		return nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	got, ok := store.Get(job.ID)
	if !ok {
		t.Fatalf("Get(%q) = not found", job.ID)
	}
	if got.Status != StatusRunning {
		t.Fatalf("unexpected status %q", got.Status)
	}
	if len(got.Steps) != 1 {
		t.Fatalf("unexpected step count %d", len(got.Steps))
	}
}
