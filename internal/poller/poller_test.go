package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/planner"
)

const (
	testToken = "ghp_supersecrettoken"
	shaA      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	shaC      = "cccccccccccccccccccccccccccccccccccccccc"
)

const testConfig = `
server:
  listen_address: ":0"
github_poller:
  enabled: %t
  interval_seconds: 1
  token_env: TEST_GITHUB_TOKEN
auth:
  webhook_header: Authorization
  webhook_token_env: TEST_WEBHOOK_TOKEN
database:
  url: postgres://unused
hosts:
  box:
    address: 10.0.0.1
    transport: ssh
    user: deploy
repos:
  app:
    provider: github
    owner: acme
    name: app
    allowed_refs: [main, dev]
    poll_refs: [main]
checkouts:
  app:
    repo: app
    host: box
    cwd: /srv/app
targets:
  web:
    checkout: app
    executor: docker-compose
    workdir: /srv/app
    watch_paths: ["deploy/**"]
    steps: ["docker compose up -d"]
`

type fakeGitHub struct {
	mu          sync.Mutex
	heads       map[string]string // ref -> sha
	compares    map[string]compareResponse
	compareErr  int
	branchCalls []http.Header
	comparePath []string
	block       chan struct{}
}

func newFakeGitHub(t *testing.T) (*fakeGitHub, *httptest.Server) {
	t.Helper()
	gh := &fakeGitHub{heads: map[string]string{}, compares: map[string]compareResponse{}}
	srv := httptest.NewServer(http.HandlerFunc(gh.serve))
	t.Cleanup(srv.Close)
	return gh, srv
}

func (g *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	block := g.block
	g.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	}

	if ref, ok := strings.CutPrefix(r.URL.Path, "/repos/acme/app/branches/"); ok {
		g.branchCalls = append(g.branchCalls, r.Header.Clone())
		sha, ok := g.heads[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		etag := `"etag-` + sha[:4] + `"`
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_ = json.NewEncoder(w).Encode(map[string]any{"name": ref, "commit": map[string]string{"sha": sha}})
		return
	}

	if spec, ok := strings.CutPrefix(r.URL.Path, "/repos/acme/app/compare/"); ok {
		g.comparePath = append(g.comparePath, spec)
		if g.compareErr != 0 {
			http.Error(w, "boom", g.compareErr)
			return
		}
		resp, ok := g.compares[spec]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	http.NotFound(w, r)
}

func (g *fakeGitHub) setHead(ref, sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.heads[ref] = sha
}

func (g *fakeGitHub) setCompare(before, after string, resp compareResponse) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.compares[before+"..."+after] = resp
}

func (g *fakeGitHub) setCompareErr(code int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.compareErr = code
}

func (g *fakeGitHub) counts() (branch, compare int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.branchCalls), len(g.comparePath)
}

func (g *fakeGitHub) lastIfNoneMatch() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.branchCalls[len(g.branchCalls)-1].Get("If-None-Match")
}

type flakyStore struct {
	*jobs.MemoryStore
	mu         sync.Mutex
	failCreate bool
}

func (s *flakyStore) setFailCreate(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failCreate = v
}

func (s *flakyStore) Create(ctx context.Context, job jobs.Job) (jobs.Job, error) {
	s.mu.Lock()
	fail := s.failCreate
	s.mu.Unlock()
	if fail {
		return jobs.Job{}, errors.New("database unavailable")
	}
	return s.MemoryStore.Create(ctx, job)
}

type fakeExecutor struct {
	mu      sync.Mutex
	started []string
}

func (e *fakeExecutor) Start(_ context.Context, jobID string, _ planner.Plan) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.started = append(e.started, jobID)
}

func (e *fakeExecutor) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.started)
}

type harness struct {
	gh       *fakeGitHub
	srv      *httptest.Server
	runtime  *config.Runtime
	cfgPath  string
	store    *flakyStore
	executor *fakeExecutor
}

