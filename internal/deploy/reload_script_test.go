package deploy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// script/reload-config.sh must authenticate with the service's real token
// (ZINO_DEPLOY_TOKEN, from the environment or the OpenRC env file) rather
// than a hard-coded value, and fail clearly when it cannot find one (ZDX-58).

func reloadScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "script", "reload-config.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func runReloadScript(t *testing.T, env ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	cmd := exec.Command("sh", reloadScriptPath(t))
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func reloadServer(t *testing.T, gotAuth *string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/config/reload" {
			http.NotFound(w, r)
			return
		}
		*gotAuth = r.Header.Get("Authorization")
		if *gotAuth != "Bearer real-token" {
			http.Error(w, "invalid webhook token", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"status":"reloaded"}`))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestReloadScriptHasNoHardcodedToken(t *testing.T) {
	payload, err := os.ReadFile(reloadScriptPath(t))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), "zino-token") {
		t.Fatal("reload-config.sh still contains the hard-coded token")
	}
}

func TestReloadScriptUsesEnvironmentToken(t *testing.T) {
	var gotAuth string
	server := reloadServer(t, &gotAuth)
	out, err := runReloadScript(t, "ZINO_DEPLOY_TOKEN=real-token", "ZINO_CI_URL="+server.URL,
		"ZINO_CI_ENV_FILE="+filepath.Join(t.TempDir(), "absent"))
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	if gotAuth != "Bearer real-token" || !strings.Contains(out, "config reload requested") {
		t.Fatalf("auth=%q output=%q", gotAuth, out)
	}
}

func TestReloadScriptReadsOpenRCEnvFile(t *testing.T) {
	var gotAuth string
	server := reloadServer(t, &gotAuth)
	envFile := filepath.Join(t.TempDir(), "zino-ci")
	content := "export ZINO_GITHUB_TOKEN=\"gh-secret\"\nexport ZINO_DEPLOY_TOKEN=\"real-token\"\n"
	if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runReloadScript(t, "ZINO_CI_URL="+server.URL, "ZINO_CI_ENV_FILE="+envFile)
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	if gotAuth != "Bearer real-token" {
		t.Fatalf("auth=%q output=%q", gotAuth, out)
	}
	if strings.Contains(out, "gh-secret") || strings.Contains(out, "real-token") {
		t.Fatalf("script output leaked a secret: %q", out)
	}
}

func TestReloadScriptFailsClearlyWithoutToken(t *testing.T) {
	out, err := runReloadScript(t, "ZINO_CI_URL=http://127.0.0.1:1",
		"ZINO_CI_ENV_FILE="+filepath.Join(t.TempDir(), "absent"))
	if err == nil {
		t.Fatalf("script succeeded without a token: %s", out)
	}
	if !strings.Contains(out, "ZINO_DEPLOY_TOKEN is not set") {
		t.Fatalf("output = %q, want a clear missing-token message", out)
	}
}

func TestReloadScriptFailsOnRejectedToken(t *testing.T) {
	var gotAuth string
	server := reloadServer(t, &gotAuth)
	out, err := runReloadScript(t, "ZINO_DEPLOY_TOKEN=wrong", "ZINO_CI_URL="+server.URL,
		"ZINO_CI_ENV_FILE="+filepath.Join(t.TempDir(), "absent"))
	if err == nil {
		t.Fatalf("script succeeded with a rejected token: %s", out)
	}
	if strings.Contains(out, "config reload requested") {
		t.Fatalf("script reported success after 401: %q", out)
	}
}
