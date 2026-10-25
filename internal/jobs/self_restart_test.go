package jobs

import (
	"context"
	"strings"
	"testing"
	"time"
)

const (
	revA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	revB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func runningSelfJob(expected string) Job {
	return Job{
		Status:  StatusRunning,
		Targets: []string{SelfDeployTarget, "zino-ci-config"},
		Steps: []Step{{
			Name:  SelfRestartPendingStep,
			Scope: SelfDeployTarget,
			Output: FormatSelfRestartPending(SelfRestartPending{
				ExpectedRevision: expected,
				PreviousInstance: "old-instance",
				PreviousRevision: revB,
			}),
		}},
		TargetResults: []TargetResult{{Target: "zino-ci-config", Status: TargetSkipped, Note: "satisfied by self-restart"}},
	}
}

func TestVerifySelfRestartMatchingBuildSucceeds(t *testing.T) {
	job := runningSelfJob(revA)
	if !VerifySelfRestart(&job, ProcessIdentity{InstanceID: "new-instance", Revision: revA}, time.Now()) {
		t.Fatal("marker not recognised")
	}
	if job.Status != StatusSucceeded || !strings.Contains(job.Message, "self-restart verified") {
		t.Fatalf("status=%q message=%q", job.Status, job.Message)
	}
	last := job.Steps[len(job.Steps)-1]
	if last.Name != SelfRestartVerifyStep || last.Status != StepSucceeded || !strings.Contains(last.Output, "new_instance_id=new-instance") {
		t.Fatalf("verification step = %+v", last)
	}
	if job.ExecutionEndedAt.IsZero() {
		t.Fatal("execution end not recorded")
	}
	results := map[string]TargetStatus{}
	for _, r := range job.TargetResults {
		results[r.Target] = r.Status
	}
	if results[SelfDeployTarget] != TargetSucceeded || results["zino-ci-config"] != TargetSkipped {
		t.Fatalf("target results = %+v", job.TargetResults)
	}
}

func TestVerifySelfRestartWrongBuildFails(t *testing.T) {
	job := runningSelfJob(revA)
	VerifySelfRestart(&job, ProcessIdentity{InstanceID: "new-instance", Revision: revB}, time.Now())
	if job.Status != StatusFailed || !strings.Contains(job.Message, "did not install the expected build") {
		t.Fatalf("status=%q message=%q", job.Status, job.Message)
	}
}

func TestVerifySelfRestartUnknownRevisionIsNotClaimedVerified(t *testing.T) {
	job := runningSelfJob("")
	VerifySelfRestart(&job, ProcessIdentity{InstanceID: "new-instance", Revision: revA}, time.Now())
	if job.Status != StatusSucceeded || !strings.Contains(job.Message, "not verified") {
		t.Fatalf("status=%q message=%q", job.Status, job.Message)
	}
}

func TestVerifySelfRestartRefusesSameInstance(t *testing.T) {
	job := runningSelfJob(revA)
	VerifySelfRestart(&job, ProcessIdentity{InstanceID: "old-instance", Revision: revA}, time.Now())
	if job.Status != StatusFailed {
		t.Fatalf("status=%q, the instance that ran the job must not certify its own restart", job.Status)
	}
}

func TestVerifySelfRestartWithoutMarkerLeavesJobAlone(t *testing.T) {
	job := Job{Status: StatusRunning, Targets: []string{SelfDeployTarget}}
	if VerifySelfRestart(&job, ProcessIdentity{InstanceID: "x", Revision: revA}, time.Now()) {
		t.Fatal("job without a marker was verified")
	}
	if job.Status != StatusRunning || len(job.Steps) != 0 {
		t.Fatalf("job mutated: %+v", job)
	}
}

// Startup reclamation in the replacement process records a verified outcome
// for a job that reached its self-restart, and keeps the legacy assumption for
// a self-deploy job without the marker. Requires ZINO_CI_TEST_DATABASE_URL.
func TestPostgresReclaimVerifiesSelfRestartMarker(t *testing.T) {
	store := openLiveStore(t)
	ctx := context.Background()

	marked := runningSelfJob(revA)
	marked.Trigger, marked.Repo, marked.Ref = "test", "zino-ci", "main"
	markedJob, err := store.Create(ctx, marked)
	if err != nil {
		t.Fatalf("Create marked: %v", err)
	}
	legacyJob, err := store.Create(ctx, Job{Trigger: "test", Repo: "zino-ci", Ref: "main", Status: StatusRunning, Targets: []string{SelfDeployTarget}})
	if err != nil {
		t.Fatalf("Create legacy: %v", err)
	}
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM jobs WHERE id = $1 OR id = $2`, markedJob.ID, legacyJob.ID)
	})

	if err := store.reclaimStaleJobs(ctx); err != nil {
		t.Fatalf("reclaimStaleJobs: %v", err)
	}

	got, _, err := store.Get(ctx, markedJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Test binaries carry no VCS revision, so the outcome is succeeded but
	// explicitly not verified against a build revision.
	if got.Status != StatusSucceeded || !strings.HasPrefix(got.Message, "self-restart") {
		t.Fatalf("marked job status=%q message=%q", got.Status, got.Message)
	}
	if got.Steps[len(got.Steps)-1].Name != SelfRestartVerifyStep {
		t.Fatalf("verification step missing: %+v", got.Steps)
	}

	legacy, _, err := store.Get(ctx, legacyJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Status != StatusSucceeded || legacy.Message != "assumed succeeded after self-restart" {
		t.Fatalf("legacy job status=%q message=%q", legacy.Status, legacy.Message)
	}
}