func newHarness(t *testing.T, enabled bool) *harness {
	t.Helper()
	t.Setenv("TEST_WEBHOOK_TOKEN", "webhook")
	t.Setenv("TEST_GITHUB_TOKEN", testToken)

	cfgPath := filepath.Join(t.TempDir(), "config.yml")
	writeConfig(t, cfgPath, fmt.Sprintf(testConfig, enabled))
	runtime, err := config.LoadRuntime(cfgPath)
	if err != nil {
		t.Fatalf("LoadRuntime() error = %v", err)
	}

	gh, srv := newFakeGitHub(t)
	return &harness{
		gh:       gh,
		srv:      srv,
		runtime:  runtime,
		cfgPath:  cfgPath,
		store:    &flakyStore{MemoryStore: jobs.NewMemoryStore()},
		executor: &fakeExecutor{},
	}
}

func writeConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) newPoller() *Poller {
	p := New(h.runtime, h.store, h.executor, h.srv.Client())
	p.apiBase = h.srv.URL
	return p
}

func (h *harness) jobs(t *testing.T) []jobs.Job {
	t.Helper()
	list, err := h.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func (h *harness) seed(t *testing.T, job jobs.Job) jobs.Job {
	t.Helper()
	created, err := h.store.MemoryStore.Create(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func (h *harness) finish(t *testing.T, id string, status jobs.Status) {
	t.Helper()
	if _, err := h.store.Update(t.Context(), id, func(j *jobs.Job) error {
		j.Status = status
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func deployChange() compareResponse {
	return compareResponse{Status: "ahead", TotalCommits: 1, Files: []compareFile{{Filename: "deploy/compose.yml", Status: "modified"}}}
}

func TestBootstrapEstablishesNoOpBaseline(t *testing.T) {
	h := newHarness(t, true)
	h.gh.setHead("main", shaA)
	p := h.newPoller()

	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatalf("PollOnce() error = %v", err)
	}

	got := h.jobs(t)
	if len(got) != 1 {
		t.Fatalf("jobs = %d, want 1 baseline", len(got))
	}
	job := got[0]
	if job.Trigger != Trigger || job.Status != jobs.StatusNoOp || job.After != shaA || job.Before != "" || job.Ref != "main" || job.Repo != "app" {
		t.Fatalf("baseline job = %+v", job)
	}
	if len(job.Targets) != 0 || h.executor.count() != 0 {
		t.Fatalf("baseline must not deploy: targets=%v started=%d", job.Targets, h.executor.count())
	}
	if _, compares := h.gh.counts(); compares != 0 {
		t.Fatalf("baseline must not compare, got %d", compares)
	}

	// Unchanged head: conditional request returns 304 and nothing is created.
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatalf("second PollOnce() error = %v", err)
	}
	if h.gh.lastIfNoneMatch() == "" {
		t.Fatal("second poll should send If-None-Match")
	}
	if n := len(h.jobs(t)); n != 1 {
		t.Fatalf("jobs after unchanged poll = %d, want 1", n)
	}
}

func TestOnlyPollRefsArePolled(t *testing.T) {
	h := newHarness(t, true)
	h.gh.setHead("main", shaA)
	h.gh.setHead("dev", shaB)

	if err := h.newPoller().PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, job := range h.jobs(t) {
		if job.Ref != "main" {
			t.Fatalf("polled ref %q outside poll_refs", job.Ref)
		}
	}
	if branch, _ := h.gh.counts(); branch != 1 {
		t.Fatalf("branch calls = %d, want 1", branch)
	}
}

func TestDisabledDoesNothing(t *testing.T) {
	h := newHarness(t, false)
	h.gh.setHead("main", shaA)
	if err := h.newPoller().PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if branch, _ := h.gh.counts(); branch != 0 {
		t.Fatalf("disabled poller made %d requests", branch)
	}
}

func TestNewHeadPlansPersistsThenStarts(t *testing.T) {
	h := newHarness(t, true)
	h.gh.setHead("main", shaA)
	p := h.newPoller()
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.gh.setHead("main", shaB)
	h.gh.setCompare(shaA, shaB, deployChange())
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatalf("PollOnce() error = %v", err)
	}

	got := h.jobs(t)
	if len(got) != 2 {
		t.Fatalf("jobs = %d, want 2", len(got))
	}
	job := got[0]
	if job.Status != jobs.StatusPlanned || job.Trigger != Trigger || job.Before != shaA || job.After != shaB {
		t.Fatalf("planned job = %+v", job)
	}
	if !slices.Equal(job.Targets, []string{"web"}) || !slices.Equal(job.ChangedPaths, []string{"deploy/compose.yml"}) {
		t.Fatalf("plan targets=%v paths=%v", job.Targets, job.ChangedPaths)
	}
	if h.executor.count() != 1 || h.executor.started[0] != job.ID {
		t.Fatalf("executor started %v, want [%s]", h.executor.started, job.ID)
	}

	// While planned/running, the ref is skipped entirely: no request, no job.
	branchBefore, _ := h.gh.counts()
	h.gh.setHead("main", shaC)
	h.gh.setCompare(shaB, shaC, deployChange())
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if branch, _ := h.gh.counts(); branch != branchBefore {
		t.Fatal("in-flight ref should not be fetched")
	}
	if len(h.jobs(t)) != 2 || h.executor.count() != 1 {
		t.Fatal("in-flight ref must not queue another deployment")
	}

	// Once terminal, the next head is planned from the finished job.
	h.finish(t, job.ID, jobs.StatusFailed)
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	got = h.jobs(t)
	if len(got) != 3 || got[0].Before != shaB || got[0].After != shaC || h.executor.count() != 2 {
		t.Fatalf("after terminal: jobs=%d newest=%+v started=%d", len(got), got[0], h.executor.count())
	}
}

func TestEmptyChangeIsNoOp(t *testing.T) {
	h := newHarness(t, true)
	h.seed(t, jobs.Job{Trigger: Trigger, Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusNoOp})
	h.gh.setHead("main", shaB)
	h.gh.setCompare(shaA, shaB, compareResponse{Status: "ahead", TotalCommits: 1})

	if err := h.newPoller().PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := h.jobs(t)
	if got[0].Status != jobs.StatusNoOp || got[0].After != shaB || h.executor.count() != 0 {
		t.Fatalf("empty change job = %+v started=%d", got[0], h.executor.count())
	}
}

func TestCursorSeededFromWebhookJobsIgnoringRejected(t *testing.T) {
	h := newHarness(t, true)
	h.seed(t, jobs.Job{Trigger: "gitea-push", Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusSucceeded})
	h.seed(t, jobs.Job{Trigger: "gitea-push", Repo: "app", Ref: "main", After: shaC, Status: jobs.StatusRejected})
	h.seed(t, jobs.Job{Trigger: "gitea-push", Repo: "app", Ref: "dev", After: shaC, Status: jobs.StatusSucceeded})
	h.gh.setHead("main", shaB)
	h.gh.setCompare(shaA, shaB, deployChange())

	if err := h.newPoller().PollOnce(t.Context()); err != nil {
		t.Fatalf("PollOnce() error = %v", err)
	}
	if got := h.jobs(t)[0]; got.Before != shaA || got.After != shaB || got.Status != jobs.StatusPlanned {
		t.Fatalf("job = %+v, want planned %s...%s", got, shaA, shaB)
	}
}

func TestRestartDoesNotReplay(t *testing.T) {
	h := newHarness(t, true)
	h.seed(t, jobs.Job{Trigger: Trigger, Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusNoOp})
	h.gh.setHead("main", shaB)
	h.gh.setCompare(shaA, shaB, deployChange())

	if err := h.newPoller().PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	planned := h.jobs(t)[0]
	// Simulates boot-time reclaim of a self-deploy job interrupted by restart.
	h.finish(t, planned.ID, jobs.StatusSucceeded)

	// A fresh poller has no in-memory state; the store alone is the cursor.
	fresh := h.newPoller()
	if err := fresh.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(h.jobs(t)); n != 2 {
		t.Fatalf("jobs after restart = %d, want 2 (no replay)", n)
	}
	if _, compares := h.gh.counts(); compares != 1 {
		t.Fatalf("compare calls = %d, want 1", compares)
	}
	if h.executor.count() != 1 {
		t.Fatalf("executor starts = %d, want 1", h.executor.count())
	}
}

func TestCompareFailureRetriesWithoutAdvancingETag(t *testing.T) {
	h := newHarness(t, true)
	h.gh.setHead("main", shaA)
	p := h.newPoller()
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	baselineETag := p.etags[keyFor("main")].etag

	h.gh.setHead("main", shaB)
	h.gh.setCompare(shaA, shaB, deployChange())
	h.gh.setCompareErr(http.StatusBadGateway)
	if err := p.PollOnce(t.Context()); err == nil {
		t.Fatal("PollOnce() error = nil, want compare failure")
	}
	if n := len(h.jobs(t)); n != 1 || h.executor.count() != 0 {
		t.Fatalf("compare failure created jobs=%d started=%d", n, h.executor.count())
	}
	if got := p.etags[keyFor("main")]; got.etag != baselineETag || got.sha != shaA {
		t.Fatalf("etag advanced on failure: %+v", got)
	}

	h.gh.setCompareErr(0)
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatalf("retry PollOnce() error = %v", err)
	}
	if h.gh.lastIfNoneMatch() != baselineETag {
		t.Fatalf("retry If-None-Match = %q, want baseline %q", h.gh.lastIfNoneMatch(), baselineETag)
	}
	if got := h.jobs(t)[0]; got.After != shaB || got.Status != jobs.StatusPlanned {
		t.Fatalf("retry job = %+v", got)
	}
	if got := p.etags[keyFor("main")]; got.sha != shaB {
		t.Fatalf("etag not advanced after success: %+v", got)
	}
}

func TestPersistenceFailureRetries(t *testing.T) {
	h := newHarness(t, true)
	h.seed(t, jobs.Job{Trigger: Trigger, Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusNoOp})
	h.gh.setHead("main", shaB)
	h.gh.setCompare(shaA, shaB, deployChange())
	p := h.newPoller()

	h.store.setFailCreate(true)
	err := p.PollOnce(t.Context())
	if err == nil {
		t.Fatal("PollOnce() error = nil, want persistence failure")
	}
	if h.executor.count() != 0 {
		t.Fatal("executor started without persisted job")
	}
	if _, ok := p.etags[keyFor("main")]; ok {
		t.Fatal("etag recorded despite persistence failure")
	}

	h.store.setFailCreate(false)
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatalf("retry PollOnce() error = %v", err)
	}
	if h.gh.lastIfNoneMatch() != "" {
		t.Fatal("retry should not be conditional on an unrecorded head")
	}
	if got := h.jobs(t)[0]; got.After != shaB || h.executor.count() != 1 {
		t.Fatalf("retry job = %+v started=%d", got, h.executor.count())
	}
}

func TestBaselinePersistenceFailureRetries(t *testing.T) {
	h := newHarness(t, true)
	h.gh.setHead("main", shaA)
	p := h.newPoller()

	h.store.setFailCreate(true)
	if err := p.PollOnce(t.Context()); err == nil {
		t.Fatal("want baseline persistence failure")
	}
	h.store.setFailCreate(false)
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.jobs(t); len(got) != 1 || got[0].Message != baselineMessage {
		t.Fatalf("baseline jobs = %+v", got)
	}
}

func TestRenameIncludesBothPaths(t *testing.T) {
	h := newHarness(t, true)
	h.seed(t, jobs.Job{Trigger: Trigger, Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusNoOp})
	h.gh.setHead("main", shaB)
	// Moving a file out of deploy/ must still trigger the target watching it.
	h.gh.setCompare(shaA, shaB, compareResponse{Status: "ahead", Files: []compareFile{
		{Filename: "archive/compose.yml", PreviousFilename: "deploy/compose.yml", Status: "renamed"},
	}})

	if err := h.newPoller().PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := h.jobs(t)[0]
	if !slices.Equal(got.ChangedPaths, []string{"archive/compose.yml", "deploy/compose.yml"}) {
		t.Fatalf("changed paths = %v", got.ChangedPaths)
	}
	if !slices.Equal(got.Targets, []string{"web"}) {
		t.Fatalf("targets = %v, want [web]", got.Targets)
	}
}

func TestFileCapFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		files   int
		wantErr bool
	}{{compareFileCap - 1, false}, {compareFileCap, true}, {compareFileCap + 5, true}} {
		t.Run(fmt.Sprint(tc.files), func(t *testing.T) {
			h := newHarness(t, true)
			h.seed(t, jobs.Job{Trigger: Trigger, Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusNoOp})
			h.gh.setHead("main", shaB)
			files := make([]compareFile, tc.files)
			for i := range files {
				files[i] = compareFile{Filename: fmt.Sprintf("deploy/f%d", i), Status: "modified"}
			}
			h.gh.setCompare(shaA, shaB, compareResponse{Status: "ahead", Files: files})
			p := h.newPoller()

			err := p.PollOnce(t.Context())
			if (err != nil) != tc.wantErr {
				t.Fatalf("PollOnce() error = %v, wantErr %v", err, tc.wantErr)
			}
			n := len(h.jobs(t))
			if tc.wantErr {
				if n != 1 || h.executor.count() != 0 {
					t.Fatalf("capped compare created jobs=%d started=%d", n, h.executor.count())
				}
				if _, ok := p.etags[keyFor("main")]; ok {
					t.Fatal("etag recorded for capped compare")
				}
			} else if n != 2 {
				t.Fatalf("jobs = %d, want 2", n)
			}
		})
	}
}

