package deploy

import (
	"strings"
	"testing"
	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/planner"
)

func TestRetryPinsRecordedCommitAndRunsFreshSteps(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal branch sync", true: "retry pinned sync"}[retry], func(t *testing.T) {
			store := jobs.NewMemoryStore()
			job, err := store.Create(t.Context(), jobs.Job{Status: jobs.StatusPlanned, Targets: []string{"api"}})
			if err != nil {
				t.Fatal(err)
			}
			remote := &fakeRemote{}
			engine := NewEngine(nil, store, remote)
			cfg := &config.Config{
				Hosts:     map[string]config.Host{"host": {Address: "test"}},
				Checkouts: map[string]config.Checkout{"checkout": {Host: "host", Repo: "app", Cwd: "/srv/app", SyncMode: "git"}},
				Targets:   map[string]config.Target{"api": {Checkout: "checkout", Executor: "build-sync", Workdir: "/srv/app", BuildSteps: []string{"build"}}},
			}
			sha := "0123456789abcdef0123456789abcdef01234567"
			engine.run(job.ID, planner.Plan{Retry: retry, RepoName: "app", Ref: "main", After: sha, Targets: []string{"api"}, Checkouts: []string{"checkout"}}, cfg)
			got, _, err := store.Get(t.Context(), job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != jobs.StatusSucceeded {
				t.Fatalf("status=%s message=%s", got.Status, got.Message)
			}
			want := "git reset --hard origin/'main'"
			if retry {
				want = "git reset --hard '" + sha + "'"
			}
			found, build := false, false
			for _, call := range remote.calls {
				if call.command == want {
					found = true
				}
				if call.command == "build" {
					build = true
				}
				if retry && strings.HasPrefix(call.command, "git reset") && call.command != want {
					t.Fatalf("unexpected reset: %s", call.command)
				}
			}
			if !found || !build {
				t.Fatalf("reset=%v build=%v calls=%+v", found, build, remote.calls)
			}
		})
	}
}
