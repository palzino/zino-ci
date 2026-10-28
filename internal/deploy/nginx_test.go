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
	"zino-ci/internal/planner"
)

type localNginxRunner struct {
	bin      string
	commands []string
}

func (r *localNginxRunner) Run(ctx context.Context, _ config.Host, cwd, command string) (string, error) {
	r.commands = append(r.commands, command)
	cmd := exec.CommandContext(ctx, "sh", "-c", "set -eu; "+command)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "PATH="+r.bin+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestNginxCertbotSyncWithRealGit(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, value string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), mode); err != nil {
			t.Fatal(err)
		}
	}
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	host := filepath.Join(root, "host")
	git(root, "init", "--bare", "--initial-branch=main", origin)
	git(root, "clone", origin, seed)
	write(filepath.Join(seed, "new.conf"), "server { listen 80; server_name new.palvir.dev; location / { proxy_pass http://192.168.0.243:8080; } }\n", 0600)
	write(filepath.Join(seed, "existing.conf"), "server { server_name old.palvir.dev; ssl_certificate /etc/letsencrypt/live/old.palvir.dev/fullchain.pem; }\n", 0600)
	git(seed, "add", ".")
	git(seed, "commit", "-m", "Add service")
	git(seed, "push", "origin", "main")
	git(root, "clone", origin, host)
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	// Simulate only the external installer; all checkout, staging, commit,
	// push, and subsequent deployment commands run against actual Git repos.
	write(filepath.Join(bin, "certbot"), "#!/bin/sh\nset -eu\nprintf '\\n# managed by Certbot\\nssl_certificate /etc/letsencrypt/live/new.palvir.dev/fullchain.pem;\\n' >> new.conf\n", 0700)
	write(filepath.Join(bin, "nginx"), "#!/bin/sh\nexit 0\n", 0700)
	write(filepath.Join(bin, "service"), "#!/bin/sh\nexit 0\n", 0700)
	runner := &localNginxRunner{bin: bin}
	store := jobs.NewMemoryStore()
	job, err := store.Create(ctx, jobs.Job{Repo: "nginx-config", Status: jobs.StatusPlanned})
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(nil, store, runner)
	cfg := &config.Config{
		Hosts:     map[string]config.Host{"nginx": {}},
		Checkouts: map[string]config.Checkout{"nginx": {Host: "nginx", Cwd: host}},
		Targets:   map[string]config.Target{"nginx": {Checkout: "nginx", Executor: "nginx-git", CertbotDomainSuffix: "palvir.dev", ConfigTestCommand: "nginx -t", ReloadCommand: "service nginx restart"}},
	}
	plan := planner.Plan{RepoName: "nginx-config", Ref: "main", Checkouts: []string{"nginx"}, Targets: []string{"nginx"}, ChangedPaths: []string{"new.conf"}}
	deploy := func() error { return engine.execute(ctx, job.ID, plan, cfg) }
	if err := deploy(); err != nil {
		t.Fatal(err)
	}
	if got := git(host, "status", "--porcelain"); got != "" {
		t.Fatalf("dirty host: %s", got)
	}
	if got := git(host, "rev-parse", "HEAD"); got != git(origin, "rev-parse", "main") {
		t.Fatal("Certbot commit was not pushed")
	}
	head := git(host, "rev-parse", "HEAD")
	if err := deploy(); err != nil {
		t.Fatal(err)
	}
	if got := git(host, "rev-parse", "HEAD"); got != head {
		t.Fatal("follow-up deployment generated another commit")
	}
	certbotCalls := 0
	for _, command := range runner.commands {
		if strings.HasPrefix(command, "certbot ") {
			certbotCalls++
		}
	}
	if certbotCalls != 1 {
		t.Fatalf("got %d certificate requests across two deployments", certbotCalls)
	}

	// A dirty installer result must survive the next job's hard reset.
	write(filepath.Join(host, "new.conf"), "uncommitted installer change\n", 0600)
	if err := deploy(); err == nil {
		t.Fatal("dirty host accepted")
	}
	if got := git(host, "diff"); !strings.Contains(got, "uncommitted installer change") {
		t.Fatal("dirty change lost")
	}
	git(host, "restore", "new.conf")

	// Simulate another new service and a rejected write-back push.
	write(filepath.Join(seed, "another.conf"), "server { server_name another.palvir.dev; }\n", 0600)
	git(seed, "pull", "--ff-only")
	git(seed, "add", "another.conf")
	git(seed, "commit", "-m", "Another service")
	git(seed, "push", "origin", "main")
	write(filepath.Join(origin, "hooks", "pre-receive"), "#!/bin/sh\nexit 1\n", 0700)
	write(filepath.Join(bin, "certbot"), "#!/bin/sh\nprintf '\\nssl_certificate /etc/letsencrypt/live/another.palvir.dev/fullchain.pem;\\n' >> another.conf\n", 0700)
	if err := deploy(); err == nil {
		t.Fatal("rejected push accepted")
	}
	unpublished := git(host, "rev-parse", "HEAD")
	if unpublished == git(origin, "rev-parse", "main") {
		t.Fatal("missing unpublished local commit")
	}
	if err := deploy(); err == nil {
		t.Fatal("unpublished commit accepted for reset")
	}
	if got := git(host, "rev-parse", "HEAD"); got != unpublished {
		t.Fatal("unpublished commit lost")
	}
}

