package deploy

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/planner"
)

type fakeRemote struct {
	calls []remoteCall
	fail  map[string]error
}

type remoteCall struct {
	host    string
	workdir string
	command string
}

func (f *fakeRemote) Run(ctx context.Context, host config.Host, workdir, command string) (string, error) {
	f.calls = append(f.calls, remoteCall{
		host:    host.Address,
		workdir: workdir,
		command: command,
	})

	if err, ok := f.fail[command]; ok {
		return "failed output", err
	}

	return "ok", nil
}

func TestEngineRunsOpenRCBuildJobToSuccess(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store, err := jobs.NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatalf("jobs.NewStore() error = %v", err)
	}

	job, err := store.Create(jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "ZinoHub",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"zinohub"},
		Checkouts: []string{"zinohub-alpine"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &fakeRemote{fail: map[string]error{}}
	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 2 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "zinohub",
		RepoName:     "ZinoHub",
		Ref:          "main",
		Targets:      []string{"zinohub"},
		Checkouts:    []string{"zinohub-alpine"},
		ChangedPaths: []string{"zinohub/main.go"},
	}, runtimeCfg.Snapshot().Config)

	got, ok := store.Get(job.ID)
	if !ok {
		t.Fatalf("job %q missing after run", job.ID)
	}
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("unexpected status %q", got.Status)
	}
	if len(got.Steps) == 0 {
		t.Fatal("expected recorded steps")
	}
	if len(remote.calls) < 5 {
		t.Fatalf("expected multiple remote calls, got %d", len(remote.calls))
	}
}

func TestEngineMarksJobFailedWhenCommandFails(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store, err := jobs.NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatalf("jobs.NewStore() error = %v", err)
	}

	job, err := store.Create(jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "ZinoHub",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"zinohub"},
		Checkouts: []string{"zinohub-alpine"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &fakeRemote{
		fail: map[string]error{
			"service zinohub stop": errors.New("service failed"),
		},
	}
	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 2 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "zinohub",
		RepoName:     "ZinoHub",
		Ref:          "main",
		Targets:      []string{"zinohub"},
		Checkouts:    []string{"zinohub-alpine"},
		ChangedPaths: []string{"zinohub/main.go"},
	}, runtimeCfg.Snapshot().Config)

	got, ok := store.Get(job.ID)
	if !ok {
		t.Fatalf("job %q missing after run", job.ID)
	}
	if got.Status != jobs.StatusFailed {
		t.Fatalf("unexpected status %q", got.Status)
	}
	if len(got.Steps) == 0 {
		t.Fatal("expected recorded steps")
	}
	if last := got.Steps[len(got.Steps)-1]; last.Status != jobs.StepFailed {
		t.Fatalf("expected failed final step, got %q", last.Status)
	}
	if !strings.Contains(got.Message, "failed") {
		t.Fatalf("expected failure message, got %q", got.Message)
	}
	if !strings.Contains(got.Message, `command="service zinohub stop"`) {
		t.Fatalf("expected failure message to include command, got %q", got.Message)
	}
	if !strings.Contains(got.Message, `output="failed output"`) {
		t.Fatalf("expected failure message to include output, got %q", got.Message)
	}
	if !strings.Contains(got.Message, "error=service failed") {
		t.Fatalf("expected failure message to include error, got %q", got.Message)
	}
}

func TestEngineSkipsGitSyncForCheckoutWithoutSync(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store, err := jobs.NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatalf("jobs.NewStore() error = %v", err)
	}

	job, err := store.Create(jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "marketplays",
		Ref:       "feature-demo",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"marketplays"},
		Checkouts: []string{"marketplays-prod"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &fakeRemote{fail: map[string]error{}}
	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 2 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "marketplays",
		RepoName:     "marketplays",
		Ref:          "feature-demo",
		Targets:      []string{"marketplays"},
		Checkouts:    []string{"marketplays-prod"},
		ChangedPaths: []string{"Dockerfile"},
	}, runtimeCfg.Snapshot().Config)

	got, ok := store.Get(job.ID)
	if !ok {
		t.Fatalf("job %q missing after run", job.ID)
	}
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("unexpected status %q", got.Status)
	}

	for _, call := range remote.calls {
		if strings.Contains(call.command, "git fetch") || strings.Contains(call.command, "git checkout") || strings.Contains(call.command, "git reset") {
			t.Fatalf("unexpected git sync command for sync_mode=none: %#v", call)
		}
	}

	if len(remote.calls) != 3 {
		t.Fatalf("expected 3 docker-compose calls, got %d", len(remote.calls))
	}
}
