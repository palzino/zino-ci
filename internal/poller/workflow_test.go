package poller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"zino-ci/internal/jobs"
)

func TestWorkflowGateRetriesWithoutAdvancingCursor(t *testing.T) {
	success := workflowRun{HeadSHA: shaB, HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success"}
	for _, tc := range []struct {
		name    string
		run     *workflowRun
		code    int
		wantErr bool
	}{
		{name: "not yet created"},
		{name: "running", run: &workflowRun{HeadSHA: shaB, HeadBranch: "main", Event: "push", Status: "in_progress"}},
		{name: "failed", run: &workflowRun{HeadSHA: shaB, HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure"}, wantErr: true},
		{name: "wrong sha", run: &workflowRun{HeadSHA: shaC, HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success"}, wantErr: true},
		{name: "wrong branch", run: &workflowRun{HeadSHA: shaB, HeadBranch: "dev", Event: "push", Status: "completed", Conclusion: "success"}, wantErr: true},
		{name: "pull request", run: &workflowRun{HeadSHA: shaB, HeadBranch: "main", Event: "pull_request", Status: "completed", Conclusion: "success"}, wantErr: true},
		{name: "missing permission", code: http.StatusForbidden, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, true)
			writeConfig(t, h.cfgPath, strings.Replace(fmt.Sprintf(testConfig, true), "poll_refs: [main]", "poll_refs: [main]\n    poll_workflow: deploy.yml", 1))
			if _, err := h.runtime.Reload(); err != nil {
				t.Fatal(err)
			}
			h.seed(t, jobs.Job{Repo: "app", Ref: "main", After: shaA, Status: jobs.StatusNoOp})
			h.gh.setHead("main", shaB)
			h.gh.setCompare(shaA, shaB, deployChange())
			var phase atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/acme/app/actions/workflows/deploy.yml/runs" {
					h.gh.serve(w, r)
					return
				}
				q := r.URL.Query()
				if q.Get("head_sha") != shaB || q.Get("branch") != "main" || q.Get("event") != "push" || q.Get("per_page") != "1" {
					t.Errorf("incorrect workflow query: %s", r.URL.RawQuery)
				}
				if r.Header.Get("Authorization") != "Bearer "+testToken {
					t.Error("workflow request missing auth")
				}
				if phase.Load() == 0 && tc.code != 0 {
					w.WriteHeader(tc.code)
					return
				}
				var runs []workflowRun
				if phase.Load() != 0 {
					runs = []workflowRun{success}
				} else if tc.run != nil {
					runs = []workflowRun{*tc.run}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs})
			}))
			defer srv.Close()
			p := h.newPoller()
			p.apiBase = srv.URL
			if err := p.PollOnce(t.Context()); (err != nil) != tc.wantErr {
				t.Fatalf("PollOnce error = %v, wantErr %v", err, tc.wantErr)
			}
			if len(h.jobs(t)) != 1 || h.executor.count() != 0 {
				t.Fatal("workflow gate advanced cursor or deployed")
			}
			if _, compares := h.gh.counts(); compares != 0 {
				t.Fatal("compared paths before workflow succeeded")
			}
			if len(p.etags) != 0 {
				t.Fatal("workflow gate advanced ETag")
			}
			phase.Store(1)
			if err := p.PollOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(h.jobs(t)) != 2 || h.executor.count() != 1 {
				t.Fatal("successful rerun did not unblock deployment")
			}
		})
	}
}
