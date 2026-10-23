package deploy

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"

	"zino-ci/internal/config"
)

var nginxConfigName = regexp.MustCompile(`^[a-zA-Z0-9_.-]+\.conf$`)
var nginxServerNames = regexp.MustCompile(`\bserver_name\s+([^;{}]+);`)
var nginxCertificate = regexp.MustCompile(`\bssl_certificate\s+`)
var dnsName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)

// Certbot is a writer to this checkout. Never reset away a failed push or
// unfinished installer run on the next deployment.
func (e *Engine) checkNginxCheckout(ctx context.Context, jobID, repo, name string, target config.Target, host config.Host, cwd, ref string) error {
	run := func(label, command string) error {
		_, err := e.runStep(ctx, jobID, repo, name, name, target.Checkout, label, host, cwd, command)
		return err
	}
	if err := run("nginx git preflight", `test -z "$(git status --porcelain)" || { echo 'Nginx checkout has local changes; reconcile them before deploying.'; exit 1; }
test "$(git symbolic-ref --short HEAD)" = `+shellQuote(ref)+` || { echo 'Nginx checkout is on another branch.'; exit 1; }`); err != nil {
		return err
	}
	if err := run("nginx git fetch", "git fetch origin --prune"); err != nil {
		return err
	}
	return run("nginx unpublished commits", "git merge-base --is-ancestor HEAD "+shellQuote("origin/"+ref)+
		" || { echo 'Nginx checkout has unpublished commits; push or reconcile them before deploying.'; exit 1; }")
}

// New services use one root-level .conf file with literal server_name values
// and no TLS directives. Certbot adds TLS and redirects; subsequent deploys skip
// these installed files. Renewals continue to use Certbot's existing scheduler.
func nginxCertificateDomains(content, suffix string) ([]string, error) {
	var clean strings.Builder
	for line := range strings.SplitSeq(content, "\n") {
		line, _, _ = strings.Cut(line, "#")
		clean.WriteString(line)
		clean.WriteByte('\n')
	}
	text := clean.String()
	if nginxCertificate.MatchString(text) {
		return nil, nil
	}
	var domains []string
	for _, match := range nginxServerNames.FindAllStringSubmatch(text, -1) {
		for value := range strings.FieldsSeq(match[1]) {
			value = strings.ToLower(strings.Trim(value, `"'`))
			if value == "_" || net.ParseIP(value) != nil {
				continue
			}
			if !dnsName.MatchString(value) || len(value) > 253 {
				return nil, fmt.Errorf("unsupported server_name %q: use literal DNS names for automatic certificates", value)
			}
			for label := range strings.SplitSeq(value, ".") {
				if len(label) > 63 {
					return nil, fmt.Errorf("server_name %q has an invalid DNS label", value)
				}
			}
			if value != suffix && !strings.HasSuffix(value, "."+suffix) {
				return nil, fmt.Errorf("server_name %q is outside certbot_domain_suffix %q", value, suffix)
			}
			domains = append(domains, value)
		}
	}
	slices.Sort(domains)
	return slices.Compact(domains), nil
}

func (e *Engine) executeNginxCertbot(ctx context.Context, jobID, repo, ref, name string, target config.Target, host config.Host, cwd string) error {
	run := func(label, command string) (string, error) {
		return e.runStep(ctx, jobID, repo, name, name, target.Checkout, label, host, cwd, command)
	}
	if _, err := run("nginx test before certbot", target.ConfigTestCommand); err != nil {
		return err
	}
	files, err := run("nginx tracked configs", "git ls-files -- '*.conf'")
	if err != nil {
		return err
	}
	allowed := map[string]bool{}
	var requests [][]string
	for file := range strings.SplitSeq(strings.TrimSpace(files), "\n") {
		if !nginxConfigName.MatchString(file) {
			return fmt.Errorf("automatic certbot expects root-level .conf files, got %q", file)
		}
		allowed[file] = true
		content, err := run("nginx read "+file, "git show "+shellQuote("HEAD:"+file))
		if err != nil {
			return err
		}
		domains, err := nginxCertificateDomains(content, target.CertbotDomainSuffix)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if len(domains) > 0 {
			requests = append(requests, domains)
		}
	}
	for _, domains := range requests {
		// Do not use --nginx: it overrides the Cloudflare DNS authenticator.
		command := "certbot --non-interactive --installer nginx --authenticator dns-cloudflare --redirect --keep-until-expiring"
		for _, domain := range domains {
			command += " -d " + shellQuote(domain)
		}
		if _, err := run("certbot "+strings.Join(domains, ", "), command); err != nil {
			return err
		}
	}
	if _, err := run("nginx test after certbot", target.ConfigTestCommand); err != nil {
		return err
	}
	status, err := run("nginx certbot changes", "git -c core.quotePath=false status --porcelain=v1 --untracked-files=all")
	if err != nil {
		return err
	}
	changed, err := nginxChangedConfigs(status, allowed)
	if err != nil {
		return err
	}
	if _, err := run("nginx reload", target.ReloadCommand); err != nil {
		return err
	}
	if len(changed) == 0 {
		return nil
	}
	command := "git add --"
	for _, file := range changed {
		command += " " + shellQuote(file)
	}
	if _, err := run("nginx stage certbot configs", command); err != nil {
		return err
	}
	if _, err := run("nginx commit certbot configs", "git -c user.name=zino-ci -c user.email=zino-ci@palvir.dev commit -m 'Sync Certbot nginx configuration'"); err != nil {
		return err
	}
	// A normal push rejects concurrent upstream changes. Leave the commit intact
	// for reconciliation; the pre-sync check protects it on subsequent jobs.
	_, err = run("nginx push certbot configs", "git push origin "+shellQuote("HEAD:refs/heads/"+ref))
	return err
}

func nginxChangedConfigs(status string, allowed map[string]bool) ([]string, error) {
	var files []string
	for line := range strings.SplitSeq(strings.TrimSuffix(status, "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(line) < 4 || line[:3] != " M " || !allowed[line[3:]] {
			return nil, fmt.Errorf("unexpected Certbot checkout change %q; reconcile before deploying", line)
		}
		files = append(files, line[3:])
	}
	return files, nil
}
