package deploy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/planner"
)

type fakeRemote struct {
	calls        []remoteCall
	fail         map[string]error
	failContains map[string]error
	failTimes    map[string]int
	failAttempts map[string]int
	outputs      map[string]string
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

	if f.failAttempts == nil {
		f.failAttempts = map[string]int{}
	}
	f.failAttempts[command]++

	if n, ok := f.failTimes[command]; ok && f.failAttempts[command] <= n {
		return "failed output", errors.New("service failed")
	}
	if err, ok := f.fail[command]; ok {
		return "failed output", err
	}
	for match, err := range f.failContains {
		if strings.Contains(command, match) {
			return "failed output", err
		}
	}
	for match, output := range f.outputs {
		if strings.Contains(command, match) {
			return output, nil
		}
	}

	return "ok", nil
}

func obsComposeServicesOutput() string {
	return strings.Join([]string{
		"alloy",
		"loki",
		"tempo",
		"prometheus",
		"grafana",
		"mcp-grafana",
		"telegram-agent",
		"proxmox",
		"nginx",
		"pgsql",
		"qbittorrent-exporter",
		"adguard",
		"cadvisor",
	}, "\n")
}

func withZeroStopRecoverySleep(cfg *config.Config, targetName string) *config.Config {
	cloned := *cfg
	targets := make(map[string]config.Target, len(cfg.Targets))
	for name, target := range cfg.Targets {
		targets[name] = target
	}
	target := targets[targetName]
	target.ServiceControl.StopRecovery.SleepSeconds = 0
	targets[targetName] = target
	cloned.Targets = targets
	return &cloned
}

func TestEngineRunsOpenRCBuildJobToSuccess(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}
	hooks := newZinoHubHookServer(t, runtimeCfg.Snapshot().Config)
	defer hooks.Close()

	store := jobs.NewMemoryStore()

	job, err := store.Create(context.Background(), jobs.Job{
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
	}, withZeroStopRecoverySleep(runtimeCfg.Snapshot().Config, "zinohub"))

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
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
	if hooks.disableCount != 1 {
		t.Fatalf("disable hook calls = %d, want 1", hooks.disableCount)
	}
	if hooks.enableCount != 1 {
		t.Fatalf("enable hook calls = %d, want 1", hooks.enableCount)
	}
	if len(got.TargetResults) != 1 || got.TargetResults[0].Target != "zinohub" || got.TargetResults[0].Status != jobs.TargetSucceeded {
		t.Fatalf("unexpected target results %#v", got.TargetResults)
	}
}

func TestEngineRecoversOpenRCStopFailure(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}
	hooks := newZinoHubHookServer(t, runtimeCfg.Snapshot().Config)
	defer hooks.Close()

	store := jobs.NewMemoryStore()

	job, err := store.Create(context.Background(), jobs.Job{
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
		failTimes: map[string]int{
			"service zinohub stop": 1,
		},
	}
	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 5 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "zinohub",
		RepoName:     "ZinoHub",
		Ref:          "main",
		Targets:      []string{"zinohub"},
		Checkouts:    []string{"zinohub-alpine"},
		ChangedPaths: []string{"zinohub/main.go"},
	}, withZeroStopRecoverySleep(runtimeCfg.Snapshot().Config, "zinohub"))

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if !ok {
		t.Fatalf("job %q missing after run", job.ID)
	}
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("unexpected status %q message=%q", got.Status, got.Message)
	}

	var sawRestart bool
	var stopCalls int
	for _, call := range remote.calls {
		switch call.command {
		case "service zinohub stop":
			stopCalls++
		case "service zinohub restart":
			sawRestart = true
		}
	}
	if stopCalls < 2 {
		t.Fatalf("expected stop to be retried, got %d stop calls", stopCalls)
	}
	if !sawRestart {
		t.Fatal("expected restart during stop recovery")
	}
	if hooks.enableCount != 1 {
		t.Fatalf("enable hook calls = %d, want 1", hooks.enableCount)
	}
}

func TestEngineMarksJobFailedWhenCommandFails(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}
	hooks := newZinoHubHookServer(t, runtimeCfg.Snapshot().Config)
	defer hooks.Close()

	store := jobs.NewMemoryStore()

	job, err := store.Create(context.Background(), jobs.Job{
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
	engine.timeout = 5 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "zinohub",
		RepoName:     "ZinoHub",
		Ref:          "main",
		Targets:      []string{"zinohub"},
		Checkouts:    []string{"zinohub-alpine"},
		ChangedPaths: []string{"zinohub/main.go"},
	}, withZeroStopRecoverySleep(runtimeCfg.Snapshot().Config, "zinohub"))

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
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
	if hooks.disableCount != 1 {
		t.Fatalf("disable hook calls = %d, want 1", hooks.disableCount)
	}
	if hooks.enableCount != 0 {
		t.Fatalf("enable hook calls = %d, want 0", hooks.enableCount)
	}
}