func TestNonFastForwardFailsClosed(t *testing.T) {
	for _, status := range []string{"divergent", "behind", ""} {
		t.Run(cmpName(status), func(t *testing.T) {
			h := newHarness(t, true)
			h.seed(t, jobs.Job{Trigger: Trigger, Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusNoOp})
			h.gh.setHead("main", shaB)
			h.gh.setCompare(shaA, shaB, compareResponse{Status: status, Files: []compareFile{{Filename: "deploy/x", Status: "modified"}}})
			p := h.newPoller()

			for range 2 {
				if err := p.PollOnce(t.Context()); err == nil {
					t.Fatal("PollOnce() error = nil, want fail closed")
				}
			}
			if n := len(h.jobs(t)); n != 1 || h.executor.count() != 0 {
				t.Fatalf("force push created jobs=%d started=%d", n, h.executor.count())
			}
		})
	}
}

func cmpName(s string) string {
	if s == "" {
		return "missing"
	}
	return s
}

func TestPollTargetsScope(t *testing.T) {
	cfg := &config.Config{Repos: map[string]config.Repo{
		"gitea":   {Provider: "gitea", Owner: "acme", Name: "g", AllowedRefs: []string{"main"}, PollRefs: []string{"main"}},
		"noowner": {Provider: "github", Name: "n", AllowedRefs: []string{"main"}, PollRefs: []string{"main"}},
		"glob":    {Provider: "github", Owner: "acme", Name: "x", AllowedRefs: []string{"**"}, PollRefs: []string{"release/*", "main"}},
		"off":     {Provider: "github", Owner: "acme", Name: "o", AllowedRefs: []string{"main"}},
	}}
	got := pollTargets(cfg)
	if len(got) != 1 || got[0].repoKey != "glob" || got[0].ref != "main" {
		t.Fatalf("pollTargets() = %+v, want only glob@main", got)
	}
}

