# zino-ci

`zino-ci` is a lightweight deployment control plane for a small, known estate of services.

It runs as a single Go service on a central VM, accepts authenticated webhook-style requests or polls configured GitHub branches, maps changes to predefined deployment targets, executes those targets over SSH, records the results, and exposes a small web UI for run history.

This project is intentionally not a generic CI/CD platform. It does not run arbitrary user-supplied commands. It dispatches approved actions for approved services on approved hosts.

## Why It Exists

Many small self-hosted environments end up with deployments spread across:

- manual SSH sessions
- handwritten Makefiles
- repo-specific shell snippets
- one-off deployment docs

`zino-ci` turns that into one control surface:

- one config file
- one HTTP entrypoint
- one job history
- one set of executor types

## Features

- Config-driven host, repo, checkout, and target inventory
- Shared-token authenticated webhook ingress
- Outbound GitHub polling for explicitly configured repo branches (no public ingress required)
- Hot config reload with last-good-config fallback
- **Path-based planning**: only targets whose `watch_paths` intersect the webhook’s changed-file list are rebuilt or deployed
- Branch/ref allowlists with glob support such as `feature-*`
- Checkout-level and target-level locking
- SSH-based remote execution
- Multiple executor types (including `systemd-build` for Ubuntu hosts with existing systemd units)
- Recorded job history with step-level logs
- Server-rendered dashboard and job detail pages
- JSON APIs for jobs and job detail
- Native MCP server (`/mcp`) so agents can list jobs and inspect their status

## Path-based rebuilds and deploys

Deployments are driven by **which paths changed** in the push payload, not by “always run everything.”

### Where changed paths come from

The planner collects paths from:

- `commits[*].added`, `commits[*].modified`, `commits[*].removed`
- the same three fields on `head_commit`, if present

Paths are de-duplicated and sorted. **If this list is empty**, no target matches and the job is recorded as `no-op` (nothing is executed). Callers that omit file lists—common with minimal GitHub Actions payloads—will see `no-op` until they send real path data (for example from `git diff`).

### How a target is selected

For each target:

1. The target’s checkout must belong to the **same repo** as the webhook (`checkouts.<name>.repo` matches the configured repo key whose `name` equals `repository.name` from the payload).
2. At least one changed path must match **at least one** `watch_paths` pattern.
3. That path must **not** match any `ignore_paths` pattern (ignored paths do not count as a match).

If multiple paths change, **any** qualifying path is enough to include the target. Multiple targets can match a single push (for example ZinoHub changes under both `zinohub/**` and `stack/downloading/download-webhook-api/**` trigger `zinohub` on the Alpine checkout and `broker-api` on the Ubuntu checkout in one job).

### Path pattern syntax

Patterns are evaluated in `internal/planner`:

| Pattern | Meaning |
|--------|---------|
| `**` | Matches any path (typical for “this whole checkout is one deploy unit,” e.g. Compose stacks). |
| `some/prefix/**` | Matches the directory itself and anything under it (`some/prefix` or `some/prefix/...`). |
| Anything else | Go’s `path.Match` rules (`*`, `?`, `[...]`), evaluated against the full path string from the webhook. |

`allowed_refs` uses the same matcher: list entries can be exact branch names or globs like `feature-*`.

### Ref normalization

`refs/heads/main` becomes `main`. Other refs (for example `refs/tags/v1.0`) are normalized with the last path segment (`v1.0`). The result must appear in the repo’s `allowed_refs`.

### Execution grouping

Matched targets are grouped by **checkout**. For each checkout (in sorted order):

1. If `sync_mode` is not `none`, the repo at `cwd` is synced to the webhook ref (`git fetch`, `git checkout <ref>`, `git reset --hard origin/<ref>`, `git rev-parse HEAD`).
2. Each matched target on that checkout runs in sorted target name order.

`rollout_groups` are computed for **recording** on the job (which named rollout touched at least one matched target). They do not change execution order today.

## Systemd units and `systemd-build`

This repository does **not** ship systemd unit files (`.service`, `.path`, `.timer`). You maintain units on the target host as you already do for production.

`systemd-build` is the executor for **build a binary in the git workdir, swap it into place, restart a systemd-managed service**. It runs whatever commands you put in config over SSH.

### Required config

Validation (`internal/config`) requires:

