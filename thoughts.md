# Thoughts

## First reaction

This idea makes sense, but I would avoid calling the first version a full CI/CD platform.
What you actually need first is a deployment trigger and execution service:

- receive a webhook or signed HTTP request
- map that request to a known deployment target
- run a safe, predefined action on a known host
- capture logs and success/failure

If that works well, you can grow it into something broader later.

## What looks strong

- The problem is real and specific: deployments are currently spread across SSH, Makefiles, and manually followed docs.
- A single internal service can standardize that without forcing every app into the same deployment model.
- Supporting multiple executors (`docker`, `systemd`, `openrc`, `script`) is practical for your environment.

## Current topology

The shape is clearer now:

- `192.168.1.16` appears to be an Alpine box running Docker Compose workloads
- `192.168.0.33` is an Alpine host
- `192.168.2.10` is an Ubuntu host
- `192.168.1.246` is the Nginx proxy host, with configs stored in a Gitea repo
- `192.168.0.243` runs the `obs` Docker Compose stack and is GitOps-managed

I am assuming `192.168.1.16` is correct and that `192.2168.1.16` was a typo.

That means this is not really a "local runner on one machine" problem anymore.
It is a central dispatch problem across a small, fixed set of hosts.

## Main concern

The request should not contain arbitrary shell details like "run this command on this host".
That turns the service into a remote code execution endpoint.

Instead, requests should identify a pre-registered target, for example:

- app or service name
- environment
- action
- optional version/ref/image tag

Then the server looks up the allowed action from its own config and executes that.

## Recommended MVP

I would scope v1 to:

- one HTTP API
- one config file or directory of target definitions
- one central dispatcher with SSH access to known hosts
- HMAC-signed requests or per-target secret tokens
- predefined host records with allowed executor types
- support for these actions:
  - restart Docker container
  - pull and restart Docker Compose app
  - restart `systemd` service
  - restart `openrc`/Alpine service
  - run a named script from an approved path
- structured logs for each deployment attempt
- per-target locking so the same service cannot be deployed twice at once

That is enough to replace a lot of manual deployment work without overbuilding.
For your current size, SSH is probably the fastest way to get value without building agents first.

## Architecture direction

The cleanest model is:

1. API receives signed request
2. API validates target and action
3. API resolves target to a predefined host and executor
4. Job is queued or locked
5. Dispatcher executes remotely over SSH
6. Result is stored and exposed in logs/status

Core modules likely look like:

- `api`: webhook/request handling
- `auth`: signature/token validation
- `hosts`: SSH connection and host capability definitions
- `targets`: load deployment definitions
- `executors`: Docker, systemd, openrc, script
- `jobs`: locking, history, status
- `logging`: structured audit trail

## Important design decision

The key decision is now transport, not just execution environment.

- A central service using SSH to known hosts is probably the right v1 tradeoff.
- A host-agent model is cleaner long term, but it adds more moving parts immediately.
- SSH matches how you already deploy today, so it reduces migration friction.

If you use SSH, the dispatcher itself can run in Docker or on a host because it no longer needs direct local access to `systemd` or OpenRC on every target machine.
If SSH becomes brittle later, that is the point to introduce per-host agents.

## `obs` should be included

Based on the current workflow, `obs` on `192.168.0.243` is not really GitOps-managed.

The flow today is:

1. developer pushes changes to Git
2. SSH to the host
3. `git pull`
4. `docker-compose restart` the affected service

That means `obs` is actually a strong candidate for v1.
It already has a repo-backed source of truth and a simple host-side reconcile process.

I would treat it as a dedicated `git-compose` executor type:

- sync repo to an allowed ref using fast-forward-only Git operations
- apply only the affected service
- optionally pull updated images when requested
- record exactly which ref and service were applied

Pinned image versions in the repo are the right model here.
If the compose file resolves image tags from repo-controlled env vars, then Git defines desired state and the host digest defines actual runtime state.

That is useful, not messy.
The dispatcher can apply the desired version from Git, then record the resolved image digest after deployment for audit and rollback visibility.

The `.env` file living only on the `obs` host is also reasonable for this case.
If that box is the only runtime location and secrets are backed up separately in Ansible Vault, then v1 does not need to distribute or centrally manage those secrets.

For `obs`, the dispatcher should assume:

- repo provides desired config and version pins
- host-local `.env` provides runtime secrets
- Ansible Vault remains the recovery path, not the deployment path
- never overwrite the host `.env` from this service unless you explicitly decide to expand scope later

One important correction to the current workflow:

- `restart` is not always enough after a Git change
- if service definition or mounted config changed, `docker compose up -d <service>` is usually safer than plain restart
- if the service image itself should be updated, that should be a separate action that includes `docker compose pull <service>`

