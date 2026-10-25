# Implementation Plan

> **Historical document.** The `x-downloader-api` target (OpenRC service
> `download-api-go`) shown below was retired in ZDX-53 (2026-10-25): the service
> was replaced by the direct-download agent inside zino-server and is no longer
> in `config.yml`. References to it here are kept as the original v1 design.

## Goal

Build a secure deployment dispatcher for known services.

It should:

- accept token-authenticated webhook requests from Gitea
- map a repo event to predefined targets
- execute approved deployment actions on known hosts over SSH
- record what ran, on which host, against which ref, and whether it succeeded

This is not a generic CI/CD platform.
It is a repo-aware deployment control plane for your current estate.

## Assumptions

- v1 uses SSH, not host agents
- v1 is a single service with a local config file
- v1 runs on a dedicated VM with inbound webhook/API access and outbound SSH access to managed hosts
- Gitea is the main webhook source
- shared code dependency analysis is out of scope
- path matching is enough for `ZinoHub`
- `obs` uses host-local `.env` and repo-controlled version pins
- Nginx new-domain automation is higher risk than the other targets

## V1 Scope

Include in v1:

- shared-token-protected webhook endpoint for Gitea push events
- YAML config loader and validation
- SSH execution on known hosts
- target locking and checkout locking
- job status and structured logs
- these executor families:
  - `docker-compose`
  - `openrc-build`
  - `systemd-build`
  - `git-compose`
  - `nginx-git`
  - `file-sync`

Defer from v1:

- host agents
- UI/dashboard
- secret management
- rollback automation
- multi-step approvals UI
- Nginx `certbot` automation for new domains

## Recommended Implementation Stack

Use Go for the service.

Reasons:

- produces a single deployable binary
- strong fit for SSH, HTTP, YAML, and concurrent job execution
- consistent with the rest of your environment
- easier long-term ops than a Python service with more runtime packaging

Recommended internal storage:

- SQLite for jobs, runs, and audit metadata
- structured file logging to stdout and a local log file

SQLite is enough for v1 and gives you queryable history without adding infrastructure.

## Architecture

The runtime flow should be:

1. receive webhook
2. authenticate request
3. resolve repo/ref/event into affected targets
4. group targets by checkout
5. acquire locks
6. sync each checkout once
7. execute target-specific deployment steps
8. persist results and emit logs

Deployment topology:

- the dispatcher runs on a central VM
- Gitea sends webhooks to that VM
- the VM connects outward over SSH to managed hosts
- managed hosts do not need to run local agents in v1

Core modules:

- `api`: HTTP routes and webhook handling
- `auth`: shared-token webhook validation
- `config`: load and validate YAML config
- `planner`: map events to targets/checkouts
- `locks`: target and checkout locks
- `ssh`: remote command execution
- `executors`: typed deploy logic
- `jobs`: persistence and status tracking
- `logging`: structured audit output

## Config Direction

The current `config.yml` is good as an estate inventory.
For implementation, it should evolve slightly so repo-driven targets can be resolved cleanly.

Recommended runtime schema:

