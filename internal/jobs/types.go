package jobs

import (
	"context"
	"errors"
	"strings"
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

const RetryTriggerPrefix = "retry:"

var ErrRetryInProgress = errors.New("a retry of this job is already queued or running")

// RetrySource identifies the original record without changing its history.
func (j Job) RetrySource() string {
	source, found := strings.CutPrefix(j.Trigger, RetryTriggerPrefix)
	if !found {
		return ""
	}
	return source
}

type Job struct {
	ID                 string         `json:"id"`
	Trigger            string         `json:"trigger"`
	Repo               string         `json:"repo"`
	Ref                string         `json:"ref"`
	Before             string         `json:"before,omitempty"`
	After              string         `json:"after,omitempty"`
	Status             Status         `json:"status"`
	Message            string         `json:"message,omitempty"`
	Traceparent        string         `json:"traceparent,omitempty"`
	ChangedPaths       []string       `json:"changed_paths,omitempty"`
	Targets            []string       `json:"targets,omitempty"`
	Checkouts          []string       `json:"checkouts,omitempty"`
	RolloutGroups      []string       `json:"rollout_groups,omitempty"`
	ExecutionStartedAt time.Time      `json:"execution_started_at,omitempty"`
	ExecutionEndedAt   time.Time      `json:"execution_ended_at,omitempty"`
	Steps              []Step         `json:"steps,omitempty"`
	TargetResults      []TargetResult `json:"target_results,omitempty"`
	RejectKind         string         `json:"reject_kind,omitempty"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
}

// RejectKind values stored on rejected jobs. Legacy rows are empty
// (RejectKindUnknown); RejectionKind classifies those conservatively.
const (
	RejectKindBranchGating = "branch-gating"
	RejectKindOther        = "other"
	RejectKindUnknown      = ""
)

// rejectGatingPhrase is the stable phrase in the planner's branch-gating
// refusal message. It is shared with the migration 000003 backfill and with
// the conservative legacy fallback in RejectionKind.
const rejectGatingPhrase = "is not allowed for repo"

// RejectionKind reports why a rejected push was refused, classifying legacy
// rows from their stored message. Non-rejected jobs have no kind. Anything not
// recognizable as expected branch gating classifies as the opposite of hidden:
// unexpected, so it is never silently filtered out of the dashboard.
func (j Job) RejectionKind() string {
	if j.Status != StatusRejected {
		return RejectKindUnknown
	}
	if j.RejectKind != "" {
		return j.RejectKind
	}
	if strings.Contains(j.Message, rejectGatingPhrase) {
		return RejectKindBranchGating
	}
	return RejectKindOther
}

// TargetStatus is the recorded deployment outcome for one planned target. It
// describes what the dispatcher executed, not the live health of the
// underlying services.
type TargetStatus string

const (
	TargetSucceeded TargetStatus = "succeeded"
	TargetFailed    TargetStatus = "failed"
	TargetSkipped   TargetStatus = "skipped"
	TargetUnknown   TargetStatus = "unknown"
)

// TargetResult records the deployment outcome of one planned target. Legacy
// jobs have no results at all; presentations must treat missing results as
// TargetUnknown rather than inferring them.
type TargetResult struct {
	Target string       `json:"target"`
	Status TargetStatus `json:"status"`
	Note   string       `json:"note,omitempty"`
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

// SummaryQuery selects a page of job summaries for the dashboard. Empty
// Repo/Ref disable those filters; Ref matches as a case-insensitive substring.
// Statuses is an optional allow-list; empty means every status. When
// IncludeGating is false, expected branch-gating rejections are excluded.
type SummaryQuery struct {
	Repo          string
	Ref           string
	Statuses      []Status
	IncludeGating bool
	Limit         int
	Offset        int
}

// SummaryCounts aggregates the job history for dashboard counters. All,
// ByStatus, and HiddenGating cover the repo/ref scope and ignore the status
// filter. Repos lists every repository regardless of filters. Matching applies
// the query's status filter and gating visibility rule and is the pagination
// denominator.
type SummaryCounts struct {
	All          int
	ByStatus     map[string]int
	HiddenGating int
	Repos        []string
	Matching     int
}

// Store persists deployment jobs.
type Store interface {
	Create(ctx context.Context, job Job) (Job, error)
	List(ctx context.Context) ([]Job, error)
	// ListSummaries returns one page of jobs without Steps and without
	// ChangedPaths; use Get when step output is actually needed.
	ListSummaries(ctx context.Context, query SummaryQuery) ([]Job, error)
	// SummaryCounts aggregates counters for the dashboard over the query's
	// repo/ref scope. Limit and Offset are ignored.
	SummaryCounts(ctx context.Context, query SummaryQuery) (SummaryCounts, error)
	Get(ctx context.Context, id string) (Job, bool, error)
	Update(ctx context.Context, id string, mutate func(*Job) error) (Job, error)
	Ping(ctx context.Context) error
	Close() error
}
