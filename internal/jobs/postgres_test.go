package jobs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func liveDatabaseURL(t *testing.T) string {
	t.Helper()
	// No fallback: these tests create rows and run startup reclamation, which
	// rewrites every running job in the table. Pointing them at a shared
	// database by default once ran them against production (ZDX-58).
	u := os.Getenv("ZINO_CI_TEST_DATABASE_URL")
	if u == "" {
		t.Skip("ZINO_CI_TEST_DATABASE_URL not set; use a throwaway database")
	}
	return u
}

func openLiveStore(t *testing.T) *PostgresStore {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Bypass NewStore import/reclaim side effects: migrate+open only.
	if err := applyMigrations(ctx, liveDatabaseURL(t)); err != nil {
		t.Skipf("postgres unavailable: %v", err)
	}
	db, err := openDB(ctx, liveDatabaseURL(t))
	if err != nil {
		t.Skipf("postgres unavailable: %v", err)
	}
	store := &PostgresStore{db: db}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestPostgresUpdateRejectsCancelledContext(t *testing.T) {
	store := openLiveStore(t)
	ctx := context.Background()

	job, err := store.Create(ctx, Job{
		Trigger: "test",
		Repo:    "zino-ci",
		Ref:     "main",
		Status:  StatusPlanned,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM jobs WHERE id = $1`, job.ID)
	})

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Update(cancelled, job.ID, func(job *Job) error {
		job.Status = StatusRunning
		return nil
	}); err == nil {
		t.Fatal("Update with cancelled ctx: want error")
	}

	got, ok, err := store.Get(ctx, job.ID)
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if got.Status != StatusPlanned {
		t.Fatalf("status = %q, want planned (cancelled update must not apply)", got.Status)
	}
}

func TestPostgresReclaimSelfDeployAndOthers(t *testing.T) {
	store := openLiveStore(t)
	ctx := context.Background()

	selfJob, err := store.Create(ctx, Job{
		Trigger: "test",
		Repo:    "zino-ci",
		Ref:     "main",
		Status:  StatusRunning,
		Targets: []string{SelfDeployTarget},
	})
	if err != nil {
		t.Fatalf("Create self: %v", err)
	}
	otherJob, err := store.Create(ctx, Job{
		Trigger: "test",
		Repo:    "obs",
		Ref:     "main",
		Status:  StatusRunning,
		Targets: []string{"obs"},
	})
	if err != nil {
		t.Fatalf("Create other: %v", err)
	}
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM jobs WHERE id = $1 OR id = $2`, selfJob.ID, otherJob.ID)
	})

	if err := store.reclaimStaleJobs(ctx); err != nil {
		t.Fatalf("reclaimStaleJobs: %v", err)
	}

	selfGot, ok, err := store.Get(ctx, selfJob.ID)
	if err != nil || !ok {
		t.Fatalf("Get self: ok=%v err=%v", ok, err)
	}
	if selfGot.Status != StatusSucceeded || selfGot.Message != "assumed succeeded after self-restart" {
		t.Fatalf("self job status=%q message=%q", selfGot.Status, selfGot.Message)
	}

	otherGot, ok, err := store.Get(ctx, otherJob.ID)
	if err != nil || !ok {
		t.Fatalf("Get other: ok=%v err=%v", ok, err)
	}
	if otherGot.Status != StatusFailed || otherGot.Message != "interrupted by process restart" {
		t.Fatalf("other job status=%q message=%q", otherGot.Status, otherGot.Message)
	}
}

