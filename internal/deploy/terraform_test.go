package deploy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
)

func terraformTarget() config.Target {
	return config.Target{Checkout: "test", Executor: "terraform", AllowedRefs: []string{"main"}, Terraform: &config.Terraform{Root: "monitoring", Image: "registry/ci@" + testDigest, EnvFile: "/etc/terraform/test.env", StateKey: "test"}}
}

func TestTerraformCommand(t *testing.T) {
	target := terraformTarget()
	for _, apply := range []bool{false, true} {
		target.Terraform.Apply = apply
		cmd, err := TerraformCommand(target, "/srv/repo", "main", testRevision, "zino-terraform-test")
		if err != nil {
			t.Fatal(err)
		}
		for _, required := range []string{"git rev-parse HEAD", testRevision, "600:0", "test ! -L", "realpath", "--read-only", "--tmpfs /work", "dst=/src,readonly", "-lockfile=readonly", "-lock-timeout=5m", "-detailed-exitcode", "-out=/work/tfplan", "sensitive output suppressed", "state-check"} {
			if !strings.Contains(cmd, required) {
				t.Errorf("missing %q", required)
			}
		}
		if got := strings.Contains(cmd, "run apply terraform apply"); got != apply {
			t.Fatalf("apply present = %v, want %v", got, apply)
		}
		// Apply must only ever run after the plan's detailed-exitcode gate.
		if apply && strings.Index(cmd, "run apply") < strings.Index(cmd, "-detailed-exitcode") {
			t.Fatal("apply before plan")
		}
	}
	for _, ref := range []string{"feature-x", "refs/heads/main", "master"} {
		if _, err := TerraformCommand(target, "/srv/repo", ref, testRevision, "zino-terraform-test"); err == nil {
			t.Fatalf("accepted %s", ref)
		}
	}
	if _, err := TerraformCommand(target, "/srv/repo", "main", "moving-head", "zino-terraform-test"); err == nil {
		t.Fatal("accepted unpinned revision")
	}
}

func TestTerraformFailureCleansContainerAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	store := jobs.NewMemoryStore()
	job, err := store.Create(ctx, jobs.Job{Repo: "test", Status: jobs.StatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	cleaned := 0
	remote := &ctxRemote{handler: func(callCtx context.Context, command string) (string, error) {
		if strings.Contains(command, "docker run") {
			cancel()
			return "terraform plan failed; sensitive output suppressed", errors.New("exit 1")
		}
		if strings.HasPrefix(command, "docker stop") {
			cleaned++
			if callCtx.Err() != nil {
				t.Error("cleanup inherited cancellation")
			}
			if !strings.Contains(command, "SIGINT") || !strings.Contains(command, "docker rm -f") {
				t.Error("missing graceful stop or removal")
			}
		}
		return "", nil
	}}
	engine := NewEngine(nil, store, remote)
	err = engine.executeTerraform(ctx, job.ID, "test", "main", testRevision, "tf", terraformTarget(), config.Host{Address: "test"}, "/srv/repo")
	if err == nil || cleaned != 1 {
		t.Fatalf("error=%v cleanups=%d", err, cleaned)
	}
}

func TestTerraformCheckoutUsesJobRevision(t *testing.T) {
	store := jobs.NewMemoryStore()
	job, _ := store.Create(t.Context(), jobs.Job{Repo: "test", Status: jobs.StatusRunning})
	remote := &ctxRemote{}
	engine := NewEngine(nil, store, remote)
	if err := engine.syncCheckout(t.Context(), job.ID, "test", "test", config.Host{}, "/srv/repo", "main", testRevision); err != nil {
		t.Fatal(err)
	}
	if !hasCommandPrefix(remote.commands, "git reset --hard '"+testRevision+"'") {
		t.Fatal(remote.commands)
	}
	remote.commands = nil
	if err := engine.syncCheckout(t.Context(), job.ID, "test", "test", config.Host{}, "/srv/repo", "main", "missing"); err == nil || len(remote.commands) != 0 {
		t.Fatal("missing revision did not fail before mutation")
	}
}

// Exercise the shell control flow: every failed phase must stop before apply,
// and even deliberately secret-bearing tool errors must stay out of job output.
// The plan phase uses -detailed-exitcode: 2 means changes (apply proceeds),
// 0 means no changes (apply skipped), and anything else fails the script
// before show/summary/apply can run.
func TestTerraformScriptFailsClosedWithoutLeakingOutput(t *testing.T) {
	allPhases := []string{"fmt", "init", "validate", "plan", "show", "apply"}
	cases := []struct {
		name      string
		failPhase string // FAIL_PHASE for the fake terraform tool
		planRC    string // PLAN_RC for the fake terraform tool
		want      []string
	}{
		{"plan reports changes and apply runs", "", "2", allPhases},
		{"plan reports no changes so apply is skipped", "", "0", []string{"fmt", "init", "validate", "plan", "show"}},
		{"fmt failure stops before init", "fmt", "2", []string{"fmt"}},
		{"init failure stops before validate", "init", "2", []string{"fmt", "init"}},
		{"validate failure stops before plan", "validate", "2", []string{"fmt", "init", "validate"}},
		{"failed plan never reaches show or apply", "plan", "1", []string{"fmt", "init", "validate", "plan"}},
		{"show failure stops before apply", "show", "2", []string{"fmt", "init", "validate", "plan", "show"}},
		{"apply failure fails the script", "apply", "2", allPhases},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			work := filepath.Join(dir, "work")
			src := filepath.Join(dir, "src")
			bin := filepath.Join(dir, "bin")
			for _, p := range []string{work, src, bin} {
				if err := os.Mkdir(p, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(src, ".terraform.lock.hcl"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			tools := map[string]string{
				"terraform": `#!/bin/sh
printf '%s\n' "$1" >> "$EVENTS"
echo 'SENSITIVE-TEST-CREDENTIAL'
if [ "$1" = "$FAIL_PHASE" ]; then exit 1; fi
if [ "$1" = "plan" ]; then exit "$PLAN_RC"; fi
`,
				"curl": "#!/bin/sh\nexit 0\n",
				"node": "#!/bin/sh\necho '{\"create\":0,\"update\":0,\"delete\":0,\"import\":0}'\n",
			}
			for name, script := range tools {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			script := strings.ReplaceAll(strings.ReplaceAll(terraformScript(true), "/work", work), "/src", src)
			command := exec.CommandContext(t.Context(), "sh", "-c", script)
			command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "EVENTS="+filepath.Join(dir, "events"), "FAIL_PHASE="+tc.failPhase, "PLAN_RC="+tc.planRC, "TF_HTTP_LOCK_METHOD=POST", "TF_HTTP_UNLOCK_METHOD=DELETE")
			for _, key := range []string{"TF_VAR_grafana_url", "TF_VAR_grafana_auth", "TF_HTTP_ADDRESS", "TF_HTTP_LOCK_ADDRESS", "TF_HTTP_UNLOCK_ADDRESS", "TF_HTTP_USERNAME", "TF_HTTP_PASSWORD"} {
				command.Env = append(command.Env, key+"=test")
			}
			out, err := command.CombinedOutput()
			if strings.Contains(string(out), "SENSITIVE-TEST-CREDENTIAL") {
				t.Fatalf("credential leaked: %s", out)
			}
			if (err != nil) != (tc.failPhase != "") {
				t.Fatalf("fail_phase=%q err=%v output=%s", tc.failPhase, err, out)
			}
			events, err := os.ReadFile(filepath.Join(dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Fields(string(events)); !slices.Equal(got, tc.want) {
				t.Fatalf("phases=%v want=%v", got, tc.want)
			}
		})
	}
}