So for `obs`, I would define at least these actions:

- `sync-service`: fast-forward repo, then `docker compose up -d <service>`
- `upgrade-service`: fast-forward repo, `docker compose pull <service>`, then `docker compose up -d <service>`
- `restart-service`: only restart an allowlisted service when no config or image change is needed

This keeps `obs` repo-driven without pretending it already has a real GitOps controller.

## Nginx is another special case

The Nginx host on `192.168.1.246` is also different from the basic Docker/systemd/OpenRC targets.

The current flow is roughly:

1. SSH to the box
2. `git pull` the config repo
3. if a new domain is being added, run `certbot -d domainname.com`
4. certbot updates the tracked Nginx config
5. `git add`, `git commit`, and `git push` from the host so the repo matches reality

That means the host is not just executing a deploy.
It is also the source of truth for some config mutations after `certbot` runs.

I would treat this as a dedicated executor type, not a generic script.

There are really two Nginx workflows:

- config sync and reload for existing domains
- domain bootstrap for new domains and certificates

The second one is materially riskier and should probably require approval plus preflight checks.

Minimum checks before any automated `certbot` flow:

- repo working tree is clean before starting
- requested domain is explicitly allowed for that target
- DNS already points at `192.168.1.246`
- `nginx -t` passes before reload
- only expected files are committed back to Git

Longer term, I would seriously consider avoiding config mutation by certbot entirely.
If possible, keep Nginx config explicit in Git and use a `certbot certonly` style flow so certificate issuance and config management are separate.

If you keep the current certbot-managed config style, then this dispatcher needs first-class support for:

- post-action Git status checks
- controlled `git add` of known files
- generated commit messages
- `git push` from the host
- clear audit logs showing which files changed

## Config shape

I would define targets explicitly, something like:

```yaml
hosts:
  edge-a:
    address: 192.168.1.16
    transport: ssh
    user: root
    capabilities: [docker-compose, docker]

  alpine-a:
    address: 192.168.0.33
    transport: ssh
    user: root
    capabilities: [openrc, script]

  ubuntu-a:
    address: 192.168.2.10
    transport: ssh
    user: root
    capabilities: [systemd, docker, script]

  proxy-a:
    address: 192.168.1.246
    transport: ssh
    user: root
    capabilities: [nginx, certbot, git]

  obs-a:
    address: 192.168.0.243
    transport: ssh
    user: root
    capabilities: [git, docker-compose]

targets:
  marketplays-prod:
    host: edge-a
    action: docker-compose
    cwd: /root/fyp
    steps:
      - docker-compose pull
      - docker-compose down
      - docker-compose up -d
    allowed_refs:
      - main

  api-prod:
    host: ubuntu-a
    action: systemd
    service: api.service

  alpine-worker:
    host: alpine-a
    action: openrc
    service: worker

  legacy-sync:
    host: ubuntu-a
    action: script
    script: /opt/deploy/legacy-sync.sh

  nginx-reload:
    host: proxy-a
    action: nginx-git
    repo_path: /path/to/nginx-config
    reload_command: nginx -t && systemctl reload nginx

  nginx-new-domain:
    host: proxy-a
    action: nginx-certbot
    repo_path: /path/to/nginx-config
    allowed_domains:
      - marketplays.co.uk
    commit_message_template: "Update nginx config after certbot for {domain}"
    require_approval: true

  obs-prometheus:
    host: obs-a
    action: git-compose
    repo_path: /srv/obs
    compose_file: docker-compose.yml
    allowed_refs:
      - main
    allowed_services:
      - prometheus
      - alloy
      - grafana
      - loki
      - tempo
```

The request should select one of these targets rather than define host, commands, or service names itself.

## What I would defer

Not needed in v1:

- full build pipelines
- UI/dashboard
- multi-step workflow engine
- automatic rollback
- secret management system
- host agents
- central secret distribution
- Git provider-specific integrations beyond basic signed webhook support

## Questions that matter before planning

- Do you want to trigger deployments from Git pushes/tags, or mostly from manual/API calls?
- Should each app have its own checked-in deployment config, or should this repo own all target definitions centrally?
- Do you need command output persisted for later inspection?
- Is approval/manual confirmation needed for production targets?
- Do you want the first version to connect over SSH, or do you already know you want agents?
- Should Nginx certificate issuance be automated in v1, or only config sync/reload?
- Do you want to keep certbot rewriting tracked configs, or move toward explicit config plus `certonly`?
- Should `obs` support only service-level sync first, or also full-stack upgrades in v1?

## Bottom line

I think this is worth building, but the right first framing is:

"secure deployment dispatcher for known services"

not

"generic CI/CD platform".

If you keep the scope there, the first version can stay small, useful, and much safer.
