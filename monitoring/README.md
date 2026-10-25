# zino-ci dashboard

`dashboards/zino-ci-overview.json.tftpl` is a Grafana **13.2.4** schema-v2
dashboard with native `TabsLayout`, `RowsLayout` and `AutoGridLayout`:
Overview, Performance, Stop recovery, and Logs & webhooks. All panels remain
visible when their data is absent. IDs 1–14 and dashboard UID
`zino-ci-overview` are preserved; `var-repo` URLs still work.

## Provisioning

The existing `grafana_dashboard.zino_ci_overview` resource accepts the **full
Kubernetes envelope** through `/api/dashboards/db` on Grafana 13. The provider
remains at the already locked **4.35.0**, with the minimum constraint tightened
to its tested release line. There is no resource/state migration or import.
The envelope's `metadata.name` is the dashboard UID. Its extra root `uid`
preserves the legacy provider's UID comparison, preventing replacement when
moving from classic JSON. Do not remove it without checking the migration plan.

The provider reads the v2 model using
`GET /api/dashboards/uid/zino-ci-overview?apiVersion=v2`, avoiding lossy classic
conversion. Native inspection is also available at
`/apis/dashboard.grafana.app/v2/namespaces/default/dashboards/zino-ci-overview`.
Keep `${prometheus_uid}` and `${loki_uid}` as Terraform substitutions; `$${...}`
escapes Grafana's braced variables in this template.

The existing zino-ci target `terraform-zino-ci` applies `monitoring/**` from
`main` on obs-a. Review its saved plan before deployment: this dashboard should
update in place, with no deletion/recreation or alert/contact-point changes.
Use the existing HTTP backend and credentials; never apply a second state to
the production UID. No deployment policy or application changes are needed.

## Query semantics

- Environment and repo selectors apply to deployment metrics and log events.
  Explicit All regex `.*` includes events with missing labels. Repo options
  include started/completed/terminal jobs and webhooks in the selected window;
  custom values allow selecting a repo observed only in logs.
- Active jobs, lock wait and authentication/panic logs explicitly cover all
  repos. Lock metrics lack repo labels; authentication errors may have none.
  Rejection/deployment logs retain the selected repo filter.
- Completed-job counts, success rate and repo breakdown use Loki job events.
  `increase()` can miss the first event on a newborn counter. Failed deployments
  still count `deployment_job_failed` logs, never step failures or rejections.
  Success rate excludes no-op/rejected jobs, reports 0% for failure-only windows,
  and remains undefined when no completed job events match.
- Empty log counts say **No matching events**, not zero or healthy. Missing
  metrics say **No samples** in gray; stop recoveries have no zero fallback.
  Query errors remain errors. Log retention/export gaps cannot prove health.
- Job instruments initialize lazily on the first execution after a restart.
  HTTP/DB telemetry can be current while deployment metrics have no current
  samples. The deployment-metric age searches 24h at one-minute resolution;
  All environments uses the freshest sample, so select an environment when
  diagnosing it. Old performance samples remain historical observations.
- Job/target/lock histogram metrics use seconds. Sparse percentiles need
  observations; failure/stop counter increases are estimates. Nulls stay gaps.
  Overlapping rolling stop windows are no longer summed in the legend.

## Validation evidence (2026-10-25)

Read-only Grafana MCP confirmed the live dashboard was classic v1: 14 flat-grid
panels, no links. Live logs have indexed `deployment_environment_name=prod`
and structured metadata `repo`, `job_id`, `error`, `trace_id`; no JSON parser
is needed. Current HTTP/DB metrics were present while the lazily initialized
deployment metrics had no current samples. Historical queries confirmed the
existing `zino_ci_*_total` and `*_seconds_bucket` metric names and labels.

For the six hours ending **2026-10-25 00:46:28 UTC**, live MCP queries and the
temporary Grafana browser agreed:

- All: 6 succeeded, 1 failed, 85.7% success.
- `prod / zino-downloader`: 2 succeeded, 1 failed, 66.7% success.
- `prod / zino-ci`: 3 succeeded, no matching failure events, 100% success.
- Selecting both repos: 5 succeeded, 1 failed, 83.3% success.
- An absent environment: no matching events, no completed-job ratio, no metric
  samples; no synthetic healthy zeros.

In that same window, the old Prometheus completed-job increases were zero,
including both succeeded and failed downloader series. This directly confirms
the need for log-based counts across fresh processes.

On a temporary **Grafana 13.2.4** with the real LAN Prometheus/Loki backends,
Terraform **1.15.8** / provider **4.35.0** created a classic baseline, then
updated it to v2 in place: **0 added, 1 changed, 0 destroyed**, keeping state ID
`0:zino-ci-overview`. A subsequent plan reported no changes. The native API
returned `dashboard.grafana.app/v2` and `TabsLayout`. Playwright exercised all
four tabs, URL single/multi repo filters, empty results and a 600px viewport
without page/query errors or horizontal overflow. The repo gauge displays
individual rows rather than averaging them. Production dashboards were only
read, never written during validation.

Local checks: `terraform fmt -check -recursive`,
`terraform init -backend=false -input=false -lockfile=readonly`, and
`terraform validate -no-color`. Final production plan/apply and post-deploy
browser acceptance belong to the parent after review/push.

References: [Dynamic dashboards GA in Grafana 13](https://grafana.com/whats-new/2026-04-08-dynamic-dashboards-is-now-generally-available/),
[provider 4.35.0 dashboard resource](https://github.com/grafana/terraform-provider-grafana/blob/v4.35.0/docs/resources/dashboard.md),
[Grafana 13.2.4 v2 schema](https://github.com/grafana/grafana/blob/v13.2.4/apps/dashboard/pkg/apis/dashboard/v2/dashboard_spec.cue).
