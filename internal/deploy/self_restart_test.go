package deploy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/planner"
)

const selfTestHead = "0123456789abcdef0123456789abcdef01234567"

// restartingRemote simulates script/deploy-self.sh: once the deploy step runs,
// the health endpoint starts answering as a new process instance (unless
// restartNever is set, which models a restart that silently did not happen).
type restartingRemote struct {
	mu           sync.Mutex
	inner        *fakeRemote
	restarted    atomic.Bool
	restartNever bool
}

func (r *restartingRemote) Run(ctx context.Context, host config.Host, workdir, command string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	output, err := r.inner.Run(ctx, host, workdir, command)
	if err == nil && strings.Contains(command, "deploy-self.sh") && !r.restartNever {
		r.restarted.Store(true)
	}
	return output, err
}

func (r *restartingRemote) commands() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, call := range r.inner.calls {
		out = append(out, call.command)
	}
	return out
}

type selfDeployHarness struct {
	t      *testing.T
	store  *jobs.MemoryStore
	remote *restartingRemote
	engine *Engine
	cfg    *config.Config
}

// newSelfDeployHarness loads the checked-in config.yml so the test exercises
// the real zino-ci / zino-ci-config targets, pointing the health wait at a
// fake /health that reports instance_id "old" until deploy-self.sh has run.
func newSelfDeployHarness(t *testing.T, remote *fakeRemote) *selfDeployHarness {
	t.Helper()
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")

	runtimeCfg, err := config.LoadRuntime(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.LoadRuntime() error = %v", err)
	}
	if remote.outputs == nil {
		remote.outputs = map[string]string{}
	}
	remote.outputs["git rev-parse"] = selfTestHead + "\n"
	h := &selfDeployHarness{
		t:      t,
		store:  jobs.NewMemoryStore(),
		remote: &restartingRemote{inner: remote},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		instance := "old-instance"
		if h.remote.restarted.Load() {
			instance = "new-instance"
		}
		_, _ = w.Write([]byte(`{"status":"ok","instance_id":"` + instance + `"}`))
	}))
	t.Cleanup(server.Close)

	cfg := runtimeCfg.Snapshot().Config
	target := cfg.Targets["zino-ci"]
	if !target.SelfRestart || len(target.PostWaitHTTP) != 1 || target.PostWaitHTTP[0].ExpectJSONChanged != "instance_id" {
		t.Fatalf("config.yml zino-ci target lost its self-restart contract: %+v", target)
	}
	if !cfg.Targets["zino-ci-config"].SatisfiedBySelfRestart {
		t.Fatal("config.yml zino-ci-config target is not satisfied_by_self_restart")
	}
	waits := append([]config.HTTPWait(nil), target.PostWaitHTTP...)
	waits[0].URL = server.URL + "/health"
	waits[0].IntervalSeconds = 1
	waits[0].TimeoutSeconds = 2
	target.PostWaitHTTP = waits
	cfg.Targets["zino-ci"] = target
	h.cfg = cfg

	h.engine = NewEngine(runtimeCfg, h.store, h.remote)
	h.engine.timeout = 10 * time.Second
	return h
}

func (h *selfDeployHarness) run(targets []string, changed []string) jobs.Job {
	h.t.Helper()
	job, err := h.store.Create(context.Background(), jobs.Job{
		Trigger:   "github-poll",
		Repo:      "zino-ci",
		Ref:       "main",
		Status:    jobs.StatusPlanned,
		Targets:   targets,
		Checkouts: []string{"zino-ci-prod"},
	})
	if err != nil {
		h.t.Fatalf("store.Create() error = %v", err)
	}
	h.engine.run(job.ID, planner.Plan{
		RepoKey:      "zino-ci",
		RepoName:     "zino-ci",
		Ref:          "main",
		Targets:      targets,
		Checkouts:    []string{"zino-ci-prod"},
		ChangedPaths: changed,
	}, h.cfg)
	got, ok, err := h.store.Get(context.Background(), job.ID)
	if err != nil || !ok {
		h.t.Fatalf("store.Get() ok=%v err=%v", ok, err)
	}
	return got
}

func commandIndex(commands []string, needle string) int {
	for i, command := range commands {
		if strings.Contains(command, needle) {
			return i
		}
	}
	return -1
}

func stepIndex(steps []jobs.Step, name string) int {
	for i, step := range steps {
		if step.Name == name {
			return i
		}
	}
	return -1
}