- `service` — human-oriented name of the unit (e.g. `broker.service`); required for schema consistency alongside other build executors.
- `workdir` — directory on the remote host where `build_steps` run (usually the app subdirectory inside the checkout).
- `build_steps` — non-empty list (e.g. `go build -o temp .`).
- `deploy_steps` — non-empty list; typically **only** file moves that replace the running binary while the service is stopped.
- `service_control.stop` and `service_control.start` — full shell commands, often `sudo systemctl stop …` / `sudo systemctl start …` when SSH logs in as a non-root user.

### Execution order (important)

For `systemd-build`, the engine runs:

1. All `build_steps` (while the service may still be running).
2. `service_control.stop` (single step).
3. All `deploy_steps`.
4. `service_control.start` (single step).

So **do not** put `systemctl stop`/`start` inside `deploy_steps` for this executor; use `service_control` so stop/start bracket the binary swap.

### Comparison with `openrc-build`

`openrc-build` runs `build_steps` then **only** `deploy_steps`. On Alpine/OpenRC hosts, stop/start/rename commands normally live inside `deploy_steps` (e.g. `service myapp stop`, `mv temp main`, `service myapp start`). There is no separate `service_control` block.

### Example (from `config.yml`)

The `broker-api` target uses Ubuntu + systemd: build in `stack/downloading/download-webhook-api`, stop `broker.service`, swap the binary, start the service again via `sudo systemctl`.

## Current executor types

- `docker-compose` — run configured `steps` in `workdir` (often pull / down / up).
- `openrc-build` — `build_steps` then `deploy_steps` (typically includes OpenRC `service` commands).
- `systemd-build` — `build_steps`, then `service_control.stop`, `deploy_steps`, then `service_control.start`.
- `file-sync` — `cp` (and optional `chmod`) for small artifact-style deploys.
- `build-sync` — `build_steps`, then `cp`/optional `chmod` for built artifacts that are not services.
- `nginx-git` — `config_test_command` then `reload_command` from the checkout `cwd` (after git sync). With `certbot_domain_suffix`, also installs certificates for new service configs and pushes Certbot's config edits back to Git (see below).
- `git-compose` — after sync, reconciles Compose from checkout `cwd`. `allowed_services` is a permission ceiling. Path hits under `service_paths` do a scoped `up -d` (no orphan prune). Compose-file / `reconcile_all_paths` changes do a topology reconcile: `desired = compose config --services ∩ allowed_services`, then `up -d --remove-orphans <desired>`; removed services are audited on the job and allowlist drift is warned.

## LAN image builds for Compose

`git-compose` targets can declare `image_builds` for approved services:

```yaml
image_builds:
  - service: telegram-agent
    context: telegram-agent
    image: gitea.palvir.dev/palzino/obs
    platform: linux/amd64
```

The build runs over SSH on the checkout host after git sync, under the checkout
lock. Only selected services are built; changing Loki does not rebuild the
Telegram agent. After Docker builds successfully, zino-ci pushes `<image>:<sha>`,
reads the registry digest, and supplies `<image>@sha256:...` through a temporary
Compose override. Job steps record the source revision and digest. The override
is removed after Compose finishes. Build or push failure prevents `compose up`.

OBS builds on obs-a (`192.168.0.243`) with its existing Docker registry login.
Its multi-stage Dockerfile runs frozen dependency installation, type checking,
and unit tests before producing the runtime image. GitHub Actions retains code
checks but no registry publishing or deployment callbacks. Registry credentials
stay in the host's Docker configuration, outside git and job logs.

## Target HTTP hooks

Targets can define local HTTP hooks around executor work:

- `pre_http` — one-shot requests before the executor runs.
- `pre_wait_http` — polling checks before the executor runs.
- `post_wait_http` — polling checks after the executor succeeds.
- `post_http` — one-shot requests after post-wait checks succeed.

Wait hooks support `expect_json_bool` for a top-level boolean response field, such as ZinoHub's `safe_to_stop` deployment status.

`post_wait_http` checks also support `expect_json_changed: <field>`. The field is read from the same URL before the target deploys, and the check passes only once a different non-empty value answers. Use it with `instance_id` so a restarted service's old process cannot satisfy its own health check. Targets marked `self_restart: true` (zino-ci itself) require it, run last in their job, and make `satisfied_by_self_restart: true` targets on the same checkout redundant. See [PHASE0-SELF-DEPLOY.md](PHASE0-SELF-DEPLOY.md#self-restart-and-config-reload-in-one-job-zdx-58).

