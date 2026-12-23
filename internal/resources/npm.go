package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

var (
	npmTagRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]*$`)
	npmSemverRe = regexp.MustCompile(`^\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.+-]+)?$`)
)

// NpmDistTagSpec returns "<pkg>@<tag>" for mise npm:* packages using a non-numeric dist-tag.
func NpmDistTagSpec(res ir.Resource) string {
	if res.Kind != ir.KindPackage || res.Manager != ir.ManagerMise || !strings.HasPrefix(res.Name, "npm:") {
		return ""
	}
	selector := res.Version
	if selector == "" {
		selector = "latest"
	}
	if !npmTagRe.MatchString(selector) {
		return ""
	}
	name := strings.SplitN(strings.TrimPrefix(res.Name, "npm:"), "[", 2)[0]
	return name + "@" + selector
}

// ResolveNpmDistTag resolves an npm dist-tag via `npm view <spec> version --json`.
func ResolveNpmDistTag(ctx context.Context, spec string, runner Runner) (string, error) {
	res, err := RequireSuccess(ctx, runner, "npm", []string{"view", spec, "version", "--json"}, RunOptions{})
	if err != nil {
		return "", err
	}
	var version string
	if err := json.Unmarshal([]byte(res.Stdout), &version); err != nil {
		return "", fmt.Errorf("npm view %s did not report a valid version: %w", spec, err)
	}
	if !npmSemverRe.MatchString(version) {
		return "", fmt.Errorf("npm view %s did not report a concrete version", spec)
	}
	return version, nil
}
