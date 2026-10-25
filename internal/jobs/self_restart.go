package jobs

import (
	"fmt"
	"strings"
	"time"
)

// SelfRestartPendingStep is the step the engine records immediately before a
// self_restart target's deploy phase, i.e. before the process running the job
// is replaced. Its presence on a job left running tells the replacement
// process that the restart was intentional, and which build it should be
// running (ZDX-58).
const SelfRestartPendingStep = "self-restart pending"

// SelfRestartVerifyStep is the step the replacement process appends when it
// reclaims a job that recorded SelfRestartPendingStep.
const SelfRestartVerifyStep = "self-restart verification"

// SelfRestartPending is the payload of SelfRestartPendingStep.
type SelfRestartPending struct {
	// ExpectedRevision is the commit the checkout held when the new binary was
	// built (the job's `git rev-parse HEAD`), "" when unknown.
	ExpectedRevision string
	PreviousInstance string
	PreviousRevision string
}

func FormatSelfRestartPending(p SelfRestartPending) string {
	return fmt.Sprintf("expected_build_revision=%s\nprevious_instance_id=%s\nprevious_build_revision=%s",
		p.ExpectedRevision, p.PreviousInstance, p.PreviousRevision)
}

func ParseSelfRestartPending(output string) SelfRestartPending {
	var p SelfRestartPending
	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "expected_build_revision":
			p.ExpectedRevision = value
		case "previous_instance_id":
			p.PreviousInstance = value
		case "previous_build_revision":
			p.PreviousRevision = value
		}
	}
	return p
}

// ProcessIdentity is what the replacement process knows about itself.
type ProcessIdentity struct {
	InstanceID string
	Revision   string
}

// selfRestartPending returns the job's pending marker and the restart target
// it was recorded for, if any.
func selfRestartPending(job Job) (SelfRestartPending, string, bool) {
	for i := len(job.Steps) - 1; i >= 0; i-- {
		if job.Steps[i].Name == SelfRestartPendingStep {
			target := job.Steps[i].Scope
			if target == "" {
				target = SelfDeployTarget
			}
			return ParseSelfRestartPending(job.Steps[i].Output), target, true
		}
	}
	return SelfRestartPending{}, "", false
}

// VerifySelfRestart decides, in the replacement process, the outcome of an
// interrupted job that recorded SelfRestartPendingStep. It returns false when
// the job has no marker; callers then keep the legacy assumption.
//
// The job is succeeded only if this process is a different instance from the
// one that ran the job and, when both revisions are known, runs the build the
// job produced. A revision mismatch means the restart did not install what the
// job built (e.g. the swap failed or an older binary was started).
func VerifySelfRestart(job *Job, self ProcessIdentity, now time.Time) bool {
	pending, target, ok := selfRestartPending(*job)
	if !ok {
		return false
	}

	status := StatusSucceeded
	stepStatus := StepSucceeded
	var message string
	switch {
	case pending.PreviousInstance != "" && pending.PreviousInstance == self.InstanceID:
		// Cannot happen across a real restart; refuse to self-certify.
		status, stepStatus = StatusFailed, StepFailed
		message = "self-restart not verified: reclaiming process is the instance that ran the job"
	case pending.ExpectedRevision == "" || self.Revision == "":
		message = fmt.Sprintf("self-restart completed: new instance %s started; build revision not verified (expected %q, running %q)",
			self.InstanceID, pending.ExpectedRevision, self.Revision)
	case pending.ExpectedRevision == self.Revision:
		message = fmt.Sprintf("self-restart verified: new instance %s runs build %s", self.InstanceID, self.Revision)
	default:
		status, stepStatus = StatusFailed, StepFailed
		message = fmt.Sprintf("self-restart did not install the expected build: running %s, job built %s", self.Revision, pending.ExpectedRevision)
	}

	output := fmt.Sprintf("%s\nprevious_instance_id=%s\nnew_instance_id=%s\nexpected_build_revision=%s\nrunning_build_revision=%s",
		message, pending.PreviousInstance, self.InstanceID, pending.ExpectedRevision, self.Revision)
	job.Steps = append(job.Steps, Step{
		Name:       SelfRestartVerifyStep,
		Scope:      target,
		Command:    "verify running build after self-restart",
		Status:     stepStatus,
		Output:     output,
		StartedAt:  now,
		FinishedAt: now,
	})
	targetStatus := TargetSucceeded
	if status == StatusFailed {
		targetStatus = TargetFailed
	}
	setTargetResult(job, target, targetStatus, message)
	job.Status = status
	job.Message = message
	if job.ExecutionEndedAt.IsZero() {
		job.ExecutionEndedAt = now
	}
	return true
}

func setTargetResult(job *Job, target string, status TargetStatus, note string) {
	for i := range job.TargetResults {
		if job.TargetResults[i].Target == target {
			job.TargetResults[i].Status = status
			job.TargetResults[i].Note = note
			return
		}
	}
	job.TargetResults = append(job.TargetResults, TargetResult{Target: target, Status: status, Note: note})
}