// Round-trips the new outcome columns through Postgres: reject_kind and
// target_results must survive Create/Get/Update, and the summary queries must
// apply the gating rule and keep legacy rows visible. A unique repo scopes the
// summary assertions away from any pre-existing rows in the live table.
func TestPostgresOutcomesRoundTripAndSummaries(t *testing.T) {
	store := openLiveStore(t)
	ctx := context.Background()
	repo := "zino-ci-outcomes-test"

	gated, err := store.Create(ctx, Job{
		Trigger: "test",
		Repo:    repo,
		Ref:     "main",
		Status:  StatusRejected,
		Message: `ref "refs/heads/feature" is not allowed for repo "` + repo + `"`,
		// Imported legacy jobs have no RejectKind. Creation must classify
		// them so SQL visibility agrees with Job.RejectionKind.
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	legacy, err := store.Create(ctx, Job{
		Trigger: "test",
		Repo:    repo,
		Ref:     "legacy",
		Status:  StatusRejected,
		Message: "some ancient refusal",
	})
	if err != nil {
		t.Fatalf("Create legacy: %v", err)
	}
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM jobs WHERE id = $1 OR id = $2`, gated.ID, legacy.ID)
	})

	if _, err := store.Update(ctx, gated.ID, func(job *Job) error {
		job.TargetResults = []TargetResult{
			{Target: "tf", Status: TargetFailed, Note: "terraform plan failed"},
			{Target: "web", Status: TargetSucceeded},
		}
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got, ok, err := store.Get(ctx, gated.ID)
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if len(got.TargetResults) != 2 || got.TargetResults[0].Target != "tf" || got.TargetResults[0].Status != TargetFailed {
		t.Fatalf("target results did not round-trip: %#v", got.TargetResults)
	}

	// Expected gating hidden by default, visible on request, legacy visible.
	hidden, err := store.ListSummaries(ctx, SummaryQuery{Repo: repo, Statuses: []Status{StatusRejected}})
	if err != nil {
		t.Fatalf("ListSummaries: %v", err)
	}
	if len(hidden) != 1 || hidden[0].ID != legacy.ID {
		t.Fatalf("expected only the legacy rejection visible, got %v", ids(hidden))
	}
	shown, err := store.ListSummaries(ctx, SummaryQuery{Repo: repo, Statuses: []Status{StatusRejected}, IncludeGating: true})
	if err != nil {
		t.Fatalf("ListSummaries: %v", err)
	}
	if len(shown) != 2 {
		t.Fatalf("expected both rejections with IncludeGating, got %d rows", len(shown))
	}
	filtered, err := store.ListSummaries(ctx, SummaryQuery{Repo: repo, Ref: "LEG", IncludeGating: true})
	if err != nil || len(filtered) != 1 || filtered[0].ID != legacy.ID {
		t.Fatalf("case-insensitive ref filter: jobs=%v err=%v", ids(filtered), err)
	}

	counts, err := store.SummaryCounts(ctx, SummaryQuery{Repo: repo, Statuses: []Status{StatusRejected}})
	if err != nil {
		t.Fatalf("SummaryCounts: %v", err)
	}
	if counts.All != 2 || counts.HiddenGating != 1 || counts.Matching != 1 {
		t.Fatalf("counts = %+v, want All=2 HiddenGating=1 Matching=1", counts)
	}
	if !slices.Contains(counts.Repos, repo) {
		t.Fatalf("Repos = %v, missing %q", counts.Repos, repo)
	}
}

func TestPostgresImportWhenEmptyAndSkipWhenNonEmpty(t *testing.T) {
	store := openLiveStore(t)
	ctx := context.Background()

	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")
	now := time.Now().UTC()
	payload, err := json.Marshal([]Job{{
		ID:        "import-test-1",
		Trigger:   "import",
		Repo:      "zino-ci",
		Ref:       "main",
		Status:    StatusSucceeded,
		CreatedAt: now,
		UpdatedAt: now,
	}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Ensure empty table for this test — only safe if we can use a transaction
	// scoped cleanup. Import requires COUNT(*)==0 globally, so skip if table has rows.
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count > 0 {
		t.Skip("jobs table not empty; cannot exercise import-when-empty path")
	}

	if err := store.importJSONIfEmpty(ctx, path); err != nil {
		t.Fatalf("importJSONIfEmpty: %v", err)
	}
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM jobs WHERE id = $1`, "import-test-1")
	})

	got, ok, err := store.Get(ctx, "import-test-1")
	if err != nil || !ok {
		t.Fatalf("Get imported: ok=%v err=%v", ok, err)
	}
	if got.Repo != "zino-ci" {
		t.Fatalf("imported repo = %q", got.Repo)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		// Rename may warn-and-continue; either archived or left in place is OK after commit.
		if err != nil {
			t.Fatalf("stat source: %v", err)
		}
	}

	// Second import with another file must no-op (table non-empty).
	path2 := filepath.Join(dir, "jobs2.json")
	if err := os.WriteFile(path2, payload, 0o644); err != nil {
		t.Fatalf("WriteFile path2: %v", err)
	}
	if err := store.importJSONIfEmpty(ctx, path2); err != nil {
		t.Fatalf("second importJSONIfEmpty: %v", err)
	}
}
