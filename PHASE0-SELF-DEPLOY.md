# zino-ci self-deployment via GitHub polling (ZDX-29 Phase 1)

Live on obs-a as of 2026-10-23. Poll-triggered job `1792766191-8384cdb3`
built and deployed `e542767`, followed by a clean OpenRC restart and healthy
`/healthz`. The credential stays in root-owned `/etc/conf.d/zino-ci` (`0600`).

The service polls `palzino/zino-ci` branch `main` every 60 seconds over outbound
HTTPS. No public webhook or GitHub Actions deployment callback is required.
The checked-in config also polls `palzino/obs` on `master`. Its Telegram-agent
image is checked, built and pushed on obs-a before Compose deployment; there
is no GitHub Actions registry dependency. Other repos can opt in with `owner` and explicit `poll_refs`; Gitea webhooks continue
to work over the LAN.

## One-time bootstrap on obs-a

Completed for the live host; retain these steps for recovery or a replacement host.
The OpenRC stop command must allow graceful shutdown before starting the new
binary. On obs-a it is now:

```sh
start-stop-daemon --stop --retry TERM/30/KILL/5 --pidfile "${pidfile}"
```

Keep migrations 1 and 2 in the binary: the live database is already at version 2.
The version-2 `poll_state` migration was restored from its original repository
checkpoint during cutover to match the existing schema; this poller uses job
history for its cursor and leaves that table untouched.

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
the cursor because GitHub may truncate the changed-file list. These refusals deliberately block later pushes too until the cursor is recovered;
the poller does not silently skip files or deploy everything. The compare response
also has an 8 MiB body limit; unusually large patches may need the same recovery.

## Recovering a blocked comparison

