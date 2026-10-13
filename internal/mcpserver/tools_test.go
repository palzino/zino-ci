package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"zino-ci/internal/jobs"
)

func seedStore(t *testing.T) (*jobs.MemoryStore, []jobs.Job) {
	t.Helper()
	store := jobs.NewMemoryStore()

	created := []jobs.Job{}
	for _, job := range []jobs.Job{
		{
			Trigger: "gitea-push",
			Repo:    "ZinoHub",
			Ref:     "main",
			Before:  "1111111111111111111111111111111111111111",
			After:   "2222222222222222222222222222222222222222",
			Status:  jobs.StatusSucceeded,
			Message: "deployed zinohub",
			Targets: []string{"zinohub"},
			Steps:   []jobs.Step{{Name: "build", Scope: "target", Command: "go build -o temp .", Status: jobs.StepSucceeded, Output: "built"}},
		},
		{
			Trigger:            "gitea-push",
			Repo:               "zino-ci",
			Ref:                "main",
			Status:             jobs.StatusFailed,
			Message:            "step failed",
			Targets:            []string{"zino-ci"},
			ChangedPaths:       []string{"cmd/server/main.go"},
			ExecutionStartedAt: time.Now().UTC().Add(-time.Minute),
			ExecutionEndedAt:   time.Now().UTC(),
			Steps:              []jobs.Step{{Name: "deploy", Status: jobs.StepFailed, Output: "exit status 1"}},
		},
		{
			Trigger: "gitea-push",
			Repo:    "Zinodex",
			Ref:     "main-release",
			Status:  jobs.StatusRunning,
			Targets: []string{"zinodex"},
		},
	} {
		stored, err := store.Create(context.Background(), job)
		if err != nil {
			t.Fatalf("seed job: %v", err)
		}
		created = append(created, stored)
	}

	return store, created
}

func callTool(t *testing.T, tool Tool, args string) string {
	t.Helper()
	raw := json.RawMessage(args)
	if args == "" {
		raw = nil
	}
	res, err := tool.Handle(context.Background(), raw)
	if err != nil {
		t.Fatalf("tool %s: %v", tool.Name, err)
	}
	if res.IsError {
		t.Fatalf("tool %s returned error result: %s", tool.Name, resultText(res))
	}
	return resultText(res)
}

func resultText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

func TestListJobsDefaultsNewestFirst(t *testing.T) {
	store, created := seedStore(t)
	tools := NewRegistry(store).All()
	list := toolByName(t, tools, "list_jobs")

	var got []jobSummary
	if err := json.Unmarshal([]byte(callTool(t, list, `{}`)), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 jobs, got %d", len(got))
	}
	if got[0].ID != created[2].ID || got[2].ID != created[0].ID {
		t.Fatalf("expected newest first, got %s .. %s", got[0].ID, got[2].ID)
	}
	if got[1].StepCount != 1 {
		t.Fatalf("expected step_count 1, got %d", got[1].StepCount)
	}
}

func TestListJobsFilters(t *testing.T) {
	store, _ := seedStore(t)
	tools := NewRegistry(store).All()
	list := toolByName(t, tools, "list_jobs")

	var byStatus []jobSummary
	if err := json.Unmarshal([]byte(callTool(t, list, `{"status":"running"}`)), &byStatus); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(byStatus) != 1 || byStatus[0].Repo != "Zinodex" {
		t.Fatalf("status filter: %+v", byStatus)
	}

	var byRepo []jobSummary
	if err := json.Unmarshal([]byte(callTool(t, list, `{"repo":"zino-ci"}`)), &byRepo); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(byRepo) != 1 || byRepo[0].Status != "failed" {
		t.Fatalf("repo filter: %+v", byRepo)
	}

	var limited []jobSummary
	if err := json.Unmarshal([]byte(callTool(t, list, `{"limit":2}`)), &limited); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(limited) != 2 {
		t.Fatalf("limit filter: %d", len(limited))
	}
}

func TestListJobsInvalidStatus(t *testing.T) {
	store, _ := seedStore(t)
	tools := NewRegistry(store).All()
	list := toolByName(t, tools, "list_jobs")

	res, err := list.Handle(context.Background(), json.RawMessage(`{"status":"pending"}`))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected error result for invalid status")
	}
}

func TestGetJob(t *testing.T) {
	store, created := seedStore(t)
	tools := NewRegistry(store).All()
	get := toolByName(t, tools, "get_job")

	args, _ := json.Marshal(map[string]string{"id": created[1].ID})
	var got jobDetail
	if err := json.Unmarshal([]byte(callTool(t, get, string(args))), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.ID != created[1].ID || got.Repo != "zino-ci" || got.Status != "failed" {
		t.Fatalf("unexpected detail: %+v", got)
	}
	if len(got.Steps) != 1 || got.Steps[0].Output != "exit status 1" {
		t.Fatalf("unexpected steps: %+v", got.Steps)
	}
	if got.StartedAt == nil || got.EndedAt == nil {
		t.Fatalf("expected execution timestamps on finished job: %+v", got)
	}
	if len(got.ChangedPaths) != 1 || got.ChangedPaths[0] != "cmd/server/main.go" {
		t.Fatalf("unexpected changed paths: %+v", got.ChangedPaths)
	}
}

func TestGetJobUnstartedHasNoTimestamps(t *testing.T) {
	store, created := seedStore(t)
	tools := NewRegistry(store).All()
	get := toolByName(t, tools, "get_job")

	args, _ := json.Marshal(map[string]string{"id": created[2].ID})
	raw := callTool(t, get, string(args))
	if strings.Contains(raw, "execution_started_at") {
		t.Fatalf("unstarted job should omit execution_started_at, body: %s", raw)
	}
}

func TestGetJobNotFound(t *testing.T) {
	store, _ := seedStore(t)
	tools := NewRegistry(store).All()
	get := toolByName(t, tools, "get_job")

	res, err := get.Handle(context.Background(), json.RawMessage(`{"id":"does-not-exist"}`))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected error result for unknown id")
	}
}

func TestGetJobRequiresID(t *testing.T) {
	store, _ := seedStore(t)
	tools := NewRegistry(store).All()
	get := toolByName(t, tools, "get_job")

	res, err := get.Handle(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected error result for missing id")
	}
}

func toolByName(t *testing.T, tools []Tool, name string) Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not registered", name)
	return Tool{}
}
