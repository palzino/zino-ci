package deploy

import (
	"context"
	"crypto/rand"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"zino-ci/internal/config"
	"zino-ci/internal/logger"
)

var terraformNameRE = regexp.MustCompile(`^zino-terraform-[A-Za-z0-9_-]+$`)

func terraformRevision(cfg *config.Config, targets []string, revision string) string {
	for _, name := range targets {
		if cfg.Targets[name].Executor == "terraform" {
			// An absent SHA must fail closed rather than syncing a moving branch.
			if revision == "" {
				return "missing"
			}
			return revision
		}
	}
	return ""
}

// TerraformCommand uses a read-only source mount and an ephemeral tmpfs for
// provider data, backend metadata, output and the sensitive saved plan. It never
// returns raw Terraform output: provider errors can include credentials too.
// The caller must hold the checkout/state locks and always remove the container.
func TerraformCommand(target config.Target, cwd, ref, revision, container string) (string, error) {
	if target.Executor != "terraform" || target.Terraform == nil || len(target.AllowedRefs) != 1 || ref != target.AllowedRefs[0] {
		return "", fmt.Errorf("Terraform branch is not explicitly approved")
	}
	if !gitRevisionRE.MatchString(revision) || !validTerraformContainer(container) {
		return "", fmt.Errorf("invalid Terraform revision or container name")
	}
	tf := target.Terraform
	script := terraformScript(tf.Apply)

	// realpath prevents a symlinked root from escaping the approved checkout.
	guard := "test \"$(git rev-parse HEAD)\" = " + shellQuote(revision) +
		" && test \"$(stat -c '%a:%u' " + shellQuote(tf.EnvFile) + ")\" = '600:0'" +
		" && test ! -L " + shellQuote(tf.EnvFile) +
		" && test \"$(realpath " + shellQuote(tf.Root) + ")\" = " + shellQuote(path.Join(cwd, tf.Root))
	command := "docker run --rm --name " + shellQuote(container) +
		" --network host --read-only --cap-drop ALL --security-opt no-new-privileges" +
		" --tmpfs /work:rw,exec,mode=0700,size=1g --tmpfs /tmp:rw,mode=1777,size=256m" +
		" --env-file " + shellQuote(tf.EnvFile) +
		" --mount " + shellQuote("type=bind,src="+path.Join(cwd, tf.Root)+",dst=/src,readonly") +
		" --entrypoint sh " + shellQuote(tf.Image) + " -c " + shellQuote(script)
	return guard + " && " + command, nil
}

func validTerraformContainer(name string) bool {
	return strings.HasPrefix(name, "zino-terraform-") && terraformNameRE.MatchString(name)
}

