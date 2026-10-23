# zino-ci self-deployment via GitHub polling (ZDX-29 Phase 1)

The service polls `palzino/zino-ci` branch `main` every 60 seconds over outbound
HTTPS. No public webhook or GitHub Actions deployment callback is required.
The checked-in config enables polling only for this repo and branch. Other
repos can opt in with `owner` and explicit `poll_refs`; Gitea webhooks continue
to work over the LAN.

## One-time bootstrap on obs-a

The old binary cannot discover this implementation. After merging it to `main`,
bootstrap once on `root@192.168.0.243` in `/root/zino-ci`:

1. Provision a fine-grained GitHub token with **Contents: read** access to
   `palzino/zino-ci` in root-owned `/etc/conf.d/zino-ci` (mode `0600`), using an
   exported `ZINO_GITHUB_TOKEN` variable. Keep its value outside git and logs.
   OpenRC sources this configuration when starting the service. The token is
   optional for public repositories; this repository is private.
2. Check that no unrelated deployments are running via `/api/jobs`.
3. Pull, validate, build and schedule the existing deferred restart:

   ```sh
   cd /root/zino-ci
   git pull --ff-only origin main
   export PATH=/usr/local/go/bin:$PATH
   go run ./cmd/validate-config -config config.yml
   go build -o temp ./cmd/server
   sh script/deploy-self.sh
   ```

4. Confirm `http://192.168.0.243:8080/healthz` is healthy and inspect job history
   or logs for `github_poll_baseline`, `github_poll_planned`, or
   `github_poll_no_op`. A `github_poll_failed` with HTTP 401/403/404 generally
   means the token is absent, expired, or lacks repository Contents access.
5. Merge a small watched code change into `main`. Within about a minute it
   should create a `github-poll` job, build, and restart the service. Confirm
   the new commit in job `after` and the service health after restart.

## Cursor and retries

The newest non-rejected job's `after` SHA for each repo/branch is the durable
cursor, including jobs created by the former webhook trigger. This reuses the
existing Postgres job store without another migration. On a brand-new repo with
no history, the first poll records a baseline `no-op`; it does not deploy the
whole repository. Later changes are compared from that baseline. Bootstrap
therefore installs the current merged code; polling handles subsequent pushes.

The poller waits for planned/running jobs on the same repo/branch before
planning another. Persistence or API failures leave the cursor and conditional
request cache unchanged so the next poll retries. Failed deployments remain in
history and are not automatically retried at the same SHA, matching the
existing no-retry-queue behavior.

Renames include both old and new paths. Empty diffs are recorded as no-ops.
History rewrites and comparisons with 300 or more files fail without advancing
the cursor because GitHub may truncate the changed-file list. Resolve such a
case explicitly; the poller does not silently skip files or deploy everything.

## Configuration and restart

`github_poller.enabled`, `interval_seconds`, `token_env`, repository `owner` and
`poll_refs` reload through the existing authenticated config reload endpoint.
Token changes are read from the process environment during reload. Updating an
OpenRC environment file requires a service restart so the new process inherits
it. `poll_refs` must be explicit allowed branch names; wildcards are not
expanded or polled automatically.

`zino-ci-config` reloads config-only changes. `zino-ci` builds watched code and
runs `script/deploy-self.sh`, which swaps `temp` into `main` and schedules a
restart after two seconds. Existing startup reclamation marks interrupted
self-deploy jobs succeeded and other interrupted jobs failed. Inspect health
and the actual binary after a restart; reclamation is an assumption, not a
post-restart deployment verification.

The former `.github/workflows/deploy.yml` callback remains during bootstrap;
remove it after the poller is live. GitHub Actions Terraform monitoring remains
separate. Image-build migration, LAN-side Terraform execution, other repos'
trigger cutovers, and making Gitea LAN-only remain later phases of ZDX-29.
