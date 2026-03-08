package api

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"time"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/planner"
)

type Server struct {
	cfg          *config.Config
	webhookToken string
	jobStore     *jobs.Store
	executor     executor
	mux          *http.ServeMux
	indexTmpl    *template.Template
	detailTmpl   *template.Template
}

type executor interface {
	Start(jobID string, plan planner.Plan)
}

type indexView struct {
	GeneratedAt time.Time
	Stats       dashboardStats
	Jobs        []jobs.Job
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
	Job jobs.Job
}

func NewServer(cfg *config.Config, webhookToken string, jobStore *jobs.Store, exec executor) *Server {
	s := &Server{
		cfg:          cfg,
		webhookToken: webhookToken,
		jobStore:     jobStore,
		executor:     exec,
		mux:          http.NewServeMux(),
		indexTmpl:    template.Must(template.New("index").Parse(indexTemplate)),
		detailTmpl:   template.Must(template.New("detail").Parse(detailTemplate)),
	}

	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /", s.handleIndex)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /jobs/{id}", s.handleJobDetail)
	s.mux.HandleFunc("GET /api/jobs", s.handleJobsAPI)
	s.mux.HandleFunc("GET /api/jobs/{id}", s.handleJobAPI)
	s.mux.HandleFunc("POST /webhooks/gitea", s.handleGiteaWebhook)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	jobsList := s.jobStore.List()
	view := indexView{
		GeneratedAt: time.Now().UTC(),
		Stats:       buildStats(jobsList),
		Jobs:        jobsList,
	}

	if err := s.indexTmpl.Execute(w, view); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleJobsAPI(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.jobStore.List())
}

