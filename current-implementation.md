# Current Implementation

Date: 2026-03-08

## Purpose

`zino-ci` is currently a central deployment dispatcher that runs on a VM, accepts authenticated webhook-style HTTP requests, plans deployments from a local YAML config, executes approved actions over SSH on known hosts, records job history locally, and exposes a small web UI plus JSON APIs for run visibility.

This is not a generic CI/CD platform and it does not accept arbitrary remote commands from callers.
It is a config-driven control plane for a fixed set of known services and hosts.

## Current Runtime Model

- One Go service runs centrally on a VM.
- Inbound requests hit the VM over HTTP.
- The service fans out over SSH to managed hosts.
- The service has no host agents.
- Config is loaded from `config.yml`.
- Config can now be hot reloaded from an authenticated endpoint.
- Job history is stored in Postgres (`database.url` in `config.yml`).
- Auth is a shared token carried in the `Authorization` header.

## What Is Implemented Today

### Config and validation

The runtime config schema is implemented and validated.

Top-level sections:

- `server`
- `auth`
- `hosts`
- `repos`
- `checkouts`
- `targets`
- `rollout_groups`

Implemented config semantics:

- host inventory with SSH user and capabilities
- repo inventory with provider, display name, and `allowed_refs`
- branch/ref matching supports glob patterns such as `feature-*`
- host-local checkouts are modeled separately from logical repos
- targets define executor type, working directory, watch paths, and executor-specific steps
- `ignore_paths` is supported to prevent doc-only changes from triggering deployments
- `sync_mode` is supported on checkouts so non-Git deploy surfaces can skip remote Git sync
- config validation CLI exists at `cmd/validate-config`

### Webhook ingestion and planning

Implemented HTTP routes:

- `GET /healthz`
- `GET /`
- `GET /jobs/{id}`
- `GET /api/jobs`
- `GET /api/jobs/{id}`
- `POST /api/config/reload`
- `POST /webhooks/gitea`

Webhook behavior today:

- request must include `Authorization`
- token is validated against `ZINO_DEPLOY_TOKEN`
- `Bearer <token>` and raw `<token>` are both accepted
- request body is decoded into the current push payload model
- repo is resolved by `repository.name`
- ref is normalized from values like `refs/heads/main`
- ref is checked against `allowed_refs`
- changed paths are collected from `commits[*]` and `head_commit`
- changed paths are matched against `watch_paths` and `ignore_paths`
- matched targets are grouped by checkout
- rollout groups are resolved for matching repo/ref/target combinations
- a rejected webhook still creates a recorded job with `status: rejected`
- unmatched but valid changes create a recorded job with `status: no-op`
- matched changes create a job with `status: planned` and then execution starts in the background

Important current detail:

- the endpoint path is still `/webhooks/gitea`, but the payload shape is generic enough that GitHub Actions can call it directly if it sends the expected fields
- native GitHub webhook signature verification is not implemented
- config reload validates a new config before swapping it in, and a bad config leaves the last known good config active

### Execution engine

Execution is implemented and runs asynchronously after a planned job is created.

Current execution behavior:

- job moves from `planned` to `running`
- execution runs in a goroutine
- each job has a 30 minute timeout
- each affected checkout is locked
- each target is also locked
- each checkout is synced once before target execution
- checkouts with `sync_mode: none` skip the Git sync phase
- targets on the same checkout run after that sync
- on failure the job becomes `failed`
- on success the job becomes `succeeded`

Checkout sync sequence today:

1. `git fetch --all --prune`
2. `git checkout <ref>`
3. `git reset --hard origin/<ref>`
4. `git rev-parse HEAD`

Current executor types implemented:

- `docker-compose`
- `openrc-build`
- `systemd-build`
- `file-sync`
- `build-sync`
- `nginx-git`
- `git-compose`

Executor behavior summary:

- `docker-compose`
  Runs configured `steps` in target `workdir`.

- `openrc-build`
  Runs `build_steps` then `deploy_steps`.

- `systemd-build`
  Runs `build_steps`, then `service_control.stop`, then `deploy_steps`, then `service_control.start`.

- `file-sync`
  Copies configured files with `cp` and optionally applies `chmod`.

