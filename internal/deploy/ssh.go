package deploy

import (
	"context"
	"fmt"
	"os/exec"

	"zino-ci/internal/config"
)

type SSHRunner struct{}

func (r SSHRunner) Run(ctx context.Context, host config.Host, workdir, command string) (string, error) {
	target := fmt.Sprintf("%s@%s", host.User, host.Address)
	cmd := exec.CommandContext(ctx, "ssh", target, sshRemoteCommand(workdir, command))
	output, err := cmd.CombinedOutput()
	return string(output), err
}

// sshRemoteCommand returns a single remote argv string for ssh(1).
// OpenSSH joins multiple remote args with spaces and runs them under the
// user shell, so the script for `sh -lc` must be one shell-quoted word.
func sshRemoteCommand(workdir, command string) string {
	remoteScript := "set -eu;"
	if workdir != "" {
		remoteScript += " cd " + shellQuote(workdir) + ";"
	}
	remoteScript += " " + command
	return "sh -lc " + shellQuote(remoteScript)
}