## Architecture

```mermaid
flowchart LR
  A["Git Provider / CI"] --> B["zino-ci API"]
  B --> C["Planner"]
  C --> D["Job Store (Postgres)"]
  C --> E["Execution Engine"]
  E --> F["SSH"]
  F --> G["Docker Host"]
  F --> H["Alpine / OpenRC Host"]
  F --> I["Ubuntu / systemd Host"]
  F --> J["Nginx Host"]
  B --> K["Web UI / JSON API"]
  D --> K
```

Runtime model:

- `zino-ci` runs on one VM
- webhooks or CI jobs call the VM over HTTP
- the VM connects outward to managed hosts over SSH
- hosts do not run local agents

## What it manages today

The sample `config.yml` models:

- Docker Compose deployments on a dedicated host
- Alpine/OpenRC build-and-restart for ZinoHub components
- Ubuntu/systemd build-and-restart (`broker-api`)
- `build-sync` for the qBittorrent completion hook CLI
- Nginx config test + reload
- Selective Compose reconciliation for `obs` via `git-compose`, `service_paths`, and narrow `watch_paths`

Repos referenced there are `ZinoHub` (key `zinohub`), `nginx-config`, `obs`, `zino-ci`, `zinobackups`, `zino-downloader`, and `Zinodex` (key `zinodex`). Names in `repos.*.name` must match the webhook’s `repository.name` exactly.

## Project layout

```text
cmd/server             Main HTTP server (web UI, JSON API, webhook ingress, /mcp)
cmd/validate-config    Config validation CLI
internal/api           HTTP handlers and server-rendered UI
internal/config        Config loading and validation
internal/deploy        Execution engine and SSH runner
internal/jobs          Postgres-backed job store
internal/mcpserver     Read-only MCP server for agent access to job history
migrations/            Versioned SQL schema for the job store
config.yml             Runtime inventory and deployment config (includes database.url)
```

## Quick start

Requirements:

- Go 1.24+
- SSH access from the `zino-ci` VM to all managed hosts
- a configured `config.yml` including `database.url` (Postgres)
- `ZINO_DEPLOY_TOKEN` set in the environment

Validate the config:

```bash
go run ./cmd/validate-config -config config.yml
```

Run the server:

```bash
export ZINO_DEPLOY_TOKEN='replace-me'
go run ./cmd/server -config config.yml
```

By default it listens on `:8080`.

Hot reload the config without restarting the process:

```bash
curl -X POST http://localhost:8080/api/config/reload \
  -H 'Authorization: Bearer replace-me'
```

If the new config is invalid, the reload is rejected and the service keeps the last known good configuration.

## UI and API

HTML routes:

- `GET /`
- `GET /jobs/{id}`
- `GET /healthz`

JSON routes:

- `GET /api/jobs`
- `GET /api/jobs/{id}`
- `POST /api/config/reload`

Webhook ingress:

- `POST /webhooks/gitea` — accepts any caller that sends a compatible JSON body (name is historical).

Successful webhook handling returns **202 Accepted** with the created job (`planned`, `no-op`, or after persistence of a `rejected`-status job for planner errors, **400** with the stored job). Auth failures return **401**.

### MCP server (agents)

`/mcp` speaks the Model Context Protocol over streamable HTTP (stateless), exposing the job store to agents. It is read-only and unauthenticated, matching the trust model of the JSON read APIs.

Tools:

- `list_jobs` — newest-first job summaries. Optional `status` (`planned`, `running`, `succeeded`, `failed`, `no-op`, `rejected`), exact `repo`, and `limit` (default 25, max 200).
- `get_job` — one job by `id` with changed paths, targets, rollout groups, timing, and per-step command output.

Wire an agent client (opencode example):

```json
"mcp": {
  "zino-ci": {
    "type": "remote",
    "url": "http://192.168.0.243:8080/mcp"
  }
}
```

The web UI includes:

- job counts by status
- active run visibility
- detailed execution timeline
- per-step output
- authenticated retries from failed-job details, with each attempt kept in history

## Config model

Top-level config sections:

- `server`
- `auth`
- `hosts`
- `repos`
- `checkouts`
- `targets`
- `rollout_groups`

### Hosts