- `build-sync`
  Runs `build_steps`, then copies configured files with `cp` and optionally applies `chmod`.

- `nginx-git`
  Runs `config_test_command` and then `reload_command`.

- `git-compose`
  Path-scoped apply: `up -d` for `service_paths` matches (intersected with live compose services).
  Topology reconcile (compose-file / `reconcile_all_paths`, or no `service_paths`):
  `desired = compose config --services ∩ allowed_services`, then
  `up -d --remove-orphans <desired>`. Pre/post service lists audit removals;
  allowlist entries missing from compose are recorded as drift warnings.

### Job history and step logging

Persistence is implemented with a Postgres-backed store (`database.url`).

Schema:

- `migrations/000001_jobs.up.sql` (applied on boot via golang-migrate)

On boot:

- One-shot import from `.data/jobs.json` if the `jobs` table is empty (then renamed to `.data/jobs.json.migrated`)
- Stale `planned`/`running` jobs with target `zino-ci` → `succeeded`; other in-flight jobs → `failed`

Job states implemented:

- `planned`
- `running`
- `succeeded`
- `failed`
- `no-op`
- `rejected`

Each job records:

- repo
- ref
- before SHA
- after SHA
- changed paths
- matched targets
- matched checkouts
- matched rollout groups
- start and finish timestamps
- step-by-step output

Each recorded step includes:

- step name
- scope
- command
- step status
- combined output
- started and finished timestamps

### Web UI and APIs

There is a working server-rendered UI.

Current UI characteristics:

- dashboard at `/`
- job detail page at `/jobs/{id}`
- NERV-inspired operations-console styling
- active jobs auto-refresh
- detail page auto-refreshes while job status is `planned` or `running`
- dashboard shows aggregate counts by status
- detail page shows execution timeline and per-step output

Current JSON APIs:

- `/api/jobs`
- `/api/jobs/{id}`

## Current Config Inventory

As of today, the config models:

- 5 hosts
- 4 repos
- 5 checkouts
- 7 targets
- 1 rollout group

### Hosts

- `external-docker-host` at `192.168.1.16`
- `alpine-zinohub` at `192.168.0.33`
- `ubuntu-qbit` at `192.168.2.10`
- `nginx` at `192.168.1.246`
- `obs-a` at `192.168.0.243`

### Repos

- `marketplays`
- `ZinoHub`
- `nginx-config`
- `obs`

### Checkouts

- `marketplays-prod`
- `zinohub-alpine`
- `zinohub-ubuntu`
- `nginx-proxy`
- `obs-stack`

### Targets

- `marketplays`
- `zinohub`
- `broker-api`
- `completed-download-script`
- `nginx-reload`
- `obs-prometheus`

### Rollout groups

- `zinohub-main`

## Important Behavior by Repo

### marketplays

- Executor: `docker-compose`
- Watch paths: `**`
- Allowed refs currently include `main` and `feature-*`
- `marketplays-prod` uses `sync_mode: none` because the remote host is not a Git checkout and only needs Compose-based deploy commands
- Intended use: GitHub Actions can act as CI and then POST to this service as the CD trigger

### ZinoHub

- One logical repo with two host-local checkouts
- Alpine checkout: `zinohub` (the legacy `x-downloader-api` / `download-api-go` target was retired in ZDX-53; direct downloads now run inside zino-server)
- Ubuntu checkout: `broker-api`, `completed-download-script`
- Docs named `deployment-procecdure.md` and `deployment-procedure.md` are ignored for these deploy targets
- `main` and `pgsql` are currently allowed refs
- Single webhook fan-out across multiple checkouts is supported

### nginx-config

- Executor: `nginx-git`
- With `certbot_domain_suffix`, new HTTP-only service files receive certificates through Cloudflare DNS and the nginx installer; nginx is validated and reloaded, and tracked config edits are committed and pushed back.
- Dirty or unpublished host changes block sync; existing TLS files and the daily renewal scheduler are left to Certbot. See README for the one-service-per-file convention and recovery.

### obs

- Config lists provider `github`
- Executor implemented is `git-compose`
- Current target is `obs-prometheus`
- Path changes under service config dirs apply only that Compose service
- `docker-compose.yml` changes topology-reconcile `compose ∩ allowed_services` with `--remove-orphans` (safe service removal; volumes not deleted)