func TestRefOutsideAllowedRefsRejectedWithoutJob(t *testing.T) {
	h := newHarness(t, true)
	h.seed(t, jobs.Job{Trigger: Trigger, Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusNoOp})
	h.gh.setHead("main", shaB)
	h.gh.setCompare(shaA, shaB, deployChange())
	p := h.newPoller()

	// Bypass config validation to prove the planner still guards scope.
	snapshot := h.runtime.Snapshot()
	cfg := *snapshot.Config
	repo := cfg.Repos["app"]
	repo.AllowedRefs = []string{"dev"}
	cfg.Repos = map[string]config.Repo{"app": repo}
	target := pollTarget{repoKey: "app", repo: repo, ref: "main"}
	list, _ := h.store.List(t.Context())
	if err := p.pollRef(t.Context(), &cfg, testToken, list, target); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("pollRef() error = %v, want ref not allowed", err)
	}
	if n := len(h.jobs(t)); n != 1 {
		t.Fatalf("jobs = %d, want no rejected job persisted", n)
	}
}

func TestReloadDiscardsETagCache(t *testing.T) {
	h := newHarness(t, true)
	h.gh.setHead("main", shaA)
	p := h.newPoller()
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.gh.lastIfNoneMatch() == "" {
		t.Fatal("expected conditional request before reload")
	}

	time.Sleep(time.Millisecond)
	if _, err := h.runtime.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.gh.lastIfNoneMatch() != "" {
		t.Fatal("etag cache survived config reload")
	}
}

