package tailscale

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/internal/secrets"
)

// ServeRoute defines one declarative `tailscale serve` or `tailscale funnel` mapping.
type ServeRoute struct {
	Name      string `json:"name"`
	HTTPSPort int    `json:"httpsPort"`
	Path      string `json:"path,omitempty"`
	Target    string `json:"target"`
	Funnel    bool   `json:"funnel,omitempty"`
}

// Payload describes a managed Tailscale node invoked via `workstation _runtime tailscale`.
type Payload struct {
	Name         string       `json:"name"`
	Binary       string       `json:"binary,omitempty"`
	Install      bool         `json:"install"`
	Hostname     string       `json:"hostname,omitempty"`
	AuthKey      string       `json:"authKey,omitempty"` // secret ref marker, passed via TS_AUTHKEY env
	AcceptRoutes *bool        `json:"acceptRoutes,omitempty"`
	AcceptDNS    *bool        `json:"acceptDns,omitempty"`
	SSH          *bool        `json:"ssh,omitempty"`
	Routes       []ServeRoute `json:"routes,omitempty"`
}

type statusJSON struct {
	BackendState string `json:"BackendState"`
}

// Run executes a Tailscale runtime action (`check`, `setup`, `up`, `down`, `status`, `serve`).
func Run(
	ctx context.Context,
	payloadJSON string,
	action string,
	extra []string,
	runner resources.Runner,
	stdout io.Writer,
	stderr io.Writer,
) int {
	var p Payload
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
		fmt.Fprintf(stderr, "invalid tailscale payload: %v\n", err)
		return 1
	}
	bin := p.Binary
	if bin == "" {
		bin = "tailscale"
	}

	switch action {
	case "check":
		ok, reason := checkConverged(ctx, bin, p, runner)
		if !ok {
			fmt.Fprintf(stderr, "tailscale %s not converged: %s\n", p.Name, reason)
			return 1
		}
		fmt.Fprintf(stdout, "tailscale %s running\n", p.Name)
		return 0

	case "status":
		args := append([]string{"status"}, extra...)
		res, err := runner.Run(ctx, bin, args, resources.RunOptions{})
		if err != nil {
			fmt.Fprintf(stderr, "tailscale status failed: %v\n", err)
			return 1
		}
		fmt.Fprint(stdout, res.Stdout)
		if res.Stderr != "" {
			fmt.Fprint(stderr, res.Stderr)
		}
		return res.ExitCode

	case "serve":
		res, err := runner.Run(ctx, bin, []string{"serve", "status"}, resources.RunOptions{})
		if err != nil {
			fmt.Fprintf(stderr, "tailscale serve status failed: %v\n", err)
			return 1
		}
		fmt.Fprint(stdout, res.Stdout)
		if res.Stderr != "" {
			fmt.Fprint(stderr, res.Stderr)
		}
		return res.ExitCode

	case "down":
		res, err := runner.Run(ctx, bin, []string{"down"}, resources.RunOptions{StreamOutput: true})
		if err != nil {
			fmt.Fprintf(stderr, "tailscale down failed: %v\n", err)
			return 1
		}
		return res.ExitCode

	case "setup", "up":
		if err := ensureSetup(ctx, bin, p, action == "up", runner, stdout); err != nil {
			fmt.Fprintf(stderr, "tailscale %s %s failed: %v\n", p.Name, action, err)
			return 1
		}
		return 0

	default:
		fmt.Fprintf(stderr, "unknown tailscale action %q (expected check, setup, up, down, status, serve)\n", action)
		return 1
	}
}

func checkConverged(ctx context.Context, bin string, p Payload, runner resources.Runner) (bool, string) {
	running, reason := isRunning(ctx, bin, runner)
	if !running {
		return false, reason
	}
	if len(p.Routes) == 0 {
		return true, ""
	}
	res, err := runner.Run(ctx, bin, []string{"serve", "status", "--json"}, resources.RunOptions{})
	if err != nil || res.ExitCode != 0 {
		return false, "tailscale serve status unavailable"
	}
	for _, r := range p.Routes {
		if !strings.Contains(res.Stdout, r.Target) || !strings.Contains(res.Stdout, strconv.Itoa(r.HTTPSPort)) {
			return false, fmt.Sprintf("serve route %q (:%d -> %s) not configured", r.Name, r.HTTPSPort, r.Target)
		}
	}
	return true, ""
}

