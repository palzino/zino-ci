package deploy

import (
	"context"
	"fmt"
	"os/exec"

	"zino-ci/internal/config"
)

type SSHRunner struct{}

func (r SSHRunner) Run(ctx context.Context, host config.Host, workdir, command string) (string, error) {
	remoteScript := "set -eu;"
	if workdir != "" {
		remoteScript += " cd " + shellQuote(workdir) + ";"
	}
	remoteScript += " " + command

	target := fmt.Sprintf("%s@%s", host.User, host.Address)
	cmd := exec.CommandContext(ctx, "ssh", target, "sh", "-lc", remoteScript)
	output, err := cmd.CombinedOutput()
	return string(output), err
}