func targetResult(job jobs.Job, target string) (jobs.TargetResult, bool) {
	for _, result := range job.TargetResults {
		if result.Target == target {
			return result, true
		}
	}
	return jobs.TargetResult{}, false
}

// The planner selects both targets for a push touching config.yml and
// internal/**, exactly as in production job 1792959816-02f601fa.
func TestPlannerSelectsBothSelfTargetsForCombinedPush(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test-token")
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planner.PlanGiteaPush(cfg, planner.GiteaPushPayload{
		Ref:        "refs/heads/main",
		Repository: planner.GiteaRepository{Name: "zino-ci"},
		Commits:    []planner.GiteaCommit{{Modified: []string{"config.yml", "internal/deploy/engine_test.go"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(plan.Targets, ",") != "zino-ci,zino-ci-config" {
		t.Fatalf("targets = %v, want [zino-ci zino-ci-config]", plan.Targets)
	}
}

// ZDX-58 core case: config + self code in one job. The reload must not race
// the restart; it is recorded as skipped (satisfied by the restart), the
// reload script never runs, and the job does not fail.
func TestSelfDeployWithConfigChangeSkipsReloadInsteadOfRacingRestart(t *testing.T) {
	h := newSelfDeployHarness(t, &fakeRemote{})
	got := h.run([]string{"zino-ci", "zino-ci-config"}, []string{"config.yml", "internal/deploy/engine.go"})

	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %q (%s), want succeeded", got.Status, got.Message)
	}
	commands := h.remote.commands()
	if i := commandIndex(commands, "reload-config.sh"); i >= 0 {
		t.Fatalf("reload-config.sh ran (command %d) in a job that also restarts zino-ci: %v", i, commands)
	}
	if last := commands[len(commands)-1]; !strings.Contains(last, "deploy-self.sh") {
		t.Fatalf("last remote command = %q, want the self restart to be the final step", last)
	}

	result, ok := targetResult(got, "zino-ci-config")
	if !ok || result.Status != jobs.TargetSkipped || !strings.Contains(result.Note, "satisfied by self-restart of zino-ci") {
		t.Fatalf("zino-ci-config result = %+v (ok=%v), want skipped: satisfied by self-restart", result, ok)
	}
	if result, ok := targetResult(got, "zino-ci"); !ok || result.Status != jobs.TargetSucceeded {
		t.Fatalf("zino-ci result = %+v (ok=%v), want succeeded", result, ok)
	}

	// The skip and the pending marker are both recorded before the restart
	// step, because nothing after it is guaranteed to run in this process.
	pending := stepIndex(got.Steps, jobs.SelfRestartPendingStep)
	skipped := stepIndex(got.Steps, "skipped: satisfied by self-restart")
	deploy := stepIndex(got.Steps, "deploy")
	if pending < 0 || skipped < 0 || deploy < 0 || pending > deploy || skipped > deploy {
		t.Fatalf("step order pending=%d skipped=%d deploy=%d, want pending and skip before deploy", pending, skipped, deploy)
	}
	marker := jobs.ParseSelfRestartPending(got.Steps[pending].Output)
	if marker.ExpectedRevision != selfTestHead || marker.PreviousInstance == "" {
		t.Fatalf("pending marker = %+v, want expected revision %s and the current instance id", marker, selfTestHead)
	}
}

// If the self build fails, no restart happens, so the config reload is still
// needed and runs after the failed restart target.
func TestSelfDeployBuildFailureStillReloadsConfig(t *testing.T) {
	h := newSelfDeployHarness(t, &fakeRemote{failContains: map[string]error{"go build": context.DeadlineExceeded}})
	got := h.run([]string{"zino-ci", "zino-ci-config"}, []string{"config.yml", "internal/deploy/engine.go"})

	if got.Status != jobs.StatusFailed {
		t.Fatalf("status = %q, want failed (build failed)", got.Status)
	}
	commands := h.remote.commands()
	if commandIndex(commands, "deploy-self.sh") >= 0 {
		t.Fatalf("deploy-self.sh ran after a failed build: %v", commands)
	}
	if commandIndex(commands, "reload-config.sh") < 0 {
		t.Fatalf("reload-config.sh did not run although no restart happened: %v", commands)
	}
	if stepIndex(got.Steps, jobs.SelfRestartPendingStep) >= 0 {
		t.Fatal("self-restart pending recorded although the build failed")
	}
	if result, ok := targetResult(got, "zino-ci-config"); !ok || result.Status != jobs.TargetSucceeded {
		t.Fatalf("zino-ci-config result = %+v (ok=%v), want succeeded", result, ok)
	}
}

// A config-only push reloads through the API exactly as before: no build of
// zino-ci, no restart, no marker.
func TestConfigOnlyPushReloadsWithoutRestart(t *testing.T) {
	h := newSelfDeployHarness(t, &fakeRemote{})
	got := h.run([]string{"zino-ci-config"}, []string{"config.yml"})

	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %q (%s), want succeeded", got.Status, got.Message)
	}
	commands := h.remote.commands()
	if commandIndex(commands, "reload-config.sh") < 0 {
		t.Fatalf("reload-config.sh did not run for a config-only push: %v", commands)
	}
	if commandIndex(commands, "deploy-self.sh") >= 0 || commandIndex(commands, "go build") >= 0 {
		t.Fatalf("config-only push built or restarted zino-ci: %v", commands)
	}
	if stepIndex(got.Steps, jobs.SelfRestartPendingStep) >= 0 || stepIndex(got.Steps, "skipped: satisfied by self-restart") >= 0 {
		t.Fatal("config-only push recorded self-restart steps")
	}
}

// A code-only push keeps its self-deploy, and the health wait passes only once
// a new instance answers.
func TestCodeOnlyPushSelfDeploysAndWaitsForNewInstance(t *testing.T) {
	h := newSelfDeployHarness(t, &fakeRemote{})
	got := h.run([]string{"zino-ci"}, []string{"internal/deploy/engine.go"})

	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %q (%s), want succeeded", got.Status, got.Message)
	}
	if commandIndex(h.remote.commands(), "deploy-self.sh") < 0 {
		t.Fatal("code-only push did not self-deploy")
	}
	wait := stepIndex(got.Steps, "wait for zino-ci health")
	if wait < 0 || got.Steps[wait].Status != jobs.StepSucceeded {
		t.Fatalf("health wait step missing or failed: %+v", got.Steps)
	}
	if out := got.Steps[wait].Output; !strings.Contains(out, `instance_id changed from "old-instance" to "new-instance"`) {
		t.Fatalf("health wait output = %q, want it to show the instance change", out)
	}
}

// The stale-health case from production: the old process keeps answering
// 200 OK. That must never satisfy the self-deploy wait.
func TestSelfDeployHealthWaitIgnoresOldProcess(t *testing.T) {
	h := newSelfDeployHarness(t, &fakeRemote{})
	h.remote.restartNever = true
	got := h.run([]string{"zino-ci"}, []string{"internal/deploy/engine.go"})

	if got.Status != jobs.StatusFailed {
		t.Fatalf("status = %q, want failed: only the pre-deploy instance ever answered", got.Status)
	}
	wait := stepIndex(got.Steps, "wait for zino-ci health")
	if wait < 0 || got.Steps[wait].Status != jobs.StepFailed {
		t.Fatalf("health wait step missing or not failed: %+v", got.Steps)
	}
	if out := got.Steps[wait].Output; !strings.Contains(out, "instance_id unchanged") {
		t.Fatalf("health wait output = %q, want it to say the old instance is still answering", out)
	}
}

// Self-restart targets run last even when other targets on the checkout sort
// after them, and their checkout runs after the job's other checkouts.
func TestSelfRestartOrdering(t *testing.T) {
	cfg := &config.Config{Targets: map[string]config.Target{
		"a-self":    {Checkout: "self", SelfRestart: true},
		"b-other":   {Checkout: "self"},
		"c-reload":  {Checkout: "self", SatisfiedBySelfRestart: true},
		"elsewhere": {Checkout: "other"},
	}}
	order := orderSelfRestartTargets(cfg, []string{"a-self", "b-other", "c-reload"})
	if strings.Join(order.normal, ",") != "b-other" || strings.Join(order.restart, ",") != "a-self" || strings.Join(order.satisfied, ",") != "c-reload" {
		t.Fatalf("order = %+v", order)
	}
	// Without a restart in the job, the reload target is an ordinary target.
	order = orderSelfRestartTargets(cfg, []string{"c-reload"})
	if strings.Join(order.normal, ",") != "c-reload" || len(order.satisfied) != 0 {
		t.Fatalf("config-only order = %+v", order)
	}
	checkouts := selfRestartCheckoutsLast(cfg, []string{"a-self", "elsewhere"}, []string{"other", "self", "zzz"})
	if strings.Join(checkouts, ",") != "other,zzz,self" {
		t.Fatalf("checkouts = %v, want self-restart checkout last", checkouts)
	}
}
