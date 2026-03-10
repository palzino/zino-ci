# zino-ci

`zino-ci` is a lightweight deployment control plane for a small, known estate of services.

It runs as a single Go service on a central VM, accepts authenticated webhook-style requests, maps them to predefined deployment targets, executes those targets over SSH, records the results, and exposes a small web UI for run history.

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
- Hot config reload with last-good-config fallback
- Path-based planning from repo events to deployment targets
- Branch/ref allowlists with glob support such as `feature-*`
- Checkout-level and target-level locking
- SSH-based remote execution
- Multiple executor types
- Recorded job history with step-level logs
- Server-rendered dashboard and job detail pages
- JSON APIs for jobs and job detail

## Current Executor Types

- `docker-compose`
- `openrc-build`
- `systemd-build`
- `file-sync`
- `nginx-git`
- `git-compose`

## Architecture

```mermaid
flowchart LR
  A["Git Provider / CI"] --> B["zino-ci API"]
  B --> C["Planner"]
  C --> D["Job Store (.data/jobs.json)"]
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

## What It Manages Today

The current config models:

- Docker Compose deployments
- Alpine/OpenRC build-and-restart services
- Ubuntu/systemd build-and-restart services
- file sync artifacts
- Nginx config test + reload
- repo-backed Compose reconciliation for `obs`

The current estate in `config.yml` includes:

- `marketplays`
- `ZinoHub`
- `nginx-config`
- `obs`

## Project Layout

```text
cmd/server             Main HTTP server
cmd/validate-config    Config validation CLI
internal/api           HTTP handlers and server-rendered UI
internal/config        Config loading and validation
internal/planner       Repo/ref/path matching
internal/deploy        Execution engine and SSH runner
internal/jobs          File-backed job store
config.yml             Runtime inventory and deployment config
.data/jobs.json        Local persisted job history
```

## Quick Start

Requirements:

- Go 1.24+
- SSH access from the `zino-ci` VM to all managed hosts
- a configured `config.yml`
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

- `POST /webhooks/gitea`

The current web UI includes:

- job counts by status
- active run visibility
- detailed execution timeline
- per-step output

## Config Model

Top-level config sections:

- `server`
- `auth`
- `hosts`
- `repos`
- `checkouts`
- `targets`
- `rollout_groups`

### Hosts

Hosts define the SSH surface:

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
  marketplays:
    provider: github
    name: marketplays
    allowed_refs:
      - main
      - feature-*
```

`allowed_refs` supports glob-style matching.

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

Supported `sync_mode` values:

- `git`
- `none`

Use `sync_mode: none` when the target host is not a Git checkout and should only run deployment commands. `marketplays` is currently modeled this way.

### Targets

Targets define what can actually run:

```yaml
targets:
  zinohub:
    checkout: zinohub-alpine
    executor: openrc-build
    workdir: /root/zinohub/zinohub
    watch_paths:
      - zinohub/**
    ignore_paths:
      - zinohub/deployment-procedure.md
    build_steps:
      - go build -o temp .
    deploy_steps:
      - service zinohub stop
      - mv zinohub zinohub.backup
      - mv temp zinohub
      - service zinohub start
```

Targets are matched by changed paths. If no target matches, the job is recorded as `no-op`.

### Rollout Groups

Rollout groups provide a higher-level grouping for a repo/ref combination:

```yaml
rollout_groups:
  zinohub-main:
    repo: zinohub
    ref: main
    targets:
      - zinohub
      - x-downloader-api
      - broker-api
      - completed-download-script
```

## How Planning Works

When a push-style request arrives:

1. The request token is validated.
2. The repo is resolved from `repository.name`.
3. The ref is normalized from values like `refs/heads/main`.
4. The normalized ref is checked against `allowed_refs`.
5. Changed paths are collected.
6. Each target's `watch_paths` and `ignore_paths` are evaluated.
7. Matching targets are grouped by checkout.
8. A job is recorded as `rejected`, `no-op`, or `planned`.
9. Planned jobs are executed in the background.

## How Execution Works

For Git-backed checkouts, the current sync sequence is:

1. `git fetch --all --prune`
2. `git checkout <ref>`
3. `git reset --hard origin/<ref>`
4. `git rev-parse HEAD`

Then the selected executor runs target-specific commands.

For checkouts with `sync_mode: none`, the Git sync phase is skipped and the target runs only its configured executor steps.

Current job states:

- `planned`
- `running`
- `succeeded`
- `failed`
- `no-op`
- `rejected`

Each job stores:

- repo and ref
- before and after SHAs
- changed paths
- matched targets and checkouts
- rollout groups
- execution timestamps
- step-level logs

## Webhook Contract

Current auth model:

- header: `Authorization`
- token env var: `ZINO_DEPLOY_TOKEN`
- accepted formats:
  - `Authorization: Bearer <token>`
  - `Authorization: <token>`

The current push payload model expects:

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
    "ref": "refs/heads/main",
    "before": "1111111111111111111111111111111111111111",
    "after": "2222222222222222222222222222222222222222",
    "repository": {
      "name": "ZinoHub",
      "full_name": "palzino/ZinoHub"
    },
    "commits": [
      {
        "modified": [
          "stack/downloading/x-downloader-api/main.go"
        ]
      }
    ]
  }'
```

The same auth header is also used for `POST /api/config/reload`.

## GitHub Actions Usage

`zino-ci` can be triggered from GitHub Actions as the CD step after a successful build.

Important detail:

- the planner matches on changed paths
- GitHub Actions should compute changed paths with `git diff` and send them
- sending commit metadata without `added`, `modified`, or `removed` arrays will produce a `no-op`

This makes Actions a good fit for repos like `marketplays` where CI runs on GitHub and deployment happens elsewhere.

## Nginx Example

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

## Security Model

Current design assumptions:

- private or controlled network
- one central VM
- SSH key access to known hosts
- shared token for ingress
- callers cannot supply arbitrary commands

This keeps the blast radius smaller than a generic remote command runner, but it is still a privileged internal control plane.

## Current Limitations

- No native GitHub webhook signature verification
- No native Gitea HMAC verification
- Reloading `server.listen_address` does not move the already-running HTTP listener; that still requires a process restart
- No retry queue
- No rollback automation
- No cancellation API
- In-memory locks only
- JSON-backed job store, not SQLite
- `nginx-certbot` automation is not implemented
- The webhook path name is still `/webhooks/gitea` even when used by non-Gitea callers

## Roadmap

Likely next improvements:

- provider-neutral or provider-specific webhook endpoints
- GitHub `X-Hub-Signature-256` verification
- better Git safety and preflight checks
- richer `git-compose` behavior
- filtering/search in the UI
- optional SQLite persistence if usage grows
- guarded `nginx-certbot` support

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
