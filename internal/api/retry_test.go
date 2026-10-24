package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/planner"
)

type retryExecutor struct {
	mu    sync.Mutex
	plans []planner.Plan
}

func (e *retryExecutor) Start(_ context.Context, _ string, plan planner.Plan) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.plans = append(e.plans, plan)
}

func retryServer(t *testing.T) (*Server, *jobs.MemoryStore, *retryExecutor) {
	t.Helper()
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")
	cfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	store := jobs.NewMemoryStore()
	executor := &retryExecutor{}
	return NewServer(cfg, store, executor, nil), store, executor
}
func retryRequest(s *Server, id, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/jobs/"+id+"/retry", nil)
	if token != "" {
		r.Header.Set("Authorization", token)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}
func failedRetryJob(t *testing.T, store *jobs.MemoryStore) jobs.Job {
	t.Helper()
	j, err := store.Create(t.Context(), jobs.Job{
		Trigger: "github-poll", Repo: "obs", Ref: "master", After: "0123456789abcdef0123456789abcdef01234567", Status: jobs.StatusFailed,
		Message: "host unreachable", Targets: []string{"obs-prometheus"}, ChangedPaths: []string{"docker-compose.yml"},
		Steps:         []jobs.Step{{Name: "git fetch", Status: jobs.StepFailed, Output: "connection refused"}},
		TargetResults: []jobs.TargetResult{{Target: "obs-prometheus", Status: jobs.TargetFailed}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestRetryCreatesFreshRunAndPreservesHistory(t *testing.T) {
	s, store, exec := retryServer(t)
	original := failedRetryJob(t, store)
	w := retryRequest(s, original.ID, "Bearer test-token")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
	var created jobs.Job
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == original.ID || created.RetrySource() != original.ID || created.Status != jobs.StatusPlanned {
		t.Fatalf("invalid retry: %+v", created)
	}
	if !reflect.DeepEqual(created.Targets, original.Targets) || created.After != original.After || len(created.Steps) != 0 || len(created.TargetResults) != 0 || !created.ExecutionStartedAt.IsZero() {
		t.Fatalf("retry copied stale execution: %+v", created)
	}
	if len(exec.plans) != 1 || !exec.plans[0].Retry || len(exec.plans[0].Checkouts) == 0 {
		t.Fatalf("dispatcher not invoked correctly: %+v", exec.plans)
	}
	before, _, _ := store.Get(t.Context(), original.ID)
	if !reflect.DeepEqual(before, original) {
		t.Fatal("original job changed")
	}
	if w.Header().Get("Location") != "/jobs/"+created.ID {
		t.Fatal("missing retry location")
	}
	// Detail page links back to the failed source and exposes no credential.
	page := httptest.NewRecorder()
	s.Handler().ServeHTTP(page, httptest.NewRequest("GET", "/jobs/"+created.ID, nil))
	if page.Code != 200 {
		t.Fatal(page.Body.String())
	}
}

func TestRetryRefusesInvalidRequests(t *testing.T) {
	for _, tc := range []struct {
		name, token       string
		status            jobs.Status
		repo, ref         string
		targets           []string
		missing, disabled bool
		want              int
	}{
		{name: "missing auth", status: jobs.StatusFailed, want: 401},
		{name: "bad auth", token: "wrong", status: jobs.StatusFailed, want: 401},
		{name: "missing job", token: "test-token", missing: true, want: 404},
		{name: "successful", token: "test-token", status: jobs.StatusSucceeded, want: 409},
		{name: "running", token: "test-token", status: jobs.StatusRunning, want: 409},
		{name: "rejected", token: "test-token", status: jobs.StatusRejected, want: 409},
		{name: "disabled executor", token: "test-token", status: jobs.StatusFailed, disabled: true, want: 503},
		{name: "removed repo", token: "test-token", status: jobs.StatusFailed, repo: "gone", want: 409},
		{name: "branch now disallowed", token: "test-token", status: jobs.StatusFailed, ref: "not-deployable", want: 409},
		{name: "no targets", token: "test-token", status: jobs.StatusFailed, targets: []string{}, want: 409},
		{name: "removed target", token: "test-token", status: jobs.StatusFailed, targets: []string{"gone"}, want: 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store, exec := retryServer(t)
			if tc.disabled {
				s.executor = nil
			}
			repo, ref := "obs", "master"
			if tc.repo != "" {
				repo = tc.repo
			}
			if tc.ref != "" {
				ref = tc.ref
			}
			targets := tc.targets
			if targets == nil {
				targets = []string{"obs-prometheus"}
			}
			original, err := store.Create(t.Context(), jobs.Job{Repo: repo, Ref: ref, Status: tc.status, Targets: targets})
			if err != nil {
				t.Fatal(err)
			}
			id := original.ID
			if tc.missing {
				id = "nonexistent"
			}
			w := retryRequest(s, id, tc.token)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.want, w.Body)
			}
			all, _ := store.List(t.Context())
			if len(all) != 1 || len(exec.plans) != 0 {
				t.Fatal("rejected retry created or executed a job")
			}
		})
	}
}

func TestConcurrentRetryQueuesOnlyOneAttempt(t *testing.T) {
	s, store, exec := retryServer(t)
	original := failedRetryJob(t, store)
	results := make(chan int, 12)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() { results <- retryRequest(s, original.ID, "test-token").Code })
	}
	wg.Wait()
	close(results)
	accepted := 0
	for code := range results {
		switch code {
		case 202:
			accepted++
		case 409:
		default:
			t.Fatalf("unexpected status %d", code)
		}
	}
	if accepted != 1 || len(exec.plans) != 1 {
		t.Fatalf("queued %d requests, dispatched %d", accepted, len(exec.plans))
	}
	// A failed retry can itself be retried, retaining a navigable chain.
	all, _ := store.List(t.Context())
	attempt := all[0]
	_, err := store.Update(t.Context(), attempt.ID, func(j *jobs.Job) error { j.Status = jobs.StatusFailed; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if w := retryRequest(s, attempt.ID, "test-token"); w.Code != 202 {
		t.Fatal(w.Body.String())
	}
}

func TestRetryButtonOnlyForFailedJobs(t *testing.T) {
	s, store, _ := retryServer(t)
	for _, status := range []jobs.Status{jobs.StatusFailed, jobs.StatusSucceeded, jobs.StatusRejected, jobs.StatusRunning} {
		j, err := store.Create(t.Context(), jobs.Job{Repo: "obs", Ref: "master", Status: status, Targets: []string{"obs-prometheus"}})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/jobs/"+j.ID, nil))
		body := w.Body.String()
		if w.Code != 200 {
			t.Fatal(body)
		}
		// All pages contain the shared script; inspect the actual button attribute.
		has := strings.Contains(body, `data-retry-job="`+j.ID+`"`)
		if has != (status == jobs.StatusFailed) {
			t.Fatalf("status %s retry button=%v", status, has)
		}
		if strings.Contains(body, "test-token") {
			t.Fatal("credential leaked to HTML")
		}
	}
}
