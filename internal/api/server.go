package api

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/logger"
	"zino-ci/internal/observability"
	"zino-ci/internal/planner"
	"zino-ci/internal/poller"
)

type Server struct {
	runtime    *config.Runtime
	jobStore   jobs.Store
	executor   executor
	poll       *poller.Poller
	mux        *http.ServeMux
	mcpHandler http.Handler
	indexTmpl  *template.Template
	detailTmpl *template.Template
	startedAt  time.Time
}

type executor interface {
	Start(ctx context.Context, jobID string, plan planner.Plan)
}

type indexView struct {
	GeneratedAt time.Time
	Stats       dashboardStats
	Jobs        []jobs.Job
	Active      []jobs.Job
	Latest      *jobs.Job
	Poll        poller.Status
}

type dashboardStats struct {
	Total     int
	Planned   int
	Running   int
	Succeeded int
	Failed    int
	NoOp      int
	Rejected  int
}

type detailView struct {
	Job            jobs.Job
	TraceID        string
	SucceededSteps int
	FailedSteps    int
}

type jobView struct {
	jobs.Job
	TraceID string `json:"trace_id,omitempty"`
}

func enrichJob(job jobs.Job) jobView {
	return jobView{
		Job:     job,
		TraceID: observability.TraceIDFromTraceparent(job.Traceparent),
	}
}

func enrichJobs(items []jobs.Job) []jobView {
	views := make([]jobView, len(items))
	for i, job := range items {
		views[i] = enrichJob(job)
	}
	return views
}

