package render

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

// ValidateShellContent parses candidate shell files with `<shell> -f -n` without executing code.
func ValidateShellContent(ctx context.Context, res ir.Resource, content string) error {
	switch res.Format {
	case ir.FormatSh, ir.FormatBash, ir.FormatZsh:
	default:
		return nil
	}
	cmd := exec.CommandContext(ctx, string(res.Format), "-f", "-n")
	cmd.Stdin = strings.NewReader(content)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("invalid %s file %s: %s", res.Format, res.Target, msg)
	}
	return nil
}
