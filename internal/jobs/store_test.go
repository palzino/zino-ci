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