Hosts define the SSH surface. `capabilities` is **documentation for operators** today; the dispatcher does not enforce it.

```yaml
hosts:
  alpine-zinohub:
    address: 192.168.0.33
    transport: ssh
    user: root
    capabilities: [git, openrc, script]
```

### Repos

Repos define the source identity and allowed refs:

```yaml
repos:
  obs:
    provider: github
    name: obs
    allowed_refs:
      - master
      - feature-*
```

`allowed_refs` supports glob-style matching (same rules as path patterns where applicable).

### Checkouts

Checkouts represent a repo at a specific path on a specific host:

```yaml
checkouts:
  zinohub-alpine:
    repo: zinohub
    host: alpine-zinohub
    cwd: /root/zinohub
    sync_mode: git
```

Default `sync_mode` is `git` if omitted.

Supported `sync_mode` values:

- `git` — sync with `git fetch` / `checkout` / `reset --hard` to `origin/<ref>` before targets run.
- `none` — skip git sync; only executor steps run (used when the host directory is not updated by this dispatcher, e.g. some Docker-only checkouts).

### Targets

Targets define what can run when paths match.

**OpenRC-style** (stop/start inside `deploy_steps`):

```yaml
targets:
  zinohub:
    checkout: zinohub-alpine
    executor: openrc-build
    service: zinohub
    workdir: /root/zinohub/zinohub
    watch_paths:
      - zinohub/**
    ignore_paths:
      - zinohub/deployment-procedure.md
    build_steps:
      - go build -o temp .
    deploy_steps:
      - service zinohub stop
      - mv main main.backup
      - mv temp main
      - service zinohub start
```

**systemd-style** (stop/start via `service_control`):

```yaml
targets:
  broker-api:
    checkout: zinohub-ubuntu
    executor: systemd-build
    service: broker.service
    workdir: /home/nino/zinohub/stack/downloading/download-webhook-api
    watch_paths:
      - stack/downloading/download-webhook-api/**
    ignore_paths:
      - stack/downloading/download-webhook-api/deployment-procedure.md
    build_steps:
      - go build -o temp .
    deploy_steps:
      - mv download-webhook-api download-webhook-api.backup
      - mv temp download-webhook-api
    service_control:
      stop: sudo systemctl stop broker.service
      start: sudo systemctl start broker.service
```

If no target matches the changed paths, the job is recorded as `no-op` and no SSH commands run.

### Rollout groups

Rollout groups label jobs when a ref + repo group had any matched target:

```yaml
rollout_groups:
  zinohub-main:
    repo: zinohub
    ref: main
    targets:
      - zinohub
      - broker-api
      - completed-download-script
```

## How planning works

When a push-style request arrives:

1. The request token is validated (`auth.webhook_header` / `webhook_token_env` / optional `webhook_token_prefix`).
2. The repo is resolved: `repository.name` must equal some `repos.*.name`.
3. The ref is normalized from values like `refs/heads/main`.
4. The normalized ref is checked against `allowed_refs`.
5. Changed paths are collected from commits (and optional `head_commit`).
6. Each target’s `watch_paths` and `ignore_paths` are evaluated.
7. Matching targets are grouped by checkout.
8. A job is recorded as `rejected` (planner error), `no-op` (no targets), or `planned`.
9. `planned` jobs are executed in the background.

## How execution works

For Git-backed checkouts, the sync sequence is:

1. `git fetch --all --prune`
2. `git checkout <ref>`
3. `git reset --hard origin/<ref>`
4. `git rev-parse HEAD`

Then the selected executor runs target-specific commands in `workdir` (or `cwd` for `nginx-git` / `git-compose` steps as implemented).

If a target defines HTTP hooks, `pre_http` and `pre_wait_http` run before executor commands, while `post_wait_http` and `post_http` run only after executor commands succeed.

For checkouts with `sync_mode: none`, the Git sync phase is skipped and the target runs only its configured executor steps.

Job states:

- `planned`
- `running`
- `succeeded`
- `failed`
- `no-op`
- `rejected`

Each job stores:

- repo and ref
- `before` and `after` from the webhook payload (not re-fetched from the remote git host as separate fields)
- changed paths
- matched targets and checkouts
- rollout groups
- execution timestamps
- step-level logs

## Webhook contract

Current auth model:

- header: configured by `auth.webhook_header` (default in sample config: `Authorization`)
- token env var: `ZINO_DEPLOY_TOKEN` (or whatever `webhook_token_env` names)
- accepted formats:
  - `Authorization: Bearer <token>` when `webhook_token_prefix` is `Bearer`
  - raw header value equal to the token

The push payload shape mirrors Gitea/GitHub-style hooks:

- `ref`
- `before`
- `after`
- `repository.name`
- changed paths inside:
  - `commits[*].added`
  - `commits[*].modified`
  - `commits[*].removed`
  - optionally `head_commit`

Example:

```bash
curl -X POST http://localhost:8080/webhooks/gitea \
  -H 'Authorization: Bearer replace-me' \
  -H 'Content-Type: application/json' \
  -d '{
    "ref": "refs/heads/main-release",
    "before": "1111111111111111111111111111111111111111",
    "after": "2222222222222222222222222222222222222222",
    "repository": {
      "name": "ZinoHub",
      "full_name": "palzino/ZinoHub"
    },
    "commits": [
      {
        "modified": [
          "zinohub/main.go"
        ]
      }
    ]
  }'
```

The same auth header is used for `POST /api/config/reload`.

## GitHub polling (ZDX-29 Phase 1)

The sample config polls `palzino/zino-ci` branch `main` and `palzino/obs` branch
`master` every 60 seconds. It reuses the path planner, Postgres job history, and deploy
executors. Only repos with explicit `poll_refs` are polled:

```yaml
github_poller:
  enabled: true
  interval_seconds: 60
  token_env: ZINO_GITHUB_TOKEN

repos:
  zino-ci:
    provider: github
    owner: palzino
    name: zino-ci
    allowed_refs: [main]
    poll_refs: [main]
  obs:
    provider: github
    owner: palzino
    name: obs
    allowed_refs: [master]
    poll_refs: [master]
```

Set `ZINO_GITHUB_TOKEN` in the service environment for private repositories
(**Contents: read**). Public repositories can be polled without a token, subject
to GitHub's unauthenticated rate limit. Conditional ETag requests avoid fetching
unchanged branch data. Config and token values use the existing runtime reload
mechanism.

`poll_workflow` optionally names an Actions workflow file. Before deploying a
new SHA, the poller requires its latest `push` run for that branch and SHA to
complete successfully. Missing, queued, running, failed, or cancelled runs leave
the cursor unchanged; a successful rerun can unblock it. This requires **Actions:
read** in addition to **Contents: read**. OBS has no workflow gate: its Telegram-agent image is built and pushed inside
the LAN before Compose runs, using the checkout host's Docker login.

The cursor is the newest non-rejected persisted job's `after` SHA per repo and
branch, including earlier webhook jobs. With no history, the first poll records
a baseline `no-op`; subsequent changes produce `github-poll` jobs. Active jobs
on that branch finish before the next deployment is planned. API/persistence
failures retry on the next interval without moving the cursor. Renames include
both paths. Force-push divergence and comparisons reaching GitHub's 300-file
limit stop with an error to avoid incomplete path planning. Failed deploys are
recorded without automatically retrying the same SHA.

See [self-deployment bootstrap](PHASE0-SELF-DEPLOY.md) for the one manual install
needed to give the existing service polling support and the live cutover checks.
Other repositories opt in individually; `allowed_refs` alone does not enable
polling.

## GitHub Actions usage

`zino-ci` can be triggered from GitHub Actions as the CD step after a successful build.

Important detail:

- the planner matches on **changed paths**
- GitHub Actions should compute changed paths with `git diff` (or equivalent) and send them in `commits` / `head_commit`
- sending commit metadata without `added`, `modified`, or `removed` arrays will produce a `no-op`

The live zino-ci and OBS deployments use outbound polling; their deployment callbacks have been removed.

## Nginx example

If you place `zino-ci` behind Nginx, make sure the auth header is preserved:

```nginx
location /webhooks/gitea {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Authorization $http_authorization;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
}
```

## Security model

Current design assumptions:

- private or controlled network
- one central VM
- SSH key access to known hosts
- shared token for ingress (webhook and config reload); read surfaces — dashboard, JSON APIs, and `/mcp` — are unauthenticated
- callers cannot supply arbitrary commands

This keeps the blast radius smaller than a generic remote command runner, but it is still a privileged internal control plane.

## Automatic nginx certificates

