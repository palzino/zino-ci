# Phase 0 — zino-ci Self-Deploy

**Status:** Config ready; needs one manual bootstrap; deploy via GitHub Actions on push to `main`  
**Host:** `obs-a` / `192.168.0.243`  
**Checkout:** `root@192.168.0.243:/root/zino-ci`  
**Service:** OpenRC `zino-ci` (binary `main`)

---

## Goal

zino-ci redeploys itself when the `zino-ci` GitHub repo changes — without manual `make alpine`. This unblocks all later work (Postgres targets, ZinoHub resilience, shared DB layer).

---

## Targets (in `config.yml`)

| Target | Repo | Branch | `repository.name` | Host |
|--------|------|--------|---------------------|------|
| **`zino-ci-config`** | zino-ci | `main` | `zino-ci` | `root@192.168.0.243:/root/zino-ci` |
| **`zino-ci`** | zino-ci | `main` | `zino-ci` | `root@192.168.0.243:/root/zino-ci` |

Rollout group **`zino-ci-main`**: repo `zino-ci`, ref `main`.

---

## Self-restart pattern

**Problem:** Synchronous `rc-service zino-ci stop` kills the process running the deployment job.

**Solution:** `script/deploy-self.sh` swaps `temp` → `main`, then backgrounds restart:

```sh
nohup sh -c 'sleep 2 && rc-service zino-ci restart' &
```

`post_wait_http` polls `http://127.0.0.1:8080/healthz` after restart.

**Restart reclaim:** On boot, jobs still `planned`/`running` whose targets include `zino-ci` are marked `succeeded` (`assumed succeeded after self-restart`). Other in-flight jobs are marked `failed` (`interrupted by process restart`).

---

## Bootstrap (one time)

1. Ensure `/root/zino-ci` exists on obs-a with git remote `github.com:palzino/zino-ci`
2. Ensure OpenRC service `zino-ci` runs `main` with `ZINO_DEPLOY_TOKEN` in environment
3. Ensure SSH loopback: `root@192.168.0.243` from obs-a (zino-ci SSHes to itself via `obs-a` host)
4. Deploy this config manually:

   ```bash
   make alpine
   ```

   Or equivalent: pull, build, swap, restart.

5. Push to GitHub `zino-ci` / `main` — `.github/workflows/deploy.yml` POSTs to `https://marketplays.co.uk/webhooks/gitea` using repo secret **`ZINO_DEPLOY_TOKEN`** (same pattern as `obs/.github/workflows/deploy.yml`)

6. Test: push a `config.yml`-only change → should hit `zino-ci-config` target only

---

## Verification

| Test | Expected |
|------|----------|
| Push `config.yml` change | Job succeeds; config reload without restart |
| Push `internal/**` change | Job builds; service restarts; `/healthz` 200 |
| Invalid config push | Reload rejected; last-good config kept |

---

## Replaces

Manual `Makefile` target `make alpine` — keep as emergency fallback until webhook proven.
