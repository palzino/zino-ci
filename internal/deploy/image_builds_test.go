package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
)

const (
	testRevision     = "0123456789abcdef0123456789abcdef01234567"
	testImage        = "gitea.palvir.dev/palzino/obs"
	testDigest       = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testRepoDigests  = `["gitea.palvir.dev/palzino/obs@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]`
	testOverridePath = "/tmp/tmp.Zx81kQ"
)

// imageBuildOutput returns canned successful outputs for the image build flow.
func imageBuildOutput(command string) (string, bool) {
	switch {
	case command == "git rev-parse HEAD":
		return testRevision + "\n", true
	case strings.HasPrefix(command, "docker image inspect"):
		return testRepoDigests + "\n", true
	case command == "mktemp":
		return testOverridePath + "\n", true
	}
	return "", false
}

// errUnhandled lets a ctxRemote handler fall through to the default outputs.
var errUnhandled = errors.New("unhandled")

type ctxRemote struct {
	commands []string
	handler  func(ctx context.Context, command string) (string, error)
}

func (r *ctxRemote) Run(ctx context.Context, host config.Host, workdir, command string) (string, error) {
	r.commands = append(r.commands, command)
	if r.handler != nil {
		if output, err := r.handler(ctx, command); !errors.Is(err, errUnhandled) {
			return output, err
		}
	}
	if strings.Contains(command, "config --services") {
		return "grafana\nloki\ntelegram-agent\n", nil
	}
	if output, ok := imageBuildOutput(command); ok {
		return output, nil
	}
	return "ok", nil
}

func imageBuildTarget() config.Target {
	return config.Target{
		Checkout:        "obs-stack",
		Executor:        "git-compose",
		ComposeFile:     "docker-compose.yml",
		AllowedServices: []string{"grafana", "loki", "telegram-agent"},
		ServicePaths: map[string][]string{
			"loki":           {"loki/**"},
			"telegram-agent": {"telegram-agent/**"},
		},
		ImageBuilds: []config.ImageBuild{{
			Service:  "telegram-agent",
			Context:  "telegram-agent",
			Image:    testImage,
			Platform: "linux/amd64",
		}},
	}
}

func runImageBuildCompose(t *testing.T, target config.Target, changedPaths, pre []string, remote *ctxRemote) (jobs.Job, error) {
	t.Helper()
	store := jobs.NewMemoryStore()
	job, err := store.Create(t.Context(), jobs.Job{Repo: "obs", Ref: "main", Status: jobs.StatusRunning})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}
	engine := NewEngine(nil, store, remote)
	runErr := engine.executeGitCompose(t.Context(), job.ID, "obs", "obs-prometheus", target, config.Host{Address: "obs"}, "/srv/obs", changedPaths, pre, trace.SpanFromContext(t.Context()))
	got, _, err := store.Get(t.Context(), job.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	return got, runErr
}

func hasCommandPrefix(commands []string, prefix string) bool {
	for _, command := range commands {
		if strings.HasPrefix(command, prefix) {
			return true
		}
	}
	return false
}

func TestGitComposeBuildsPushesAndPinsDigest(t *testing.T) {
	t.Parallel()

	remote := &ctxRemote{}
	job, err := runImageBuildCompose(t, imageBuildTarget(), []string{"telegram-agent/src/index.ts"}, nil, remote)
	if err != nil {
		t.Fatalf("executeGitCompose() error = %v", err)
	}

	tagged := testImage + ":" + testRevision
	want := []string{
		"docker compose -f 'docker-compose.yml' config --services 2>/dev/null",
		"git rev-parse HEAD",
		"docker build --platform 'linux/amd64' --label 'org.opencontainers.image.revision=" + testRevision + "' -t '" + tagged + "' 'telegram-agent'",
		"docker push '" + tagged + "'",
		"docker image inspect --format '{{json .RepoDigests}}' '" + tagged + "'",
		"mktemp",
		`printf '%s\n' '{"services":{"telegram-agent":{"image":"` + testImage + "@" + testDigest + `"}}}' > '` + testOverridePath + "'",
		"docker compose -f 'docker-compose.yml' -f '" + testOverridePath + "' up -d --pull always telegram-agent",
		"rm -f -- '" + testOverridePath + "'",
	}
	if strings.Join(remote.commands, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s\nwant:\n%s", strings.Join(remote.commands, "\n"), strings.Join(want, "\n"))
	}

	var pinned bool
	for _, step := range job.Steps {
		if step.Name == "image pinned telegram-agent" &&
			strings.Contains(step.Output, "revision="+testRevision) &&
			strings.Contains(step.Output, "image="+testImage+"@"+testDigest) {
			pinned = true
		}
	}
	if !pinned {
		t.Fatalf("expected image pinned step with revision and digest; steps=%#v", job.Steps)
	}
}