## How A Job Flows Today

1. HTTP request arrives at `/webhooks/gitea`.
   Config reload arrives at `/api/config/reload`.
2. Shared token in `Authorization` is validated.
3. Push payload is decoded.
4. Repo and ref are resolved from config.
5. Changed paths are collected.
6. Matching targets are resolved from `watch_paths` and `ignore_paths`.
7. Job is persisted as `rejected`, `no-op`, or `planned`.
8. If `planned`, background execution starts.
9. Job becomes `running`.
10. Each affected checkout is synced once.
11. Matching targets for that checkout execute.
12. Each step appends output into the job record.
13. Job finishes as `succeeded` or `failed`.
14. UI and JSON APIs reflect current state from Postgres.

## How To Run It

Server:

```bash
export ZINO_DEPLOY_TOKEN='your-token'
go run ./cmd/server -config config.yml
```

Config validation:

```bash
go run ./cmd/validate-config -config config.yml
```

Tests:

```bash
go test ./...
```

## Current Constraints And Known Gaps

These are important for any future agent picking this up.

### Auth and ingress

- shared-token auth only
- no HMAC verification for Gitea
- no GitHub `X-Hub-Signature-256` verification
- no source IP filtering implemented in app
- no user accounts
- no manual deployment endpoint by design

### Execution and orchestration

- execution is in-process only
- no durable work queue
- no retry policy
- no rollback support
- no cancellation API
- no concurrency tuning beyond simple in-memory locks
- lock state is lost if the process restarts

### Git and deploy safety

- checkout sync currently uses `git reset --hard origin/<ref>`
- there is no explicit dirty-working-tree guard before reset
- there is no commit SHA pinning beyond branch/ref sync from webhook data
- executor commands are static from config, but command success validation is only exit-code based
- reloading `server.listen_address` does not move the already-running HTTP listener; that still requires a restart

### Persistence

- jobs are stored in JSON, not SQLite
- this is acceptable for the current single-user, low-frequency deployment assumption
- there is no pagination or retention policy

### Provider support

- only one webhook endpoint exists today
- planner is implemented around the current push payload model
- config can say `provider: github`, but there is no separate provider-specific endpoint yet

### UI

- UI is functional and styled, but still intentionally minimal
- no filtering, searching, or live streaming
- no per-host or per-target dashboards

### Estate-specific gaps

- `obs` `git-compose` selects services via `service_paths`; compose-file changes reconcile the full allowlist

## Design Decisions That Have Been Settled

- central VM control plane over SSH
- no host agents in v1
- shared token auth is sufficient for v1
- no manual deploy endpoints for now
- hot reload should never replace the live config with an invalid config
- JSON job store is acceptable for current usage
- `completed-download-script` is a built CLI artifact, not a service restart
- Ubuntu service control should run as `nino` with `sudo systemctl`
- `ZinoHub` doc-only deployment procedure edits must not trigger deploys
- branch allowlists support wildcard patterns like `feature-*`

## Immediate Goals For The Next Agent

If work resumes later, the highest-value next steps are:

1. Add a provider-neutral or GitHub-specific webhook endpoint with native signature verification.
2. Tighten deploy safety around checkout sync and preflight validation.
3. Improve executor behavior where estate-specific workflows need more than the current generic steps.
4. Add better operational controls to the UI and APIs such as filtering, rerun visibility, and maybe log streaming.
5. Decide whether the current JSON store remains sufficient or whether SQLite becomes necessary later.

## Good First Tasks From Here

Concrete next tasks that can be picked up with minimal context:

- add `/webhooks/github` with `X-Hub-Signature-256` verification
- add provider-neutral naming for the current webhook route
- add dirty-working-tree detection before checkout reset
- add a small version or build-info endpoint for easier operational debugging
- add filtering by status, repo, or target in the UI

## Bottom Line

The system is no longer just a planner.
It is already a working deployment dispatcher with config validation, webhook planning, remote execution, job persistence, and a readable operations UI.

The main missing pieces are hardening, provider-specific webhook support, and estate-specific refinement rather than basic architecture.