func TestEngineContinuesIndependentTargetsAfterFailure(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}
	hooks := newZinoHubHookServer(t, runtimeCfg.Snapshot().Config)
	defer hooks.Close()

	store := jobs.NewMemoryStore()

	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "ZinoHub",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"zinohub", "completed-download-script"},
		Checkouts: []string{"zinohub-alpine", "zinohub-ubuntu"},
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
	engine.timeout = 2 * time.Minute

	engine.run(job.ID, planner.Plan{
		RepoKey:   "zinohub",
		RepoName:  "ZinoHub",
		Ref:       "main",
		Targets:   []string{"zinohub", "completed-download-script"},
		Checkouts: []string{"zinohub-alpine", "zinohub-ubuntu"},
	}, withZeroStopRecoverySleep(runtimeCfg.Snapshot().Config, "zinohub"))

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if !ok {
		t.Fatalf("job %q missing after run", job.ID)
	}
	if got.Status != jobs.StatusFailed {
		t.Fatalf("unexpected status %q", got.Status)
	}
	if !strings.Contains(got.Message, "target zinohub:") {
		t.Fatalf("expected zinohub failure in message, got %q", got.Message)
	}

	ranDownloadScript := false
	succeededDownloadScript := false
	for _, call := range remote.calls {
		if call.command == "go build -o download-complete-hook ." {
			ranDownloadScript = true
		}
	}
	for _, step := range got.Steps {
		if step.Scope == "completed-download-script" && step.Status == jobs.StepSucceeded {
			succeededDownloadScript = true
		}
	}
	if !ranDownloadScript {
		t.Fatal("expected completed-download-script build to run after zinohub failure")
	}
	if !succeededDownloadScript {
		t.Fatal("expected completed-download-script steps to succeed")
	}
	if hooks.disableCount != 1 {
		t.Fatalf("disable hook calls = %d, want 1", hooks.disableCount)
	}
	if hooks.enableCount != 0 {
		t.Fatalf("enable hook calls = %d, want 0", hooks.enableCount)
	}
}

func TestEngineSkipsGitSyncForCheckoutWithoutSync(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()

	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "Zinodex",
		Ref:       "main-release",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"zinodex"},
		Checkouts: []string{"zinodex-prod"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &fakeRemote{fail: map[string]error{}}
	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 2 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "zinodex",
		RepoName:     "Zinodex",
		Ref:          "main-release",
		Targets:      []string{"zinodex"},
		Checkouts:    []string{"zinodex-prod"},
		ChangedPaths: []string{"Dockerfile"},
	}, runtimeCfg.Snapshot().Config)

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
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

func TestEngineRunsBuildSyncWithoutServiceControl(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()

	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "ZinoHub",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"completed-download-script"},
		Checkouts: []string{"zinohub-ubuntu"},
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
		Targets:      []string{"completed-download-script"},
		Checkouts:    []string{"zinohub-ubuntu"},
		ChangedPaths: []string{"stack/downloading/on-complete-script/main.go"},
	}, runtimeCfg.Snapshot().Config)

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if !ok {
		t.Fatalf("job %q missing after run", job.ID)
	}
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("unexpected status %q", got.Status)
	}

	commands := make([]string, 0, len(remote.calls))
	for _, call := range remote.calls {
		commands = append(commands, call.command)
		if strings.Contains(call.command, "systemctl") || strings.HasPrefix(call.command, "service ") {
			t.Fatalf("build-sync should not run service control command: %#v", call)
		}
	}

	wantCommands := []string{
		"git fetch --all --prune",
		"git checkout 'main'",
		"git reset --hard origin/'main'",
		"git rev-parse HEAD",
		"go build -o download-complete-hook .",
		"cp 'download-complete-hook' '/home/nino/download-complete-hook'",
		"chmod 'a+x' '/home/nino/download-complete-hook'",
	}
	if strings.Join(commands, "\n") != strings.Join(wantCommands, "\n") {
		t.Fatalf("unexpected commands:\n%s", strings.Join(commands, "\n"))
	}
}

type zinoHubHookServer struct {
	*httptest.Server
	disableCount int
	enableCount  int
}

type cancelRejectingStore struct {
	*jobs.MemoryStore
	rejectedCancelled int
}

