package jobs

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type Status string

const (
	StatusPlanned   Status = "planned"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusNoOp      Status = "no-op"
	StatusRejected  Status = "rejected"
)

type StepStatus string

const (
	StepSucceeded StepStatus = "succeeded"
	StepFailed    StepStatus = "failed"
)

type Job struct {
	ID                 string    `json:"id"`
	Trigger            string    `json:"trigger"`
	Repo               string    `json:"repo"`
	Ref                string    `json:"ref"`
	Before             string    `json:"before,omitempty"`
	After              string    `json:"after,omitempty"`
	Status             Status    `json:"status"`
	Message            string    `json:"message,omitempty"`
	Traceparent        string    `json:"traceparent,omitempty"`
	ChangedPaths       []string  `json:"changed_paths,omitempty"`
	Targets            []string  `json:"targets,omitempty"`
	Checkouts          []string  `json:"checkouts,omitempty"`
	RolloutGroups      []string  `json:"rollout_groups,omitempty"`
	ExecutionStartedAt time.Time `json:"execution_started_at,omitempty"`
	ExecutionEndedAt   time.Time `json:"execution_ended_at,omitempty"`
	Steps              []Step    `json:"steps,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type Step struct {
	Name       string     `json:"name"`
	Scope      string     `json:"scope,omitempty"`
	Command    string     `json:"command,omitempty"`
	Status     StepStatus `json:"status"`
	Output     string     `json:"output,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt time.Time  `json:"finished_at"`
}

type Store struct {
	path string
	mu   sync.RWMutex
	jobs []Job
}

func NewStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create store dir: %w", err)
	}

	store := &Store{path: path}
	if err := store.load(); err != nil {
		return nil, err
	}

	return store, nil
}

func (s *Store) Create(job Job) (Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	job.ID = newID()
	job.CreatedAt = now
	job.UpdatedAt = now
	s.jobs = append([]Job{job}, s.jobs...)

	if err := s.saveLocked(); err != nil {
		return Job{}, err
	}

	return job, nil
}

func (s *Store) List() []Job {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return slices.Clone(s.jobs)
}

func (s *Store) Get(id string) (Job, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, job := range s.jobs {
		if job.ID == id {
			return job, true
		}
	}

	return Job{}, false
}

func (s *Store) Update(id string, mutate func(*Job) error) (Job, error) {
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

		if err := s.saveLocked(); err != nil {
			return Job{}, err
		}

		return s.jobs[i], nil
	}

	return Job{}, fmt.Errorf("job %q not found", id)
}

func (s *Store) load() error {
	payload, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.jobs = []Job{}
			return nil
		}
		return fmt.Errorf("read job store: %w", err)
	}

	if len(payload) == 0 {
		s.jobs = []Job{}
		return nil
	}

	if err := json.Unmarshal(payload, &s.jobs); err != nil {
		return fmt.Errorf("decode job store: %w", err)
	}

	return nil
}

func (s *Store) saveLocked() error {
	payload, err := json.MarshalIndent(s.jobs, "", "  ")
	if err != nil {
		return fmt.Errorf("encode job store: %w", err)
	}

	if err := os.WriteFile(s.path, payload, 0o644); err != nil {
		return fmt.Errorf("write job store: %w", err)
	}

	return nil
}

func newID() string {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UTC().UnixNano())
	}

	return fmt.Sprintf("%d-%s", time.Now().UTC().Unix(), hex.EncodeToString(buf))
}