func TestNginxCertificateDomains(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          []string
		wantErr       bool
	}{
		{"new aliases", "server_name new.palvir.dev www.palvir.dev; # comment\nserver_name new.palvir.dev;", []string{"new.palvir.dev", "www.palvir.dev"}, false},
		{"installed", "server_name old.palvir.dev; ssl_certificate /cert;", nil, false},
		{"default", "server_name _ 192.168.0.246;", nil, false},
		{"comments", "# server_name ignored.example.org;\nserver_name new.palvir.dev; # ssl_certificate /fake;", []string{"new.palvir.dev"}, false},
		{"multiline", "server_name\n new.palvir.dev\n www.palvir.dev;", []string{"new.palvir.dev", "www.palvir.dev"}, false},
		{"other zone", "server_name new.example.org;", nil, true},
		{"suffix boundary", "server_name evilpalvir.dev;", nil, true},
		{"wildcard", "server_name *.palvir.dev;", nil, true},
		{"regex", "server_name ~^(.+)\\.palvir\\.dev$;", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := nginxCertificateDomains(tc.content, "palvir.dev")
			if (err != nil) != tc.wantErr || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, %v; want %v, error=%v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestNginxChangedConfigsRejectsUnexpectedChanges(t *testing.T) {
	allowed := map[string]bool{"new.conf": true}
	for _, status := range []string{"?? private.key\n", " M certbot/cli.ini\n", " D new.conf\n", "M  new.conf\n", " M unknown.conf\n"} {
		if _, err := nginxChangedConfigs(status, allowed); err == nil {
			t.Fatalf("accepted %q", status)
		}
	}
	files, err := nginxChangedConfigs(" M new.conf\n", allowed)
	if err != nil || !slices.Equal(files, []string{"new.conf"}) {
		t.Fatalf("got %v, %v", files, err)
	}
}

func TestNginxCertbotFailuresDoNotCommitOrPush(t *testing.T) {
	const certbot = "certbot --non-interactive --installer nginx --authenticator dns-cloudflare --redirect --keep-until-expiring -d 'new.palvir.dev'"
	for _, tc := range []struct {
		name, failedCommand, status string
	}{
		{"invalid nginx", "nginx -t", ""},
		{"certbot failure", certbot, ""},
		{"unexpected change", "", "?? private.key\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := &fakeRemote{
				fail: map[string]error{},
				outputs: map[string]string{
					"git ls-files":       "new.conf\n",
					"git show":           "server { server_name new.palvir.dev; }\n",
					"status --porcelain": tc.status,
				},
			}
			if tc.failedCommand != "" {
				remote.fail[tc.failedCommand] = errors.New("failed")
			}
			store := jobs.NewMemoryStore()
			job, err := store.Create(t.Context(), jobs.Job{Repo: "nginx-config", Status: jobs.StatusPlanned})
			if err != nil {
				t.Fatal(err)
			}
			engine := NewEngine(nil, store, remote)
			target := config.Target{Checkout: "nginx", CertbotDomainSuffix: "palvir.dev", ConfigTestCommand: "nginx -t", ReloadCommand: "service nginx restart"}
			if err := engine.executeNginxCertbot(t.Context(), job.ID, "nginx-config", "main", "nginx", target, config.Host{}, "/etc/nginx/http.d"); err == nil {
				t.Fatal("expected failure")
			}
			for _, call := range remote.calls {
				if strings.Contains(call.command, "git add") || strings.Contains(call.command, " commit ") || strings.Contains(call.command, "git push") || call.command == target.ReloadCommand {
					t.Fatalf("unexpected command after failure: %s", call.command)
				}
			}
		})
	}
}
