package api

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"

	"zino-ci/internal/buildinfo"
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

const (
	// prefsCookie stores dashboard preferences browser-locally. Filter state
	// deliberately never lives in URLs so ordinary job links stay shareable.
	prefsCookie = "zino_prefs"
	// defaultTheme is Neostyle, the original console look.
	defaultTheme = "neostyle"
	jobsPerPage  = 25
	// maxFilterLen caps cookie-provided filter text before it reaches
	// templates or queries.
	maxFilterLen = 120
	// maxFilterPage bounds the cookie page number.
	maxFilterPage = 100000
)

// validThemes lists the complete themes served on every page.
var validThemes = []string{"neostyle", "candy", "barbie"}

// uiPrefs holds presentation state persisted in a browser-local cookie. The
// server renders from it directly, so filters, theme, and page survive the
// auto-refresh without ever touching the URL.
type uiPrefs struct {
	Theme      string
	Repo       string
	Status     string
	Ref        string
	ShowGating bool
	WrapOutput bool
	Page       int
}

func defaultPrefs() uiPrefs {
	return uiPrefs{Theme: defaultTheme, Page: 1, WrapOutput: true}
}

func validStatusFilter(status string) bool {
	switch jobs.Status(status) {
	case "", jobs.StatusPlanned, jobs.StatusRunning, jobs.StatusSucceeded,
		jobs.StatusFailed, jobs.StatusNoOp, jobs.StatusRejected:
		return true
	}
	return false
}

// readPrefs parses the preferences cookie. Malformed or unknown values fall
// back to defaults instead of erroring; cookies are advisory UI state. Values
// are "|" separated entries of key=percent-encoded-value written by uiScript.
func readPrefs(r *http.Request) uiPrefs {
	prefs := defaultPrefs()
	cookie, err := r.Cookie(prefsCookie)
	if err != nil || cookie.Value == "" {
		return prefs
	}
	for part := range strings.SplitSeq(cookie.Value, "|") {
		key, raw, found := strings.Cut(part, "=")
		if !found {
			continue
		}
		value, err := url.QueryUnescape(raw)
		if err != nil {
			continue
		}
		switch key {
		case "theme":
			if slices.Contains(validThemes, value) {
				prefs.Theme = value
			}
		case "repo":
			if value != "" && len(value) <= maxFilterLen {
				prefs.Repo = value
			}
		case "status":
			if validStatusFilter(value) {
				prefs.Status = value
			}
		case "ref":
			if len(value) <= maxFilterLen {
				prefs.Ref = value
			}
		case "gating":
			prefs.ShowGating = value == "1"
		case "wrap":
			prefs.WrapOutput = value != "0"
		case "page":
			if page, err := strconv.Atoi(value); err == nil && page >= 1 && page <= maxFilterPage {
				prefs.Page = page
			}
		}
	}
	return prefs
}

type indexView struct {
	GeneratedAt time.Time
	Prefs       uiPrefs
	Counts      jobs.SummaryCounts
	Jobs        []jobs.Job
	Active      []jobs.Job
	// Latest is the newest meaningful deployment outcome (a job that actually
	// executed: succeeded or failed). Rejected pushes and no-ops are planner
	// bookkeeping, not deployment results, so they never pose as the headline.
	Latest *jobs.Job
	Poll   poller.Status
	Page   pageInfo
}

type pageInfo struct {
	Number   int
	From     int
	To       int
	Total    int
	PageSize int
}

type detailView struct {
	CanRetry       bool
	RetryHeader    string
	RetryPrefix    string
	Job            jobs.Job
	TraceID        string
	SucceededSteps int
	FailedSteps    int
	// Outcomes maps every planned target to its recorded deployment result;
	// targets without a stored result surface as unknown.
	Outcomes      []jobs.TargetResult
	OutcomesKnown bool
	Prefs         uiPrefs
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
		"minus":        func(a, b int) int { return a - b },
		"plus":         func(a, b int) int { return a + b },
		"uiStyle":      func() template.CSS { return uiStylesheet },
		"uiScript":     func() template.JS { return uiScript },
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
	s.mux.HandleFunc("POST /api/jobs/{id}/retry", s.handleJobRetry)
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
	build := buildinfo.Current()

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
		// started_at and instance_id identify this process. Self-deploy waits
		// require instance_id to change so the process being replaced can never
		// satisfy its own post-deploy health check (ZDX-58).
		"started_at":     s.startedAt,
		"instance_id":    build.InstanceID,
		"build_revision": build.Revision,
		"build_time":     build.RevisionTime,
		"build_modified": build.Modified,
		"checks": map[string]string{
			"config": "ok",
			"jobs":   jobsCheck,
		},
	})
}

