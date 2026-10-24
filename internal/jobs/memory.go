package jobs

import (
	"context"
	"fmt"
	"slices"
	"strings"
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
	if job.RetrySource() != "" && (job.Status == StatusPlanned || job.Status == StatusRunning) {
		for _, existing := range s.jobs {
			if existing.Trigger == job.Trigger && (existing.Status == StatusPlanned || existing.Status == StatusRunning) {
				return Job{}, ErrRetryInProgress
			}
		}
	}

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

// ListSummaries mirrors the Postgres summary semantics: filters, gating
// visibility, ordering, paging, and summaries stripped of Steps and
// ChangedPaths.
func (s *MemoryStore) ListSummaries(_ context.Context, query SummaryQuery) ([]Job, error) {
	matches := s.summaryMatcher(query)

	s.mu.RLock()
	defer s.mu.RUnlock()

	limit := query.Limit
	if limit <= 0 {
		limit = 25
	}

	out := []Job{}
	matched := 0
	for _, job := range s.jobs {
		if !matches(job) {
			continue
		}
		if matched < query.Offset {
			matched++
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, summarizeJob(job))
		matched++
	}
	return out, nil
}

// SummaryCounts mirrors the Postgres aggregates over the same scope rules.
func (s *MemoryStore) SummaryCounts(_ context.Context, query SummaryQuery) (SummaryCounts, error) {
	counts := SummaryCounts{ByStatus: map[string]int{}}
	repos := map[string]struct{}{}
	matches := s.summaryMatcher(query)
	scoped := s.summaryMatcher(SummaryQuery{Repo: query.Repo, Ref: query.Ref, IncludeGating: true})

	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, job := range s.jobs {
		if scoped(job) {
			counts.All++
			counts.ByStatus[string(job.Status)]++
			if job.RejectionKind() == RejectKindBranchGating {
				counts.HiddenGating++
			}
			repos[job.Repo] = struct{}{}
		}
		if matches(job) {
			counts.Matching++
		}
	}
	for repo := range repos {
		counts.Repos = append(counts.Repos, repo)
	}
	slices.Sort(counts.Repos)
	return counts, nil
}

func (s *MemoryStore) summaryMatcher(query SummaryQuery) func(Job) bool {
	statuses := map[Status]struct{}{}
	for _, status := range query.Statuses {
		statuses[status] = struct{}{}
	}
	refLower := strings.ToLower(query.Ref)
	return func(job Job) bool {
		if query.Repo != "" && job.Repo != query.Repo {
			return false
		}
		if refLower != "" && !strings.Contains(strings.ToLower(job.Ref), refLower) {
			return false
		}
		if len(statuses) > 0 {
			if _, ok := statuses[job.Status]; !ok {
				return false
			}
		}
		if !query.IncludeGating && job.RejectionKind() == RejectKindBranchGating {
			return false
		}
		return true
	}
}

func summarizeJob(job Job) Job {
	job.Steps = []Step{}
	job.ChangedPaths = []string{}
	return job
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
