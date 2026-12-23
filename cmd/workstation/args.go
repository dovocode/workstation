package main

import (
	"fmt"
	"strings"
)

// cliOptions holds the parsed CLI invocation while preserving literal task arguments.
type cliOptions struct {
	ShowHelp    bool
	ShowVersion bool

	Command    string // "", "build", "plan", "upgrade", "init", "update", "check", "fmt", "migrate-state", "status", "doctor", "history", "rollback", "lock"
	UpgradeIDs []string
	ExtraArgs  []string // literal args for task, fmt, rollback, lock, migrate-state, check

	Frozen           bool
	NoRemove         bool
	NoSecrets        bool
	RefreshRemote    bool
	VerifyExtensions bool
	Verbose          bool
	ListTasks     bool
	JSONOut       bool
	FmtWrite      bool
	FmtCheck      bool
	Force         bool

	ConfigPath    string
	ConfigSHA256  string
	Machine       string
	Platform      string
	FromConfig    string
	FromStateFile string

	Task     string
	TaskArgs []string
}

var topLevelCommands = map[string]bool{
	"build":         true,
	"plan":          true,
	"upgrade":       true,
	"init":          true,
	"update":        true,
	"check":         true,
	"fmt":           true,
	"lsp":           true,
	"tools":         true,
	"migrate-state": true,
	"status":        true,
	"doctor":        true,
	"history":       true,
	"rollback":      true,
	"lock":          true,
}

func parseCLIArgs(args []string) (cliOptions, error) {
	var opts cliOptions
	if len(args) == 0 {
		opts.ShowHelp = true
		return opts, nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--version" {
			opts.ShowVersion = true
			return opts, nil
		}
		if arg == "help" || arg == "--help" || arg == "-h" {
			opts.ShowHelp = true
			return opts, nil
		}

		// Subcommands with dedicated positional/flag tails stop global parsing cleanly.
		if opts.Command == "fmt" {
			switch arg {
			case "--write":
				opts.FmtWrite = true
			case "--check":
				opts.FmtCheck = true
			default:
				if strings.HasPrefix(arg, "-") {
					return cliOptions{}, fmt.Errorf("unknown fmt flag: %s", arg)
				}
				opts.ExtraArgs = append(opts.ExtraArgs, arg)
			}
			continue
		}
		if opts.Command == "lock" || opts.Command == "rollback" {
			if arg == "--config" || arg == "--machine" || arg == "--sha256" {
				val, err := requireFlagValue(args, &i, arg)
				if err != nil {
					return cliOptions{}, err
				}
				switch arg {
				case "--config":
					opts.ConfigPath = val
				case "--machine":
					opts.Machine = val
				case "--sha256":
					opts.ConfigSHA256 = val
				}
				continue
			}
			if arg == "--refresh-remote" {
				opts.RefreshRemote = true
				continue
			}
			if arg == "-v" || arg == "--verbose" {
				opts.Verbose = true
				continue
			}
			opts.ExtraArgs = append(opts.ExtraArgs, arg)
			continue
		}

		switch arg {
		case "--frozen-lockfile":
			opts.Frozen = true
			continue
		case "--no-remove":
			opts.NoRemove = true
			continue
		case "--no-secrets":
			opts.NoSecrets = true
			continue
		case "--refresh-remote":
			opts.RefreshRemote = true
			continue
		case "--verify-extensions":
			opts.VerifyExtensions = true
			continue
		case "--verbose", "-v":
			opts.Verbose = true
			continue
		case "--list-tasks":
			opts.ListTasks = true
			continue
		case "--json":
			opts.JSONOut = true
			continue
		case "--force":
			opts.Force = true
			continue
		case "--config":
			val, err := requireFlagValue(args, &i, arg)
			if err != nil {
				return cliOptions{}, err
			}
			opts.ConfigPath = val
			continue
		case "--sha256":
			val, err := requireFlagValue(args, &i, arg)
			if err != nil {
				return cliOptions{}, err
			}
			opts.ConfigSHA256 = val
			continue
		case "--machine":
			val, err := requireFlagValue(args, &i, arg)
			if err != nil {
				return cliOptions{}, err
			}
			opts.Machine = val
			continue
		case "--platform":
			val, err := requireFlagValue(args, &i, arg)
			if err != nil {
				return cliOptions{}, err
			}
			opts.Platform = val
			continue
		case "--from-config":
			val, err := requireFlagValue(args, &i, arg)
			if err != nil {
				return cliOptions{}, err
			}
			opts.FromConfig = val
			continue
		case "--from", "--from-state":
			val, err := requireFlagValue(args, &i, arg)
			if err != nil {
				return cliOptions{}, err
			}
			opts.FromStateFile = val
			continue
		}

		if topLevelCommands[arg] && opts.Command == "" {
			opts.Command = arg
			continue
		}

		if opts.Command == "upgrade" && strings.HasPrefix(arg, "package:") {
			opts.UpgradeIDs = append(opts.UpgradeIDs, arg)
			continue
		}

		if opts.Command != "" {
			return cliOptions{}, fmt.Errorf("%s cannot be combined with %q", opts.Command, arg)
		}

		if strings.HasPrefix(arg, "-") {
			return cliOptions{}, fmt.Errorf("unknown argument: %s", arg)
		}
		opts.Task = arg
		rest := args[i+1:]
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		opts.TaskArgs = rest
		break
	}

	if err := validateCLIOptions(opts); err != nil {
		return cliOptions{}, err
	}
	return opts, nil
}

func requireFlagValue(args []string, idx *int, flagName string) (string, error) {
	*idx++
	if *idx >= len(args) || args[*idx] == "" || strings.HasPrefix(args[*idx], "--") {
		return "", fmt.Errorf("%s requires a value", flagName)
	}
	return args[*idx], nil
}

func validateCLIOptions(opts cliOptions) error {
	if opts.ListTasks && (opts.Task != "" || opts.Command != "") {
		return fmt.Errorf("--list-tasks cannot be combined with a command or task name")
	}
	if opts.Command == "upgrade" && opts.Frozen {
		return fmt.Errorf("upgrade cannot be combined with --frozen-lockfile")
	}
	if opts.Frozen && opts.RefreshRemote {
		return fmt.Errorf("--refresh-remote cannot be combined with --frozen-lockfile")
	}
	if (opts.Frozen || opts.NoRemove) && opts.Command != "build" && opts.Command != "plan" && opts.Command != "upgrade" {
		return fmt.Errorf("build options require build, plan, or upgrade")
	}
	if opts.Command == "init" && (opts.Machine != "" || opts.Platform != "" || opts.Verbose) {
		return fmt.Errorf("init supports only --config PATH and --help")
	}
	if opts.Command == "update" && (opts.Machine != "" || opts.ConfigPath != "" || opts.Verbose) {
		return fmt.Errorf("update does not accept options or a task")
	}
	if opts.Command == "fmt" && opts.FmtWrite && opts.FmtCheck {
		return fmt.Errorf("--write and --check cannot be used together")
	}
	if (opts.FromStateFile != "" || opts.FromConfig != "") && opts.Command != "migrate-state" {
		return fmt.Errorf("--from, --from-state, and --from-config require migrate-state")
	}
	if opts.Command == "" && opts.Task == "" && !opts.ListTasks {
		return fmt.Errorf("specify build to reconcile the workstation")
	}
	return nil
}