// NewServer builds the HTTP surface. mcpHandler may be nil to serve without
// the MCP endpoint (tests); in production it is the zino-ci MCP server
// handler mounted unauthenticated next to the read-only JSON APIs. poll may
// be omitted (tests) to render the index without a poll countdown.
func NewServer(runtime *config.Runtime, jobStore jobs.Store, exec executor, mcpHandler http.Handler, poll ...*poller.Poller) *Server {
	funcs := template.FuncMap{
		"formatTime":   formatTime,
		"relativeTime": relativeTime,
		"shortCommit":  shortCommit,
		"elapsed":      elapsed,
		"join":         strings.Join,
	}

	s := &Server{
		runtime:    runtime,
		jobStore:   jobStore,
		executor:   exec,
		mcpHandler: mcpHandler,
		mux:        http.NewServeMux(),
		indexTmpl:  template.Must(template.New("index").Funcs(funcs).Parse(indexTemplate)),
		detailTmpl: template.Must(template.New("detail").Funcs(funcs).Parse(detailTemplate)),
		startedAt:  time.Now().UTC(),
	}
	if len(poll) > 0 {
		s.poll = poll[0]
	}

	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /", s.handleIndex)
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /jobs/{id}", s.handleJobDetail)
	s.mux.HandleFunc("GET /api/jobs", s.handleJobsAPI)
	s.mux.HandleFunc("GET /api/jobs/{id}", s.handleJobAPI)
	s.mux.HandleFunc("GET /api/poller", s.handlePollerAPI)
	s.mux.HandleFunc("POST /api/config/reload", s.handleConfigReload)
	s.mux.HandleFunc("POST /webhooks/gitea", s.handleGiteaWebhook)
	if s.mcpHandler != nil {
		// Method-scoped to avoid conflicting with the "GET /" catch-all; the
		// stateless MCP handler answers GET/DELETE with 405 itself.
		s.mux.Handle("POST /mcp", s.mcpHandler)
		s.mux.Handle("GET /mcp", s.mcpHandler)
		s.mux.Handle("DELETE /mcp", s.mcpHandler)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	// Unauthenticated probe for deploy post-wait checks and agents.
	// Includes a DB ping so readiness fails when Postgres is unreachable.
	snapshot := s.runtime.Snapshot()
	uptime := time.Since(s.startedAt).Round(time.Second)

	jobsCheck := "ok"
	status := "ok"
	code := http.StatusOK
	pingCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.jobStore.Ping(pingCtx); err != nil {
		jobsCheck = "error"
		status = "degraded"
		code = http.StatusServiceUnavailable
		logger.Log.WarnContext(r.Context(), "health_jobs_ping_failed",
			"module", "api",
			"error", err,
		)
	}

	writeJSON(w, code, map[string]any{
		"status":           status,
		"service":          snapshot.Config.Observability.ServiceName,
		"version":          snapshot.Config.Observability.ServiceVersion,
		"environment":      snapshot.Config.Observability.Environment,
		"config_loaded_at": snapshot.LoadedAt.UTC(),
		"uptime_seconds":   int(uptime.Seconds()),
		"checks": map[string]string{
			"config": "ok",
			"jobs":   jobsCheck,
		},
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	jobsList, err := s.jobStore.List(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	view := indexView{
		GeneratedAt: time.Now().UTC(),
		Stats:       buildStats(jobsList),
		Jobs:        jobsList,
		Active:      activeJobs(jobsList),
		Latest:      latestJob(jobsList),
	}
	if s.poll != nil {
		view.Poll = s.poll.Status()
	}

	if err := s.indexTmpl.Execute(w, view); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleJobsAPI(w http.ResponseWriter, r *http.Request) {
	jobsList, err := s.jobStore.List(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, enrichJobs(jobsList))
}

func (s *Server) handlePollerAPI(w http.ResponseWriter, r *http.Request) {
	// Unauthenticated read like /api/jobs. Without a poller (tests) report it
	// as disabled rather than erroring.
	if s.poll == nil {
		writeJSON(w, http.StatusOK, poller.Status{})
		return
	}
	writeJSON(w, http.StatusOK, s.poll.Status())
}

func (s *Server) handleJobDetail(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	job, ok, err := s.jobStore.Get(r.Context(), jobID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}

	succeeded, failed := stepCounts(job.Steps)
	if err := s.detailTmpl.Execute(w, detailView{
		Job:            job,
		TraceID:        observability.TraceIDFromTraceparent(job.Traceparent),
		SucceededSteps: succeeded,
		FailedSteps:    failed,
	}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleJobAPI(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	job, ok, err := s.jobStore.Get(r.Context(), jobID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}

	writeJSON(w, http.StatusOK, enrichJob(job))
}

func (s *Server) handleGiteaWebhook(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer(observability.TracerAPI).Start(r.Context(), "webhook.gitea")
	defer span.End()

	snapshot, authReason := s.authenticate(w, r)
	if authReason != "" {
		observability.RecordWebhook(ctx, "gitea", "", "auth_failed")
		span.SetAttributes(attribute.String("webhook.auth_reason", authReason))
		span.SetStatus(codes.Error, "webhook authentication failed")
		logger.Log.WarnContext(ctx, "webhook_auth_failed",
			"module", "api",
			"provider", "gitea",
			"result", "auth_failed",
			"auth_reason", authReason,
		)
		return
	}

	var payload planner.GiteaPushPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		observability.RecordWebhook(ctx, "gitea", "", "decode_failed")
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		logger.Log.WarnContext(ctx, "webhook_decode_failed",
			"module", "api",
			"provider", "gitea",
			"result", "decode_failed",
			"error", err,
		)
		http.Error(w, fmt.Sprintf("decode payload: %v", err), http.StatusBadRequest)
		return
	}

	repoName := payload.Repository.Name
	ref := planner.NormalizeRef(payload.Ref)
	span.SetAttributes(
		attribute.String("webhook.provider", "gitea"),
		attribute.String("repo.name", repoName),
		attribute.String("git.ref", ref),
		attribute.String("git.before", payload.Before),
		attribute.String("git.after", payload.After),
		attribute.Int("commit.count", len(payload.Commits)),
	)

	plan, err := planner.PlanGiteaPush(snapshot.Config, payload)
	if err != nil {
		observability.RecordWebhook(ctx, "gitea", repoName, "rejected")
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		carrier := propagation.MapCarrier{}
		otel.GetTextMapPropagator().Inject(ctx, carrier)
		rejectedJob, storeErr := s.jobStore.Create(ctx, jobs.Job{
			Trigger:      "gitea-push",
			Repo:         repoName,
			Ref:          ref,
			Before:       payload.Before,
			After:        payload.After,
			Status:       jobs.StatusRejected,
			Message:      err.Error(),
			Traceparent:  carrier["traceparent"],
			ChangedPaths: planner.ChangedPaths(payload),
		})
		if storeErr != nil {
			span.RecordError(storeErr)
			logger.Log.ErrorContext(ctx, "webhook_store_failed",
				"module", "api",
				"provider", "gitea",
				"result", "store_failed",
				"repo", repoName,
				"ref", ref,
				"git_after", payload.After,
				"error", storeErr,
			)
			http.Error(w, fmt.Sprintf("store rejected job: %v", storeErr), http.StatusInternalServerError)
			return
		}
		observability.RecordJobTerminal(ctx, repoName, string(jobs.StatusRejected), nil)
		span.SetAttributes(attribute.String("job.id", rejectedJob.ID))
		logger.Log.WarnContext(ctx, "webhook_rejected",
			"module", "api",
			"provider", "gitea",
			"result", "rejected",
			"job_id", rejectedJob.ID,
			"repo", repoName,
			"ref", ref,
			"git_after", payload.After,
			"reason", err.Error(),
			"changed_paths", planner.ChangedPaths(payload),
		)

		writeJSON(w, http.StatusBadRequest, enrichJob(rejectedJob))
		return
	}

	jobStatus := jobs.StatusPlanned
	if len(plan.Targets) == 0 {
		jobStatus = jobs.StatusNoOp
	}

	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	job, err := s.jobStore.Create(ctx, jobs.Job{
		Trigger:       "gitea-push",
		Repo:          plan.RepoName,
		Ref:           plan.Ref,
		Before:        payload.Before,
		After:         payload.After,
		Status:        jobStatus,
		Message:       plan.Message,
		Traceparent:   carrier["traceparent"],
		ChangedPaths:  plan.ChangedPaths,
		Targets:       plan.Targets,
		Checkouts:     plan.Checkouts,
		RolloutGroups: plan.RolloutGroups,
	})
	if err != nil {
		observability.RecordWebhook(ctx, "gitea", repoName, "store_failed")
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		logger.Log.ErrorContext(ctx, "webhook_store_failed",
			"module", "api",
			"provider", "gitea",
			"result", "store_failed",
			"repo", repoName,
			"ref", ref,
			"git_after", payload.After,
			"error", err,
		)
		http.Error(w, fmt.Sprintf("store job: %v", err), http.StatusInternalServerError)
		return
	}

	span.SetAttributes(
		attribute.String("job.id", job.ID),
		attribute.String("job.status", string(jobStatus)),
		attribute.Int("job.targets", len(plan.Targets)),
		attribute.Int("job.checkouts", len(plan.Checkouts)),
	)
	if jobStatus == jobs.StatusNoOp {
		observability.RecordWebhook(ctx, "gitea", repoName, "no_op")
		observability.RecordJobTerminal(ctx, plan.RepoName, string(jobs.StatusNoOp), nil)
		logger.Log.InfoContext(ctx, "webhook_no_op",
			"module", "api",
			"provider", "gitea",
			"result", "no_op",
			"job_id", job.ID,
			"repo", repoName,
			"ref", ref,
			"git_after", payload.After,
			"reason", plan.Message,
			"changed_paths", plan.ChangedPaths,
		)
	} else {
		observability.RecordWebhook(ctx, "gitea", repoName, "planned")
		logger.Log.InfoContext(ctx, "webhook_planned",
			"module", "api",
			"provider", "gitea",
			"result", "planned",
			"job_id", job.ID,
			"repo", repoName,
			"ref", ref,
			"git_after", payload.After,
			"targets", plan.Targets,
			"checkouts", plan.Checkouts,
		)
	}

	if s.executor != nil && jobStatus == jobs.StatusPlanned {
		s.executor.Start(ctx, job.ID, plan)
	}

	span.SetStatus(codes.Ok, "")
	writeJSON(w, http.StatusAccepted, enrichJob(job))
}

func (s *Server) handleConfigReload(w http.ResponseWriter, r *http.Request) {
	if _, authReason := s.authenticate(w, r); authReason != "" {
		return
	}

	snapshot, err := s.runtime.Reload()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"status": "reload_failed",
			"error":  err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "reloaded",
		"loaded_at":      snapshot.LoadedAt,
		"hosts":          len(snapshot.Config.Hosts),
		"repos":          len(snapshot.Config.Repos),
		"checkouts":      len(snapshot.Config.Checkouts),
		"targets":        len(snapshot.Config.Targets),
		"rollout_groups": len(snapshot.Config.RolloutGroups),
	})
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (config.Snapshot, string) {
	snapshot := s.runtime.Snapshot()

	got := r.Header.Get(snapshot.Config.Auth.WebhookHeader)
	if got == "" {
		http.Error(w, "missing webhook token header", http.StatusUnauthorized)
		return config.Snapshot{}, "missing_header"
	}
	if !snapshot.Config.WebhookTokenMatches(got, snapshot.WebhookToken) {
		http.Error(w, "invalid webhook token", http.StatusUnauthorized)
		return config.Snapshot{}, "invalid_token"
	}

	return snapshot, ""
}

func buildStats(items []jobs.Job) dashboardStats {
	stats := dashboardStats{Total: len(items)}
	for _, job := range items {
		switch job.Status {
		case jobs.StatusPlanned:
			stats.Planned++
		case jobs.StatusRunning:
			stats.Running++
		case jobs.StatusSucceeded:
			stats.Succeeded++
		case jobs.StatusFailed:
			stats.Failed++
		case jobs.StatusNoOp:
			stats.NoOp++
		case jobs.StatusRejected:
			stats.Rejected++
		}
	}

	return stats
}

func latestJob(items []jobs.Job) *jobs.Job {
	if len(items) == 0 {
		return nil
	}

	job := items[0]
	return &job
}

func activeJobs(items []jobs.Job) []jobs.Job {
	active := make([]jobs.Job, 0, len(items))
	for _, job := range items {
		if job.Status == jobs.StatusPlanned || job.Status == jobs.StatusRunning {
			active = append(active, job)
		}
	}

	return active
}

func stepCounts(steps []jobs.Step) (succeeded, failed int) {
	for _, step := range steps {
		switch step.Status {
		case jobs.StepSucceeded:
			succeeded++
		case jobs.StepFailed:
			failed++
		}
	}

	return succeeded, failed
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return "Not recorded"
	}

	return value.Format("2006-01-02 15:04:05 MST")
}

func relativeTime(value time.Time) string {
	if value.IsZero() {
		return "not recorded"
	}

	diff := time.Since(value)
	if diff < 0 {
		diff = -diff
	}

	switch {
	case diff < time.Minute:
		return "moments ago"
	case diff < time.Hour:
		return fmt.Sprintf("%dm ago", int(diff.Minutes()))
	case diff < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(diff.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(diff.Hours()/24))
	}
}

func shortCommit(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	if len(value) <= 8 {
		return value
	}

	return value[:8]
}

func elapsed(start, end time.Time) string {
	if start.IsZero() {
		return "Not started"
	}
	if end.IsZero() {
		return fmt.Sprintf("Running for %s", time.Since(start).Round(time.Second))
	}

	return end.Sub(start).Round(time.Second).String()
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(payload); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

const indexTemplate = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  {{if gt (len .Active) 0}}<meta http-equiv="refresh" content="10">{{end}}
  <title>Zino CI Jobs</title>
  <style>
    :root {
      --void: #000000;
      --void-warm: #0a0a08;
      --void-panel: #111110;
      --nerv-orange: #ff9830;
      --nerv-orange-dim: #d08028;
      --nerv-orange-hot: #ffcc50;
      --data-green: #50ff50;
      --data-green-dim: #30bb30;
      --data-green-faint: rgba(80, 255, 80, 0.1);
      --wire-cyan: #20f0ff;
      --wire-cyan-dim: #10a8b8;
      --wire-cyan-glow: rgba(32, 240, 255, 0.15);
      --alert-red: #ff4840;
      --alert-red-fill: rgba(255, 72, 64, 0.18);
      --steel: #e0e0d8;
      --steel-dim: #9a9a90;
      --steel-faint: rgba(224, 224, 216, 0.08);
      --font-sys: "IBM Plex Mono", "SFMono-Regular", "Cascadia Mono", "Courier New", monospace;
      --font-label: "Bebas Neue", "Arial Narrow", "Helvetica Neue", sans-serif;
      --font-stamp: "Bebas Neue", "Impact", "Arial Narrow", sans-serif;
    }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      min-height: 100vh;
      font-family: var(--font-sys);
      background:
        radial-gradient(circle at 22% 0%, rgba(255, 152, 48, 0.08), transparent 18rem),
        radial-gradient(circle at 88% 10%, rgba(32, 240, 255, 0.08), transparent 20rem),
        var(--void);
      color: var(--steel);
    }
    .crt-overlay::after {
      content: "";
      position: fixed;
      inset: 0;
      background: repeating-linear-gradient(
        0deg,
        transparent,
        transparent 2px,
        rgba(0, 0, 0, 0.06) 2px,
        rgba(0, 0, 0, 0.06) 4px
      );
      pointer-events: none;
      z-index: 9999;
    }
    .crt-vignette::before {
      content: "";
      position: fixed;
      inset: 0;
      background: radial-gradient(ellipse at center, transparent 58%, rgba(0, 0, 0, 0.42) 100%);
      pointer-events: none;
      z-index: 9998;
    }
    @keyframes phosphor {
      0%, 100% { opacity: 1; }
      50% { opacity: 0.985; }
    }
    .crt-flicker {
      animation: phosphor 0.08s infinite;
    }
    .shell {
      position: relative;
      max-width: 1320px;
      margin: 0 auto;
      padding: 1.15rem 1rem 3rem;
    }
    .nav {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      margin-bottom: 0.9rem;
      color: var(--nerv-orange);
      font-size: 0.72rem;
      letter-spacing: 0.14em;
      text-transform: uppercase;
    }
    .nav strong {
      color: var(--steel);
      font-weight: 500;
    }
    .alert-banner {
      margin-bottom: 0.9rem;
      padding: 0.65rem 1rem;
      background: var(--alert-red);
      color: var(--void);
      font-family: var(--font-stamp);
      font-size: clamp(1.35rem, 3vw, 2rem);
      letter-spacing: 0.14em;
      text-transform: uppercase;
      text-align: center;
      overflow: hidden;
    }
    .alert-banner::before { content: "<< "; }
    .alert-banner::after { content: " >>"; }
    .alert-banner.live {
      background: var(--nerv-orange);
    }
    @keyframes alert-pulse {
      0%, 100% { opacity: 1; }
      50% { opacity: 0.72; }
    }
    .pulse-banner {
      animation: alert-pulse 1s ease-in-out infinite;
    }
    .hero {
      display: grid;
      grid-template-columns: minmax(0, 1.4fr) minmax(320px, 0.8fr);
      gap: 1rem;
      margin-bottom: 1rem;
    }
    .measurement-overlay {
      position: relative;
    }
    .measurement-overlay::before {
      content: "";
      position: absolute;
      inset: 0;
      background-image:
        linear-gradient(var(--steel-faint) 1px, transparent 1px),
        linear-gradient(90deg, var(--steel-faint) 1px, transparent 1px);
      background-size: 80px 80px;
      pointer-events: none;
      z-index: 1;
    }
    .panel,
    .command-block,
    .id-block {
      position: relative;
      z-index: 0;
      background: var(--void-warm);
      border: 1px solid rgba(255, 152, 48, 0.22);
      overflow: hidden;
    }
    .command-block {
      border-top: 2px solid var(--nerv-orange);
      padding: 1.25rem;
      min-height: 100%;
    }
    .command-block > * {
      position: relative;
      z-index: 2;
    }
    .cmd-header {
      color: var(--nerv-orange);
      font-size: 0.72rem;
      letter-spacing: 0.08em;
      text-transform: uppercase;
      line-height: 1.8;
    }
    .cmd-header span {
      color: var(--steel);
    }
    .cmd-header strong {
      color: var(--data-green);
      font-weight: 500;
    }
    .console-title {
      margin: 0.9rem 0 0.55rem;
      font-family: var(--font-label);
      font-size: clamp(2.2rem, 5vw, 4rem);
      letter-spacing: 0.12em;
      text-transform: uppercase;
      color: var(--nerv-orange);
      line-height: 0.95;
    }
    .console-copy {
      max-width: 52rem;
      margin: 0;
      color: var(--steel-dim);
      font-size: 0.82rem;
      line-height: 1.7;
      text-transform: uppercase;
      letter-spacing: 0.04em;
    }
    .cmd-stamp {
      position: absolute;
      right: 1.3rem;
      top: 1.1rem;
      padding: 0.15em 0.38em;
      border: 3px solid;
      font-family: var(--font-stamp);
      font-size: clamp(2.6rem, 7vw, 4.8rem);
      letter-spacing: 0.08em;
      text-transform: uppercase;
      transform: rotate(-4deg);
      opacity: 0.98;
    }
    .cmd-stamp.approved {
      color: var(--data-green);
      border-color: var(--data-green);
    }
    .cmd-stamp.pending {
      color: var(--nerv-orange);
      border-color: var(--nerv-orange);
    }
    .cmd-stamp.refused {
      color: var(--alert-red);
      border-color: var(--alert-red);
    }
    .id-block {
      padding: 0.95rem 1rem;
    }
    .id-title {
      margin-bottom: 0.5rem;
      font-family: var(--font-label);
      font-size: 1.35rem;
      letter-spacing: 0.14em;
      color: var(--nerv-orange);
      text-transform: uppercase;
    }
    .id-row {
      display: flex;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.18rem 0;
      color: var(--steel-dim);
      font-size: 0.68rem;
      letter-spacing: 0.08em;
      text-transform: uppercase;
    }
    .id-row .value {
      color: var(--data-green);
    }
    .id-caution {
      margin-top: 0.55rem;
      display: inline-block;
      background: var(--alert-red);
      color: var(--void);
      padding: 0.25rem 0.55rem;
      font-size: 0.58rem;
      letter-spacing: 0.1em;
      text-transform: uppercase;
    }
    .panel-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
      gap: 0.9rem;
      margin-bottom: 1rem;
    }
    .data-panel {
      padding: 0.8rem 0.9rem 0.9rem;
    }
    .data-panel .label {
      color: var(--nerv-orange-dim);
      font-size: 0.66rem;
      letter-spacing: 0.11em;
      text-transform: uppercase;
    }
    .data-panel strong {
      display: block;
      margin-top: 0.25rem;
      color: var(--data-green);
      font-size: 1.9rem;
      font-weight: 500;
      line-height: 1;
      font-variant-numeric: tabular-nums;
    }
    .data-panel small {
      display: block;
      margin-top: 0.45rem;
      color: var(--steel-dim);
      font-size: 0.65rem;
      line-height: 1.5;
      text-transform: uppercase;
      letter-spacing: 0.06em;
    }
    .active-band {
      margin-bottom: 1rem;
    }
    .section-head {
      display: flex;
      align-items: end;
      justify-content: space-between;
      gap: 1rem;
      margin-bottom: 0.7rem;
    }
    .section-head h2 {
      margin: 0;
      color: var(--nerv-orange);
      font-family: var(--font-label);
      font-size: 1.45rem;
      letter-spacing: 0.13em;
      text-transform: uppercase;
    }
    .section-head p {
      margin: 0;
      color: var(--steel-dim);
      font-size: 0.64rem;
      letter-spacing: 0.1em;
      text-transform: uppercase;
    }
    .section-label {
      margin: 0 0 0.35rem;
      color: var(--nerv-orange-dim);
      font-size: 0.62rem;
      letter-spacing: 0.16em;
      text-transform: uppercase;
    }
    .active-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
      gap: 0.9rem;
    }
    .active-card {
      padding: 0.95rem 1rem 1rem;
      background: var(--void-panel);
      border: 1px solid rgba(32, 240, 255, 0.26);
    }
    .pulse {
      width: 0.6rem;
      height: 0.6rem;
      border-radius: 999px;
      background: var(--wire-cyan);
      box-shadow: 0 0 0 rgba(32, 240, 255, 0.5);
      animation: pulse 1.6s infinite;
    }
    @keyframes pulse {
      0% { box-shadow: 0 0 0 0 rgba(32, 240, 255, 0.35); }
      70% { box-shadow: 0 0 0 12px rgba(32, 240, 255, 0); }
      100% { box-shadow: 0 0 0 0 rgba(11,87,208,0); }
    }
    .job-list {
      display: grid;
      gap: 1rem;
    }
    .nerv-table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.79rem;
      table-layout: fixed;
      background: var(--void-warm);
      border: 1px solid rgba(255, 152, 48, 0.22);
    }
    .nerv-table th {
      padding: 0.55rem 0.8rem;
      text-align: left;
      color: var(--nerv-orange);
      border-bottom: 1px solid rgba(255, 152, 48, 0.3);
      font-size: 0.62rem;
      letter-spacing: 0.11em;
      text-transform: uppercase;
      font-weight: 400;
    }
    .nerv-table td {
      padding: 0.5rem 0.8rem;
      color: var(--data-green);
      border-bottom: 1px solid rgba(80, 255, 80, 0.08);
      vertical-align: top;
      font-variant-numeric: tabular-nums;
      word-break: break-word;
    }
    .nerv-table td.label {
      color: var(--nerv-orange-dim);
      text-transform: uppercase;
      letter-spacing: 0.06em;
      font-size: 0.68rem;
    }
    .nerv-table tr:hover td {
      background: var(--data-green-faint);
    }
    .nerv-table tr.alert td {
      color: var(--alert-red);
      background: var(--alert-red-fill);
    }
    .nerv-table tr.alert td.label {
      color: #ff8a84;
    }
    .status {
      display: inline-flex;
      align-items: center;
      gap: 0.35rem;
      padding: 0.14rem 0.4rem;
      font-size: 0.68rem;
      letter-spacing: 0.08em;
      text-transform: uppercase;
      border: 1px solid currentColor;
    }
    .status::before {
      content: "";
      width: 0.38rem;
      height: 0.38rem;
      border-radius: 999px;
      background: currentColor;
    }
    .status-planned { color: var(--nerv-orange); }
    .status-running { color: var(--wire-cyan); }
    .status-succeeded { color: var(--data-green); }
    .status-failed { color: var(--alert-red); }
    .status-no-op { color: var(--nerv-orange-hot); }
    .status-rejected { color: var(--alert-red); }
    code {
      font-family: var(--font-sys);
      font-size: 0.95em;
    }
    a {
      color: inherit;
      text-decoration: none;
    }
    .wire {
      color: var(--wire-cyan);
    }
    .empty {
      padding: 2rem 1rem;
      border: 1px solid rgba(255, 152, 48, 0.22);
      background: var(--void-warm);
      color: var(--steel-dim);
      text-align: center;
      text-transform: uppercase;
      letter-spacing: 0.08em;
    }
    .mobile-job-list {
      display: none;
      gap: 0.8rem;
    }
    .mobile-job {
      padding: 0.9rem;
      background: var(--void-warm);
      border: 1px solid rgba(255, 152, 48, 0.22);
    }
    .mobile-job h3 {
      margin: 0.5rem 0 0;
      color: var(--nerv-orange);
      font-family: var(--font-label);
      font-size: 1.2rem;
      letter-spacing: 0.1em;
      text-transform: uppercase;
    }
    .mobile-job p {
      margin: 0.5rem 0 0;
      color: var(--steel-dim);
      font-size: 0.68rem;
      line-height: 1.6;
      text-transform: uppercase;
    }
    .mobile-meta {
      display: grid;
      gap: 0.35rem;
      margin-top: 0.7rem;
      color: var(--data-green);
      font-size: 0.72rem;
    }
    @media (max-width: 980px) {
      .hero {
        grid-template-columns: 1fr;
      }
    }
    @media (max-width: 760px) {
      .shell {
        padding: 1rem 0.85rem 2rem;
      }
      .nav,
      .section-head {
        flex-direction: column;
        align-items: start;
      }
      .command-block {
        padding-top: 5.3rem;
      }
      .cmd-stamp {
        top: 0.75rem;
        right: 0.8rem;
      }
      .nerv-table {
        display: none;
      }
      .mobile-job-list {
        display: grid;
      }
    }
    @media (prefers-reduced-motion: reduce) {
      .crt-flicker,
      .pulse-banner {
        animation: none !important;
      }
    }
  </style>
</head>
<body class="crt-overlay crt-vignette crt-flicker">
  <main class="shell">
    <div class="nav">
      <div>zino-ci deployment console / <strong>run monitor</strong></div>
      <div{{if .Poll.Enabled}} id="poll-nav" data-next="{{if .Poll.NextPollAt}}{{.Poll.NextPollAt.UTC.Format "2006-01-02T15:04:05Z07:00"}}{{end}}"{{end}}>github poll{{if .Poll.Enabled}} in <strong id="poll-countdown">…</strong>{{else}} <strong>off</strong>{{end}}</div>
      <div>generated <strong>{{formatTime .GeneratedAt}}</strong></div>
    </div>

    {{if gt .Stats.Failed 0}}
    <div class="alert-banner pulse-banner">failure detected</div>
    {{else if gt (len .Active) 0}}
    <div class="alert-banner live">active deployments</div>
    {{end}}

    <section class="hero">
      <article class="command-block measurement-overlay">
        <div class="cmd-header">
          unit: <span>zino-ci remote deployment node</span><br>
          mode: <span>webhook ingress / ssh dispatch / json history store</span><br>
          nominal: <strong>{{.Stats.Succeeded}}</strong> / active: <strong>{{len .Active}}</strong> / failures: <strong>{{.Stats.Failed}}</strong>
        </div>
        <h1 class="console-title">Zino CI Run History</h1>
        <p class="console-copy">Operators are expected to read target fan-out, branch gating, and execution state directly from the stream. Auto-refresh is enabled only while live jobs exist.</p>
        {{if gt .Stats.Failed 0}}
        <div class="cmd-stamp refused">alert</div>
        {{else if gt (len .Active) 0}}
        <div class="cmd-stamp pending">live</div>
        {{else}}
        <div class="cmd-stamp approved">nominal</div>
        {{end}}
      </article>

      {{if .Latest}}
      <aside class="id-block">
        <div class="id-title">latest transmission</div>
        <div class="id-row"><span>job</span><span class="value"><a href="/jobs/{{.Latest.ID}}"><code>{{.Latest.ID}}</code></a></span></div>
        <div class="id-row"><span>repo</span><span class="value">{{.Latest.Repo}}</span></div>
        <div class="id-row"><span>ref</span><span class="value">{{.Latest.Ref}}</span></div>
        <div class="id-row"><span>status</span><span class="value">{{.Latest.Status}}</span></div>
        <div class="id-row"><span>targets</span><span class="value">{{len .Latest.Targets}}</span></div>
        <div class="id-row"><span>created</span><span class="value">{{relativeTime .Latest.CreatedAt}}</span></div>
        {{if .Latest.After}}<div class="id-row"><span>commit</span><span class="value">{{shortCommit .Latest.After}}</span></div>{{end}}
        {{if or (eq .Latest.Status "failed") (eq .Latest.Status "rejected")}}<span class="id-caution">attention required</span>{{end}}
      </aside>
      {{end}}
    </section>

    <section class="panel-grid">
      <article class="panel data-panel"><span class="label">total jobs</span><strong>{{.Stats.Total}}</strong><small>persistent entries in postgres</small></article>
      <article class="panel data-panel"><span class="label">planned</span><strong>{{.Stats.Planned}}</strong><small>accepted and queued</small></article>
      <article class="panel data-panel"><span class="label">running</span><strong>{{.Stats.Running}}</strong><small>active on remote hosts</small></article>
      <article class="panel data-panel"><span class="label">succeeded</span><strong>{{.Stats.Succeeded}}</strong><small>completed without step failure</small></article>
      <article class="panel data-panel"><span class="label">failed</span><strong>{{.Stats.Failed}}</strong><small>checkout or deploy interruption</small></article>
      <article class="panel data-panel"><span class="label">no-op</span><strong>{{.Stats.NoOp}}</strong><small>webhook matched no deploy paths</small></article>
      <article class="panel data-panel"><span class="label">rejected</span><strong>{{.Stats.Rejected}}</strong><small>auth or planner refusal</small></article>
    </section>

    {{if .Active}}
    <section class="active-band">
      <div class="section-head">
        <div>
          <p class="section-label">live activity</p>
          <h2>active runs</h2>
        </div>
        <p>refresh every 10 seconds while activity is present</p>
      </div>
      <div class="active-grid">
        {{range .Active}}
        <article class="active-card measurement-overlay">
          <div style="display:flex; align-items:center; justify-content:space-between; gap:0.75rem; position:relative; z-index:2;">
            <div style="display:flex; align-items:center; gap:0.55rem;">
              <span class="pulse"></span>
              <span class="status status-{{.Status}}">{{.Status}}</span>
            </div>
            <code>{{.ID}}</code>
          </div>
          <p class="section-label" style="margin-top:1rem; position:relative; z-index:2;">{{.Repo}}</p>
          <div style="position:relative; z-index:2; color:var(--nerv-orange); font-family:var(--font-label); font-size:1.35rem; letter-spacing:0.1em; text-transform:uppercase;">
            <a href="/jobs/{{.ID}}">{{.Ref}}</a>
          </div>
          <p style="position:relative; z-index:2; margin:0.65rem 0 0; color:var(--steel-dim); font-size:0.68rem; line-height:1.7; text-transform:uppercase;">{{if .Message}}{{.Message}}{{else}}Awaiting execution output.{{end}}</p>
          <div style="position:relative; z-index:2; display:grid; gap:0.3rem; margin-top:0.75rem; color:var(--data-green); font-size:0.72rem;">
            <div>targets: {{len .Targets}}</div>
            <div>checkouts: {{len .Checkouts}}</div>
            <div>created: {{relativeTime .CreatedAt}}</div>
          </div>
        </article>
        {{end}}
      </div>
    </section>
    {{end}}

    <section>
      <div class="section-head">
        <div>
          <p class="section-label">history</p>
          <h2>recent runs</h2>
        </div>
        <p>newest jobs first with target fan-out and execution summary</p>
      </div>

      {{if .Jobs}}
      <table class="nerv-table">
        <thead>
          <tr>
            <th style="width: 15%;">job</th>
            <th style="width: 11%;">repo</th>
            <th style="width: 9%;">ref</th>
            <th style="width: 10%;">status</th>
            <th style="width: 8%;">targets</th>
            <th style="width: 8%;">steps</th>
            <th style="width: 13%;">created</th>
            <th>message</th>
          </tr>
        </thead>
        <tbody>
          {{range .Jobs}}
          <tr class="{{if or (eq .Status "failed") (eq .Status "rejected")}}alert{{end}}">
            <td class="label"><a href="/jobs/{{.ID}}"><code>{{.ID}}</code></a></td>
            <td>{{.Repo}}</td>
            <td><code>{{.Ref}}</code></td>
            <td><span class="status status-{{.Status}}">{{.Status}}</span></td>
            <td>{{len .Targets}}</td>
            <td>{{len .Steps}}</td>
            <td>{{relativeTime .CreatedAt}}</td>
            <td>{{if .Message}}{{.Message}}{{else}}-{{end}}</td>
          </tr>
          {{end}}
        </tbody>
      </table>

      <div class="mobile-job-list">
        {{range .Jobs}}
        <article class="mobile-job">
          <div style="display:flex; align-items:center; justify-content:space-between; gap:0.75rem; flex-wrap:wrap;">
            <span class="status status-{{.Status}}">{{.Status}}</span>
            <code>{{.ID}}</code>
          </div>
          <h3><a href="/jobs/{{.ID}}">{{.Repo}} / {{.Ref}}</a></h3>
          <div class="mobile-meta">
            <div>targets: {{len .Targets}} / steps: {{len .Steps}}</div>
            <div>created: {{relativeTime .CreatedAt}}</div>
            {{if .After}}<div>commit: {{shortCommit .After}}</div>{{end}}
          </div>
          <p>{{if .Message}}{{.Message}}{{else}}No message recorded.{{end}}</p>
        </article>
        {{end}}
      </div>
      {{else}}
      <div class="empty">No jobs have been recorded yet. Send a webhook to start building the run history.</div>
      {{end}}
    </section>
  </main>
  <script>
    (function () {
      var el = document.getElementById('poll-countdown');
      if (!el) return;
      var next = el.parentElement.dataset.next ? Date.parse(el.parentElement.dataset.next) : NaN;
      var refreshing = false;
      var lastRefresh = 0;

      function fmt(ms) {
        var s = Math.max(0, Math.round(ms / 1000));
        var m = Math.floor(s / 60);
        return (m > 0 ? m + 'm ' : '') + (s % 60) + 's';
      }

      // Poll the read API once the countdown goes due, so the timer resets to
      // the next cycle instead of hanging at zero until a page reload.
      async function refresh() {
        if (refreshing || Date.now() - lastRefresh < 3000) return;
        refreshing = true;
        lastRefresh = Date.now();
        try {
          var res = await fetch('/api/poller');
          if (!res.ok) return;
          var st = await res.json();
          if (st && st.enabled && st.next_poll_at) {
            var t = Date.parse(st.next_poll_at);
            if (!isNaN(t)) {
              next = t;
              el.textContent = fmt(t - Date.now());
            }
          } else if (st && !st.enabled) {
            next = NaN;
            el.textContent = 'off';
          }
        } catch (e) {
          // Network blip: keep the current display and retry on a later tick.
        } finally {
          refreshing = false;
        }
      }

      function tick() {
        if (isNaN(next)) { el.textContent = 'scheduled'; return; }
        var remain = next - Date.now();
        if (remain <= 0) {
          el.textContent = 'polling…';
          refresh();
          return;
        }
        el.textContent = fmt(remain);
      }
      tick();
      setInterval(tick, 1000);
    })();
  </script>
</body>
</html>`

const detailTemplate = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  {{if or (eq .Job.Status "planned") (eq .Job.Status "running")}}<meta http-equiv="refresh" content="5">{{end}}
  <title>Job {{.Job.ID}}</title>
  <style>
    :root {
      --void: #000000;
      --void-warm: #0a0a08;
      --void-panel: #111110;
      --nerv-orange: #ff9830;
      --nerv-orange-dim: #d08028;
      --nerv-orange-hot: #ffcc50;
      --data-green: #50ff50;
      --data-green-dim: #30bb30;
      --data-green-faint: rgba(80, 255, 80, 0.1);
      --wire-cyan: #20f0ff;
      --wire-cyan-dim: #10a8b8;
      --alert-red: #ff4840;
      --alert-red-fill: rgba(255, 72, 64, 0.18);
      --steel: #e0e0d8;
      --steel-dim: #9a9a90;
      --steel-faint: rgba(224, 224, 216, 0.08);
      --font-sys: "IBM Plex Mono", "SFMono-Regular", "Cascadia Mono", "Courier New", monospace;
      --font-label: "Bebas Neue", "Arial Narrow", "Helvetica Neue", sans-serif;
      --font-stamp: "Bebas Neue", "Impact", "Arial Narrow", sans-serif;
    }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      min-height: 100vh;
      font-family: var(--font-sys);
      background:
        radial-gradient(circle at 18% 8%, rgba(255, 152, 48, 0.08), transparent 18rem),
        radial-gradient(circle at 84% 12%, rgba(32, 240, 255, 0.08), transparent 20rem),
        var(--void);
      color: var(--steel);
    }
    .crt-overlay::after {
      content: "";
      position: fixed;
      inset: 0;
      background: repeating-linear-gradient(
        0deg,
        transparent,
        transparent 2px,
        rgba(0, 0, 0, 0.06) 2px,
        rgba(0, 0, 0, 0.06) 4px
      );
      pointer-events: none;
      z-index: 9999;
    }
    .crt-vignette::before {
      content: "";
      position: fixed;
      inset: 0;
      background: radial-gradient(ellipse at center, transparent 58%, rgba(0, 0, 0, 0.42) 100%);
      pointer-events: none;
      z-index: 9998;
    }
    @keyframes phosphor {
      0%, 100% { opacity: 1; }
      50% { opacity: 0.985; }
    }
    .crt-flicker {
      animation: phosphor 0.08s infinite;
    }
    .shell {
      position: relative;
      max-width: 1320px;
      margin: 0 auto;
      padding: 1.15rem 1rem 3rem;
    }
    a { color: inherit; }
    .back-link {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      margin-bottom: 1rem;
      padding: 0.35rem 0.55rem;
      text-decoration: none;
      color: var(--nerv-orange);
      border: 1px solid rgba(255, 152, 48, 0.24);
      background: var(--void-warm);
      font-size: 0.72rem;
      letter-spacing: 0.12em;
      text-transform: uppercase;
    }
    .panel {
      position: relative;
      background: var(--void-warm);
      border: 1px solid rgba(255, 152, 48, 0.22);
      padding: 1rem;
      overflow: hidden;
    }
    .hero {
      display: grid;
      grid-template-columns: minmax(0, 1.35fr) minmax(300px, 0.75fr);
      gap: 1rem;
      margin-bottom: 1rem;
    }
    .measurement-overlay {
      position: relative;
    }
    .measurement-overlay::before {
      content: "";
      position: absolute;
      inset: 0;
      background-image:
        linear-gradient(var(--steel-faint) 1px, transparent 1px),
        linear-gradient(90deg, var(--steel-faint) 1px, transparent 1px);
      background-size: 80px 80px;
      pointer-events: none;
      z-index: 1;
    }
    .command-block {
      position: relative;
      background: var(--void-warm);
      border-top: 2px solid var(--nerv-orange);
      border-left: 1px solid rgba(255, 152, 48, 0.22);
      border-right: 1px solid rgba(255, 152, 48, 0.22);
      border-bottom: 1px solid rgba(255, 152, 48, 0.22);
      padding: 1.15rem;
      overflow: hidden;
    }
    .command-block > * {
      position: relative;
      z-index: 2;
    }
    .cmd-header {
      color: var(--nerv-orange);
      font-size: 0.72rem;
      letter-spacing: 0.08em;
      text-transform: uppercase;
      line-height: 1.8;
    }
    .cmd-header span {
      color: var(--steel);
    }
    .console-title {
      margin: 0.9rem 0 0.55rem;
      font-family: var(--font-label);
      font-size: clamp(2.2rem, 4vw, 3.8rem);
      letter-spacing: 0.12em;
      text-transform: uppercase;
      color: var(--nerv-orange);
      line-height: 0.95;
    }
    .console-copy {
      margin: 0;
      color: var(--steel-dim);
      font-size: 0.76rem;
      line-height: 1.7;
      text-transform: uppercase;
      letter-spacing: 0.04em;
    }
    .cmd-stamp {
      position: absolute;
      right: 1rem;
      top: 0.95rem;
      padding: 0.15em 0.38em;
      border: 3px solid;
      font-family: var(--font-stamp);
      font-size: clamp(2.4rem, 6vw, 4.4rem);
      letter-spacing: 0.08em;
      text-transform: uppercase;
      transform: rotate(-4deg);
    }
    .cmd-stamp.approved {
      color: var(--data-green);
      border-color: var(--data-green);
    }
    .cmd-stamp.pending {
      color: var(--nerv-orange);
      border-color: var(--nerv-orange);
    }
    .cmd-stamp.refused {
      color: var(--alert-red);
      border-color: var(--alert-red);
    }
    .alert-banner {
      margin-bottom: 1rem;
      padding: 0.65rem 1rem;
      background: var(--alert-red);
      color: var(--void);
      font-family: var(--font-stamp);
      font-size: clamp(1.3rem, 3vw, 1.9rem);
      letter-spacing: 0.14em;
      text-transform: uppercase;
      text-align: center;
    }
    .alert-banner.live {
      background: var(--nerv-orange);
    }
    .metric-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(130px, 1fr));
      gap: 0.85rem;
      margin-bottom: 1rem;
    }
    .metric {
      padding: 0.8rem 0.9rem 0.9rem;
      background: var(--void-warm);
      border: 1px solid rgba(255, 152, 48, 0.22);
    }
    .metric span {
      display: block;
      margin-bottom: 0.25rem;
      color: var(--nerv-orange-dim);
      font-size: 0.64rem;
      text-transform: uppercase;
      letter-spacing: 0.12em;
    }
    .metric strong {
      display: block;
      color: var(--data-green);
      font-size: 1.55rem;
      font-weight: 500;
      line-height: 1.1;
      font-variant-numeric: tabular-nums;
    }
    .layout {
      display: grid;
      grid-template-columns: minmax(280px, 0.8fr) minmax(0, 1.25fr);
      gap: 1rem;
    }
    .stack {
      display: grid;
      gap: 1rem;
      align-content: start;
    }
    h2 {
      margin: 0 0 0.9rem;
      font-family: var(--font-label);
      font-size: 1rem;
      text-transform: uppercase;
      letter-spacing: 0.16em;
      color: var(--nerv-orange);
    }
    dl {
      display: grid;
      grid-template-columns: 140px 1fr;
      gap: 0.55rem 1rem;
      margin: 0;
    }
    dt {
      color: var(--nerv-orange-dim);
      text-transform: uppercase;
      letter-spacing: 0.06em;
      font-size: 0.72rem;
    }
    dd {
      margin: 0;
      color: var(--data-green);
      font-size: 0.76rem;
    }
    ul {
      list-style: none;
      margin: 0;
      padding: 0;
      display: grid;
      gap: 0.55rem;
    }
    li {
      padding: 0.7rem 0.8rem;
      background: var(--void-panel);
      border: 1px solid rgba(32, 240, 255, 0.18);
      color: var(--data-green);
      font-size: 0.74rem;
    }
    code {
      font-family: var(--font-sys);
      font-size: 0.94em;
    }
    .status {
      display: inline-flex;
      align-items: center;
      gap: 0.35rem;
      padding: 0.14rem 0.4rem;
      font-size: 0.68rem;
      text-transform: uppercase;
      letter-spacing: 0.08em;
      border: 1px solid currentColor;
    }
    .status::before {
      content: "";
      width: 0.38rem;
      height: 0.38rem;
      border-radius: 999px;
      background: currentColor;
    }
    .status-planned { color: var(--nerv-orange); }
    .status-running { color: var(--wire-cyan); }
    .status-succeeded { color: var(--data-green); }
    .status-failed { color: var(--alert-red); }
    .status-no-op { color: var(--nerv-orange-hot); }
    .status-rejected { color: var(--alert-red); }
    .timeline {
      display: grid;
      gap: 0.85rem;
    }
    .step-card {
      position: relative;
      background: var(--void-warm);
      border-top: 2px solid var(--nerv-orange);
      border-left: 1px solid rgba(255, 152, 48, 0.22);
      border-right: 1px solid rgba(255, 152, 48, 0.22);
      border-bottom: 1px solid rgba(255, 152, 48, 0.22);
      padding: 1rem;
      overflow: hidden;
    }
    .step-card::before {
      content: "";
      position: absolute;
      inset: 0;
      background-image:
        linear-gradient(var(--steel-faint) 1px, transparent 1px),
        linear-gradient(90deg, var(--steel-faint) 1px, transparent 1px);
      background-size: 80px 80px;
      pointer-events: none;
      z-index: 1;
    }
    .step-head {
      display: flex;
      align-items: start;
      justify-content: space-between;
      gap: 1rem;
      margin-bottom: 0.75rem;
      position: relative;
      z-index: 2;
    }
    .step-head h3 {
      margin: 0.35rem 0 0;
      font-family: var(--font-label);
      font-size: 1.25rem;
      letter-spacing: 0.08em;
      text-transform: uppercase;
      color: var(--nerv-orange);
    }
    .step-tags {
      display: flex;
      flex-wrap: wrap;
      gap: 0.45rem;
    }
    .tag {
      display: inline-flex;
      padding: 0.2rem 0.45rem;
      border: 1px solid rgba(32, 240, 255, 0.35);
      color: var(--wire-cyan);
      font-size: 0.66rem;
      text-transform: uppercase;
      letter-spacing: 0.08em;
    }
    .step-time {
      text-align: right;
      color: var(--steel-dim);
      font-size: 0.68rem;
      text-transform: uppercase;
      letter-spacing: 0.08em;
    }
    .command {
      position: relative;
      z-index: 2;
      margin-top: 0.4rem;
      padding: 0.78rem 0.88rem;
      background: rgba(255, 152, 48, 0.06);
      border: 1px solid rgba(255, 152, 48, 0.15);
      overflow-x: auto;
      color: var(--steel);
    }
    .console {
      position: relative;
      z-index: 2;
      margin: 0.75rem 0 0;
      padding: 0.95rem;
      background: #070a07;
      color: var(--data-green);
      border: 1px solid rgba(80, 255, 80, 0.18);
      overflow-x: auto;
      white-space: pre-wrap;
      line-height: 1.45;
      font-size: 0.9rem;
    }
    .empty {
      color: var(--steel-dim);
      text-align: center;
      text-transform: uppercase;
      letter-spacing: 0.08em;
    }
    @media (max-width: 920px) {
      .hero,
      .layout {
        grid-template-columns: 1fr;
      }
      .step-time {
        text-align: left;
      }
    }
    @media (max-width: 680px) {
      .shell {
        padding: 1rem 0.85rem 2rem;
      }
      dl {
        grid-template-columns: 1fr;
      }
      .step-head {
        flex-direction: column;
      }
      .command-block {
        padding-top: 4.8rem;
      }
      .cmd-stamp {
        top: 0.65rem;
        right: 0.7rem;
      }
    }
    @media (prefers-reduced-motion: reduce) {
      .crt-flicker {
        animation: none !important;
      }
    }
  </style>
</head>
<body class="crt-overlay crt-vignette crt-flicker">
  <main class="shell">
    <a class="back-link" href="/">Back to jobs</a>

    {{if or (eq .Job.Status "failed") (eq .Job.Status "rejected")}}
    <div class="alert-banner">deployment fault</div>
    {{else if or (eq .Job.Status "planned") (eq .Job.Status "running")}}
    <div class="alert-banner live">execution active</div>
    {{end}}

    <section class="hero">
      <article class="command-block measurement-overlay">
        <div class="cmd-header">
          repo: <span>{{.Job.Repo}}</span><br>
          ref: <span>{{.Job.Ref}}</span><br>
          trigger: <span>{{.Job.Trigger}}</span><br>
          job id: <span>{{.Job.ID}}</span><br>
          {{if .TraceID}}trace id: <span>{{.TraceID}}</span>{{end}}
        </div>
        <h1 class="console-title">execution record</h1>
        <p class="console-copy">{{if .Job.Message}}{{.Job.Message}}{{else}}No message recorded for this job.{{end}}</p>
        {{if or (eq .Job.Status "failed") (eq .Job.Status "rejected")}}
        <div class="cmd-stamp refused">fail</div>
        {{else if or (eq .Job.Status "planned") (eq .Job.Status "running")}}
        <div class="cmd-stamp pending">live</div>
        {{else}}
        <div class="cmd-stamp approved">ok</div>
        {{end}}
      </article>

      <aside class="panel">
        <h2>time matrix</h2>
        <div class="metric"><span>Created</span><strong>{{formatTime .Job.CreatedAt}}</strong></div>
        <div class="metric"><span>Started</span><strong>{{formatTime .Job.ExecutionStartedAt}}</strong></div>
        <div class="metric"><span>Finished</span><strong>{{formatTime .Job.ExecutionEndedAt}}</strong></div>
        <div class="metric"><span>Elapsed</span><strong>{{elapsed .Job.ExecutionStartedAt .Job.ExecutionEndedAt}}</strong></div>
      </aside>
    </section>

    <section class="metric-grid">
      <div class="metric"><span>Targets</span><strong>{{len .Job.Targets}}</strong></div>
      <div class="metric"><span>Checkouts</span><strong>{{len .Job.Checkouts}}</strong></div>
      <div class="metric"><span>Changed Paths</span><strong>{{len .Job.ChangedPaths}}</strong></div>
      <div class="metric"><span>Steps</span><strong>{{len .Job.Steps}}</strong></div>
      <div class="metric"><span>Successful Steps</span><strong>{{.SucceededSteps}}</strong></div>
      <div class="metric"><span>Failed Steps</span><strong>{{.FailedSteps}}</strong></div>
    </section>

    <section class="layout">
      <div class="stack">
        <article class="panel">
          <h2>scope matrix</h2>
          <dl>
            <dt>Status</dt><dd><span class="status status-{{.Job.Status}}">{{.Job.Status}}</span></dd>
            <dt>Repo</dt><dd>{{.Job.Repo}}</dd>
            <dt>Ref</dt><dd><code>{{.Job.Ref}}</code></dd>
            <dt>Rollout Groups</dt><dd>{{if .Job.RolloutGroups}}{{join .Job.RolloutGroups ", "}}{{else}}None{{end}}</dd>
            <dt>Checkouts</dt><dd>{{if .Job.Checkouts}}{{join .Job.Checkouts ", "}}{{else}}None{{end}}</dd>
            <dt>Targets</dt><dd>{{if .Job.Targets}}{{join .Job.Targets ", "}}{{else}}None{{end}}</dd>
          </dl>
        </article>

        <article class="panel">
          <h2>changed paths</h2>
          <ul>
            {{range .Job.ChangedPaths}}
            <li><code>{{.}}</code></li>
            {{else}}
            <li class="empty">No changed paths recorded.</li>
            {{end}}
          </ul>
        </article>
      </div>

      <div class="stack">
        <article class="panel">
          <h2>execution timeline</h2>
          {{if .Job.Steps}}
          <div class="timeline">
            {{range .Job.Steps}}
            <article class="step-card">
              <div class="step-head">
                <div>
                  <div class="step-tags">
                    <span class="tag">{{.Scope}}</span>
                    <span class="status status-{{.Status}}">{{.Status}}</span>
                  </div>
                  <h3>{{.Name}}</h3>
                </div>
                <div class="step-time">
                  <div>{{formatTime .StartedAt}}</div>
                  <div>{{elapsed .StartedAt .FinishedAt}}</div>
                </div>
              </div>
              <div class="command"><code>{{.Command}}</code></div>
              {{if .Output}}<pre class="console">{{.Output}}</pre>{{end}}
            </article>
            {{end}}
          </div>
          {{else}}
          <p class="empty">No steps recorded yet. If this job is still queued or running, refresh in a few seconds.</p>
          {{end}}
        </article>
      </div>
    </section>
  </main>
</body>
</html>`
