package api

import (
	"errors"
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"zino-ci/internal/jobs"
	"zino-ci/internal/logger"
	"zino-ci/internal/planner"
)

// Retrying creates a new audit record and uses the normal dispatcher; the
// failed record and its logs remain unchanged. Require the same credential as
// webhook deployments rather than granting write access to dashboard readers.
func (s *Server) handleJobRetry(w http.ResponseWriter, r *http.Request) {
	snapshot, authReason := s.authenticate(w, r)
	if authReason != "" {
		return
	}
	if s.executor == nil {
		http.Error(w, "deployment executor is unavailable", http.StatusServiceUnavailable)
		return
	}
	original, found, err := s.jobStore.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, "could not load original job", http.StatusInternalServerError)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if original.Status != jobs.StatusFailed {
		http.Error(w, "only failed jobs can be retried", http.StatusConflict)
		return
	}
	plan, err := planner.PlanRetry(snapshot.Config, planner.Plan{
		RepoName: original.Repo, Ref: original.Ref,
		Before: original.Before, After: original.After,
		ChangedPaths: original.ChangedPaths, Targets: original.Targets,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(r.Context(), carrier)
	job, err := s.jobStore.Create(r.Context(), jobs.Job{
		Trigger: jobs.RetryTriggerPrefix + original.ID,
		Repo:    plan.RepoName, Ref: plan.Ref, Before: plan.Before, After: plan.After,
		Status: jobs.StatusPlanned, Message: plan.Message,
		ChangedPaths: plan.ChangedPaths, Targets: plan.Targets,
		Checkouts: plan.Checkouts, RolloutGroups: plan.RolloutGroups,
		Traceparent: carrier["traceparent"],
	})
	if errors.Is(err, jobs.ErrRetryInProgress) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "could not create retry job", http.StatusInternalServerError)
		return
	}
	logger.Log.InfoContext(r.Context(), "deployment_retry_queued", "job_id", job.ID, "retry_of", original.ID,
		"repo", job.Repo, "ref", job.Ref)
	s.executor.Start(r.Context(), job.ID, plan)
	w.Header().Set("Location", "/jobs/"+job.ID)
	writeJSON(w, http.StatusAccepted, enrichJob(job))
}
