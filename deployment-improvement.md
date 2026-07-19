# Deployment Improvement Notes

## Current Behavior

When a single ZinoHub commit touches both `zinohub/**` and `stack/downloading/on-complete-script/**`, zino-ci creates one job with both matching targets:

- `zinohub`
- `completed-download-script`

Execution is grouped by checkout name and sorted alphabetically. Today that means:

1. `zinohub-alpine` runs first and deploys the main `zinohub` service.
2. `zinohub-ubuntu` runs second and deploys the `completed-download-script` Go CLI.

If `zinohub` fails, execution stops immediately. The `completed-download-script` target is not built or copied.

## Problem

This can leave a matched target dangling.

Example: a commit includes both a main app change and an `on-complete-script` change. If the main `zinohub` deployment fails because of an app bug, the hook CLI deployment is skipped. A later fix commit may only touch `zinohub/**`, so the hook target will not match again and may remain undeployed indefinitely.

The current ordering is also accidental. `zinohub` currently runs before `completed-download-script` because checkout names sort that way, not because the config explicitly expresses that dependency.

## Recommendation

Change deployment execution to continue running independent matched targets after a target failure.

Suggested behavior:

- Plan all matched targets from the webhook payload as usual.
- Execute each matched target unless it explicitly depends on a failed target.
- Collect target failures instead of returning on the first failure.
- Mark the overall job as failed or partially failed if any target failed.
- Preserve per-target step logs so it is clear which targets succeeded and which failed.

This would allow `completed-download-script` to deploy even if `zinohub` fails, while still making the overall job visibly unsuccessful.

## Future Config Direction

If some targets really must wait for others, make that dependency explicit instead of relying on checkout sort order. Possible options:

- Honor `rollout_groups.*.targets` ordering during execution.
- Add target-level dependencies such as `depends_on`.
- Add a `continue_on_failure` or `failure_policy` setting for rollout groups or targets.

For the current ZinoHub case, the safest improvement is to keep deploying independent matched targets and report partial failure rather than stopping the whole job at the first failed target.
