package jobs

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

func assertActiveRetryUniqueness(t *testing.T, store Store) {
	t.Helper()
	trigger := RetryTriggerPrefix + newID()
	attempts := make(chan error, 12)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			_, err := store.Create(t.Context(), Job{Trigger: trigger, Repo: "retry-test", Ref: "main", Status: StatusPlanned})
			attempts <- err
		})
	}
	wg.Wait()
	close(attempts)
	accepted := 0
	for err := range attempts {
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrRetryInProgress) {
			t.Fatal(err)
		}
	}
	if accepted != 1 {
		t.Fatalf("created %d active retries, want 1", accepted)
	}
	all, err := store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, j := range all {
		if j.Trigger == trigger {
			id = j.ID
			break
		}
	}
	if id == "" {
		t.Fatal("retry not stored")
	}
	// Planned -> running must retain protection; terminal failure releases it.
	for _, status := range []Status{StatusRunning, StatusFailed} {
		_, err = store.Update(t.Context(), id, func(j *Job) error { j.Status = status; return nil })
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.Create(t.Context(), Job{Trigger: trigger, Repo: "retry-test", Ref: "main", Status: StatusPlanned})
		if status == StatusRunning && !errors.Is(err, ErrRetryInProgress) {
			t.Fatalf("running duplicate: %v", err)
		}
		if status == StatusFailed && err != nil {
			t.Fatalf("new attempt after failure: %v", err)
		}
	}
}

func TestMemoryActiveRetryUniqueness(t *testing.T) { assertActiveRetryUniqueness(t, NewMemoryStore()) }

func TestPostgresActiveRetryUniqueness(t *testing.T) {
	store := openLiveStore(t)
	// Test only its generated retry records; do not touch deployment history.
	before, err := store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, j := range before {
		known[j.ID] = true
	}
	t.Cleanup(func() {
		after, err := store.List(context.Background())
		if err != nil {
			t.Error(err)
			return
		}
		for _, j := range after {
			if !known[j.ID] && j.Repo == "retry-test" {
				if _, err := store.db.ExecContext(context.Background(), "DELETE FROM jobs WHERE id = $1", j.ID); err != nil {
					t.Error(fmt.Errorf("cleanup retry: %w", err))
				}
			}
		}
	})
	assertActiveRetryUniqueness(t, store)
}
