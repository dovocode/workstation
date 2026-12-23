package resources

import (
	"context"
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

// ResolveTaskName follows task aliases while rejecting cycles and unknown targets.
func ResolveTaskName(name string, tasks map[string]ir.TaskDefinition, aliases map[string]string) (string, error) {
	visited := map[string]bool{}
	var chain []string
	current := name
	for {
		target, isAlias := aliases[current]
		if !isAlias {
			break
		}
		if visited[current] {
			chain = append(chain, current)
			return "", fmt.Errorf("task alias cycle: %s", strings.Join(chain, " -> "))
		}
		visited[current] = true
		chain = append(chain, current)
		current = target
	}
	if _, ok := tasks[current]; !ok {
		return "", fmt.Errorf("unknown task: %s", current)
	}
	return current, nil
}

// RunTask executes one declared task or alias, appending CLI arguments directly without shell interpolation.
func RunTask(ctx context.Context, cfg ir.ResolvedConfig, name string, extraArgs []string, runner Runner) (CommandResult, error) {
	resolved, err := ResolveTaskName(name, cfg.Tasks, cfg.Aliases)
	if err != nil {
		return CommandResult{}, err
	}
	task := cfg.Tasks[resolved]
	args := make([]string, 0, len(task.Args)+len(extraArgs))
	args = append(args, task.Args...)
	args = append(args, extraArgs...)
	return runner.Run(ctx, task.Command, args, RunOptions{
		Cwd:          task.Cwd,
		Environment:  task.Environment,
		StreamOutput: true,
	})
}
