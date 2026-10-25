// Package poller detects GitHub branch movement for repos that cannot deliver
// webhooks to zino-ci and feeds it through the same planner and executor as a
// Gitea push.
//
// The durable cursor for each repo/ref is the newest non-rejected job in the
// job store, excluding manual retries. A poll never advances anything in memory
// until the resulting job has been persisted, so a restart (including a
// self-deploy) resumes from the store without replaying work.
package poller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/logger"
	"zino-ci/internal/planner"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const (
	// Trigger is recorded on every job the poller creates.
	Trigger = "github-poll"

	defaultAPIBase  = "https://api.github.com"
	defaultInterval = 60 * time.Second
	requestTimeout  = 15 * time.Second
	maxResponseBody = 8 << 20

	// GitHub's compare API truncates the file list at 300 entries. A list of
	// that size may be incomplete, so the poller refuses to plan from it.
	compareFileCap = 300

	baselineMessage = "github poll baseline established; no deployment"
)

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Executor starts a persisted planned job. deploy.Engine satisfies it.
type Executor interface {
	Start(ctx context.Context, jobID string, plan planner.Plan)
}

// Poller polls configured GitHub branches and plans deployments for new heads.
type Poller struct {
	runtime  *config.Runtime
	store    jobs.Store
	executor Executor
	client   *http.Client
	apiBase  string

	// etags caches conditional-request state for branch lookups. It is only
	// written after a head has been durably recorded, and is discarded whenever
	// the runtime snapshot changes.
	etags       map[etagKey]etagEntry
	etagsLoaded time.Time

	// mu guards the schedule snapshot read by Status for the UI countdown.
	mu         sync.Mutex
	lastPollAt time.Time
	nextPollAt time.Time
}

// Status is a point-in-time snapshot of the poll loop schedule. It is safe to
// call from any goroutine and is served unauthenticated like the other read
// APIs.
type Status struct {
	Enabled         bool       `json:"enabled"`
	IntervalSeconds int        `json:"interval_seconds"`
	LastPollAt      *time.Time `json:"last_poll_at,omitempty"`
	NextPollAt      *time.Time `json:"next_poll_at,omitempty"`
}

