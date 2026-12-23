package render

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

var (
	systemdWantedByRe = regexp.MustCompile(`^[A-Za-z0-9_.@-]+\.(?:target|service)$`)
	systemdEnvKeyRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// SystemdService renders unit, service, and install sections with scope-appropriate defaults.
func SystemdService(res ir.Resource) (string, error) {
	description := res.Description
	if description == "" {
		description = res.Name
	}
	if strings.ContainsAny(description, "\r\n") {
		return "", fmt.Errorf("systemd descriptions cannot contain newlines")
	}
	restart := res.Restart
	if restart == "" {
		restart = "on-failure"
	}
	wantedBy := res.WantedBy
	if wantedBy == "" {
		if res.Scope == ir.SystemdUser {
			wantedBy = "default.target"
		} else {
			wantedBy = "multi-user.target"
		}
	}
	if !systemdWantedByRe.MatchString(wantedBy) {
		return "", fmt.Errorf("invalid systemd WantedBy unit: %s", wantedBy)
	}

	execParts := make([]string, 0, 1+len(res.Args))
	execParts = append(execParts, quoteSystemd(res.Program))
	for _, arg := range res.Args {
		execParts = append(execParts, quoteSystemd(arg))
	}

	lines := []string{
		"[Unit]",
		"Description=" + description,
		"",
		"[Service]",
		"ExecStart=" + strings.Join(execParts, " "),
	}
	if len(res.Environment) > 0 {
		keys := make([]string, 0, len(res.Environment))
		for k := range res.Environment {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if !systemdEnvKeyRe.MatchString(k) {
				return "", fmt.Errorf("invalid systemd environment variable: %s", k)
			}
			lines = append(lines, "Environment="+quoteSystemd(k+"="+res.Environment[k]))
		}
	}
	lines = append(lines,
		"Restart="+restart,
		"",
		"[Install]",
		"WantedBy="+wantedBy,
		"",
	)
	return strings.Join(lines, "\n"), nil
}

func quoteSystemd(value string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		"\n", `\n`,
		"\r", `\r`,
		"\t", `\t`,
	)
	return `"` + r.Replace(value) + `"`
}