func TestGitComposeSkipsImageBuildForUnselectedServices(t *testing.T) {
	t.Parallel()

	remote := &ctxRemote{}
	if _, err := runImageBuildCompose(t, imageBuildTarget(), []string{"loki/config.yaml"}, nil, remote); err != nil {
		t.Fatalf("executeGitCompose() error = %v", err)
	}
	want := []string{
		"docker compose -f 'docker-compose.yml' config --services 2>/dev/null",
		"docker compose -f 'docker-compose.yml' up -d loki",
	}
	if strings.Join(remote.commands, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s", strings.Join(remote.commands, "\n"))
	}
}

func TestGitComposeSkipsImageBuildForRemovedService(t *testing.T) {
	t.Parallel()

	remote := &ctxRemote{handler: func(_ context.Context, command string) (string, error) {
		if strings.Contains(command, "config --services") {
			return "grafana\nloki\n", nil
		}
		return "", errUnhandled
	}}
	_, err := runImageBuildCompose(t, imageBuildTarget(), []string{"docker-compose.yml"}, []string{"grafana", "loki", "telegram-agent"}, remote)
	if err != nil {
		t.Fatalf("executeGitCompose() error = %v", err)
	}
	if hasCommandPrefix(remote.commands, "docker build") || hasCommandPrefix(remote.commands, "git rev-parse") {
		t.Fatalf("removed service must not be built: %q", remote.commands)
	}
	last := remote.commands[len(remote.commands)-1]
	if last != "docker compose -f 'docker-compose.yml' up -d --remove-orphans grafana loki" {
		t.Fatalf("compose up = %q", last)
	}
}

func TestGitComposeWithoutImageBuildsIsUnchanged(t *testing.T) {
	t.Parallel()

	target := imageBuildTarget()
	target.ImageBuilds = nil
	remote := &ctxRemote{}
	if _, err := runImageBuildCompose(t, target, []string{"telegram-agent/src/index.ts"}, nil, remote); err != nil {
		t.Fatalf("executeGitCompose() error = %v", err)
	}
	want := []string{
		"docker compose -f 'docker-compose.yml' config --services 2>/dev/null",
		"docker compose -f 'docker-compose.yml' up -d --pull always telegram-agent",
	}
	if strings.Join(remote.commands, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s", strings.Join(remote.commands, "\n"))
	}
}

func TestGitComposeImageBuildFailuresStopBeforeComposeUp(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		handler   func(command string) (string, error)
		wantStep  string
		forbidden string
	}{
		{
			name: "non-hex revision",
			handler: func(command string) (string, error) {
				if command == "git rev-parse HEAD" {
					return "HEAD; rm -rf /\n", nil
				}
				return "", errUnhandled
			},
			forbidden: "docker build",
		},
		{
			name: "uppercase revision",
			handler: func(command string) (string, error) {
				if command == "git rev-parse HEAD" {
					return strings.ToUpper(testRevision), nil
				}
				return "", errUnhandled
			},
			forbidden: "docker build",
		},
		{
			name: "build fails",
			handler: func(command string) (string, error) {
				if strings.HasPrefix(command, "docker build") {
					return "bun test failed", errors.New("exit status 1")
				}
				return "", errUnhandled
			},
			wantStep:  "image build telegram-agent",
			forbidden: "docker push",
		},
		{
			name: "push fails",
			handler: func(command string) (string, error) {
				if strings.HasPrefix(command, "docker push") {
					return "denied", errors.New("exit status 1")
				}
				return "", errUnhandled
			},
			wantStep:  "image push telegram-agent",
			forbidden: "docker image inspect",
		},
		{
			name: "digest for other repository",
			handler: func(command string) (string, error) {
				if strings.HasPrefix(command, "docker image inspect") {
					return `["gitea.palvir.dev/palzino/obs-evil@sha256:` + strings.Repeat("b", 64) + `"]`, nil
				}
				return "", errUnhandled
			},
			forbidden: "mktemp",
		},
		{
			name: "digest with injected suffix",
			handler: func(command string) (string, error) {
				if strings.HasPrefix(command, "docker image inspect") {
					return `["` + testImage + "@" + testDigest + `' ; rm -rf / '"]`, nil
				}
				return "", errUnhandled
			},
			forbidden: "mktemp",
		},
		{
			name: "invalid mktemp path",
			handler: func(command string) (string, error) {
				if command == "mktemp" {
					return "/tmp/x'; rm -rf /", nil
				}
				return "", errUnhandled
			},
			forbidden: "printf",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			remote := &ctxRemote{handler: func(_ context.Context, command string) (string, error) {
				return tc.handler(command)
			}}
			job, err := runImageBuildCompose(t, imageBuildTarget(), []string{"telegram-agent/src/index.ts"}, nil, remote)
			if err == nil {
				t.Fatal("executeGitCompose() error = nil, want failure")
			}
			if hasCommandPrefix(remote.commands, tc.forbidden) {
				t.Fatalf("unexpected %q after failure: %q", tc.forbidden, remote.commands)
			}
			if hasCommandPrefix(remote.commands, "docker compose -f 'docker-compose.yml' -f") ||
				slicesContainsSubstring(remote.commands, "up -d") {
				t.Fatalf("compose up ran after image failure: %q", remote.commands)
			}
			if tc.wantStep != "" {
				var failed bool
				for _, step := range job.Steps {
					if step.Name == tc.wantStep && step.Status == jobs.StepFailed {
						failed = true
					}
				}
				if !failed {
					t.Fatalf("expected failed step %q; steps=%#v", tc.wantStep, job.Steps)
				}
			}
		})
	}
}

