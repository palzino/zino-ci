package jobs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMemoryStoreCreateAndList(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	job, err := store.Create(ctx, Job{
		Trigger: "gitea-push",
		Repo:    "ZinoHub",
		Ref:     "main",
		Status:  StatusPlanned,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if job.ID == "" {
		t.Fatal("expected job id")
	}

	items, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 job, got %d", len(items))
	}
	if items[0].ID != job.ID {
		t.Fatalf("unexpected job id %q", items[0].ID)
	}
}

func TestMemoryStoreUpdate(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	job, err := store.Create(ctx, Job{
		Trigger: "gitea-push",
		Repo:    "ZinoHub",
		Ref:     "main",
		Status:  StatusPlanned,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if _, err := store.Update(ctx, job.ID, func(job *Job) error {
		job.Status = StatusRunning
		job.Message = "execution started"
		return nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	got, ok, err := store.Get(ctx, job.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok {
		t.Fatal("expected job to exist")
	}
	if got.Status != StatusRunning {
		t.Fatalf("unexpected status %q", got.Status)
	}
	if got.Message != "execution started" {
		t.Fatalf("unexpected message %q", got.Message)
	}
}

func TestNormalizeDatabaseURLSSLModeFalse(t *testing.T) {
	got, err := normalizeDatabaseURL("postgres://zinohub:password123!@192.168.0.33:5432/zino-ci?sslmode=false")
	if err != nil {
		t.Fatalf("normalizeDatabaseURL() error = %v", err)
	}
	if !strings.Contains(got, "sslmode=disable") {
		t.Fatalf("expected sslmode=disable, got %q", got)
	}
	if !strings.Contains(got, "192.168.0.33") || !strings.Contains(got, "zino-ci") {
		t.Fatalf("unexpected normalized url %q", got)
	}
}

// seedSummaryJobs creates one of every dashboard-relevant shape. Jobs are
// created in order and Create prepends, so List order is the reverse of this
// slice: newest first.
func seedSummaryJobs(t *testing.T, store *MemoryStore) {
	t.Helper()
	seed := []Job{
		{Repo: "ZinoHub", Ref: "main", Status: StatusSucceeded, Targets: []string{"zinohub"},
			Steps: []Step{{Name: "deploy", Status: StepSucceeded}}, ChangedPaths: []string{"zinohub/main.go"}},
		{Repo: "ZinoHub", Ref: "dev", Status: StatusFailed},
		{Repo: "obs", Ref: "main", Status: StatusRunning},
		{Repo: "obs", Ref: "feature/x", Status: StatusRejected,
			RejectKind: RejectKindBranchGating,
			Message:    `ref "refs/heads/feature/x" is not allowed for repo "obs"`},
		{Repo: "obs", Ref: "legacy/gate", Status: StatusRejected,
			Message: `ref "refs/heads/legacy/gate" is not allowed for repo "obs"`},
		{Repo: "obs", Ref: "weird", Status: StatusRejected,
			RejectKind: RejectKindOther,
			Message:    `repo "ghost" is not configured`},
	}
	for _, job := range seed {
		if _, err := store.Create(context.Background(), job); err != nil {
			t.Fatalf("store.Create() error = %v", err)
		}
	}
}

func TestMemoryStoreSummariesHideExpectedGatingByDefault(t *testing.T) {
	store := NewMemoryStore()
	seedSummaryJobs(t, store)
	ctx := context.Background()

	defaultView, err := store.ListSummaries(ctx, SummaryQuery{})
	if err != nil {
		t.Fatalf("ListSummaries() error = %v", err)
	}
	if len(defaultView) != 4 {
		t.Fatalf("expected 4 visible jobs (gating hidden), got %d: %+v", len(defaultView), statuses(defaultView))
	}
	for _, job := range defaultView {
		if job.RejectionKind() == RejectKindBranchGating {
			t.Fatalf("branch-gating rejection leaked into default view: %+v", job)
		}
	}

	everything, err := store.ListSummaries(ctx, SummaryQuery{IncludeGating: true})
	if err != nil {
		t.Fatalf("ListSummaries() error = %v", err)
	}
	if len(everything) != 6 {
		t.Fatalf("expected 6 jobs with gating included, got %d", len(everything))
	}
}

func TestMemoryStoreSummariesStatusFilterWithGating(t *testing.T) {
	store := NewMemoryStore()
	seedSummaryJobs(t, store)
	ctx := context.Background()

	rejectedOnly, err := store.ListSummaries(ctx, SummaryQuery{Statuses: []Status{StatusRejected}})
	if err != nil {
		t.Fatalf("ListSummaries() error = %v", err)
	}
	if len(rejectedOnly) != 1 || rejectedOnly[0].RejectionKind() != RejectKindOther {
		t.Fatalf("expected only the unexpected rejection, got %+v", statuses(rejectedOnly))
	}

	rejectedAll, err := store.ListSummaries(ctx, SummaryQuery{Statuses: []Status{StatusRejected}, IncludeGating: true})
	if err != nil {
		t.Fatalf("ListSummaries() error = %v", err)
	}
	if len(rejectedAll) != 3 {
		t.Fatalf("expected all 3 rejections, got %d", len(rejectedAll))
	}
}

func TestMemoryStoreSummariesRepoRefFiltersAndPaging(t *testing.T) {
	store := NewMemoryStore()
	seedSummaryJobs(t, store)
	ctx := context.Background()

	// Ref is a case-insensitive substring match.
	byRef, err := store.ListSummaries(ctx, SummaryQuery{Ref: "MAIN", IncludeGating: true})
	if err != nil {
		t.Fatalf("ListSummaries() error = %v", err)
	}
	if len(byRef) != 2 {
		t.Fatalf("expected 2 jobs matching ref substring, got %+v", statuses(byRef))
	}

	byRepo, err := store.ListSummaries(ctx, SummaryQuery{Repo: "ZinoHub", IncludeGating: true})
	if err != nil {
		t.Fatalf("ListSummaries() error = %v", err)
	}
	if len(byRepo) != 2 {
		t.Fatalf("expected 2 ZinoHub jobs, got %d", len(byRepo))
	}

	page1, err := store.ListSummaries(ctx, SummaryQuery{IncludeGating: true, Limit: 2})
	if err != nil {
		t.Fatalf("ListSummaries() error = %v", err)
	}
	if len(page1) != 2 {
		t.Fatalf("expected 2 jobs on page 1, got %d", len(page1))
	}
	page2, err := store.ListSummaries(ctx, SummaryQuery{IncludeGating: true, Limit: 2, Offset: 2})
	if err != nil {
		t.Fatalf("ListSummaries() error = %v", err)
	}
	if len(page2) != 2 || page2[0].ID == page1[0].ID || page2[0].ID == page1[1].ID {
		t.Fatalf("page 2 must not overlap page 1: page1=%v page2=%v", ids(page1), ids(page2))
	}
	// Newest first: page 1 must not contain the oldest job (first in seed).
	for _, job := range page1 {
		if job.ID == page2[len(page2)-1].ID {
			t.Fatalf("ordering broken: oldest job on page 1")
		}
	}

	// Summaries strip the heavy payloads; full records keep them.
	for _, job := range append(append([]Job{}, page1...), page2...) {
		if job.Steps == nil || len(job.Steps) != 0 || job.ChangedPaths == nil || len(job.ChangedPaths) != 0 {
			t.Fatalf("summary carried steps/changed paths: %+v", job)
		}
	}
	full, ok, err := store.Get(ctx, page1[0].ID)
	if err != nil || !ok {
		t.Fatalf("Get() error = %v ok = %v", err, ok)
	}
	if full.Repo == "ZinoHub" && full.Status == StatusSucceeded && len(full.Steps) != 1 {
		t.Fatalf("full record lost steps: %+v", full)
	}
}

func TestMemoryStoreSummaryCounts(t *testing.T) {
	store := NewMemoryStore()
	seedSummaryJobs(t, store)
	ctx := context.Background()

	counts, err := store.SummaryCounts(ctx, SummaryQuery{})
	if err != nil {
		t.Fatalf("SummaryCounts() error = %v", err)
	}
	if counts.All != 6 {
		t.Fatalf("All = %d, want 6 (scope includes hidden gating)", counts.All)
	}
	if counts.HiddenGating != 2 {
		t.Fatalf("HiddenGating = %d, want 2 (typed + legacy)", counts.HiddenGating)
	}
	if counts.ByStatus["rejected"] != 3 || counts.ByStatus["succeeded"] != 1 {
		t.Fatalf("ByStatus = %+v", counts.ByStatus)
	}
	if counts.Matching != 4 {
		t.Fatalf("Matching = %d, want 4 with gating hidden", counts.Matching)
	}
	if len(counts.Repos) != 2 || counts.Repos[0] != "ZinoHub" || counts.Repos[1] != "obs" {
		t.Fatalf("Repos = %+v", counts.Repos)
	}

	filtered, err := store.SummaryCounts(ctx, SummaryQuery{Repo: "ZinoHub", Statuses: []Status{StatusFailed}})
	if err != nil {
		t.Fatalf("SummaryCounts() error = %v", err)
	}
	if filtered.All != 2 || filtered.Matching != 1 || len(filtered.Repos) != 2 {
		t.Fatalf("scoped counts = %+v", filtered)
	}
}

func statuses(jobs []Job) []string {
	out := make([]string, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, string(job.Status)+":"+job.RejectionKind())
	}
	return out
}

func ids(jobs []Job) []string {
	out := make([]string, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, job.ID)
	}
	return out
}

func TestJobRejectionKind(t *testing.T) {
	cases := []struct {
		name string
		job  Job
		want string
	}{
		{"non-rejected has no kind", Job{Status: StatusFailed, RejectKind: RejectKindOther}, ""},
		{"stored kind wins", Job{Status: StatusRejected, RejectKind: RejectKindBranchGating, Message: "anything"}, RejectKindBranchGating},
		{"legacy phrase falls back to gating", Job{Status: StatusRejected, Message: `ref "x" is not allowed for repo "y"`}, RejectKindBranchGating},
		{"legacy without phrase stays unexpected", Job{Status: StatusRejected, Message: "repo missing"}, RejectKindOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.job.RejectionKind(); got != tc.want {
				t.Fatalf("RejectionKind() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The gating phrase is shared by the planner message, this package's legacy
// fallback, and the migration backfill. Pin all three so a rewording cannot
// silently break classification of historic rejections.
func TestRejectGatingPhraseSyncedAcrossBackfill(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "migrations", "000003_job_outcomes.up.sql"))
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if !strings.Contains(string(data), "LIKE '%"+rejectGatingPhrase+"%'") {
		t.Fatalf("migration backfill no longer matches %q", rejectGatingPhrase)
	}
}