func (s *cancelRejectingStore) Update(ctx context.Context, id string, mutate func(*jobs.Job) error) (jobs.Job, error) {
	if err := ctx.Err(); err != nil {
		s.rejectedCancelled++
		return jobs.Job{}, err
	}
	return s.MemoryStore.Update(ctx, id, mutate)
}

type blockingRemote struct {
	started chan struct{}
}

func (b *blockingRemote) Run(ctx context.Context, host config.Host, workdir, command string) (string, error) {
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestEngineGitComposeSelectsAffectedServices(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()
	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "obs",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"obs-prometheus"},
		Checkouts: []string{"obs-stack"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &fakeRemote{outputs: map[string]string{
		"config --services": obsComposeServicesOutput(),
	}}
	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 2 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "obs",
		RepoName:     "obs",
		Ref:          "main",
		Targets:      []string{"obs-prometheus"},
		Checkouts:    []string{"obs-stack"},
		ChangedPaths: []string{"loki/loki-config.yaml"},
	}, runtimeCfg.Snapshot().Config)

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if !ok {
		t.Fatal("job missing")
	}
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded; message=%q", got.Status, got.Message)
	}

	var composeCmd string
	for _, call := range remote.calls {
		if strings.Contains(call.command, "docker compose") && strings.Contains(call.command, "up -d") {
			composeCmd = call.command
			break
		}
	}
	if composeCmd == "" {
		t.Fatalf("compose up command not found in %#v", remote.calls)
	}
	if !strings.Contains(composeCmd, "up -d loki") {
		t.Fatalf("compose command = %q, want only loki selected", composeCmd)
	}
	if strings.Contains(composeCmd, "--remove-orphans") {
		t.Fatalf("compose command = %q, path apply must not remove orphans", composeCmd)
	}
	for _, service := range []string{"prometheus", "alloy", "grafana", "tempo", "cadvisor"} {
		if strings.Contains(composeCmd, service) {
			t.Fatalf("compose command = %q, unexpectedly includes %s", composeCmd, service)
		}
	}
}

func TestEngineGitComposePullsTelegramAgentImage(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()
	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "obs",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"obs-prometheus"},
		Checkouts: []string{"obs-stack"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &fakeRemote{outputs: map[string]string{
		"config --services": obsComposeServicesOutput(),
		"rev-parse HEAD":    testRevision,
		"image inspect":     testRepoDigests,
		"mktemp":            testOverridePath,
	}}
	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 2 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "obs",
		RepoName:     "obs",
		Ref:          "main",
		Targets:      []string{"obs-prometheus"},
		Checkouts:    []string{"obs-stack"},
		ChangedPaths: []string{"telegram-agent/src/foo.ts"},
	}, runtimeCfg.Snapshot().Config)

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if !ok {
		t.Fatal("job missing")
	}
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded; message=%q", got.Status, got.Message)
	}

	var composeCmd string
	for _, call := range remote.calls {
		if strings.Contains(call.command, "docker compose") && strings.Contains(call.command, "up -d") {
			composeCmd = call.command
			break
		}
	}
	if composeCmd == "" {
		t.Fatalf("compose up command not found in %#v", remote.calls)
	}
	if !strings.Contains(composeCmd, "-f '"+testOverridePath+"' up -d --pull always telegram-agent") {
		t.Fatalf("compose command = %q, want telegram-agent apply with --pull always", composeCmd)
	}
	if strings.Contains(composeCmd, "--remove-orphans") {
		t.Fatalf("compose command = %q, path apply must not remove orphans", composeCmd)
	}
	for _, service := range []string{"prometheus", "alloy", "grafana", "tempo", "loki"} {
		if strings.Contains(composeCmd, service) {
			t.Fatalf("compose command = %q, unexpectedly includes %s", composeCmd, service)
		}
	}
}