func (e *Engine) executeTerraform(ctx context.Context, jobID, repo, ref, revision, name string, target config.Target, host config.Host, cwd string) error {
	if target.Terraform == nil {
		return fmt.Errorf("target %s: missing Terraform configuration", name)
	}
	unlock := e.acquireLock(ctx, "terraform-state:"+host.Address+":"+target.Terraform.StateKey, "terraform-state", target.Terraform.StateKey)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	container := "zino-terraform-" + rand.Text()
	command, err := TerraformCommand(target, cwd, ref, revision, container)
	if err != nil {
		return fmt.Errorf("target %s: %w", name, err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()
		if _, err := e.remote.Run(cleanupCtx, host, cwd, TerraformCleanupCommand(container)); err != nil {
			logger.Log.WarnContext(ctx, "terraform_container_cleanup_failed", "target", name, "container", container)
		}
	}()
	e.recordInfoStepBestEffort(ctx, jobID, repo, name, target.Checkout, "terraform revision", "revision="+revision+" image="+target.Terraform.Image)
	_, err = e.runStep(ctx, jobID, repo, name, name, target.Checkout, "terraform", host, cwd, command)
	return err
}

// TerraformCleanupCommand interrupts Terraform first so it can release backend
// locks, then removes the container and its tmpfs even after SSH cancellation.
func TerraformCleanupCommand(container string) string {
	if !validTerraformContainer(container) {
		return "false"
	}
	return "docker stop --signal SIGINT --timeout 20 " + shellQuote(container) + " >/dev/null 2>&1 || true; docker rm -f " + shellQuote(container) + " >/dev/null 2>&1 || true"
}

func terraformScript(doApply bool) string {
	mode := "plan only; apply disabled"
	apply := ""
	if doApply {
		mode = "plan+apply finished"
		apply = `if test "$plan_rc" = 2; then
  run apply terraform apply -input=false -no-color -lock-timeout=5m /work/tfplan
else
  echo 'terraform apply skipped; plan reported no changes'
fi
`
	}
	return `set -eu
umask 077
unset TF_LOG TF_LOG_PATH
export TF_IN_AUTOMATION=1 TF_INPUT=0 TF_DATA_DIR=/work/data
run_pid=
trap 'trap "" INT TERM; if test -n "$run_pid"; then kill -INT "$run_pid" 2>/dev/null || true; wait "$run_pid" || true; fi; exit 130' INT TERM
for key in TF_VAR_grafana_url TF_VAR_grafana_auth TF_HTTP_ADDRESS TF_HTTP_LOCK_ADDRESS TF_HTTP_UNLOCK_ADDRESS TF_HTTP_USERNAME TF_HTTP_PASSWORD; do
  eval 'value=${'"$key"':-}'
  test -n "$value" || { echo 'terraform credentials incomplete'; exit 1; }
done
test "${TF_HTTP_LOCK_METHOD:-}" = POST && test "${TF_HTTP_UNLOCK_METHOD:-}" = DELETE || { echo 'terraform lock methods invalid'; exit 1; }
run() {
  phase=$1; shift
  "$@" >/work/terraform.log 2>&1 &
  run_pid=$!
  if wait "$run_pid"; then
    run_pid=
    echo "terraform $phase succeeded"
  else
    echo "terraform $phase failed; sensitive output suppressed"
    exit 1
  fi
}
# Refuse an empty/missing backend: this executor migrates existing states only.
run state-read curl --fail --silent --show-error --user "$TF_HTTP_USERNAME:$TF_HTTP_PASSWORD" --output /work/state "$TF_HTTP_ADDRESS"
run state-check node -e 'const s=JSON.parse(require("fs").readFileSync("/work/state")); if(!s.lineage || !Array.isArray(s.resources) || !s.resources.length) process.exit(1)'
mkdir /work/root
cp -R /src/. /work/root/
cd /work/root
test -f .terraform.lock.hcl || { echo 'terraform dependency lock file missing'; exit 1; }
run fmt terraform fmt -check -recursive
run init terraform init -input=false -no-color -reconfigure -lockfile=readonly
run validate terraform validate -no-color
# -detailed-exitcode: 0 = plan succeeded with no changes, 2 = plan succeeded
# with changes (apply proceeds), any other exit is an error that must fail the
# step, fail the job, and prevent apply. Terraform's own output stays
# suppressed in every case.
plan_rc=0
terraform plan -input=false -no-color -lock-timeout=5m -detailed-exitcode -out=/work/tfplan >/work/terraform.log 2>&1 &
run_pid=$!
if wait "$run_pid"; then
  plan_rc=0
else
  plan_rc=$?
fi
run_pid=
case "$plan_rc" in
  0) echo 'terraform plan succeeded; no changes' ;;
  2) echo 'terraform plan succeeded; changes detected' ;;
  *) echo "terraform plan failed (exit $plan_rc); sensitive output suppressed"; exit 1 ;;
esac
terraform show -json /work/tfplan >/work/plan.json 2>/work/terraform.log || { echo 'terraform plan summary failed'; exit 1; }
# Only aggregate counts leave the container; no values or resource identities.
run summary node -e 'const p=JSON.parse(require("fs").readFileSync("/work/plan.json")); const r=p.resource_changes || []; const n=a=>r.filter(x=>x.change.actions.includes(a)).length; console.log(JSON.stringify({create:n("create"),update:n("update"),delete:n("delete"),import:r.filter(x=>x.change.importing).length}))'
cat /work/terraform.log
` + apply + "echo " + shellQuote("terraform "+mode) + "\n"
}