// Status reports whether polling is enabled, its configured interval, and the
// last/next poll times recorded by Run. NextPollAt is nil while polling is
// disabled.
func (p *Poller) Status() Status {
	st := Status{IntervalSeconds: int(p.interval().Seconds())}
	if cfg := p.runtime.Snapshot().Config; cfg != nil {
		st.Enabled = cfg.GitHubPoller.Enabled
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.lastPollAt.IsZero() {
		last := p.lastPollAt.UTC()
		st.LastPollAt = &last
	}
	if st.Enabled && !p.nextPollAt.IsZero() {
		next := p.nextPollAt.UTC()
		st.NextPollAt = &next
	}
	return st
}

type etagKey struct {
	repoKey string
	owner   string
	name    string
	ref     string
	token   string // sha256 fingerprint, never the token itself
}

type etagEntry struct {
	etag string
	sha  string
}

// New builds a poller. A nil client gets a default with a bounded timeout.
func New(runtime *config.Runtime, store jobs.Store, executor Executor, client *http.Client) *Poller {
	if client == nil {
		// otelhttp gives outbound GitHub/Gitea polls client spans and trace
		// propagation, mirroring deploy.Engine's HTTP client.
		client = &http.Client{
			Timeout:   requestTimeout,
			Transport: otelhttp.NewTransport(http.DefaultTransport),
		}
	}
	return &Poller{
		runtime:  runtime,
		store:    store,
		executor: executor,
		client:   client,
		apiBase:  defaultAPIBase,
		etags:    map[etagKey]etagEntry{},
	}
}

// Run polls until ctx is cancelled. Config is re-read on every iteration so
// enabling, disabling, interval and repo changes apply without a restart.
func (p *Poller) Run(ctx context.Context) {
	for {
		p.mu.Lock()
		p.nextPollAt = time.Now()
		p.mu.Unlock()

		func() {
			// A bad iteration must not disable self-deployment until restart.
			defer logger.CatchPanic("poller")
			if err := p.PollOnce(ctx); err != nil && ctx.Err() == nil {
				logger.Log.WarnContext(ctx, "github_poll_failed",
					"module", "poller",
					"error", err,
				)
			}
		}()

		interval := p.interval()
		p.mu.Lock()
		p.lastPollAt = time.Now()
		p.nextPollAt = p.lastPollAt.Add(interval)
		p.mu.Unlock()

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (p *Poller) interval() time.Duration {
	cfg := p.runtime.Snapshot().Config
	if cfg == nil || cfg.GitHubPoller.IntervalSeconds <= 0 {
		return defaultInterval
	}
	return time.Duration(cfg.GitHubPoller.IntervalSeconds) * time.Second
}

// PollOnce checks every configured repo/ref once. Failures are isolated per
// repo/ref and returned joined.
func (p *Poller) PollOnce(ctx context.Context) error {
	snapshot := p.runtime.Snapshot()
	cfg := snapshot.Config
	if cfg == nil || !cfg.GitHubPoller.Enabled {
		return nil
	}

	if !snapshot.LoadedAt.Equal(p.etagsLoaded) {
		clear(p.etags)
		p.etagsLoaded = snapshot.LoadedAt
	}

	targets := pollTargets(cfg)
	if len(targets) == 0 {
		return nil
	}

	existing, err := p.store.List(ctx)
	if err != nil {
		return fmt.Errorf("list jobs: %w", err)
	}

	var errs []error
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := p.pollRef(ctx, cfg, snapshot.GitHubToken, existing, target); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s@%s: %w", target.repo.Owner, target.repo.Name, target.ref, err))
		}
	}
	return errors.Join(errs...)
}

type pollTarget struct {
	repoKey string
	repo    config.Repo
	ref     string
}

func pollTargets(cfg *config.Config) []pollTarget {
	var out []pollTarget
	for key, repo := range cfg.Repos {
		if len(repo.PollRefs) == 0 {
			continue
		}
		if repo.Provider != "github" || strings.TrimSpace(repo.Owner) == "" || strings.TrimSpace(repo.Name) == "" {
			logger.Log.Warn("github_poll_repo_skipped",
				"module", "poller",
				"repo_key", key,
				"reason", "polling requires provider github with owner and name",
			)
			continue
		}
		for _, ref := range repo.PollRefs {
			if ref == "" || strings.ContainsAny(ref, "*?[") {
				logger.Log.Warn("github_poll_ref_skipped",
					"module", "poller",
					"repo_key", key,
					"ref", ref,
					"reason", "poll_refs must be explicit branch names",
				)
				continue
			}
			out = append(out, pollTarget{repoKey: key, repo: repo, ref: ref})
		}
	}
	// Map order is random; keep polling order stable for logs and tests.
	slices.SortFunc(out, func(a, b pollTarget) int {
		return cmp.Or(cmp.Compare(a.repoKey, b.repoKey), cmp.Compare(a.ref, b.ref))
	})
	return out
}

func (p *Poller) pollRef(ctx context.Context, cfg *config.Config, token string, existing []jobs.Job, target pollTarget) error {
	repoName := target.repo.Name
	cursor, inFlight := cursorFor(existing, repoName, target.ref)
	if inFlight {
		// Let the active job finish before planning another one for this ref.
		// The ETag is left untouched so the next poll sees the head afresh.
		logger.Log.DebugContext(ctx, "github_poll_in_flight",
			"module", "poller",
			"repo", repoName,
			"ref", target.ref,
		)
		return nil
	}

	key := etagKey{
		repoKey: target.repoKey,
		owner:   target.repo.Owner,
		name:    repoName,
		ref:     target.ref,
		token:   fingerprint(token),
	}
	cached, hasCached := p.etags[key]

	head, etag, notModified, err := p.fetchBranchHead(ctx, token, target, cached, hasCached)
	if err != nil {
		return err
	}
	if notModified {
		head, etag = cached.sha, cached.etag
	}

	if cursor == head {
		p.etags[key] = etagEntry{etag: etag, sha: head}
		return nil
	}

	if cursor == "" {
		if _, err := p.store.Create(ctx, jobs.Job{
			Trigger: Trigger,
			Repo:    repoName,
			Ref:     target.ref,
			After:   head,
			Status:  jobs.StatusNoOp,
			Message: baselineMessage,
		}); err != nil {
			return fmt.Errorf("persist baseline: %w", err)
		}
		logger.Log.InfoContext(ctx, "github_poll_baseline",
			"module", "poller",
			"repo", repoName,
			"ref", target.ref,
			"git_after", head,
		)
		p.etags[key] = etagEntry{etag: etag, sha: head}
		return nil
	}

	if !shaPattern.MatchString(cursor) {
		return fmt.Errorf("cursor %q from job store is not a commit sha; refusing to compare", cursor)
	}
	if target.repo.PollWorkflow != "" {
		ready, err := p.workflowReady(ctx, token, target, head)
		if err != nil || !ready {
			return err
		}
	}
	payload, err := p.compare(ctx, token, target, cursor, head)
	if err != nil {
		return err
	}

	plan, err := planner.PlanGiteaPush(cfg, payload)
	if err != nil {
		return fmt.Errorf("plan: %w", err)
	}
	if plan.RepoKey != target.repoKey {
		return fmt.Errorf("plan resolved repo %q, expected %q; repo names must be unique", plan.RepoKey, target.repoKey)
	}

	status := jobs.StatusPlanned
	if len(plan.Targets) == 0 {
		status = jobs.StatusNoOp
	}
	job, err := p.store.Create(ctx, jobs.Job{
		Trigger:       Trigger,
		Repo:          plan.RepoName,
		Ref:           plan.Ref,
		Before:        cursor,
		After:         head,
		Status:        status,
		Message:       plan.Message,
		ChangedPaths:  plan.ChangedPaths,
		Targets:       plan.Targets,
		Checkouts:     plan.Checkouts,
		RolloutGroups: plan.RolloutGroups,
	})
	if err != nil {
		return fmt.Errorf("persist job: %w", err)
	}
	p.etags[key] = etagEntry{etag: etag, sha: head}

	logger.Log.InfoContext(ctx, "github_poll_"+strings.ReplaceAll(string(status), "-", "_"),
		"module", "poller",
		"job_id", job.ID,
		"repo", plan.RepoName,
		"ref", plan.Ref,
		"git_before", cursor,
		"git_after", head,
		"targets", plan.Targets,
		"changed_paths", plan.ChangedPaths,
	)

	if status == jobs.StatusPlanned && p.executor != nil {
		p.executor.Start(ctx, job.ID, plan)
	}
	return nil
}

// cursorFor returns the newest non-rejected, non-retry After for repo/ref,
// and whether any job (including a retry) is still planned or running. A
// manual retry of an old commit must not rewind the polling cursor.
func cursorFor(existing []jobs.Job, repoName, ref string) (cursor string, inFlight bool) {
	for _, job := range existing {
		if job.Repo != repoName || job.Ref != ref {
			continue
		}
		if job.Status == jobs.StatusPlanned || job.Status == jobs.StatusRunning {
			return "", true
		}
		if cursor == "" && job.RetrySource() == "" && job.Status != jobs.StatusRejected && job.After != "" {
			cursor = job.After
		}
	}
	return cursor, false
}

func fingerprint(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

type branchResponse struct {
	Commit struct {
		SHA string `json:"sha"`
	} `json:"commit"`
}

func (p *Poller) fetchBranchHead(ctx context.Context, token string, target pollTarget, cached etagEntry, hasCached bool) (sha, etag string, notModified bool, err error) {
	endpoint := p.apiBase + "/repos/" + url.PathEscape(target.repo.Owner) + "/" + url.PathEscape(target.repo.Name) +
		"/branches/" + escapeRef(target.ref)

	header := http.Header{}
	if hasCached && cached.etag != "" {
		header.Set("If-None-Match", cached.etag)
	}

	var body branchResponse
	status, respHeader, err := p.getJSON(ctx, token, endpoint, header, &body)
	if err != nil {
		return "", "", false, fmt.Errorf("get branch: %w", err)
	}
	if status == http.StatusNotModified {
		if !hasCached {
			return "", "", false, fmt.Errorf("get branch: unexpected 304 without cached etag")
		}
		return "", "", true, nil
	}
	if !shaPattern.MatchString(body.Commit.SHA) {
		return "", "", false, fmt.Errorf("get branch: invalid head sha %q", body.Commit.SHA)
	}
	return body.Commit.SHA, respHeader.Get("ETag"), false, nil
}

type compareResponse struct {
	Status       string        `json:"status"`
	TotalCommits int           `json:"total_commits"`
	Files        []compareFile `json:"files"`
}

type compareFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
}

func (p *Poller) compare(ctx context.Context, token string, target pollTarget, before, after string) (planner.GiteaPushPayload, error) {
	endpoint := p.apiBase + "/repos/" + url.PathEscape(target.repo.Owner) + "/" + url.PathEscape(target.repo.Name) +
		"/compare/" + before + "..." + after

	var body compareResponse
	if _, _, err := p.getJSON(ctx, token, endpoint, nil, &body); err != nil {
		return planner.GiteaPushPayload{}, fmt.Errorf("compare: %w", err)
	}

	switch body.Status {
	case "ahead":
	case "identical":
		// Different SHAs with identical trees still move the cursor as a no-op.
	default:
		return planner.GiteaPushPayload{}, fmt.Errorf("compare %s...%s status %q: history rewritten or not a fast-forward; refusing to plan", short(before), short(after), body.Status)
	}
	if len(body.Files) >= compareFileCap {
		return planner.GiteaPushPayload{}, fmt.Errorf("compare %s...%s lists %d files (cap %d); changed paths may be truncated, refusing to plan", short(before), short(after), len(body.Files), compareFileCap)
	}

	var commit planner.GiteaCommit
	for _, file := range body.Files {
		if file.Filename == "" {
			return planner.GiteaPushPayload{}, fmt.Errorf("compare: file entry without filename")
		}
		switch file.Status {
		case "added":
			commit.Added = append(commit.Added, file.Filename)
		case "removed":
			commit.Removed = append(commit.Removed, file.Filename)
		case "renamed":
			if file.PreviousFilename != "" {
				commit.Removed = append(commit.Removed, file.PreviousFilename)
			}
			commit.Added = append(commit.Added, file.Filename)
		default:
			// modified, changed, copied, unchanged: treat as modified.
			if file.PreviousFilename != "" {
				commit.Modified = append(commit.Modified, file.PreviousFilename)
			}
			commit.Modified = append(commit.Modified, file.Filename)
		}
	}

	return planner.GiteaPushPayload{
		Ref:        "refs/heads/" + target.ref,
		Before:     before,
		After:      after,
		Repository: planner.GiteaRepository{Name: target.repo.Name, FullName: target.repo.Owner + "/" + target.repo.Name},
		Commits:    []planner.GiteaCommit{commit},
	}, nil
}

// getJSON performs a bounded GET. A 304 returns without decoding.
func (p *Poller) getJSON(ctx context.Context, token, endpoint string, header http.Header, out any) (int, http.Header, error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, err
	}
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "zino-ci")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBody))
		return resp.StatusCode, resp.Header, nil
	}
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.StatusCode, resp.Header, fmt.Errorf("github %s: %s", resp.Status, strings.TrimSpace(string(snippet)))
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBody)).Decode(out); err != nil {
		return resp.StatusCode, resp.Header, fmt.Errorf("decode response: %w", err)
	}
	return resp.StatusCode, resp.Header, nil
}

func escapeRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func short(sha string) string {
	return sha[:min(len(sha), 12)]
}
