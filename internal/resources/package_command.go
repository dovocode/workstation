package resources

import (
	"context"
	"encoding/json"
)

// PackageCommand represents a validated native package mutation with targets separate from shared flags.
type PackageCommand struct {
	Command string
	Args    []string
	Targets []string
	Options RunOptions
	Single  bool
}

// RunPackageCommand executes a prepared package mutation, streaming output.
func RunPackageCommand(ctx context.Context, mutation *PackageCommand, runner Runner) error {
	if mutation == nil {
		return nil
	}
	args := make([]string, 0, len(mutation.Args)+len(mutation.Targets))
	args = append(args, mutation.Args...)
	args = append(args, mutation.Targets...)
	opts := mutation.Options
	opts.StreamOutput = true
	_, err := RequireSuccess(ctx, runner, mutation.Command, args, opts)
	return err
}

// PackageCommandKey returns a grouping key for commands that can share a single native transaction,
// or "" when the command must execute alone.
func PackageCommandKey(mutation *PackageCommand) string {
	if mutation == nil || mutation.Single {
		return ""
	}
	raw, err := json.Marshal([]any{mutation.Command, mutation.Args, mutation.Options})
	if err != nil {
		return ""
	}
	return string(raw)
}