The `nginx-reload` target enables `certbot_domain_suffix: palvir.dev`.
Add a new root-level `.conf` file with an HTTP server block, literal
`server_name` values under that zone, and the internal upstream. Use one service
per file; aliases in that file share a certificate. Leave TLS directives to
Certbot. Files already containing `ssl_certificate` are skipped for issuance.
Adding aliases to an existing TLS file is not automatically provisioned.

The executor checks nginx, runs noninteractive Certbot with Cloudflare DNS
validation and the nginx installer, checks nginx again, then reloads. Only
modifications to tracked root-level `.conf` files can be staged and committed.
The host pushes a normal, non-forced commit to the deployed branch. The resulting
webhook may run one more deployment, which skips installed configs and produces
no further commit. Existing daily Certbot renewals stay in place.

The host needs an existing Certbot account, the Cloudflare DNS plugin and
credentials/defaults in `/etc/letsencrypt/cli.ini`, and Git credentials with
write access to the config repository. Certificates, keys, and credentials stay
outside Git. No commands or domains are accepted from webhook fields.

Before syncing, the executor refuses dirty checkouts, another checked-out
branch, and local commits absent from the remote branch. If Certbot or a push
fails, its edits/commit remain on the host and the next deploy stops before
resetting them. Reconcile and push those changes before retrying; concurrent
upstream pushes are never overwritten.

## Current limitations

- No native GitHub webhook signature verification
- No native Gitea HMAC verification
- Reloading `server.listen_address` does not move the already-running HTTP listener; that still requires a process restart
- No retry queue
- No rollback automation
- No cancellation API
- In-memory locks only
- JSON-backed job store, not SQLite
- The webhook path name is still `/webhooks/gitea` even when used by non-Gitea callers
- Host `capabilities` are not enforced by the engine

## Roadmap

Likely next improvements:

- provider-neutral or provider-specific webhook endpoints
- GitHub `X-Hub-Signature-256` verification
- better Git safety and preflight checks
- filtering/search in the UI
- optional SQLite persistence if usage grows

## Observability

`zino-ci` exports OpenTelemetry traces, metrics, and logs to an OTLP HTTP collector (Alloy in the sample `obs` stack).

### Configuration

`config.yml` `obs` section:

```yaml
obs:
  service_name: zino-ci
  service_version: 1.0.0
  environment: prod
  otel_collector_host: 192.168.0.243
  otel_collector_port: "4319"
  trace_sample_rate: 1.0
```

`OTEL_EXPORTER_OTLP_ENDPOINT` overrides the host/port from config when set (for example `http://192.168.0.243:4319`). Standard `OTEL_*` resource attributes from the environment are merged via `resource.WithFromEnv()`.

### Signals

| Signal | Path | Notes |
|--------|------|-------|
| Traces | `/v1/traces` | HTTP ingress (`otelhttp`), webhook span, async `deploy.job` → `deploy.checkout` / `deploy.target` / `deploy.step` / HTTP hooks |
| Metrics | `/v1/metrics` | Job and step counters, duration histograms, active jobs gauge, per-target completion metrics |
| Logs | `/v1/logs` | Text stderr + OTLP via `otelslog`; trace correlation from request context |

### Key metrics

- `zino_ci_active_jobs` — gauge of running deployments
- `zino_ci_jobs_completed_total{repo,status}` — executed job outcomes (succeeded/failed)
- `zino_ci_jobs_terminal_total{repo,status}` — jobs that never ran (rejected, no-op)
- `zino_ci_job_duration_seconds` — end-to-end job time
- `zino_ci_targets_completed{repo,target,executor,status}` — per-target outcomes
- `zino_ci_target_duration_seconds` — per-target latency by executor
- `zino_ci_steps_completed_total{repo,scope,target,checkout,step,status}` — step-level success/failure
- `zino_ci_webhook_requests_total{provider,repo,result}` — webhook ingress outcomes
- `zino_ci_deploy_lock_wait_seconds{lock_type,name}` — time blocked waiting for checkout/target locks

Job API responses and `/jobs/{id}` include a `trace_id` field parsed from the stored traceparent for Tempo/Loki drill-down.

Grafana dashboard and alert rules live under `monitoring/` (Terraform). PRs plan; pushes to `main` apply via `.github/workflows/monitoring.yml` (HTTP backend, same pattern as obs).

### Debugging workflow

