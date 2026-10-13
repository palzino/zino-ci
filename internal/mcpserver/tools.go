package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"zino-ci/internal/jobs"
	"zino-ci/internal/observability"
)

// Registry holds the read-only zino-ci MCP tools.
type Registry struct {
	store jobs.Store
}

// NewRegistry builds a tool registry over a job store.
func NewRegistry(store jobs.Store) *Registry { return &Registry{store: store} }

// Tool is one registered MCP tool.
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Handle      func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error)
}

// All returns every tool exposed on /mcp.
func (r *Registry) All() []Tool {
	return []Tool{
		{
			Name: "list_jobs",
			Description: "List zino-ci deployment jobs, newest first. Optional status filter " +
				"(planned, running, succeeded, failed, no-op, rejected), optional exact repo name " +
				"filter, optional limit (default 25). Returns compact summaries; use get_job for " +
				"step-level output.",
			InputSchema: objSchema(map[string]any{
				"status": str("Filter by status: planned, running, succeeded, failed, no-op, rejected"),
				"repo":   str("Filter by exact repository name as recorded on the job (webhook repository.name)"),
				"limit":  num("Maximum jobs to return (default 25, max 200)"),
			}),
			Handle: r.listJobs,
		},
		{
			Name: "get_job",
			Description: "Get one zino-ci job by id with full detail: changed paths, matched targets, " +
				"rollout groups, timing, and per-step command output. Use the id from list_jobs.",
			InputSchema: objSchema(map[string]any{
				"id": str("Job id from list_jobs"),
			}, "id"),
			Handle: r.getJob,
		},
	}
}

type jobSummary struct {
	ID        string     `json:"id"`
	Repo      string     `json:"repo"`
	Ref       string     `json:"ref"`
	Status    string     `json:"status"`
	Message   string     `json:"message,omitempty"`
	Targets   []string   `json:"targets"`
	StepCount int        `json:"step_count"`
	TraceID   string     `json:"trace_id,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	StartedAt *time.Time `json:"execution_started_at,omitempty"`
	EndedAt   *time.Time `json:"execution_ended_at,omitempty"`
}

type jobDetail struct {
	ID            string       `json:"id"`
	Trigger       string       `json:"trigger"`
	Repo          string       `json:"repo"`
	Ref           string       `json:"ref"`
	Before        string       `json:"before,omitempty"`
	After         string       `json:"after,omitempty"`
	Status        string       `json:"status"`
	Message       string       `json:"message,omitempty"`
	TraceID       string       `json:"trace_id,omitempty"`
	ChangedPaths  []string     `json:"changed_paths"`
	Targets       []string     `json:"targets"`
	Checkouts     []string     `json:"checkouts"`
	RolloutGroups []string     `json:"rollout_groups"`
	CreatedAt     time.Time    `json:"created_at"`
	StartedAt     *time.Time   `json:"execution_started_at,omitempty"`
	EndedAt       *time.Time   `json:"execution_ended_at,omitempty"`
	Steps         []stepDetail `json:"steps"`
}

type stepDetail struct {
	Name       string     `json:"name"`
	Scope      string     `json:"scope,omitempty"`
	Command    string     `json:"command,omitempty"`
	Status     string     `json:"status"`
	Output     string     `json:"output,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

func (r *Registry) listJobs(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
	var in struct {
		Status string  `json:"status"`
		Repo   string  `json:"repo"`
		Limit  float64 `json:"limit"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return errorResult(err.Error()), nil
		}
	}

	if in.Status != "" && !validStatus(in.Status) {
		return errorResult(fmt.Sprintf("invalid status %q: must be one of planned, running, succeeded, failed, no-op, rejected", in.Status)), nil
	}

	limit := 25
	if in.Limit > 0 {
		limit = int(in.Limit)
	}
	if limit > 200 {
		limit = 200
	}

	all, err := r.store.List(ctx)
	if err != nil {
		return errorResult(err.Error()), nil
	}

	summaries := make([]jobSummary, 0, limit)
	for _, job := range all {
		if in.Status != "" && string(job.Status) != in.Status {
			continue
		}
		if in.Repo != "" && job.Repo != in.Repo {
			continue
		}
		summaries = append(summaries, summarize(job))
		if len(summaries) == limit {
			break
		}
	}

	return jsonResult(summaries)
}

func (r *Registry) getJob(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
	var in struct {
		ID string `json:"id"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return errorResult(err.Error()), nil
		}
	}
	if in.ID == "" {
		return errorResult("id is required"), nil
	}

	job, ok, err := r.store.Get(ctx, in.ID)
	if err != nil {
		return errorResult(err.Error()), nil
	}
	if !ok {
		return errorResult(fmt.Sprintf("job %q not found", in.ID)), nil
	}

	return jsonResult(detail(job))
}

func validStatus(status string) bool {
	switch jobs.Status(status) {
	case jobs.StatusPlanned, jobs.StatusRunning, jobs.StatusSucceeded,
		jobs.StatusFailed, jobs.StatusNoOp, jobs.StatusRejected:
		return true
	}
	return false
}

func summarize(job jobs.Job) jobSummary {
	return jobSummary{
		ID:        job.ID,
		Repo:      job.Repo,
		Ref:       job.Ref,
		Status:    string(job.Status),
		Message:   job.Message,
		Targets:   job.Targets,
		StepCount: len(job.Steps),
		TraceID:   observability.TraceIDFromTraceparent(job.Traceparent),
		CreatedAt: job.CreatedAt,
		StartedAt: optTime(job.ExecutionStartedAt),
		EndedAt:   optTime(job.ExecutionEndedAt),
	}
}

func detail(job jobs.Job) jobDetail {
	out := jobDetail{
		ID:            job.ID,
		Trigger:       job.Trigger,
		Repo:          job.Repo,
		Ref:           job.Ref,
		Before:        job.Before,
		After:         job.After,
		Status:        string(job.Status),
		Message:       job.Message,
		TraceID:       observability.TraceIDFromTraceparent(job.Traceparent),
		ChangedPaths:  job.ChangedPaths,
		Targets:       job.Targets,
		Checkouts:     job.Checkouts,
		RolloutGroups: job.RolloutGroups,
		CreatedAt:     job.CreatedAt,
		StartedAt:     optTime(job.ExecutionStartedAt),
		EndedAt:       optTime(job.ExecutionEndedAt),
		Steps:         make([]stepDetail, 0, len(job.Steps)),
	}
	for _, step := range job.Steps {
		out.Steps = append(out.Steps, stepDetail{
			Name:       step.Name,
			Scope:      step.Scope,
			Command:    step.Command,
			Status:     string(step.Status),
			Output:     step.Output,
			StartedAt:  optTime(step.StartedAt),
			FinishedAt: optTime(step.FinishedAt),
		})
	}
	return out
}

func optTime(v time.Time) *time.Time {
	if v.IsZero() {
		return nil
	}
	t := v.UTC()
	return &t
}

func objSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }

func jsonResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return textResult(string(b)), nil
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func errorResult(msg string) *mcp.CallToolResult {
	r := textResult(msg)
	r.IsError = true
	return r
}
