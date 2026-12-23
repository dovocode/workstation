package resources

import (
	"context"
	"fmt"

	"github.com/dovocode/workstation/internal/ir"
)

// RunAfterApply runs post-apply hooks sequentially, streaming output and stopping on first failure.
func RunAfterApply(ctx context.Context, cfg ir.ResolvedConfig, runner Runner, onProgress func(string)) error {
	for i, hook := range cfg.AfterApply {
		desc := hook.Description
		if desc == "" {
			desc = hook.Command
		}
		label := fmt.Sprintf("afterApply[%d]: %s", i, desc)
		if onProgress != nil {
			onProgress("> " + label)
		}
		cwd := hook.Cwd
		if cwd == "" {
			cwd = cfg.Context.ConfigDir
		}
		if _, err := RequireSuccess(ctx, runner, hook.Command, hook.Args, RunOptions{
			Cwd:          cwd,
			Environment:  hook.Environment,
			StreamOutput: true,
		}); err != nil {
			return fmt.Errorf("%s failed; applied resources remain in place: %w", label, err)
		}
	}
	return nil
}
