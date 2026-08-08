package jobs

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// MemoryStore is an in-memory Store for unit tests.
type MemoryStore struct {
	mu   sync.RWMutex
	jobs []Job
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{jobs: []Job{}}
}

func (s *MemoryStore) Close() error { return nil }

func (s *MemoryStore) Ping(context.Context) error { return nil }

func (s *MemoryStore) Create(_ context.Context, job Job) (Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	job.ID = newID()
	job.CreatedAt = now
	job.UpdatedAt = now
	normalizeJobSlices(&job)
	s.jobs = append([]Job{job}, s.jobs...)
	return job, nil
}

func (s *MemoryStore) List(_ context.Context) ([]Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.jobs), nil
}

func (s *MemoryStore) Get(_ context.Context, id string) (Job, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, job := range s.jobs {
		if job.ID == id {
			return job, true, nil
		}
	}
	return Job{}, false, nil
}

func (s *MemoryStore) Update(_ context.Context, id string, mutate func(*Job) error) (Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.jobs {
		if s.jobs[i].ID != id {
			continue
		}
		if err := mutate(&s.jobs[i]); err != nil {
			return Job{}, err
		}
		s.jobs[i].UpdatedAt = time.Now().UTC()
		normalizeJobSlices(&s.jobs[i])
		return s.jobs[i], nil
	}
	return Job{}, fmt.Errorf("job %q not found", id)
}
