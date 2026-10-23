package config

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

var (
	imageRepositoryRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(:[0-9]+)?/[a-z0-9][a-z0-9._/-]*$`)
	imagePlatformRE   = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+(/[a-z0-9]+)?$`)
)

func validateImageBuilds(name string, target Target, checkout Checkout) []string {
	if len(target.ImageBuilds) == 0 {
		return nil
	}
	var problems []string
	if target.Executor != "git-compose" || !checkout.RequiresSync() {
		problems = append(problems, fmt.Sprintf("targets.%s.image_builds requires git-compose with git checkout sync", name))
	}
	seen := map[string]bool{}
	for _, build := range target.ImageBuilds {
		prefix := fmt.Sprintf("targets.%s.image_builds.%s", name, build.Service)
		if !slices.Contains(target.AllowedServices, build.Service) || seen[build.Service] {
			problems = append(problems, prefix+" must name a unique allowed service")
		}
		seen[build.Service] = true
		clean := path.Clean(build.Context)
		if strings.TrimSpace(build.Context) == "" || path.IsAbs(build.Context) || clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsAny(build.Context, "\\\n\r\x00") {
			problems = append(problems, prefix+".context must be inside the checkout")
		}
		if !imageRepositoryRE.MatchString(build.Image) || strings.HasSuffix(build.Image, "/") || strings.Contains(build.Image, "//") {
			problems = append(problems, prefix+".image must be a registry repository without a tag or digest")
		}
		if !imagePlatformRE.MatchString(build.Platform) {
			problems = append(problems, prefix+".platform must be os/architecture[/variant]")
		}
	}
	return problems
}