func TestEngineGitComposeTopologyRemovesOrphans(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := jobs.NewMemoryStore()
	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "obs",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"obs-prometheus"},
		Checkouts: []string{"obs-stack"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	preServices := obsComposeServicesOutput()
	postServices := strings.Join([]string{
		"alloy", "loki", "tempo", "prometheus", "grafana", "mcp-grafana",
		"telegram-agent", "proxmox", "nginx", "pgsql", "adguard", "cadvisor",
	}, "\n")

	configCalls := 0
	remote := &sequenceRemote{
		handler: func(command string) (string, error) {
			if strings.Contains(command, "config --services") {
				configCalls++
				if configCalls == 1 {
					return preServices, nil
				}
				return postServices, nil
			}
			if output, ok := imageBuildOutput(command); ok {
				return output, nil
			}
			return "ok", nil
		},
	}

	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 2 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "obs",
		RepoName:     "obs",
		Ref:          "main",
		Targets:      []string{"obs-prometheus"},
		Checkouts:    []string{"obs-stack"},
		ChangedPaths: []string{"docker-compose.yml"},
	}, runtimeCfg.Snapshot().Config)

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if !ok {
		t.Fatal("job missing")
	}
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded; message=%q", got.Status, got.Message)
	}

	var sawRemoved, sawDrift, sawPreSync, sawOrphans, sawQbit bool
	for _, step := range got.Steps {
		if step.Name == "compose removed" && strings.Contains(step.Output, "qbittorrent-exporter") {
			sawRemoved = true
		}
		if step.Name == "compose allowlist drift" && strings.Contains(step.Output, "qbittorrent-exporter") {
			sawDrift = true
		}
		if step.Name == "compose config services (pre-sync)" {
			sawPreSync = true
		}
	}
	for _, call := range remote.calls {
		if strings.Contains(call.command, "up -d") && strings.Contains(call.command, "--remove-orphans") {
			sawOrphans = true
			if strings.Contains(call.command, "qbittorrent-exporter") {
				sawQbit = true
			}
		}
	}
	if !sawRemoved {
		t.Fatalf("expected compose removed step mentioning qbittorrent-exporter; steps=%#v", got.Steps)
	}
	if !sawDrift {
		t.Fatal("expected allowlist drift warning for qbittorrent-exporter")
	}
	if !sawPreSync {
		t.Fatal("expected pre-sync compose config services step")
	}
	if !sawOrphans {
		t.Fatal("expected topology up with --remove-orphans")
	}
	if sawQbit {
		t.Fatal("topology up must not include removed qbittorrent-exporter")
	}
}

type sequenceRemote struct {
	calls   []remoteCall
	handler func(command string) (string, error)
}

func (s *sequenceRemote) Run(ctx context.Context, host config.Host, workdir, command string) (string, error) {
	s.calls = append(s.calls, remoteCall{
		host:    host.Address,
		workdir: workdir,
		command: command,
	})
	if s.handler == nil {
		return "ok", nil
	}
	return s.handler(command)
}

func TestEnginePersistsFailureAfterTimeout(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}

	store := &cancelRejectingStore{MemoryStore: jobs.NewMemoryStore()}
	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "obs",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   []string{"obs-prometheus"},
		Checkouts: []string{"obs-stack"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &blockingRemote{started: make(chan struct{})}
	engine := NewEngine(runtimeCfg, store, remote)
	engine.timeout = 100 * time.Millisecond

	engine.run(job.ID, planner.Plan{
		RepoKey:   "obs",
		RepoName:  "obs",
		Ref:       "main",
		Targets:   []string{"obs-prometheus"},
		Checkouts: []string{"obs-stack"},
	}, runtimeCfg.Snapshot().Config)

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if !ok {
		t.Fatal("job missing after timeout")
	}
	if got.Status != jobs.StatusFailed {
		t.Fatalf("status = %q, want failed (terminal persist must outlive deploy ctx)", got.Status)
	}
}