func isRunning(ctx context.Context, bin string, runner resources.Runner) (bool, string) {
	res, err := runner.Run(ctx, bin, []string{"status", "--json"}, resources.RunOptions{})
	if err != nil {
		return false, fmt.Sprintf("cannot run %s: %v", bin, err)
	}
	if res.ExitCode != 0 {
		return false, strings.TrimSpace(res.Stderr + res.Stdout)
	}
	var st statusJSON
	if err := json.Unmarshal([]byte(res.Stdout), &st); err != nil {
		return false, fmt.Sprintf("invalid tailscale status JSON: %v", err)
	}
	if st.BackendState != "Running" {
		return false, fmt.Sprintf("backend state is %q (expected Running)", st.BackendState)
	}
	return true, ""
}

func ensureSetup(ctx context.Context, bin string, p Payload, interactive bool, runner resources.Runner, stdout io.Writer) error {
	if p.Install && !binaryAvailable(ctx, bin, runner) {
		if err := installTailscale(ctx, runner); err != nil {
			return err
		}
	}

	running, _ := isRunning(ctx, bin, runner)
	if !running || interactive {
		if !running && p.AuthKey == "" && !interactive {
			return fmt.Errorf("tailscale %s is not logged in and no auth_key is configured; run 'workstation %s:up' to authenticate", p.Name, p.Name)
		}
		args := []string{"up"}
		if p.Hostname != "" {
			args = append(args, "--hostname", p.Hostname)
		}
		if p.AcceptRoutes != nil {
			args = append(args, fmt.Sprintf("--accept-routes=%t", *p.AcceptRoutes))
		}
		if p.AcceptDNS != nil {
			args = append(args, fmt.Sprintf("--accept-dns=%t", *p.AcceptDNS))
		}
		if p.SSH != nil {
			args = append(args, fmt.Sprintf("--ssh=%t", *p.SSH))
		}
		opts := resources.RunOptions{StreamOutput: interactive}
		if p.AuthKey != "" {
			resolvedKey, err := secrets.ResolveString(ctx, p.AuthKey)
			if err != nil {
				return fmt.Errorf("resolve tailscale auth_key: %w", err)
			}
			opts.Environment = map[string]string{"TS_AUTHKEY": strings.TrimSpace(resolvedKey)}
		}
		if _, err := resources.RequireSuccess(ctx, runner, bin, args, opts); err != nil {
			return err
		}
	}

	for _, r := range p.Routes {
		sub := "serve"
		if r.Funnel {
			sub = "funnel"
		}
		args := []string{sub, "--bg", fmt.Sprintf("--https=%d", r.HTTPSPort)}
		if r.Path != "" && r.Path != "/" {
			args = append(args, "--set-path="+r.Path)
		}
		args = append(args, r.Target)
		if _, err := resources.RequireSuccess(ctx, runner, bin, args, resources.RunOptions{}); err != nil {
			return err
		}
	}

	fmt.Fprintf(stdout, "tailscale %s converged\n", p.Name)
	return nil
}

func binaryAvailable(ctx context.Context, bin string, runner resources.Runner) bool {
	if _, isProcess := runner.(*resources.ProcessRunner); isProcess {
		_, err := exec.LookPath(bin)
		return err == nil
	}
	res, err := runner.Run(ctx, bin, []string{"version"}, resources.RunOptions{})
	return err == nil && res.ExitCode == 0
}

func installTailscale(ctx context.Context, runner resources.Runner) error {
	if runtime.GOOS == "darwin" {
		_, err := resources.RequireSuccess(ctx, runner, "brew", []string{"install", "tailscale"}, resources.RunOptions{StreamOutput: true})
		return err
	}
	_, err := resources.RequireSuccess(ctx, runner, "/bin/sh", []string{"-c", "curl -fsSL https://tailscale.com/install.sh | sh"}, resources.RunOptions{StreamOutput: true})
	return err
}