func slicesContainsSubstring(values []string, substr string) bool {
	for _, value := range values {
		if strings.Contains(value, substr) {
			return true
		}
	}
	return false
}

func TestGitComposeRemovesOverrideWhenWriteFails(t *testing.T) {
	t.Parallel()

	remote := &ctxRemote{handler: func(_ context.Context, command string) (string, error) {
		if strings.HasPrefix(command, "printf") {
			return "disk full", errors.New("exit status 1")
		}
		return "", errUnhandled
	}}
	if _, err := runImageBuildCompose(t, imageBuildTarget(), []string{"telegram-agent/src/index.ts"}, nil, remote); err == nil {
		t.Fatal("executeGitCompose() error = nil, want write failure")
	}
	if slicesContainsSubstring(remote.commands, "up -d") {
		t.Fatalf("compose up ran after override write failure: %q", remote.commands)
	}
	if got := remote.commands[len(remote.commands)-1]; got != "rm -f -- '"+testOverridePath+"'" {
		t.Fatalf("last command = %q, want override removal", got)
	}
	if n := strings.Count(strings.Join(remote.commands, "\n"), "rm -f --"); n != 1 {
		t.Fatalf("override removed %d times, want once", n)
	}
}

func TestGitComposeRemovesOverrideAfterCancelledComposeUp(t *testing.T) {
	t.Parallel()

	store := jobs.NewMemoryStore()
	job, err := store.Create(t.Context(), jobs.Job{Repo: "obs", Ref: "main", Status: jobs.StatusRunning})
	if err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var cleanupCtxErr error = errors.New("cleanup not run")
	remote := &ctxRemote{handler: func(runCtx context.Context, command string) (string, error) {
		switch {
		case strings.Contains(command, " up -d "):
			cancel()
			return "", context.Canceled
		case strings.HasPrefix(command, "rm -f --"):
			cleanupCtxErr = runCtx.Err()
			return "", nil
		}
		return "", errUnhandled
	}}
	engine := NewEngine(nil, store, remote)
	err = engine.executeGitCompose(ctx, job.ID, "obs", "obs-prometheus", imageBuildTarget(), config.Host{Address: "obs"}, "/srv/obs", []string{"telegram-agent/src/index.ts"}, nil, trace.SpanFromContext(ctx))
	if err == nil {
		t.Fatal("executeGitCompose() error = nil, want cancellation")
	}
	if cleanupCtxErr != nil {
		t.Fatalf("cleanup context error = %v, want live context", cleanupCtxErr)
	}
}

func TestSelectRepoDigest(t *testing.T) {
	t.Parallel()

	other := "sha256:" + strings.Repeat("c", 64)
	cases := []struct {
		name    string
		output  string
		want    string
		wantErr bool
	}{
		{name: "exact repository", output: testRepoDigests, want: testDigest},
		{name: "ignores other repositories", output: `["registry.other/obs@` + other + `","` + testImage + "@" + testDigest + `"]`, want: testDigest},
		{name: "duplicate entries", output: `["` + testImage + "@" + testDigest + `","` + testImage + "@" + testDigest + `"]`, want: testDigest},
		{name: "ambiguous digests", output: `["` + testImage + "@" + testDigest + `","` + testImage + "@" + other + `"]`, wantErr: true},
		{name: "repository prefix only", output: `["` + testImage + "-evil@" + testDigest + `"]`, wantErr: true},
		{name: "uppercase hex", output: `["` + testImage + "@sha256:" + strings.Repeat("A", 64) + `"]`, wantErr: true},
		{name: "short digest", output: `["` + testImage + "@sha256:abc" + `"]`, wantErr: true},
		{name: "non sha256 algorithm", output: `["` + testImage + "@sha512:" + strings.Repeat("a", 64) + `"]`, wantErr: true},
		{name: "empty list", output: `[]`, wantErr: true},
		{name: "null", output: `null`, wantErr: true},
		{name: "not json", output: "Error: No such image", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := selectRepoDigest(tc.output, testImage)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("selectRepoDigest() = %q, want error", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("selectRepoDigest() = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