func (s *Server) handleJobDetail(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	job, ok := s.jobStore.Get(jobID)
	if !ok {
		http.NotFound(w, r)
		return
	}

	if err := s.detailTmpl.Execute(w, detailView{Job: job}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleJobAPI(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	job, ok := s.jobStore.Get(jobID)
	if !ok {
		http.NotFound(w, r)
		return
	}

	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleGiteaWebhook(w http.ResponseWriter, r *http.Request) {
	if got := r.Header.Get(s.cfg.Auth.WebhookHeader); got == "" {
		http.Error(w, "missing webhook token header", http.StatusUnauthorized)
		return
	} else if !s.cfg.WebhookTokenMatches(got, s.webhookToken) {
		http.Error(w, "invalid webhook token", http.StatusUnauthorized)
		return
	}

	var payload planner.GiteaPushPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, fmt.Sprintf("decode payload: %v", err), http.StatusBadRequest)
		return
	}

	plan, err := planner.PlanGiteaPush(s.cfg, payload)
	if err != nil {
		rejectedJob, storeErr := s.jobStore.Create(jobs.Job{
			Trigger:      "gitea-push",
			Repo:         payload.Repository.Name,
			Ref:          planner.NormalizeRef(payload.Ref),
			Before:       payload.Before,
			After:        payload.After,
			Status:       jobs.StatusRejected,
			Message:      err.Error(),
			ChangedPaths: planner.ChangedPaths(payload),
		})
		if storeErr != nil {
			http.Error(w, fmt.Sprintf("store rejected job: %v", storeErr), http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusBadRequest, rejectedJob)
		return
	}

	jobStatus := jobs.StatusPlanned
	if len(plan.Targets) == 0 {
		jobStatus = jobs.StatusNoOp
	}

	job, err := s.jobStore.Create(jobs.Job{
		Trigger:       "gitea-push",
		Repo:          plan.RepoName,
		Ref:           plan.Ref,
		Before:        payload.Before,
		After:         payload.After,
		Status:        jobStatus,
		Message:       plan.Message,
		ChangedPaths:  plan.ChangedPaths,
		Targets:       plan.Targets,
		Checkouts:     plan.Checkouts,
		RolloutGroups: plan.RolloutGroups,
	})
	if err != nil {
		http.Error(w, fmt.Sprintf("store job: %v", err), http.StatusInternalServerError)
		return
	}

	if s.executor != nil && jobStatus == jobs.StatusPlanned {
		s.executor.Start(job.ID, plan)
	}

	writeJSON(w, http.StatusAccepted, job)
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
  <title>Zino CI Jobs</title>
  <style>
    :root {
      --bg: #f4efe4;
      --panel: #fffdf7;
      --ink: #1a1c18;
      --muted: #68655e;
      --line: #d9d0c0;
      --accent: #0f766e;
      --planned: #0f766e;
      --running: #155eef;
      --succeeded: #067647;
      --failed: #b42318;
      --noop: #9a6700;
      --rejected: #b42318;
    }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      font-family: "Iowan Old Style", "Palatino Linotype", serif;
      background:
        radial-gradient(circle at top left, rgba(15,118,110,0.14), transparent 28rem),
        linear-gradient(180deg, #fbf7ee 0%, var(--bg) 100%);
      color: var(--ink);
    }
    main {
      max-width: 1100px;
      margin: 0 auto;
      padding: 2rem 1.25rem 3rem;
    }
    .hero {
      display: grid;
      gap: 1rem;
      margin-bottom: 1.5rem;
    }
    h1 {
      margin: 0;
      font-size: clamp(2rem, 3vw, 3.25rem);
      line-height: 0.95;
      letter-spacing: -0.04em;
    }
    .sub {
      margin: 0;
      color: var(--muted);
      max-width: 48rem;
      font-size: 1rem;
    }
    .cards {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
      gap: 0.75rem;
      margin-bottom: 1.5rem;
    }
    .card {
      background: var(--panel);
      border: 1px solid var(--line);
      border-radius: 18px;
      padding: 1rem;
      box-shadow: 0 10px 24px rgba(26,28,24,0.05);
    }
    .card h2 {
      margin: 0 0 0.25rem;
      font-size: 0.85rem;
      text-transform: uppercase;
      letter-spacing: 0.08em;
      color: var(--muted);
    }
    .card strong {
      font-size: 2rem;
      line-height: 1;
    }
    .panel {
      background: var(--panel);
      border: 1px solid var(--line);
      border-radius: 22px;
      overflow: hidden;
      box-shadow: 0 18px 40px rgba(26,28,24,0.08);
    }
    table {
      width: 100%;
      border-collapse: collapse;
    }
    th, td {
      padding: 0.95rem 1rem;
      border-bottom: 1px solid var(--line);
      vertical-align: top;
      text-align: left;
    }
    th {
      font-size: 0.82rem;
      text-transform: uppercase;
      letter-spacing: 0.08em;
      color: var(--muted);
    }
    tbody tr:hover {
      background: rgba(15,118,110,0.05);
    }
    .status {
      display: inline-block;
      border-radius: 999px;
      padding: 0.2rem 0.6rem;
      font-size: 0.8rem;
      font-weight: 700;
      text-transform: lowercase;
      background: rgba(26,28,24,0.08);
    }
    .status-planned { color: var(--planned); background: rgba(15,118,110,0.12); }
    .status-running { color: var(--running); background: rgba(21,94,239,0.12); }
    .status-succeeded { color: var(--succeeded); background: rgba(6,118,71,0.12); }
    .status-failed { color: var(--failed); background: rgba(180,35,24,0.12); }
    .status-no-op { color: var(--noop); background: rgba(154,103,0,0.13); }
    .status-rejected { color: var(--rejected); background: rgba(180,35,24,0.12); }
    code {
      font-family: "SFMono-Regular", "Consolas", monospace;
      font-size: 0.92em;
    }
    a {
      color: inherit;
    }
    .empty {
      padding: 2rem 1rem;
      color: var(--muted);
    }
    @media (max-width: 780px) {
      table, thead, tbody, tr, th, td { display: block; }
      thead { display: none; }
      td {
        border-bottom: none;
        padding: 0.55rem 1rem;
      }
      tbody tr {
        border-bottom: 1px solid var(--line);
        padding: 0.5rem 0;
      }
      td::before {
        display: block;
        font-size: 0.72rem;
        text-transform: uppercase;
        letter-spacing: 0.08em;
        color: var(--muted);
        margin-bottom: 0.15rem;
      }
      td:nth-child(1)::before { content: "Job"; }
      td:nth-child(2)::before { content: "Repo"; }
      td:nth-child(3)::before { content: "Ref"; }
      td:nth-child(4)::before { content: "Status"; }
      td:nth-child(5)::before { content: "Targets"; }
      td:nth-child(6)::before { content: "Created"; }
    }
  </style>
</head>
<body>
  <main>
    <section class="hero">
      <h1>Zino CI Run History</h1>
      <p class="sub">Webhook jobs are planned and recorded here. This slice shows current and past runs, affected targets, and whether a webhook resolved to a real rollout or a no-op.</p>
    </section>

    <section class="cards">
      <article class="card"><h2>Total Jobs</h2><strong>{{.Stats.Total}}</strong></article>
      <article class="card"><h2>Planned</h2><strong>{{.Stats.Planned}}</strong></article>
      <article class="card"><h2>Running</h2><strong>{{.Stats.Running}}</strong></article>
      <article class="card"><h2>Succeeded</h2><strong>{{.Stats.Succeeded}}</strong></article>
      <article class="card"><h2>Failed</h2><strong>{{.Stats.Failed}}</strong></article>
      <article class="card"><h2>No-op</h2><strong>{{.Stats.NoOp}}</strong></article>
      <article class="card"><h2>Rejected</h2><strong>{{.Stats.Rejected}}</strong></article>
    </section>

    <section class="panel">
      {{if .Jobs}}
      <table>
        <thead>
          <tr>
            <th>Job</th>
            <th>Repo</th>
            <th>Ref</th>
            <th>Status</th>
            <th>Targets</th>
            <th>Created</th>
          </tr>
        </thead>
        <tbody>
          {{range .Jobs}}
          <tr>
            <td><a href="/jobs/{{.ID}}"><code>{{.ID}}</code></a></td>
            <td>{{.Repo}}</td>
            <td><code>{{.Ref}}</code></td>
            <td><span class="status status-{{.Status}}">{{.Status}}</span></td>
            <td>{{len .Targets}}</td>
            <td>{{.CreatedAt.Format "2006-01-02 15:04:05 MST"}}</td>
          </tr>
          {{end}}
        </tbody>
      </table>
      {{else}}
      <div class="empty">No jobs have been recorded yet. Send a webhook to start building the job history.</div>
      {{end}}
    </section>
  </main>
</body>
</html>`

const detailTemplate = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Job {{.Job.ID}}</title>
  <style>
    :root {
      --bg: #f5f1e8;
      --panel: #fffdf8;
      --ink: #191b17;
      --muted: #6d685f;
      --line: #d8cfbf;
    }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      font-family: "Iowan Old Style", "Palatino Linotype", serif;
      background: linear-gradient(180deg, #faf7f0 0%, var(--bg) 100%);
      color: var(--ink);
    }
    main {
      max-width: 900px;
      margin: 0 auto;
      padding: 2rem 1.25rem 3rem;
    }
    a { color: inherit; }
    .panel {
      background: var(--panel);
      border: 1px solid var(--line);
      border-radius: 22px;
      padding: 1.25rem;
      box-shadow: 0 18px 40px rgba(25,27,23,0.08);
    }
    h1 { margin: 0 0 0.5rem; font-size: 2rem; }
    h2 { margin-top: 1.5rem; font-size: 1rem; text-transform: uppercase; letter-spacing: 0.08em; color: var(--muted); }
    dl {
      display: grid;
      grid-template-columns: 180px 1fr;
      gap: 0.5rem 1rem;
      margin: 0;
    }
    dt { color: var(--muted); }
    dd { margin: 0; }
    ul {
      margin: 0.5rem 0 0;
      padding-left: 1.25rem;
    }
    code {
      font-family: "SFMono-Regular", "Consolas", monospace;
      font-size: 0.92em;
    }
    @media (max-width: 720px) {
      dl { grid-template-columns: 1fr; }
    }
  </style>
</head>
<body>
  <main>
    <p><a href="/">Back to jobs</a></p>
    <section class="panel">
      <h1>Job <code>{{.Job.ID}}</code></h1>
      <dl>
        <dt>Status</dt><dd>{{.Job.Status}}</dd>
        <dt>Trigger</dt><dd>{{.Job.Trigger}}</dd>
        <dt>Repo</dt><dd>{{.Job.Repo}}</dd>
        <dt>Ref</dt><dd><code>{{.Job.Ref}}</code></dd>
        <dt>Created</dt><dd>{{.Job.CreatedAt.Format "2006-01-02 15:04:05 MST"}}</dd>
        <dt>Started</dt><dd>{{if .Job.ExecutionStartedAt.IsZero}}Not started{{else}}{{.Job.ExecutionStartedAt.Format "2006-01-02 15:04:05 MST"}}{{end}}</dd>
        <dt>Finished</dt><dd>{{if .Job.ExecutionEndedAt.IsZero}}Not finished{{else}}{{.Job.ExecutionEndedAt.Format "2006-01-02 15:04:05 MST"}}{{end}}</dd>
        <dt>Message</dt><dd>{{.Job.Message}}</dd>
      </dl>

      <h2>Targets</h2>
      <ul>{{range .Job.Targets}}<li><code>{{.}}</code></li>{{else}}<li>None</li>{{end}}</ul>

      <h2>Checkouts</h2>
      <ul>{{range .Job.Checkouts}}<li><code>{{.}}</code></li>{{else}}<li>None</li>{{end}}</ul>

      <h2>Rollout Groups</h2>
      <ul>{{range .Job.RolloutGroups}}<li><code>{{.}}</code></li>{{else}}<li>None</li>{{end}}</ul>

      <h2>Changed Paths</h2>
      <ul>{{range .Job.ChangedPaths}}<li><code>{{.}}</code></li>{{else}}<li>None</li>{{end}}</ul>

      <h2>Steps</h2>
      <ul>
        {{range .Job.Steps}}
        <li>
          <strong>{{.Name}}</strong> on <code>{{.Scope}}</code> ({{.Status}})
          <div><code>{{.Command}}</code></div>
          {{if .Output}}<pre style="white-space: pre-wrap; background: #f6f1e7; padding: 0.75rem; border-radius: 12px; overflow-x: auto;">{{.Output}}</pre>{{end}}
        </li>
        {{else}}
        <li>No steps recorded</li>
        {{end}}
      </ul>
    </section>
  </main>
</body>
</html>`