**From a failed job ID:**
```logql
{service="zino-ci"} | json | job_id="<id>"
```

**Recent failures (also on the Grafana dashboard):**
```logql
{service="zino-ci"} | json | message=~"deployment_step_failed|deployment_job_failed|webhook_rejected"
```

**From `trace_id` on the job API → Tempo:**
```
{ resource.service.name = "zino-ci" && trace.trace_id = "<trace_id>" }
```

**Webhook ingress issues:**
```logql
{service="zino-ci"} | json | message=~"webhook_" | repo="ZinoHub"
```

### Trace propagation

Webhook handling injects W3C `traceparent` into each job record. Background execution continues that trace. Outbound deployment HTTP hooks inject trace context into request headers so downstream services can join the same trace when instrumented.

## Development

Run tests:

```bash
go test ./...
```

The codebase is small and intentionally straightforward. The easiest way to understand it is:

1. read `config.yml`
2. read `internal/planner`
3. read `internal/deploy`
4. run the server and inspect `/`

## Status

`zino-ci` is already usable as a deployment dispatcher today. The remaining work is mostly hardening and provider-specific polish, not basic architecture.

## LAN Terraform

The `terraform` executor runs approved Grafana roots in the digest-pinned
`go-ci` image on obs-a. `terraform-obs` watches `grafana-dashboards/**` on OBS
`master`; `terraform-zino-ci` watches `monitoring/**` on zino-ci `main`. Other
branches cannot select these targets. Each target requires one exact
`allowed_refs` branch, a relative `terraform.root`, an immutable `image`, an
absolute `env_file` outside the checkout, and a stable `state_key`. `apply`
defaults to false for plan-only onboarding.

Credentials live in `/etc/zino-ci/terraform/{obs,zino-ci}.env` on obs-a, owned
by root with mode 0600. Files use Docker env-file syntax, without `export`.
Required variables are `TF_VAR_grafana_url`, `TF_VAR_grafana_auth`,
`TF_HTTP_ADDRESS`, `TF_HTTP_LOCK_ADDRESS`, `TF_HTTP_UNLOCK_ADDRESS`,
`TF_HTTP_USERNAME`, `TF_HTTP_PASSWORD`, `TF_HTTP_LOCK_METHOD=POST`, and
`TF_HTTP_UNLOCK_METHOD=DELETE`. Keep the existing backend addresses: the
executor refuses missing or empty state rather than creating a replacement.

Jobs pin the checkout to the triggering SHA, hold the checkout and state locks,
and run fmt, readonly-lockfile init, validate, saved-plan creation and (when
enabled) apply of that same plan. Backend locking remains enabled with a five
minute lock timeout. The source mount is read-only. Temporary provider data,
backend metadata and sensitive plans stay in container tmpfs and are removed
with the container. Cancellation interrupts Terraform before forced cleanup;
a backend lock left by a host crash still requires normal operator inspection
and recovery, never automatic force-unlock.

Job output includes the source SHA, image digest, phase results and aggregate
create/update/delete/import counts. Raw Terraform output is suppressed because
provider errors and plans can contain credentials. After fixing the cause,
open the failed job and choose **Retry deployment**, or submit a new commit
affecting that Terraform root. Polling does not retry failed deployments automatically.

The retry button asks for the existing deployment webhook token and uses it
for one authenticated request; it does not save the token. Retries create a new
job linked to the failed record, preserving the original logs. All original
targets run again, including targets that previously succeeded, using current
configuration and branch permissions. Git-synced checkouts retry the recorded
commit when available; legacy jobs without a recorded commit use the current
branch, and checkouts with sync disabled use their existing contents. A queued
or running retry prevents another retry of the same source job.

API clients can also `POST /api/jobs/{id}/retry` with the configured webhook
authentication header. Only failed jobs are eligible. A successful request
returns HTTP 202 with the new job and a `Location` header for its detail page;
HTTP 409 indicates an active retry or a job/configuration that is no longer
eligible. Manual retries do not rewind the GitHub poller's cursor.

GitHub Terraform workflows perform credential-free formatting, backend-disabled
initialization and validation on pull requests. They no longer access LAN state,
upload saved plans or apply. Authenticated plans run on obs-a after merge to the
approved deployment branch; PRs do not receive a live-state plan. Provider
updates must explicitly update the committed lock file (including linux_amd64
checksums); the deployment executor never upgrades providers.