func newZinoHubHookServer(t *testing.T, cfg *config.Config) *zinoHubHookServer {
	t.Helper()

	hooks := &zinoHubHookServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/forwarding/disable":
			if r.Method != http.MethodPost {
				t.Errorf("disable method = %s, want POST", r.Method)
			}
			hooks.disableCount++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"disabled"}`))
		case "/forwarding/enable":
			if r.Method != http.MethodPost {
				t.Errorf("enable method = %s, want POST", r.Method)
			}
			hooks.enableCount++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"enabled"}`))
		case "/deployment/status":
			if r.Method != http.MethodGet {
				t.Errorf("deployment status method = %s, want GET", r.Method)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"safe_to_stop":true}`))
		case "/health":
			if r.Method != http.MethodGet {
				t.Errorf("health method = %s, want GET", r.Method)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	hooks.Server = server

	target := cfg.Targets["zinohub"]
	target.PreHTTP[0].URL = server.URL + "/forwarding/disable"
	target.PreWaitHTTP[0].URL = server.URL + "/deployment/status"
	target.PreWaitHTTP[0].IntervalSeconds = 1
	target.PostWaitHTTP[0].URL = server.URL + "/health"
	target.PostWaitHTTP[0].IntervalSeconds = 1
	target.PostHTTP[0].URL = server.URL + "/forwarding/enable"
	cfg.Targets["zinohub"] = target

	return hooks
}

// terraformEngineConfig builds a minimal runtime config with a single
// terraform target on a synced checkout.
func terraformEngineConfig() *config.Config {
	return &config.Config{
		Hosts: map[string]config.Host{
			"h1": {Address: "tf-host", Transport: "ssh", User: "root"},
		},
		Checkouts: map[string]config.Checkout{
			"c1": {Repo: "r1", Host: "h1", Cwd: "/srv/repo"},
		},
		Targets: map[string]config.Target{
			"tf": {
				Checkout:    "c1",
				Executor:    "terraform",
				WatchPaths:  []string{"**"},
				AllowedRefs: []string{"main"},
				Terraform: &config.Terraform{
					Root:     "monitoring",
					Image:    "registry/ci@" + testDigest,
					EnvFile:  "/etc/terraform/test.env",
					StateKey: "test",
					Apply:    true,
				},
			},
		},
	}
}

// A failed terraform run must fail the whole job and record the target as
// failed in TargetResults. Whether apply actually ran is governed inside the
// container script (see TestTerraformScriptFailsClosedWithoutLeakingOutput);
// here the container command itself fails, which the engine must never
// swallow.
func TestEngineTerraformFailureFailsJobAndRecordsTargetResult(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	store := jobs.NewMemoryStore()
	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "r1",
		Ref:       "main",
		Status:    jobs.StatusRunning,
		Targets:   []string{"tf"},
		Checkouts: []string{"c1"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &fakeRemote{
		failContains: map[string]error{
			"docker run": errors.New("terraform plan failed (exit 1); sensitive output suppressed"),
		},
	}
	engine := NewEngine(nil, store, remote)
	engine.timeout = 5 * time.Second

	engine.run(job.ID, planner.Plan{
		RepoKey:      "r1",
		RepoName:     "r1",
		Ref:          "main",
		After:        testRevision,
		Targets:      []string{"tf"},
		Checkouts:    []string{"c1"},
		ChangedPaths: []string{"monitoring/main.tf"},
	}, terraformEngineConfig())

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil || !ok {
		t.Fatalf("store.Get() error = %v ok = %v", err, ok)
	}
	if got.Status != jobs.StatusFailed {
		t.Fatalf("unexpected status %q", got.Status)
	}
	if len(got.TargetResults) != 1 {
		t.Fatalf("expected one target result, got %#v", got.TargetResults)
	}
	result := got.TargetResults[0]
	if result.Target != "tf" || result.Status != jobs.TargetFailed {
		t.Fatalf("unexpected target result %#v", result)
	}
	if !strings.Contains(result.Note, "terraform plan failed") {
		t.Fatalf("target result note must carry the failure: %q", result.Note)
	}
	if !strings.Contains(got.Message, "tf") {
		t.Fatalf("job message must name the failed target: %q", got.Message)
	}
}

// When the checkout cannot be synced the target is skipped, the job still
// fails, and the skip is recorded as the target outcome rather than success.
func TestEngineCheckoutFailureRecordsSkippedTargetResult(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	store := jobs.NewMemoryStore()
	job, err := store.Create(context.Background(), jobs.Job{
		Trigger:   "gitea-push",
		Repo:      "r1",
		Ref:       "main",
		Status:    jobs.StatusRunning,
		Targets:   []string{"tf"},
		Checkouts: []string{"c1"},
	})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}

	remote := &ctxRemote{}
	engine := NewEngine(nil, store, remote)
	engine.timeout = 5 * time.Second

	// An empty After forces terraformRevision to "missing", which fails the
	// checkout sync before any mutation (see TestTerraformCheckoutUsesJobRevision).
	engine.run(job.ID, planner.Plan{
		RepoKey:      "r1",
		RepoName:     "r1",
		Ref:          "main",
		After:        "",
		Targets:      []string{"tf"},
		Checkouts:    []string{"c1"},
		ChangedPaths: []string{"monitoring/main.tf"},
	}, terraformEngineConfig())

	got, ok, err := store.Get(context.Background(), job.ID)
	if err != nil || !ok {
		t.Fatalf("store.Get() error = %v ok = %v", err, ok)
	}
	if got.Status != jobs.StatusFailed {
		t.Fatalf("unexpected status %q", got.Status)
	}
	if len(got.TargetResults) != 1 || got.TargetResults[0].Target != "tf" || got.TargetResults[0].Status != jobs.TargetSkipped {
		t.Fatalf("unexpected target results %#v", got.TargetResults)
	}
	if !strings.Contains(got.TargetResults[0].Note, "checkout sync failed") {
		t.Fatalf("skip reason missing from target result: %#v", got.TargetResults[0])
	}
}