```yaml
hosts:
  alpine-zinohub:
    address: 192.168.0.33
    transport: ssh
    user: root
    capabilities: [git, openrc, script]

repos:
  zinohub:
    provider: gitea
    name: ZinoHub
    allowed_refs: [main]

checkouts:
  zinohub-alpine:
    repo: zinohub
    host: alpine-zinohub
    cwd: /root/zinohub

  zinohub-ubuntu:
    repo: zinohub
    host: ubuntu-qbit
    cwd: /home/nino/zinohub

targets:
  zinohub:
    checkout: zinohub-alpine
    executor: openrc-build
    service: zinohub
    workdir: /root/zinohub/zinohub
    watch_paths:
      - zinohub/**
    build_steps:
      - go build -o temp .
    deploy_steps:
      - service zinohub stop
      - mv zinohub zinohub.backup
      - mv temp zinohub
      - service zinohub start

  x-downloader-api:
    checkout: zinohub-alpine
    executor: openrc-build
    service: download-api-go
    workdir: /root/zinohub/stack/downloading/x-downloader-api
    watch_paths:
      - stack/downloading/x-downloader-api/**

  broker-api:
    checkout: zinohub-ubuntu
    executor: systemd-build
    service: broker.service
    workdir: /home/nino/zinohub/stack/downloading/download-webhook-api
    watch_paths:
      - stack/downloading/download-webhook-api/**

  completed-download-script:
    checkout: zinohub-ubuntu
    executor: file-sync
    workdir: /home/nino/zinohub/stack/downloading/on-complete-script
    watch_paths:
      - stack/downloading/on-complete-script/**
    sync_files:
      - completed_download_script.py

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

## Why `repos` and `checkouts` Matter

This is the main refinement from the current config.

`ZinoHub` is one logical repo, but it exists as separate checkouts on multiple hosts:

- `/root/zinohub` on `192.168.0.33`
- `/home/nino/zinohub` on `192.168.2.10`

The dispatcher should lock and sync per checkout, not just per target and not just per repo.

That gives correct behavior for a single webhook:

- one push event for repo `ZinoHub`
- changed paths determine affected targets
- Alpine checkout syncs once, then deploys affected Alpine targets
- Ubuntu checkout syncs once, then deploys affected Ubuntu targets

## Webhook Behavior

For Gitea push events:

1. validate shared webhook token
2. extract repo name, branch/ref, before SHA, after SHA
3. reject refs not allowed by config
4. compute changed files from the webhook payload
5. match changed files to `watch_paths`
6. resolve affected targets
7. group those targets by checkout
8. run one sync per checkout
9. deploy only the matched targets

For `ZinoHub`, this means:

- changes only under `stack/downloading/x-downloader-api/**` rebuild only `x-downloader-api`
- changes only under `zinohub/**` rebuild only `zinohub`
- changes to both paths rebuild both
- changes under `stack/downloading/download-webhook-api/**` rebuild `broker-api`

If no target matches, the job should be recorded as a no-op.

## Sync Strategy

For repo-driven targets, sync must happen at the checkout level.

Recommended sync sequence:

1. `git fetch`
2. verify target ref is allowed
3. verify working tree is clean unless the target explicitly allows dirty state
4. `git checkout <ref>`
5. fast-forward to the requested commit
6. capture resulting commit SHA

Do not rely on plain `git pull`.
The dispatcher should explicitly control the requested ref and final commit.

## Executor Design

### `docker-compose`

Use for `marketplays`.

Behavior:

- run configured steps in target `cwd`
- capture stdout/stderr
- record resulting commit or tag if present in the request

### `openrc-build`

Use for `zinohub` and `x-downloader-api`.

Behavior:

- sync checkout
- run build steps in the target workdir
- stop service
- rotate current binary to backup
- move new binary into place
- start service

### `systemd-build`

Use for `broker-api`.

Behavior:

- sync checkout
- run build steps in the target workdir
- stop service with configured `sudo systemctl` commands
- rotate binary
- move new binary into place
- start service with configured `sudo systemctl` commands

Ubuntu targets should explicitly model their service-control commands in config.
For your estate, that means `nino` connects over SSH and uses `sudo` for systemd operations because root SSH is disabled.

### `git-compose`

Use for `obs`.

Behavior:

- sync checkout to allowed ref
- optionally pull allowed services
- run `docker compose up -d <service>`
- record the resolved image digest after deployment

### `nginx-git`

Use for Nginx config sync and reload only.

Behavior:

- sync repo
- test config with `nginx -t`
- reload or restart Nginx

`nginx-certbot` should be phase 2, not v1.

### `file-sync`

Use for passive artifacts like `completed-download-script`.

Behavior:

- sync checkout
- copy or install allowlisted files to their destination path
- optionally apply metadata steps like `chmod`
- do not treat the target as a long-running service

## Locking Model

Use two lock scopes:

- checkout lock
- target lock

Rules:

- only one sync per checkout at a time
- only one deployment per target at a time
- one job can deploy multiple targets on the same checkout after one sync

This prevents races like:

- two webhook jobs both trying to `git pull` the same host checkout
- one target restarting while another build is replacing binaries in the same tree

## API Surface

Recommended v1 endpoints:

- `POST /webhooks/gitea`
- `GET /jobs`
- `GET /jobs/:id`
- `GET /healthz`

The request should never send arbitrary commands.

## Security Model

Required controls:

- one shared secret token for Gitea webhooks
- allowlisted refs per repo
- allowlisted domains for any future certbot flow
- no arbitrary command execution from request payloads
- SSH keys restricted to known hosts

Recommended webhook auth contract:

- Gitea sends a shared token header such as `X-Zino-Deploy-Token`
- the dispatcher compares it to a configured secret
- mismatches are rejected immediately
- inbound access can also be restricted at the VM or reverse proxy layer

Nice-to-have, but not required for v1:

- per-target secrets
- approval workflows
- mTLS between systems

## Persistence and Observability

Persist for each job:

- trigger type
- repo
- ref
- commit SHA
- changed paths
- affected targets
- host/checkouts touched
- started/finished timestamps
- success/failure
- step output

SQLite tables should include:

- `jobs`
- `job_targets`
- `job_steps`
- `locks`

Log format should be structured JSON.

## Repository Layout

Recommended project structure:

```text
cmd/server/main.go
internal/api/
internal/auth/
internal/config/
internal/executors/
internal/jobs/
internal/locks/
internal/planner/
internal/ssh/
internal/store/
config.example.yml
```

## Delivery Phases

### Phase 1: Foundation

Build:

- config loader and schema validation
- host, repo, checkout, target models
- basic HTTP server
- job model and SQLite persistence
- structured logging

Exit criteria:

- service starts
- config validates
- dry-run plan can be produced for a webhook payload

### Phase 2: Deploy Engine

Build:

- SSH runner
- checkout sync logic
- locking
- `docker-compose`, `openrc-build`, `systemd-build`, and `file-sync` executors

Exit criteria:

- webhook-driven deploy path is executable end-to-end in a controlled test flow
- deploy works for `marketplays`
- deploy works for `zinohub`
- deploy works for `x-downloader-api`
- deploy works for `broker-api`

### Phase 3: Webhook-Driven Deploys

Build:

- Gitea webhook validation
- changed-path extraction
- target matching by `watch_paths`
- grouped deploy planning by checkout

Exit criteria:

- push to `ZinoHub` only deploys affected targets
- push to `marketplays` deploys `marketplays`
- no-op changes are recorded cleanly

### Phase 4: `obs` and Nginx Sync

Build:

- `git-compose` executor for `obs`
- `nginx-git` executor for config sync/reload
- digest capture for `obs`

Exit criteria:

- push to `obs` can reconcile selected services
- Nginx config sync/reload works from repo changes

### Phase 5: Hardening

Build:

- retry rules
- timeout handling
- improved audit output
- better dry-run support
- cleanup of executor-specific error messages

Exit criteria:

- clear failures
- safe concurrency
- usable audit trail for every job

## First Build Order

The order I would actually implement:

1. config schema and validation
2. job store and logging
3. SSH runner
4. checkout sync abstraction
5. Gitea webhook handler
6. `openrc-build` executor
7. `systemd-build` executor
8. `docker-compose` executor
9. `file-sync` executor
10. path-based planner for `ZinoHub`
11. `git-compose` executor for `obs`
12. `nginx-git` executor

This order gets value quickly and exercises the hardest part early: repo-driven build deployments across multiple hosts.

## Immediate Next Tasks

Before writing service code, do these first:

1. Normalize the config schema to add `repos`, `checkouts`, and `watch_paths`.
2. Encode the Ubuntu `sudo systemctl` service-control commands explicitly in config.
3. Model `completed-download-script` as a `file-sync` artifact target.
4. Defer `nginx-certbot` from the first implementation pass.
5. Implement shared-token webhook auth.
6. Create one dry-run planner command that can answer: "what would this webhook deploy?"

## Bottom Line

The current config is enough to start planning, but the implementation should be built around:

- one central VM control plane
- known hosts
- known checkouts
- known targets
- repo-aware webhook routing
- checkout-level sync
- target-level execution

That gives you a small, credible v1 that matches how your estate actually works.
