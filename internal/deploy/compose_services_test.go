package deploy

import (
	"strings"
	"testing"

	"zino-ci/internal/config"
)

func TestSelectComposeServices(t *testing.T) {
	t.Parallel()

	base := obsTarget()

	tests := []struct {
		name         string
		target       config.Target
		changedPaths []string
		want         []string
		wantErr      string
	}{
		{
			name:         "loki only",
			target:       base,
			changedPaths: []string{"loki/loki-config.yaml"},
			want:         []string{"loki"},
		},
		{
			name:         "telegram-agent only",
			target:       base,
			changedPaths: []string{"telegram-agent/src/foo.ts"},
			want:         []string{"telegram-agent"},
		},
		{
			name:         "multi service",
			target:       base,
			changedPaths: []string{"loki/loki-config.yaml", "prometheus/prometheus.yml"},
			want:         []string{"loki", "prometheus"},
		},
		{
			name:         "compose file reconciles all via select",
			target:       base,
			changedPaths: []string{"docker-compose.yml"},
			want: []string{
				"adguard", "alloy", "cadvisor", "grafana", "loki",
				"mcp-grafana", "nginx", "pgsql", "prometheus",
				"proxmox", "qbittorrent-exporter", "telegram-agent", "tempo",
			},
		},
		{
			name:         "ignored markdown does not select alloy",
			target:       base,
			changedPaths: []string{"loki/loki-config.yaml", "alloy/README.md"},
			want:         []string{"loki"},
		},
		{
			name:         "nested compose basename does not reconcile all",
			target:       base,
			changedPaths: []string{"loki/loki-config.yaml", "docs/docker-compose.yml"},
			want:         []string{"loki"},
		},
		{
			name: "unset service_paths returns all allowed",
			target: config.Target{
				ComposeFile:     "docker-compose.yml",
				AllowedServices: []string{"loki", "alloy"},
			},
			changedPaths: []string{"loki/loki-config.yaml"},
			want:         []string{"alloy", "loki"},
		},
		{
			name:         "mapped but no match errors",
			target:       base,
			changedPaths: []string{"grafana-dashboards/main.tf"},
			wantErr:      "no compose services matched",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := selectComposeServices(tt.target, tt.changedPaths)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("selectComposeServices() error = nil, want %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("selectComposeServices() error = %q, want substring %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("selectComposeServices() error = %v", err)
			}
			assertStrings(t, got, tt.want)
		})
	}
}

func TestPlanComposeReconcile(t *testing.T) {
	t.Parallel()

	base := obsTarget()

	kind, selected, err := planComposeReconcile(base, []string{"loki/loki-config.yaml"})
	if err != nil {
		t.Fatalf("planComposeReconcile() error = %v", err)
	}
	if kind != composeReconcileApply {
		t.Fatalf("kind = %v, want apply", kind)
	}
	assertStrings(t, selected, []string{"loki"})

	kind, selected, err = planComposeReconcile(base, []string{"telegram-agent/src/foo.ts"})
	if err != nil {
		t.Fatalf("planComposeReconcile() error = %v", err)
	}
	if kind != composeReconcileApply {
		t.Fatalf("telegram-agent kind = %v, want apply", kind)
	}
	assertStrings(t, selected, []string{"telegram-agent"})

	kind, selected, err = planComposeReconcile(base, []string{"docker-compose.yml"})
	if err != nil {
		t.Fatalf("planComposeReconcile() error = %v", err)
	}
	if kind != composeReconcileTopology {
		t.Fatalf("kind = %v, want topology", kind)
	}
	if selected != nil {
		t.Fatalf("topology selected = %v, want nil", selected)
	}

	kind, _, err = planComposeReconcile(config.Target{
		ComposeFile:     "docker-compose.yml",
		AllowedServices: []string{"loki"},
	}, []string{"loki/loki-config.yaml"})
	if err != nil {
		t.Fatalf("planComposeReconcile() error = %v", err)
	}
	if kind != composeReconcileTopology {
		t.Fatalf("unset service_paths kind = %v, want topology", kind)
	}
}

func TestIntersectAndDifferenceServices(t *testing.T) {
	t.Parallel()

	assertStrings(t, intersectServices(
		[]string{"loki", "alloy", "qbittorrent-exporter"},
		[]string{"alloy", "loki", "tempo"},
	), []string{"alloy", "loki"})

	assertStrings(t, differenceServices(
		[]string{"loki", "alloy", "qbittorrent-exporter"},
		[]string{"alloy", "loki", "tempo"},
	), []string{"qbittorrent-exporter"})
}

func TestParseComposeServicesIgnoresNoise(t *testing.T) {
	t.Parallel()

	got := parseComposeServices("loki\ntime=\"2026-01-01\" level=warning msg=hi\nalloy\ninvalid name!\n")
	assertStrings(t, got, []string{"alloy", "loki"})
}

func TestComposeUpCommand(t *testing.T) {
	t.Parallel()

	got := composeUpCommand("docker-compose.yml", "", []string{"alloy", "loki"}, true, false)
	want := "docker compose -f 'docker-compose.yml' up -d --remove-orphans alloy loki"
	if got != want {
		t.Fatalf("composeUpCommand() = %q, want %q", got, want)
	}

	got = composeUpCommand("docker-compose.yml", "", []string{"loki"}, false, false)
	want = "docker compose -f 'docker-compose.yml' up -d loki"
	if got != want {
		t.Fatalf("composeUpCommand() = %q, want %q", got, want)
	}

	got = composeUpCommand("docker-compose.yml", "", []string{"telegram-agent"}, false, true)
	want = "docker compose -f 'docker-compose.yml' up -d --pull always telegram-agent"
	if got != want {
		t.Fatalf("composeUpCommand() = %q, want %q", got, want)
	}

	got = composeUpCommand("docker-compose.yml", "/tmp/tmp.abc", []string{"telegram-agent"}, false, true)
	want = "docker compose -f 'docker-compose.yml' -f '/tmp/tmp.abc' up -d --pull always telegram-agent"
	if got != want {
		t.Fatalf("composeUpCommand() = %q, want %q", got, want)
	}
}

func obsTarget() config.Target {
	return config.Target{
		ComposeFile: "docker-compose.yml",
		AllowedServices: []string{
			"alloy", "loki", "tempo", "prometheus", "grafana",
			"mcp-grafana", "telegram-agent", "proxmox", "nginx", "pgsql",
			"qbittorrent-exporter", "adguard", "cadvisor",
		},
		IgnorePaths: []string{"**/*.md", "grafana-dashboards/**"},
		ReconcileAllPaths: []string{
			"docker-compose.yml",
		},
		ServicePaths: map[string][]string{
			"alloy":          {"alloy/**"},
			"loki":           {"loki/**"},
			"tempo":          {"tempo/**"},
			"prometheus":     {"prometheus/**"},
			"grafana":        {"grafana/**"},
			"telegram-agent": {"telegram-agent/**"},
		},
	}
}

func assertStrings(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