// handleIndex renders the dashboard from a paged summary query plus cookie
// preferences. It never reads full steps or changed paths, and it keeps every
// job record reachable through paging — nothing is filtered away permanently.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	prefs := readPrefs(r)

	// Expected branch gating is hidden by default. It reappears when the
	// operator opts in, or explicitly asks for the rejected status.
	includeGating := prefs.ShowGating || prefs.Status == string(jobs.StatusRejected)

	query := jobs.SummaryQuery{
		Repo:          prefs.Repo,
		Ref:           prefs.Ref,
		IncludeGating: includeGating,
	}
	if prefs.Status != "" {
		query.Statuses = []jobs.Status{jobs.Status(prefs.Status)}
	}

	counts, err := s.jobStore.SummaryCounts(r.Context(), query)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Clamp the cookie page into range so stale page numbers stay harmless.
	maxPage := 1
	if counts.Matching > 0 {
		maxPage = (counts.Matching + jobsPerPage - 1) / jobsPerPage
	}
	if prefs.Page > maxPage {
		prefs.Page = maxPage
	}

	query.Limit = jobsPerPage
	query.Offset = (prefs.Page - 1) * jobsPerPage
	summaries, err := s.jobStore.ListSummaries(r.Context(), query)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	active, err := s.jobStore.ListSummaries(r.Context(), jobs.SummaryQuery{
		Statuses:      []jobs.Status{jobs.StatusPlanned, jobs.StatusRunning},
		IncludeGating: true,
		Limit:         24,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// The headline outcome is the newest job that actually deployed.
	outcomes, err := s.jobStore.ListSummaries(r.Context(), jobs.SummaryQuery{
		Statuses:      []jobs.Status{jobs.StatusSucceeded, jobs.StatusFailed},
		IncludeGating: true,
		Limit:         1,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var latest *jobs.Job
	if len(outcomes) > 0 {
		latest = &outcomes[0]
	}

	from := 0
	if len(summaries) > 0 {
		from = query.Offset + 1
	}

	view := indexView{
		GeneratedAt: time.Now().UTC(),
		Prefs:       prefs,
		Counts:      counts,
		Jobs:        summaries,
		Active:      active,
		Latest:      latest,
		Page: pageInfo{
			Number:   prefs.Page,
			From:     from,
			To:       query.Offset + len(summaries),
			Total:    counts.Matching,
			PageSize: jobsPerPage,
		},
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

	// Present per-target outcomes conservatively: every planned target without
	// a stored result stays unknown instead of being inferred from messages.
	outcomes := make([]jobs.TargetResult, 0, len(job.Targets))
	for _, target := range job.Targets {
		outcome := jobs.TargetResult{Target: target, Status: jobs.TargetUnknown}
		for _, recorded := range job.TargetResults {
			if recorded.Target == target {
				outcome = recorded
				break
			}
		}
		outcomes = append(outcomes, outcome)
	}

	snapshot := s.runtime.Snapshot()
	if err := s.detailTmpl.Execute(w, detailView{
		CanRetry:       job.Status == jobs.StatusFailed && s.executor != nil,
		RetryHeader:    snapshot.Config.Auth.WebhookHeader,
		RetryPrefix:    snapshot.Config.Auth.WebhookTokenPrefix,
		Job:            job,
		TraceID:        observability.TraceIDFromTraceparent(job.Traceparent),
		SucceededSteps: succeeded,
		FailedSteps:    failed,
		Outcomes:       outcomes,
		OutcomesKnown:  len(job.TargetResults) > 0,
		Prefs:          readPrefs(r),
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
			RejectKind:   string(planner.RejectionKindOf(err)),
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
			"reject_kind", string(planner.RejectionKindOf(err)),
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

// uiStylesheet is the single shared stylesheet for the dashboard and job
// detail pages. All colors, fonts, radii, and decoration levels come from the
// semantic custom properties defined per theme below, so every theme is
// complete on every page without duplicating component CSS.
//
// Neostyle intentionally preserves the original console palette (true-black
// void, NERV orange labels, phosphor green data, cyan wireframes, red alerts,
// CRT scanlines and measurement grids). Candy Dark is a dark plum/lilac/mint
// variant; Barbie Pink pairs deep rose surfaces with hot-pink accents. Statuses always pair a
// text label with a distinct glyph so color is never the only signal.
const uiStylesheet = `
:root, [data-theme="neostyle"] {
  --bg: #000000;
  --bg-glow-1: rgba(255, 152, 48, 0.08);
  --bg-glow-2: rgba(32, 240, 255, 0.08);
  --surface: #0a0a08;
  --surface-raised: #111110;
  --border: rgba(255, 152, 48, 0.22);
  --border-strong: rgba(255, 152, 48, 0.3);
  --text: #e0e0d8;
  --text-dim: #9a9a90;
  --text-faint: rgba(224, 224, 216, 0.08);
  --accent: #ff9830;
  --accent-dim: #d08028;
  --accent-hot: #ffcc50;
  --accent-faint: rgba(255, 152, 48, 0.06);
  --ok: #50ff50;
  --ok-dim: #30bb30;
  --ok-faint: rgba(80, 255, 80, 0.1);
  --info: #20f0ff;
  --info-dim: #10a8b8;
  --info-faint: rgba(32, 240, 255, 0.12);
  --warn: #ffcc50;
  --warn-faint: rgba(255, 204, 80, 0.12);
  --danger: #ff4840;
  --danger-faint: rgba(255, 72, 64, 0.18);
  --console-bg: #070a07;
  --console-text: #50ff50;
  --console-border: rgba(80, 255, 80, 0.18);
  --banner-ink: #000000;
  --radius: 0px;
  --stamp-rotate: -4deg;
  --deco-scanlines: 1;
  --deco-vignette: 1;
  --deco-grid: 1;
  --font-sys: "IBM Plex Mono", "SFMono-Regular", "Cascadia Mono", "Courier New", monospace;
  --font-label: "Bebas Neue", "Arial Narrow", "Helvetica Neue", sans-serif;
  --font-stamp: "Bebas Neue", "Impact", "Arial Narrow", sans-serif;
}
[data-theme="candy"] {
  --bg: #150d20;
  --bg-glow-1: rgba(195, 155, 255, 0.12);
  --bg-glow-2: rgba(126, 240, 194, 0.08);
  --surface: #1d1430;
  --surface-raised: #261b3f;
  --border: rgba(195, 155, 255, 0.26);
  --border-strong: rgba(195, 155, 255, 0.45);
  --text: #efe7fb;
  --text-dim: #a99cc9;
  --text-faint: rgba(239, 231, 251, 0.09);
  --accent: #c39bff;
  --accent-dim: #9a76d8;
  --accent-hot: #e4d2ff;
  --accent-faint: rgba(195, 155, 255, 0.08);
  --ok: #7ef0c2;
  --ok-dim: #4fc39a;
  --ok-faint: rgba(126, 240, 194, 0.1);
  --info: #74e6d8;
  --info-dim: #45b3a5;
  --info-faint: rgba(116, 230, 216, 0.12);
  --warn: #ffd489;
  --warn-faint: rgba(255, 212, 137, 0.12);
  --danger: #ff6f91;
  --danger-faint: rgba(255, 111, 145, 0.16);
  --console-bg: #120b20;
  --console-text: #8df0cc;
  --console-border: rgba(126, 240, 194, 0.22);
  --banner-ink: #150d20;
  --radius: 8px;
  --stamp-rotate: -2deg;
  --deco-scanlines: 0.25;
  --deco-vignette: 0.5;
  --deco-grid: 0.5;
}
[data-theme="barbie"] {
  color-scheme: dark;
  --bg: #190d17;
  --bg-glow-1: rgba(242, 118, 186, 0.07);
  --bg-glow-2: rgba(199, 77, 135, 0.05);
  --surface: #261321;
  --surface-raised: #321b2a;
  --border: rgba(242, 118, 186, 0.22);
  --border-strong: rgba(242, 118, 186, 0.4);
  --text: #f1d5e5;
  --text-dim: #bd8da8;
  --text-faint: rgba(241, 213, 229, 0.08);
  --accent: #f276ba;
  --accent-dim: #d18ab1;
  --accent-hot: #ff9dcf;
  --accent-faint: rgba(242, 118, 186, 0.08);
  --ok: #a4d6b3;
  --ok-dim: #7ab58e;
  --ok-faint: rgba(164, 214, 179, 0.1);
  --info: #c4a0ef;
  --info-dim: #aa83cd;
  --info-faint: rgba(196, 160, 239, 0.12);
  --warn: #e7bd86;
  --warn-faint: rgba(231, 189, 134, 0.1);
  --danger: #ff8d9e;
  --danger-faint: rgba(255, 141, 158, 0.12);
  --console-bg: #160b13;
  --console-text: #e9b3d0;
  --console-border: rgba(242, 118, 186, 0.22);
  --banner-ink: #190d17;
  --radius: 14px;
  --stamp-rotate: 3deg;
  --deco-scanlines: 0;
  --deco-vignette: 0;
  --deco-grid: 0;
}
* { box-sizing: border-box; }
body {
  margin: 0;
  min-height: 100vh;
  font-family: var(--font-sys);
  background:
    radial-gradient(circle at 22% 0%, var(--bg-glow-1), transparent 18rem),
    radial-gradient(circle at 88% 10%, var(--bg-glow-2), transparent 20rem),
    var(--bg);
  color: var(--text);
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
  opacity: var(--deco-scanlines);
}
.crt-vignette::before {
  content: "";
  position: fixed;
  inset: 0;
  background: radial-gradient(ellipse at center, transparent 58%, rgba(0, 0, 0, 0.42) 100%);
  pointer-events: none;
  z-index: 9998;
  opacity: var(--deco-vignette);
}
@keyframes phosphor {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.985; }
}
[data-theme="neostyle"] .crt-flicker {
  animation: phosphor 0.08s infinite;
}
.shell {
  position: relative;
  max-width: 1320px;
  margin: 0 auto;
  padding: 0.9rem 1rem 3rem;
}
a { color: inherit; text-decoration: none; }
a:hover { text-decoration: underline; }
code { font-family: var(--font-sys); font-size: 0.95em; word-break: break-all; }
:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }
.topbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.6rem 1.2rem;
  margin-bottom: 0.8rem;
}
.brand {
  margin: 0;
  color: var(--accent);
  font-family: var(--font-label);
  font-size: 1.3rem;
  font-weight: 400;
  letter-spacing: 0.12em;
  text-transform: uppercase;
  white-space: nowrap;
}
.brand strong { color: var(--text); font-weight: 500; }
.topbar-metrics {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.45rem;
  flex: 1 1 auto;
  min-width: 0;
}
.pill {
  display: inline-flex;
  align-items: center;
  gap: 0.4rem;
  padding: 0.26rem 0.6rem;
  border: 1px solid var(--border);
  border-radius: var(--radius);
  background: var(--surface);
  color: var(--text-dim);
  font-size: 0.68rem;
  letter-spacing: 0.06em;
  text-transform: uppercase;
  max-width: 100%;
}
.pill:hover { text-decoration: none; border-color: var(--border-strong); }
.pill b { color: var(--text); font-weight: 500; font-variant-numeric: tabular-nums; }
.pill-quiet { border-style: dashed; }
.pill-live { color: var(--info); border-color: var(--info); }
.pill-outcome::before { content: "◈"; font-weight: 700; }
.pill-outcome.status-planned::before { content: "○"; }
.pill-outcome.status-planned { color: var(--accent); }
.pill-outcome.status-running::before { content: "▶"; }
.pill-outcome.status-running { color: var(--info); }
.pill-outcome.status-succeeded::before { content: "✓"; }
.pill-outcome.status-succeeded { color: var(--ok); }
.pill-outcome.status-failed::before { content: "✗"; }
.pill-outcome.status-failed { color: var(--danger); border-color: var(--danger); }
.pill-outcome.status-no-op::before { content: "∅"; }
.pill-outcome.status-no-op { color: var(--warn); }
.pill-outcome.status-rejected::before { content: "⊘"; }
.pill-outcome.status-rejected { color: var(--warn); }
.topbar-side {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.6rem 0.9rem;
  color: var(--text-dim);
  font-size: 0.68rem;
  letter-spacing: 0.08em;
  text-transform: uppercase;
}
.topbar-side strong { color: var(--text); font-weight: 500; }
.field-label { display: inline-flex; align-items: center; gap: 0.4rem; color: var(--text-dim); }
.control {
  font-family: var(--font-sys);
  font-size: 0.76rem;
  color: var(--text);
  background: var(--surface-raised);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 0.28rem 0.5rem;
  max-width: 14rem;
}
.chip-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.45rem;
  margin-bottom: 0.7rem;
}
.chip-label {
  color: var(--text-dim);
  font-size: 0.6rem;
  letter-spacing: 0.16em;
  text-transform: uppercase;
}
.chip {
  font-family: var(--font-sys);
  font-size: 0.7rem;
  letter-spacing: 0.06em;
  text-transform: uppercase;
  color: var(--text-dim);
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 0.3rem 0.6rem;
  cursor: pointer;
}
.chip b { color: var(--text); font-weight: 500; font-variant-numeric: tabular-nums; }
.chip:hover { border-color: var(--border-strong); color: var(--text); text-decoration: none; }
.chip.is-on { color: var(--accent); border-color: var(--accent); background: var(--accent-faint); }
.chip.is-on b { color: var(--accent); }
.chip:disabled { opacity: 0.45; cursor: default; }
.chip:disabled:hover { border-color: var(--border); color: var(--text-dim); }
.filter-row {
  display: flex;
  flex-wrap: wrap;
  gap: 0.6rem;
  align-items: center;
  margin-bottom: 1rem;
}
.section-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 1rem;
  margin-bottom: 0.55rem;
}
.section-head h2 {
  margin: 0;
  color: var(--accent);
  font-family: var(--font-label);
  font-size: 1.2rem;
  font-weight: 400;
  letter-spacing: 0.12em;
  text-transform: uppercase;
}
.section-head p {
  margin: 0;
  color: var(--text-dim);
  font-size: 0.62rem;
  letter-spacing: 0.1em;
  text-transform: uppercase;
}
.history-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.6rem;
  margin-bottom: 0.55rem;
  color: var(--text-dim);
  font-size: 0.68rem;
  letter-spacing: 0.08em;
  text-transform: uppercase;
}
.page-info { font-variant-numeric: tabular-nums; }
.page-nav { display: flex; gap: 0.4rem; }
.gating-note {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.6rem;
  margin-bottom: 0.6rem;
  padding: 0.4rem 0.7rem;
  border: 1px dashed var(--border-strong);
  border-radius: var(--radius);
  background: var(--surface);
  color: var(--warn);
  font-size: 0.68rem;
  letter-spacing: 0.06em;
  text-transform: uppercase;
}
.table-frame {
  border: 1px solid var(--border);
  border-radius: var(--radius);
  background: var(--surface);
  overflow-x: auto;
}
.nerv-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 0.78rem;
  table-layout: fixed;
}
.nerv-table th {
  padding: 0.5rem 0.7rem;
  text-align: left;
  color: var(--accent);
  background: var(--surface-raised);
  border-bottom: 1px solid var(--border-strong);
  font-size: 0.62rem;
  letter-spacing: 0.11em;
  text-transform: uppercase;
  font-weight: 400;
}
.nerv-table td {
  padding: 0.45rem 0.7rem;
  color: var(--text);
  border-bottom: 1px solid var(--text-faint);
  vertical-align: top;
  font-variant-numeric: tabular-nums;
  word-break: break-word;
}
.nerv-table td.label {
  color: var(--accent-dim);
  text-transform: uppercase;
  letter-spacing: 0.06em;
  font-size: 0.7rem;
}
.nerv-table td.msg { color: var(--text-dim); font-size: 0.72rem; }
.nerv-table tr:hover td { background: var(--ok-faint); }
.nerv-table tr.alert td { background: var(--danger-faint); color: var(--danger); }
.nerv-table tr.alert td.label { color: var(--danger); }
.status {
  display: inline-flex;
  align-items: center;
  gap: 0.35rem;
  padding: 0.14rem 0.45rem;
  font-size: 0.68rem;
  letter-spacing: 0.08em;
  text-transform: uppercase;
  border: 1px solid currentColor;
  border-radius: var(--radius);
  white-space: nowrap;
}
.status::before { font-weight: 700; line-height: 1; }
.status-planned { color: var(--accent); }
.status-planned::before { content: "○"; }
.status-running { color: var(--info); }
.status-running::before { content: "▶"; }
.status-succeeded { color: var(--ok); }
.status-succeeded::before { content: "✓"; }
.status-failed { color: var(--danger); }
.status-failed::before { content: "✗"; }
.status-no-op { color: var(--warn); }
.status-no-op::before { content: "∅"; }
.status-rejected { color: var(--warn); }
.status-rejected::before { content: "⊘"; }
.status-skipped { color: var(--warn); }
.status-skipped::before { content: "»"; }
.status-unknown { color: var(--text-dim); }
.status-unknown::before { content: "?"; }
.card {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 0.85rem 0.95rem;
}
.active-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
  gap: 0.8rem;
}
.active-card { border-color: var(--info-dim); }
.card-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 0.6rem;
}
.card h3 {
  margin: 0.55rem 0 0;
  font-family: var(--font-label);
  font-size: 1.1rem;
  font-weight: 400;
  letter-spacing: 0.08em;
  text-transform: uppercase;
  color: var(--accent);
  word-break: break-word;
}
.card-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 0.3rem 1rem;
  margin-top: 0.55rem;
  color: var(--ok);
  font-size: 0.7rem;
}
.card-note { margin: 0.5rem 0 0; color: var(--text-dim); font-size: 0.7rem; line-height: 1.6; }
.pulse {
  width: 0.55rem;
  height: 0.55rem;
  border-radius: 999px;
  background: var(--info);
  flex: none;
  animation: pulse 1.6s infinite;
}
@keyframes pulse {
  0% { box-shadow: 0 0 0 0 var(--info-faint); }
  70% { box-shadow: 0 0 0 10px transparent; }
  100% { box-shadow: 0 0 0 0 transparent; }
}
.empty {
  padding: 1.6rem 1rem;
  border: 1px solid var(--border);
  border-radius: var(--radius);
  background: var(--surface);
  color: var(--text-dim);
  text-align: center;
  text-transform: uppercase;
  letter-spacing: 0.08em;
  font-size: 0.72rem;
}
.mobile-job-list { display: none; gap: 0.8rem; }
/* Job detail */
.back-link {
  display: inline-flex;
  align-items: center;
  gap: 0.4rem;
  color: var(--accent);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  background: var(--surface);
  padding: 0.28rem 0.6rem;
  font-size: 0.7rem;
  letter-spacing: 0.1em;
  text-transform: uppercase;
}
.back-link:hover { text-decoration: none; border-color: var(--border-strong); }
.banner {
  margin-bottom: 0.9rem;
  padding: 0.5rem 1rem;
  border-radius: var(--radius);
  text-align: center;
  font-family: var(--font-label);
  font-size: 1.05rem;
  letter-spacing: 0.14em;
  text-transform: uppercase;
}
.banner-fault { background: var(--danger); color: var(--banner-ink); }
.banner-live { background: var(--info-dim); color: var(--banner-ink); }
.banner-rejected {
  background: var(--warn-faint);
  border: 1px solid var(--warn);
  color: var(--warn);
  font-family: var(--font-sys);
  font-size: 0.78rem;
}
.detail-grid {
  display: grid;
  grid-template-columns: minmax(0, 1.3fr) minmax(280px, 0.8fr);
  gap: 0.9rem;
  margin-bottom: 0.9rem;
}
.command-block { border-top: 2px solid var(--accent); padding: 1rem; position: relative; overflow: hidden; }
.command-block > * { position: relative; z-index: 2; }
.measurement-overlay { position: relative; }
.measurement-overlay::before {
  content: "";
  position: absolute;
  inset: 0;
  background-image:
    linear-gradient(var(--text-faint) 1px, transparent 1px),
    linear-gradient(90deg, var(--text-faint) 1px, transparent 1px);
  background-size: 80px 80px;
  pointer-events: none;
  z-index: 1;
  opacity: var(--deco-grid);
}
.cmd-header {
  color: var(--accent);
  font-size: 0.7rem;
  letter-spacing: 0.08em;
  text-transform: uppercase;
  line-height: 1.8;
}
.cmd-header span { color: var(--text); }
.console-copy {
  max-width: 52rem;
  margin: 0.6rem 0 0;
  color: var(--text-dim);
  font-size: 0.76rem;
  line-height: 1.7;
}
.cmd-stamp {
  position: absolute;
  right: 1rem;
  top: 0.9rem;
  padding: 0.12em 0.35em;
  border: 3px solid currentColor;
  font-family: var(--font-stamp);
  font-size: clamp(1.9rem, 4.5vw, 3.2rem);
  letter-spacing: 0.08em;
  text-transform: uppercase;
  transform: rotate(var(--stamp-rotate));
}
.cmd-stamp.approved { color: var(--ok); }
.cmd-stamp.pending { color: var(--accent); }
.cmd-stamp.refused { color: var(--danger); }
.cmd-stamp.gated { color: var(--warn); font-size: clamp(1.5rem, 3.5vw, 2.4rem); }
.panel {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 0.9rem;
}
h2 {
  margin: 0 0 0.7rem;
  font-family: var(--font-label);
  font-size: 1rem;
  font-weight: 400;
  text-transform: uppercase;
  letter-spacing: 0.14em;
  color: var(--accent);
}
.metric {
  padding: 0.45rem 0;
  border-bottom: 1px solid var(--text-faint);
  display: flex;
  justify-content: space-between;
  gap: 1rem;
}
.metric:last-child { border-bottom: none; }
.metric span {
  color: var(--accent-dim);
  font-size: 0.66rem;
  text-transform: uppercase;
  letter-spacing: 0.1em;
}
.metric strong {
  color: var(--ok);
  font-size: 0.78rem;
  font-weight: 500;
  text-align: right;
  font-variant-numeric: tabular-nums;
}
.outcome-list { list-style: none; margin: 0; padding: 0; display: grid; gap: 0.4rem; }
.outcome-list li {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.55rem;
  padding: 0.45rem 0.6rem;
  background: var(--surface-raised);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  font-size: 0.75rem;
}
.outcome-note { color: var(--text-dim); font-size: 0.68rem; word-break: break-word; }
.layout {
  display: grid;
  grid-template-columns: minmax(280px, 0.8fr) minmax(0, 1.25fr);
  gap: 0.9rem;
}
.stack { display: grid; gap: 0.9rem; align-content: start; }
dl { display: grid; grid-template-columns: 130px 1fr; gap: 0.45rem 0.9rem; margin: 0; }
dt { color: var(--accent-dim); text-transform: uppercase; letter-spacing: 0.06em; font-size: 0.68rem; }
dd { margin: 0; color: var(--text); font-size: 0.75rem; }
.scope-list { list-style: none; margin: 0; padding: 0; display: grid; gap: 0.4rem; }
.scope-list li {
  padding: 0.5rem 0.6rem;
  background: var(--surface-raised);
  border: 1px solid var(--info-faint);
  border-radius: var(--radius);
  color: var(--text);
  font-size: 0.72rem;
  word-break: break-all;
}
.timeline { display: grid; gap: 0.8rem; }
.step-card {
  background: var(--surface);
  border: 1px solid var(--border);
  border-top: 2px solid var(--accent);
  border-radius: var(--radius);
  padding: 0.9rem;
}
.step-head {
  display: flex;
  align-items: start;
  justify-content: space-between;
  gap: 1rem;
  margin-bottom: 0.6rem;
}
.step-head h3 {
  margin: 0.3rem 0 0;
  font-family: var(--font-label);
  font-size: 1.15rem;
  font-weight: 400;
  letter-spacing: 0.08em;
  text-transform: uppercase;
  color: var(--accent);
}
.step-tags { display: flex; flex-wrap: wrap; gap: 0.4rem; }
.tag {
  display: inline-flex;
  padding: 0.15rem 0.45rem;
  border: 1px solid var(--info-dim);
  color: var(--info);
  border-radius: var(--radius);
  font-size: 0.64rem;
  text-transform: uppercase;
  letter-spacing: 0.08em;
}
.step-time {
  text-align: right;
  color: var(--text-dim);
  font-size: 0.66rem;
  text-transform: uppercase;
  letter-spacing: 0.08em;
}
.command {
  margin-top: 0.4rem;
  padding: 0.6rem 0.7rem;
  background: var(--accent-faint);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  overflow-x: auto;
  color: var(--text);
  font-size: 0.78rem;
}
.console {
  margin: 0.7rem 0 0;
  padding: 0.8rem;
  background: var(--console-bg);
  color: var(--console-text);
  border: 1px solid var(--console-border);
  border-radius: var(--radius);
  overflow: auto;
  max-height: 28rem;
  white-space: pre-wrap;
  word-break: break-word;
  line-height: 1.5;
  font-size: 0.84rem;
}
.console-raw .console { white-space: pre; word-break: normal; }
.note-line { color: var(--text-dim); font-size: 0.7rem; letter-spacing: 0.05em; }
.retry-dialog { width: min(32rem, calc(100% - 2rem)); color: var(--text); background: var(--surface); border: 1px solid var(--border-strong); border-radius: var(--radius); padding: 1.2rem; }
.retry-dialog::backdrop { background: rgba(0, 0, 0, 0.65); }
.retry-dialog p { line-height: 1.6; font-size: 0.8rem; }
.retry-dialog input { width: 100%; margin: 0.6rem 0; }
.retry-actions { display: flex; gap: 0.6rem; margin-top: 0.8rem; }
.retry-error { color: var(--danger); }
@media (max-width: 920px) {
  .detail-grid,
  .layout { grid-template-columns: 1fr; }
  .step-time { text-align: left; }
}
@media (max-width: 760px) {
  .shell { padding: 0.8rem 0.75rem 2rem; }
  .table-frame { display: none; }
  .mobile-job-list { display: grid; }
  .topbar-side { width: 100%; justify-content: space-between; }
}
@media (max-width: 680px) {
  dl { grid-template-columns: 1fr; }
  .step-head { flex-direction: column; }
}
@media (prefers-reduced-motion: reduce) {
  .crt-flicker,
  .pulse { animation: none !important; }
}
`

// uiScript is shared by both pages. It persists dashboard preferences to the
// browser-local zino_prefs cookie and reloads so the server re-renders from
// the new state. Filter and theme state never appears in URLs.
const uiScript = `
(function () {
  'use strict';
  var KEY = 'zino_prefs';
  var scrollKey = 'zino_scroll:' + location.pathname;
  try {
    var navigation = performance.getEntriesByType('navigation')[0];
    var savedScroll = sessionStorage.getItem(scrollKey);
    if (navigation && navigation.type === 'reload' && savedScroll !== null) {
      window.scrollTo(0, Number(savedScroll));
    }
    window.addEventListener('pagehide', function () {
      sessionStorage.setItem(scrollKey, String(window.scrollY));
    });
  } catch (e) { /* Storage may be disabled; controls still work. */ }

  function readParams() {
    var match = document.cookie.match(/(?:^|;\s*)zino_prefs=([^;]*)/);
    var stored = match ? match[1] : '';
    var params = {};
    stored.split('|').forEach(function (part) {
      var eq = part.indexOf('=');
      if (eq <= 0) return;
      var key = part.slice(0, eq);
      var value = part.slice(eq + 1);
      try { params[key] = decodeURIComponent(value); } catch (e) { /* drop malformed */ }
    });
    return params;
  }

  function save(patch, resetPage) {
    var params = readParams();
    Object.keys(patch).forEach(function (key) {
      if (patch[key] === '') { delete params[key]; } else { params[key] = patch[key]; }
    });
    if (resetPage) { delete params.page; }
    var encoded = Object.keys(params)
      .filter(function (key) { return params[key] !== ''; })
      .map(function (key) { return key + '=' + encodeURIComponent(params[key]); })
      .join('|');
    document.cookie = KEY + '=' + encoded + '; path=/; max-age=31536000; samesite=lax';
    location.reload();
  }

  Array.prototype.forEach.call(document.querySelectorAll('[data-pref]'), function (el) {
    el.addEventListener('change', function () {
      var patch = {};
      patch[el.getAttribute('data-pref')] = el.value;
      save(patch, el.getAttribute('data-reset-page') === '1');
    });
  });

  Array.prototype.forEach.call(document.querySelectorAll('[data-status]'), function (el) {
    el.addEventListener('click', function () {
      var wanted = el.getAttribute('data-status');
      var current = readParams().status || '';
      save({ status: current === wanted ? '' : wanted }, true);
    });
  });

  Array.prototype.forEach.call(document.querySelectorAll('[data-pref-toggle]'), function (el) {
    el.addEventListener('click', function () {
      var key = el.getAttribute('data-pref-toggle');
      var turnOn = el.getAttribute('aria-pressed') !== 'true';
      var patch = {};
      patch[key] = turnOn ? '1' : '0';
      save(patch, false);
    });
  });

  Array.prototype.forEach.call(document.querySelectorAll('[data-page]'), function (el) {
    el.addEventListener('click', function () {
      save({ page: el.getAttribute('data-page') }, false);
    });
  });

  var reset = document.querySelector('[data-reset-prefs]');
  if (reset) {
    reset.addEventListener('click', function () {
      save({ repo: '', ref: '', status: '', gating: '', page: '' }, true);
    });
  }

  var retryButton = document.querySelector('[data-retry-job]');
  if (retryButton) {
    var dialog = document.getElementById('retry-dialog');
    var form = document.getElementById('retry-form');
    var token = document.getElementById('retry-token');
    var error = document.getElementById('retry-error');
    var submit = document.getElementById('retry-submit');
    var retryPending = false;
    retryButton.addEventListener('click', function () { error.textContent = ''; dialog.showModal(); });
    document.getElementById('retry-cancel').addEventListener('click', function () { dialog.close(); });
    dialog.addEventListener('close', function () { token.value = ''; });
    form.addEventListener('submit', async function (event) {
      event.preventDefault();
      if (retryPending) return;
      retryPending = true;
      submit.disabled = true;
      error.textContent = '';
      var headers = {};
      var prefix = retryButton.getAttribute('data-retry-prefix');
      headers[retryButton.getAttribute('data-retry-header')] = (prefix ? prefix + ' ' : '') + token.value;
      token.value = '';
      try {
        var response = await fetch('/api/jobs/' + encodeURIComponent(retryButton.getAttribute('data-retry-job')) + '/retry', {method: 'POST', headers: headers});
        if (!response.ok) { throw new Error(await response.text()); }
        var job = await response.json();
        location.assign('/jobs/' + encodeURIComponent(job.id));
      } catch (err) {
        error.textContent = err.message || 'Retry could not be queued.';
      } finally {
        retryPending = false;
        submit.disabled = false;
      }
    });
  }
})();
`

const indexTemplate = `<!doctype html>
<html lang="en" data-theme="{{.Prefs.Theme}}">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  {{if gt (len .Active) 0}}<meta http-equiv="refresh" content="10">{{end}}
  <title>Zino CI Jobs</title>
  <style>{{uiStyle}}</style>
</head>
<body class="crt-overlay crt-vignette crt-flicker">
  <main class="shell">
    <header class="topbar">
      <h1 class="brand">zino-ci <strong>run monitor</strong></h1>
      <div class="topbar-metrics">
        {{if .Active}}<a class="pill pill-live" href="#active-runs"><span class="pulse" aria-hidden="true"></span><b>{{len .Active}}</b> active</a>
        {{else}}<span class="pill pill-quiet">all quiet</span>{{end}}
        {{if .Latest}}<a class="pill pill-outcome status-{{.Latest.Status}}" href="/jobs/{{.Latest.ID}}">last deploy {{.Latest.Status}} · {{.Latest.Repo}}/{{.Latest.Ref}} · {{relativeTime .Latest.CreatedAt}}</a>
        {{else}}<span class="pill pill-quiet">no deployments recorded</span>{{end}}
      </div>
      <div class="topbar-side">
        <div class="poll"{{if .Poll.Enabled}} id="poll-nav" data-next="{{if .Poll.NextPollAt}}{{.Poll.NextPollAt.UTC.Format "2006-01-02T15:04:05Z07:00"}}{{end}}"{{end}}>github poll{{if .Poll.Enabled}} in <strong id="poll-countdown">…</strong>{{else}} <strong>off</strong>{{end}}</div>
        <label class="field-label">theme
          <select class="control" data-pref="theme" aria-label="Color theme">
            <option value="neostyle"{{if eq .Prefs.Theme "neostyle"}} selected{{end}}>Neostyle</option>
            <option value="candy"{{if eq .Prefs.Theme "candy"}} selected{{end}}>Candy Dark</option>
            <option value="barbie"{{if eq .Prefs.Theme "barbie"}} selected{{end}}>Barbie Pink</option>
          </select>
        </label>
        <span class="note-line">generated {{formatTime .GeneratedAt}}</span>
      </div>
    </header>

    <section class="chip-row" role="group" aria-label="Filter runs by status">
      <span class="chip-label">status</span>
      <button type="button" class="chip{{if eq .Prefs.Status ""}} is-on{{end}}" data-status="" aria-pressed="{{if eq .Prefs.Status ""}}true{{else}}false{{end}}">all <b>{{.Counts.All}}</b></button>
      <button type="button" class="chip{{if eq .Prefs.Status "planned"}} is-on{{end}}" data-status="planned" aria-pressed="{{if eq .Prefs.Status "planned"}}true{{else}}false{{end}}">planned <b>{{index .Counts.ByStatus "planned"}}</b></button>
      <button type="button" class="chip{{if eq .Prefs.Status "running"}} is-on{{end}}" data-status="running" aria-pressed="{{if eq .Prefs.Status "running"}}true{{else}}false{{end}}">running <b>{{index .Counts.ByStatus "running"}}</b></button>
      <button type="button" class="chip{{if eq .Prefs.Status "succeeded"}} is-on{{end}}" data-status="succeeded" aria-pressed="{{if eq .Prefs.Status "succeeded"}}true{{else}}false{{end}}">succeeded <b>{{index .Counts.ByStatus "succeeded"}}</b></button>
      <button type="button" class="chip{{if eq .Prefs.Status "failed"}} is-on{{end}}" data-status="failed" aria-pressed="{{if eq .Prefs.Status "failed"}}true{{else}}false{{end}}">failed <b>{{index .Counts.ByStatus "failed"}}</b></button>
      <button type="button" class="chip{{if eq .Prefs.Status "no-op"}} is-on{{end}}" data-status="no-op" aria-pressed="{{if eq .Prefs.Status "no-op"}}true{{else}}false{{end}}">no-op <b>{{index .Counts.ByStatus "no-op"}}</b></button>
      <button type="button" class="chip{{if eq .Prefs.Status "rejected"}} is-on{{end}}" data-status="rejected" aria-pressed="{{if eq .Prefs.Status "rejected"}}true{{else}}false{{end}}">rejected <b>{{index .Counts.ByStatus "rejected"}}</b></button>
    </section>

    <section class="filter-row" aria-label="Filter history">
      <label class="field-label">repo
        <select class="control" data-pref="repo" data-reset-page="1">
          <option value=""{{if eq .Prefs.Repo ""}} selected{{end}}>all repos</option>
          {{range .Counts.Repos}}<option value="{{.}}"{{if eq . $.Prefs.Repo}} selected{{end}}>{{.}}</option>{{end}}
        </select>
      </label>
      <label class="field-label">branch
        <input class="control" type="search" data-pref="ref" data-reset-page="1" value="{{.Prefs.Ref}}" placeholder="ref contains…" aria-label="Filter by branch or ref substring">
      </label>
      <button type="button" class="chip" data-reset-prefs>reset filters</button>
    </section>

    {{if .Active}}
    <section class="active-band" id="active-runs">
      <div class="section-head">
        <h2>active runs</h2>
        <p>auto-refresh every 10s while runs are live</p>
      </div>
      <div class="active-grid">
        {{range .Active}}
        <article class="card active-card">
          <div class="card-top">
            <span class="status status-{{.Status}}">{{.Status}}</span>
            <code><a href="/jobs/{{.ID}}">{{.ID}}</a></code>
          </div>
          <h3><a href="/jobs/{{.ID}}">{{.Repo}} / {{.Ref}}</a></h3>
          {{if .Message}}<p class="card-note">{{.Message}}</p>{{end}}
          <div class="card-meta">
            <span>targets {{len .Targets}}</span>
            <span>queued {{relativeTime .CreatedAt}}</span>
          </div>
        </article>
        {{end}}
      </div>
    </section>
    {{end}}

    <section class="history-band">
      <div class="section-head">
        <h2>run history</h2>
        <p>newest first · {{.Counts.All}} runs in scope</p>
      </div>
      <div class="history-meta">
        <span class="page-info">showing {{.Page.From}}–{{.Page.To}} of {{.Page.Total}}</span>
        <div class="page-nav">
          <button type="button" class="chip" data-page="{{minus .Page.Number 1}}"{{if le .Page.Number 1}} disabled{{end}}>← newer</button>
          <button type="button" class="chip" data-page="{{plus .Page.Number 1}}"{{if ge .Page.To .Page.Total}} disabled{{end}}>older →</button>
        </div>
      </div>
      {{if and (gt .Counts.HiddenGating 0) (or (eq .Prefs.Status "") (eq .Prefs.Status "rejected"))}}
      <div class="gating-note">
        <span>⊘ {{.Counts.HiddenGating}} expected branch-gated pushes {{if eq .Prefs.Status "rejected"}}included{{else if .Prefs.ShowGating}}shown{{else}}hidden{{end}}</span>
        {{if ne .Prefs.Status "rejected"}}
        <button type="button" class="chip" data-pref-toggle="gating" aria-pressed="{{if .Prefs.ShowGating}}true{{else}}false{{end}}">{{if .Prefs.ShowGating}}hide expected gating{{else}}show expected gating{{end}}</button>
        {{end}}
      </div>
      {{end}}
      {{if .Jobs}}
      <div class="table-frame">
        <table class="nerv-table">
          <thead>
            <tr>
              <th style="width: 15%;">job</th>
              <th style="width: 11%;">repo</th>
              <th style="width: 10%;">ref</th>
              <th style="width: 11%;">status</th>
              <th style="width: 8%;">targets</th>
              <th style="width: 12%;">created</th>
              <th>message</th>
            </tr>
          </thead>
          <tbody>
            {{range .Jobs}}
            <tr{{if eq .Status "failed"}} class="alert"{{end}}>
              <td class="label"><a href="/jobs/{{.ID}}"><code>{{.ID}}</code></a></td>
              <td>{{.Repo}}</td>
              <td><code>{{.Ref}}</code></td>
              <td><span class="status status-{{.Status}}">{{.Status}}</span></td>
              <td>{{len .Targets}}</td>
              <td>{{relativeTime .CreatedAt}}</td>
              <td class="msg">{{if .Message}}{{.Message}}{{else}}–{{end}}</td>
            </tr>
            {{end}}
          </tbody>
        </table>
      </div>

      <div class="mobile-job-list">
        {{range .Jobs}}
        <article class="card mobile-job">
          <div class="card-top">
            <span class="status status-{{.Status}}">{{.Status}}</span>
            <code><a href="/jobs/{{.ID}}">{{.ID}}</a></code>
          </div>
          <h3><a href="/jobs/{{.ID}}">{{.Repo}} / {{.Ref}}</a></h3>
          <div class="card-meta">
            <span>targets {{len .Targets}}</span>
            <span>{{relativeTime .CreatedAt}}</span>
            {{if .After}}<span>commit {{shortCommit .After}}</span>{{end}}
          </div>
          {{if .Message}}<p class="card-note">{{.Message}}</p>{{end}}
        </article>
        {{end}}
      </div>
      {{else}}
      <div class="empty">{{if gt .Counts.All 0}}No runs match the current filters.{{else}}No jobs have been recorded yet. Send a webhook to start building the run history.{{end}}</div>
      {{end}}
    </section>
  </main>
  <script>{{uiScript}}</script>
  <script>
    (function () {
      var el = document.getElementById('poll-countdown');
      if (!el) return;
      var nav = document.getElementById('poll-nav');
      var next = nav && nav.dataset.next ? Date.parse(nav.dataset.next) : NaN;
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
<html lang="en" data-theme="{{.Prefs.Theme}}">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  {{if or (eq .Job.Status "planned") (eq .Job.Status "running")}}<meta http-equiv="refresh" content="5">{{end}}
  <title>Job {{.Job.ID}}</title>
  <style>{{uiStyle}}</style>
</head>
<body class="crt-overlay crt-vignette crt-flicker{{if not .Prefs.WrapOutput}} console-raw{{end}}">
  <main class="shell">
    <header class="topbar">
      <div class="brand"><a class="back-link" href="/">← jobs</a> <strong>execution record</strong></div>
      <div class="topbar-metrics">
        <span class="pill pill-outcome status-{{.Job.Status}}">{{.Job.Status}}</span>
        {{if .TraceID}}<code class="note-line">trace {{.TraceID}}</code>{{end}}
      </div>
      <div class="topbar-side">
        <label class="field-label">theme
          <select class="control" data-pref="theme" aria-label="Color theme">
            <option value="neostyle"{{if eq .Prefs.Theme "neostyle"}} selected{{end}}>Neostyle</option>
            <option value="candy"{{if eq .Prefs.Theme "candy"}} selected{{end}}>Candy Dark</option>
            <option value="barbie"{{if eq .Prefs.Theme "barbie"}} selected{{end}}>Barbie Pink</option>
          </select>
        </label>
        <button type="button" class="chip" data-pref-toggle="wrap" aria-pressed="{{if .Prefs.WrapOutput}}true{{else}}false{{end}}">wrap output: {{if .Prefs.WrapOutput}}on{{else}}off{{end}}</button>
      </div>
    </header>

    {{if eq .Job.Status "failed"}}
    <div class="banner banner-fault">deployment fault</div>
    {{else if eq .Job.Status "rejected"}}
    <div class="banner banner-rejected">webhook rejected · no deployment attempted</div>
    {{else if or (eq .Job.Status "planned") (eq .Job.Status "running")}}
    <div class="banner banner-live">execution active</div>
    {{end}}

    {{if .Job.RetrySource}}<p class="note-line">Retry of <a class="wire" href="/jobs/{{.Job.RetrySource}}">{{.Job.RetrySource}}</a></p>{{end}}
    {{if .CanRetry}}
    <p><button type="button" class="chip" data-retry-job="{{.Job.ID}}" data-retry-header="{{.RetryHeader}}" data-retry-prefix="{{.RetryPrefix}}">↻ retry deployment</button></p>
    <dialog id="retry-dialog" class="retry-dialog" aria-labelledby="retry-title">
      <form id="retry-form">
        <h2 id="retry-title">Retry deployment</h2>
        <p>Run all original targets again with the current configuration. The original run and logs will be kept.</p>
        <p>{{if .Job.After}}Synced checkouts will use recorded commit <code>{{shortCommit .Job.After}}</code>.{{else}}No commit was recorded; synced checkouts will use the current branch.{{end}} Checkouts configured without Git sync use their existing contents.</p>
        <label class="field-label" for="retry-token">Deployment token</label>
        <input id="retry-token" class="control" type="password" required autocomplete="off">
        <p class="note-line">Use the webhook token. It is used for this request and is not saved.</p>
        <p id="retry-error" class="retry-error" role="alert"></p>
        <div class="retry-actions"><button id="retry-submit" class="chip" type="submit">Retry deployment</button><button id="retry-cancel" class="chip" type="button">Cancel</button></div>
      </form>
    </dialog>
    {{end}}

    <section class="detail-grid">
      <article class="card command-block measurement-overlay">
        <div class="cmd-header">
          repo: <span>{{.Job.Repo}}</span><br>
          ref: <span>{{.Job.Ref}}</span><br>
          trigger: <span>{{.Job.Trigger}}</span><br>
          job id: <span>{{.Job.ID}}</span><br>
          {{if .TraceID}}trace id: <span>{{.TraceID}}</span>{{end}}
        </div>
        <p class="console-copy">{{if .Job.Message}}{{.Job.Message}}{{else}}No message recorded for this job.{{end}}</p>
        {{if eq .Job.Status "failed"}}
        <div class="cmd-stamp refused">fail</div>
        {{else if eq .Job.Status "rejected"}}
        <div class="cmd-stamp gated">rejected</div>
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
        <div class="metric"><span>Steps ok / failed</span><strong>{{.SucceededSteps}} / {{.FailedSteps}}</strong></div>
      </aside>
    </section>

    {{if .Job.Targets}}
    <section class="panel outcomes-band">
      <div class="section-head">
        <h2>target outcomes</h2>
        <p>deployment execution per target · not live service health</p>
      </div>
      {{if .OutcomesKnown}}
      <ul class="outcome-list">
        {{range .Outcomes}}
        <li><span class="status status-{{.Status}}">{{.Status}}</span> <code>{{.Target}}</code>{{if .Note}} <span class="outcome-note">{{.Note}}</span>{{end}}</li>
        {{end}}
      </ul>
      {{else}}
      <p class="note-line">Per-target outcomes were not recorded for this job; the execution timeline below is authoritative.</p>
      {{end}}
    </section>
    {{end}}

    <section class="layout">
      <div class="stack">
        <article class="panel">
          <h2>scope matrix</h2>
          <dl>
            <dt>Repo</dt><dd>{{.Job.Repo}}</dd>
            <dt>Ref</dt><dd><code>{{.Job.Ref}}</code></dd>
            <dt>Rollout Groups</dt><dd>{{if .Job.RolloutGroups}}{{join .Job.RolloutGroups ", "}}{{else}}None{{end}}</dd>
            <dt>Checkouts</dt><dd>{{if .Job.Checkouts}}{{join .Job.Checkouts ", "}}{{else}}None{{end}}</dd>
            <dt>Changed Paths</dt><dd>{{len .Job.ChangedPaths}}</dd>
          </dl>
        </article>

        <article class="panel">
          <h2>changed paths</h2>
          <ul class="scope-list">
            {{range .Job.ChangedPaths}}
            <li><code>{{.}}</code></li>
            {{else}}
            <li>No changed paths recorded.</li>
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
                    {{if .Scope}}<span class="tag">{{.Scope}}</span>{{end}}
                    <span class="status status-{{.Status}}">{{.Status}}</span>
                  </div>
                  <h3>{{.Name}}</h3>
                </div>
                <div class="step-time">
                  <div>{{formatTime .StartedAt}}</div>
                  <div>{{elapsed .StartedAt .FinishedAt}}</div>
                </div>
              </div>
              {{if .Command}}<div class="command"><code>{{.Command}}</code></div>{{end}}
              {{if .Output}}<pre class="console">{{.Output}}</pre>{{end}}
            </article>
            {{end}}
          </div>
          {{else}}
          <p class="note-line">No steps recorded yet. If this job is still queued or running, refresh in a few seconds.</p>
          {{end}}
        </article>
      </div>
    </section>
  </main>
  <script>{{uiScript}}</script>
</body>
</html>`
