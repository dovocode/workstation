package resources

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// RunOptions configures one direct process execution without an implicit shell.
type RunOptions struct {
	Cwd          string
	Environment  map[string]string
	StreamOutput bool
	Stdin        string
	NullStdin    bool
	Timeout      time.Duration
}

// CommandResult captures the exit status and output of a process run.
type CommandResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// Runner executes direct child processes and optionally reports progress.
type Runner interface {
	Run(ctx context.Context, command string, args []string, opts RunOptions) (CommandResult, error)
	Report(message string)
}

// ProcessRunner executes real child processes, inheriting stdin and capturing stdout/stderr.
type ProcessRunner struct {
	Progress bool
	Verbose  bool
	Stdout   io.Writer
	Stderr   io.Writer
}

var safeArgRe = regexp.MustCompile(`^[\w./:@=+-]+$`)

// Report prints progress lines to stderr when Progress or Verbose is enabled.
func (p *ProcessRunner) Report(message string) {
	if !p.Progress && !p.Verbose {
		return
	}
	errOut := p.Stderr
	if errOut == nil {
		errOut = os.Stderr
	}
	fmt.Fprintf(errOut, "  %s\n", message)
}

// Run executes command directly without a shell. Spawn failures return an error;
// nonzero process exits return a CommandResult with ExitCode != 0 and nil error.
func (p *ProcessRunner) Run(ctx context.Context, command string, args []string, opts RunOptions) (CommandResult, error) {
	started := time.Now()
	outWriter := p.Stdout
	if outWriter == nil {
		outWriter = os.Stdout
	}
	errWriter := p.Stderr
	if errWriter == nil {
		errWriter = os.Stderr
	}

	if p.Verbose {
		formatted := make([]string, 0, 1+len(args))
		formatted = append(formatted, formatArg(command))
		for _, a := range args {
			formatted = append(formatted, formatArg(a))
		}
		cwdSuffix := ""
		if opts.Cwd != "" {
			cwdSuffix = fmt.Sprintf(" (in %s)", opts.Cwd)
		}
		fmt.Fprintf(errWriter, "  $ %s%s\n", strings.Join(formatted, " "), cwdSuffix)
	}

	execCommand := command
	if command == "workstation" && len(args) > 0 && args[0] == "_runtime" {
		if self, exeErr := os.Executable(); exeErr == nil && self != "" {
			execCommand = self
		}
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, execCommand, args...)
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	if len(opts.Environment) > 0 {
		env := os.Environ()
		keys := make([]string, 0, len(opts.Environment))
		for k := range opts.Environment {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			env = append(env, k+"="+opts.Environment[k])
		}
		cmd.Env = env
	}
	switch {
	case opts.Stdin != "":
		cmd.Stdin = strings.NewReader(opts.Stdin)
	case opts.NullStdin:
		cmd.Stdin = nil
	default:
		cmd.Stdin = os.Stdin
	}

	stream := p.Verbose || (p.Progress && opts.StreamOutput)
	var stdoutBuf, stderrBuf bytes.Buffer
	if stream {
		cmd.Stdout = io.MultiWriter(&stdoutBuf, outWriter)
		cmd.Stderr = io.MultiWriter(&stderrBuf, errWriter)
	} else {
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
	}

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return CommandResult{}, err
		}
	}

	if p.Verbose || (p.Progress && opts.StreamOutput && exitCode != 0) {
		fmt.Fprintf(errWriter, "  -> exit %d (%.1fs)\n", exitCode, time.Since(started).Seconds())
	}

	return CommandResult{
		ExitCode: exitCode,
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
	}, nil
}

func formatArg(v string) string {
	if safeArgRe.MatchString(v) {
		return v
	}
	return fmt.Sprintf("%q", v)
}

// RecordedCall stores a single invocation recorded by FakeRunner.
type RecordedCall struct {
	Command string
	Args    []string
	Opts    RunOptions
}

// FakeRunner is a thread-safe test double for Runner.
type FakeRunner struct {
	mu      sync.Mutex
	Handler func(ctx context.Context, command string, args []string, opts RunOptions) (CommandResult, error)
	Calls   []RecordedCall
	Reports []string
}

func (f *FakeRunner) Run(ctx context.Context, command string, args []string, opts RunOptions) (CommandResult, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, RecordedCall{
		Command: command,
		Args:    append([]string(nil), args...),
		Opts:    opts,
	})
	handler := f.Handler
	f.mu.Unlock()
	if handler == nil {
		return CommandResult{ExitCode: 0}, nil
	}
	return handler(ctx, command, args, opts)
}

func (f *FakeRunner) Report(message string) {
	f.mu.Lock()
	f.Reports = append(f.Reports, message)
	f.mu.Unlock()
}