Use the existing authenticated webhook endpoint **locally on obs-a**, with an
explicit complete diff. This requires no public ingress and no database edits.
Review the branch reset or large change first, and wait for active jobs to finish.
In `/root/zino-ci`, set `POLL_BEFORE` to the cursor SHA shown in job history (the
last non-rejected job's `after`), and ensure `ZINO_DEPLOY_TOKEN` is exported in
your shell without printing it. Then:

```sh
git fetch origin main
export POLL_AFTER="$(git rev-parse origin/main)"
export POLL_BEFORE # set this to the recorded cursor SHA before continuing
python3 - <<'PYCODE' > /tmp/zino-ci-recovery.json
import json, os, re, subprocess
before, after = os.environ['POLL_BEFORE'], os.environ['POLL_AFTER']
assert re.fullmatch('[0-9a-f]{40}', before)
assert re.fullmatch('[0-9a-f]{40}', after)
paths = subprocess.check_output([
    'git', 'diff', '--name-only', '--no-renames', '-z', before, after,
]).decode().split('\0')
json.dump({
    'ref': 'refs/heads/main', 'before': before, 'after': after,
    'repository': {'name': 'zino-ci', 'full_name': 'palzino/zino-ci'},
    'commits': [{'modified': [p for p in paths if p]}],
}, __import__('sys').stdout)
PYCODE
curl --fail-with-body http://127.0.0.1:8080/webhooks/gitea \
  -H "Authorization: Bearer ${ZINO_DEPLOY_TOKEN:?must be exported}" \
  -H 'Content-Type: application/json' \
  --data-binary @/tmp/zino-ci-recovery.json
rm /tmp/zino-ci-recovery.json
```

`--no-renames` includes both old and new filenames. The direct tree diff covers
rewinds too. The normal planner selects approved targets and persists the new
cursor; polling resumes from that recorded SHA after the job finishes. Check the
job outcome and health: failed jobs advance the cursor as usual and need explicit
operator remediation. If the old cursor commit is no longer available in git,
restore access to it before generating the diff; do not substitute an empty file
list or silently advance the cursor.

## Configuration and restart

`github_poller.enabled`, `interval_seconds`, `token_env`, repository `owner` and
`poll_refs` and optional `poll_workflow` reload through the existing authenticated config reload endpoint.
Token changes are read from the process environment during reload. Updating an
OpenRC environment file requires a service restart so the new process inherits
it. `poll_refs` must be explicit allowed branch names; wildcards are not
expanded or polled automatically.

`zino-ci-config` reloads config-only changes through
`script/reload-config.sh`. `zino-ci` builds watched code and runs
`script/deploy-self.sh`, which swaps `temp` into `main` and schedules a
restart after two seconds.

### Self-restart and config reload in one job (ZDX-58)

The deployment job runs **inside the process being replaced**. On SIGTERM,
`cmd/server/main.go` stops polling and shuts down HTTP but does not wait for
in-flight jobs, so nothing scheduled after the restart point runs in the old
process, and nothing in the old process can observe its replacement (OpenRC
starts the new process only after the old one exits). Production job
`1792959816-02f601fa` showed both failure modes: the health wait passed against
the old process (`uptime_seconds=24816`), then the config reload hit the
restart and failed with curl exit 7.

The contract is expressed in `config.yml` and enforced by validation:

- `self_restart: true` (target `zino-ci`): the engine runs this target after
  every other target in the job, and its checkout after every other checkout.
  Each of its `post_wait_http` checks must set `expect_json_changed`
  (`instance_id`). The engine reads the field before deploying and accepts the
  check only when a **different** value answers, so the old process can never
  satisfy it. In practice the old process is stopped while waiting; if the
  restart never happens, the wait times out after `timeout_seconds` and the job
  fails with `instance_id unchanged`.
- `satisfied_by_self_restart: true` (target `zino-ci-config`): when the restart
  target in the same job has built successfully and is about to deploy, the
  reload is recorded as a `skipped: satisfied by self-restart` step and a
  `skipped` target result instead of running. The restarted process loads the
  new config. If the restart target fails before that point (for example, the
  build fails), the reload runs normally afterwards. A config-only push reloads
  through the API exactly as before.
- Immediately before the deploy step, the engine records a
  `self-restart pending` step containing the checkout commit it built
  (`git rev-parse HEAD`) and the old `instance_id`.

On startup, `reclaimStaleJobs` lets the replacement process settle any job
still `running` with a `self-restart pending` step. It appends a
`self-restart verification` step and marks the job **succeeded** when its own
build revision (`vcs.revision`, embedded by `go build`) matches the built commit.
It marks the job **failed** on a mismatch, for example when the binary swap did not
take effect. If either revision is unknown, the job is marked succeeded with an
explicit "not verified" message. Interrupted self-deploy jobs without the marker,
such as jobs run by a pre-ZDX-58 binary, keep the legacy
`assumed succeeded after self-restart`; other interrupted jobs are marked failed.

`/health` exposes `instance_id`, `started_at`, `build_revision`, `build_time`
and `build_modified`. `build_modified` is usually true on obs-a because untracked
`main`/`main.backup` live in the checkout, so it is informational only.

### Reload token on obs-a

`script/reload-config.sh` has no built-in token. It runs over SSH as a login
shell, which does not inherit the service environment, so it uses
`ZINO_DEPLOY_TOKEN` when exported and otherwise sources (in a subshell)
`/etc/conf.d/zino-ci`, the root-owned `0600` OpenRC env file the service is started
with. **`ZINO_DEPLOY_TOKEN` must be defined in `/etc/conf.d/zino-ci`** with the
same value the running service uses. Otherwise every config reload fails with
`ZINO_DEPLOY_TOKEN is not set`. The header is passed to curl on stdin so the
token does not appear in process listings. `ZINO_CI_ENV_FILE` and `ZINO_CI_URL`
override the file path and base URL.

The former `.github/workflows/deploy.yml` callback was removed after the live
poll-triggered deployment succeeded. GitHub Actions Terraform monitoring remains
separate. Other image-build migrations, LAN-side Terraform execution, other repos'
trigger cutovers, and making Gitea LAN-only remain later phases of ZDX-29.
