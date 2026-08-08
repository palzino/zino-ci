package jobs

import (
	"context"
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

// SelfDeployTarget is the config target that restarts zino-ci itself.
const SelfDeployTarget = "zino-ci"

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

// Store persists deployment jobs.
type Store interface {
	Create(ctx context.Context, job Job) (Job, error)
	List(ctx context.Context) ([]Job, error)
	Get(ctx context.Context, id string) (Job, bool, error)
	Update(ctx context.Context, id string, mutate func(*Job) error) (Job, error)
	Ping(ctx context.Context) error
	Close() error
}
