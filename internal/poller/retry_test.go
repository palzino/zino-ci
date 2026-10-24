package poller

import (
	"testing"
	"zino-ci/internal/jobs"
)

func TestRetryDoesNotRewindPollingCursor(t *testing.T) {
	for _, status := range []jobs.Status{jobs.StatusSucceeded, jobs.StatusFailed, jobs.StatusPlanned, jobs.StatusRunning} {
		cursor, inFlight := cursorFor([]jobs.Job{
			{Repo: "app", Ref: "main", After: "old", Status: status, Trigger: jobs.RetryTriggerPrefix + "original"},
			{Repo: "app", Ref: "main", After: "latest", Status: jobs.StatusSucceeded, Trigger: "github-poll"},
		}, "app", "main")
		active := status == jobs.StatusPlanned || status == jobs.StatusRunning
		if inFlight != active || (!active && cursor != "latest") {
			t.Fatalf("status=%s cursor=%q inFlight=%v", status, cursor, inFlight)
		}
	}
}