func TestErrorsIsolatedAndTokenNotLeaked(t *testing.T) {
	h := newHarness(t, true)
	// Add a second polled ref whose branch does not exist.
	writeConfig(t, h.cfgPath, strings.Replace(fmt.Sprintf(testConfig, true), "poll_refs: [main]", "poll_refs: [dev, main]", 1))
	if _, err := h.runtime.Reload(); err != nil {
		t.Fatal(err)
	}
	h.gh.setHead("main", shaA)

	err := h.newPoller().PollOnce(t.Context())
	if err == nil || !strings.Contains(err.Error(), "@dev") {
		t.Fatalf("PollOnce() error = %v, want dev failure", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatal("error leaks token")
	}
	if got := h.jobs(t); len(got) != 1 || got[0].Ref != "main" {
		t.Fatalf("main should still baseline despite dev failure: %+v", got)
	}
}

func TestCancellation(t *testing.T) {
	h := newHarness(t, true)
	h.gh.setHead("main", shaA)
	h.gh.mu.Lock()
	h.gh.block = make(chan struct{})
	h.gh.mu.Unlock()
	t.Cleanup(func() { close(h.gh.block) })
	p := h.newPoller()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if n := len(h.jobs(t)); n != 0 {
		t.Fatalf("jobs = %d after cancelled poll", n)
	}
}

func keyFor(ref string) etagKey {
	return etagKey{repoKey: "app", owner: "acme", name: "app", ref: ref, token: fingerprint(testToken)}
}

type panicOnceStore struct {
	jobs.Store
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (s *panicOnceStore) List(ctx context.Context) ([]jobs.Job, error) {
	if s.calls.Add(1) == 1 {
		panic("test poll failure")
	}
	s.cancel()
	return s.Store.List(ctx)
}

func TestRunContinuesAfterIterationPanics(t *testing.T) {
	h := newHarness(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &panicOnceStore{Store: h.store, cancel: cancel}
	p := h.newPoller()
	p.store = store
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	select {
	case <-done:
		if got := store.calls.Load(); got != 2 {
			t.Fatalf("List calls = %d, want retry after panic", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not retry and stop")
	}
}

func TestStatusReportsSchedule(t *testing.T) {
	h := newHarness(t, true)
	p := h.newPoller()

	st := p.Status()
	if !st.Enabled {
		t.Fatal("expected enabled from config")
	}
	if st.IntervalSeconds != 1 {
		t.Fatalf("IntervalSeconds = %d, want 1", st.IntervalSeconds)
	}
	if st.LastPollAt != nil || st.NextPollAt != nil {
		t.Fatalf("expected zero times before Run, got %+v", st)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for st = p.Status(); st.LastPollAt == nil; st = p.Status() {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("poller never recorded a completed poll")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if st.NextPollAt == nil {
		t.Fatal("expected NextPollAt after a completed poll")
	}
	if st.NextPollAt.Before(*st.LastPollAt) {
		t.Fatalf("NextPollAt %v before LastPollAt %v", st.NextPollAt, st.LastPollAt)
	}
}

func TestStatusDisabledHasNoNextPoll(t *testing.T) {
	h := newHarness(t, false)
	p := h.newPoller()

	if st := p.Status(); st.Enabled || st.NextPollAt != nil {
		t.Fatalf("disabled poller reported %+v", st)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	cancel()
	<-done

	if st := p.Status(); st.Enabled || st.NextPollAt != nil {
		t.Fatalf("disabled poller reported %+v after Run", st)
	}
}
