package netbird

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"

	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/internal/secrets"
)

// Payload describes a managed NetBird peer invoked via `workstation _runtime netbird`.
type Payload struct {
	Name                string `json:"name"`
	Binary              string `json:"binary,omitempty"`
	Install             bool   `json:"install"`
	Service             bool   `json:"service"`
	Profile             string `json:"profile,omitempty"`
	ManagementURL       string `json:"managementUrl,omitempty"`
	Hostname            string `json:"hostname,omitempty"`
	SetupKey            string `json:"setupKey,omitempty"` // secret ref marker, resolved at runtime
	AllowServerSSH      *bool  `json:"allowServerSsh,omitempty"`
	AllowServerVNC      *bool  `json:"allowServerVnc,omitempty"`
	DisableDNS          *bool  `json:"disableDns,omitempty"`
	DisableClientRoutes *bool  `json:"disableClientRoutes,omitempty"`
	DisableServerRoutes *bool  `json:"disableServerRoutes,omitempty"`
	BlockInbound        *bool  `json:"blockInbound,omitempty"`
	BlockLANAccess      *bool  `json:"blockLanAccess,omitempty"`
	EnableLocalMetrics  *bool  `json:"enableLocalMetrics,omitempty"`
	LocalMetricsAddress string `json:"localMetricsAddress,omitempty"`
	NoBrowser           *bool  `json:"noBrowser,omitempty"`
}

type statusJSON struct {
	Management struct {
		URL       string `json:"url"`
		Connected bool   `json:"connected"`
	} `json:"management"`
	CLIVersion    string `json:"cliVersion"`
	DaemonVersion string `json:"daemonVersion"`
	NetBirdIP     string `json:"netbirdIp"`
	FQDN          string `json:"fqdn"`
}

// Run executes a NetBird runtime action (`check`, `setup`, `up`, `down`, `status`, `networks`).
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
		fmt.Fprintf(stderr, "invalid netbird payload: %v\n", err)
		return 1
	}
	bin := p.Binary
	if bin == "" {
		bin = "netbird"
	}

	switch action {
	case "check":
		ok, reason := isConnected(ctx, bin, p, runner)
		if !ok {
			fmt.Fprintf(stderr, "netbird %s not converged: %s\n", p.Name, reason)
			return 1
		}
		fmt.Fprintf(stdout, "netbird %s connected\n", p.Name)
		return 0

	case "status":
		args := append([]string{"status"}, extra...)
		res, err := runner.Run(ctx, bin, args, resources.RunOptions{})
		if err != nil {
			fmt.Fprintf(stderr, "netbird status failed: %v\n", err)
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
			fmt.Fprintf(stderr, "netbird down failed: %v\n", err)
			return 1
		}
		return res.ExitCode

	case "networks":
		res, err := runner.Run(ctx, bin, []string{"networks", "list"}, resources.RunOptions{})
		if err != nil {
			fmt.Fprintf(stderr, "netbird networks list failed: %v\n", err)
			return 1
		}
		fmt.Fprint(stdout, res.Stdout)
		if res.Stderr != "" {
			fmt.Fprint(stderr, res.Stderr)
		}
		return res.ExitCode

	case "setup", "up":
		if err := ensureSetup(ctx, bin, p, action == "up", runner, stdout); err != nil {
			fmt.Fprintf(stderr, "netbird %s %s failed: %v\n", p.Name, action, err)
			return 1
		}
		return 0

	default:
		fmt.Fprintf(stderr, "unknown netbird action %q (expected check, setup, up, down, status, networks)\n", action)
		return 1
	}
}

func isConnected(ctx context.Context, bin string, p Payload, runner resources.Runner) (bool, string) {
	res, err := runner.Run(ctx, bin, []string{"status", "--json"}, resources.RunOptions{})
	if err != nil {
		return false, fmt.Sprintf("cannot run %s: %v", bin, err)
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		if msg == "" {
			msg = fmt.Sprintf("exit %d", res.ExitCode)
		}
		return false, msg
	}
	var st statusJSON
	if err := json.Unmarshal([]byte(res.Stdout), &st); err != nil {
		return false, fmt.Sprintf("invalid status JSON: %v", err)
	}
	if !st.Management.Connected {
		return false, "peer is not connected to management server"
	}
	if st.CLIVersion != "" && st.DaemonVersion != "" && st.CLIVersion != st.DaemonVersion {
		return false, fmt.Sprintf("daemon version %s differs from CLI version %s", st.DaemonVersion, st.CLIVersion)
	}
	if p.ManagementURL != "" && !sameURL(st.Management.URL, p.ManagementURL) {
		return false, fmt.Sprintf("connected management URL %q differs from %q", st.Management.URL, p.ManagementURL)
	}
	return true, ""
}

func hasDaemonVersionMismatch(ctx context.Context, bin string, runner resources.Runner) bool {
	res, err := runner.Run(ctx, bin, []string{"status", "--json"}, resources.RunOptions{})
	if err != nil || res.ExitCode != 0 {
		return false
	}
	var st statusJSON
	if err := json.Unmarshal([]byte(res.Stdout), &st); err != nil {
		return false
	}
	return st.CLIVersion != "" && st.DaemonVersion != "" && st.CLIVersion != st.DaemonVersion
}

func ensureSetup(ctx context.Context, bin string, p Payload, interactive bool, runner resources.Runner, stdout io.Writer) error {
	if p.Install && !binaryAvailable(ctx, bin, runner) {
		if err := installNetBird(ctx, runner); err != nil {
			return err
		}
	}

	if p.Service {
		svcRes, err := runner.Run(ctx, bin, []string{"service", "status"}, resources.RunOptions{})
		if err != nil || svcRes.ExitCode != 0 || !strings.Contains(strings.ToLower(svcRes.Stdout), "running") {
			if _, err := runner.Run(ctx, bin, []string{"service", "install"}, resources.RunOptions{}); err != nil {
				return fmt.Errorf("netbird service install: %w", err)
			}
			if _, err := resources.RequireSuccess(ctx, runner, bin, []string{"service", "start"}, resources.RunOptions{}); err != nil {
				return err
			}
		} else if hasDaemonVersionMismatch(ctx, bin, runner) {
			if _, err := resources.RequireSuccess(ctx, runner, bin, []string{"service", "restart"}, resources.RunOptions{}); err != nil {
				return err
			}
		}
	}

	if p.Profile != "" {
		listRes, err := runner.Run(ctx, bin, []string{"profile", "list"}, resources.RunOptions{})
		if err == nil && listRes.ExitCode == 0 && !containsProfile(listRes.Stdout, p.Profile) {
			if _, err := resources.RequireSuccess(ctx, runner, bin, []string{"profile", "add", p.Profile}, resources.RunOptions{}); err != nil {
				return err
			}
		}
		if _, err := resources.RequireSuccess(ctx, runner, bin, []string{"profile", "select", p.Profile}, resources.RunOptions{}); err != nil {
			return err
		}
	}

	if !interactive {
		if ok, _ := isConnected(ctx, bin, p, runner); ok {
			fmt.Fprintf(stdout, "netbird %s already connected\n", p.Name)
			return nil
		}
	}

	if p.SetupKey == "" && !interactive {
		return fmt.Errorf("netbird %s is not logged in and no setup_key is configured; run 'workstation %s:up' to complete SSO login", p.Name, p.Name)
	}

	args := buildUpArgs(p)
	var cleanup func()
	if p.SetupKey != "" {
		resolvedKey, err := secrets.ResolveString(ctx, p.SetupKey)
		if err != nil {
			return fmt.Errorf("resolve netbird setup_key: %w", err)
		}
		keyFile, clean, err := secrets.WriteEphemeralSecretFile(strings.TrimSpace(resolvedKey))
		if err != nil {
			return fmt.Errorf("create ephemeral setup-key file: %w", err)
		}
		cleanup = clean
		defer cleanup()
		args = append(args, "--setup-key-file", keyFile)
	}

	if _, err := resources.RequireSuccess(ctx, runner, bin, args, resources.RunOptions{StreamOutput: interactive}); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "netbird %s connected\n", p.Name)
	return nil
}

func buildUpArgs(p Payload) []string {
	args := []string{"up"}
	if p.Profile != "" {
		args = append(args, "--profile", p.Profile)
	}
	if p.ManagementURL != "" {
		args = append(args, "--management-url", p.ManagementURL)
	}
	if p.Hostname != "" {
		args = append(args, "--hostname", p.Hostname)
	}
	if p.AllowServerSSH != nil {
		args = append(args, fmt.Sprintf("--allow-server-ssh=%t", *p.AllowServerSSH))
	}
	if p.AllowServerVNC != nil {
		args = append(args, fmt.Sprintf("--allow-server-vnc=%t", *p.AllowServerVNC))
	}
	if p.DisableDNS != nil {
		args = append(args, fmt.Sprintf("--disable-dns=%t", *p.DisableDNS))
	}
	if p.DisableClientRoutes != nil {
		args = append(args, fmt.Sprintf("--disable-client-routes=%t", *p.DisableClientRoutes))
	}
	if p.DisableServerRoutes != nil {
		args = append(args, fmt.Sprintf("--disable-server-routes=%t", *p.DisableServerRoutes))
	}
	if p.BlockInbound != nil {
		args = append(args, fmt.Sprintf("--block-inbound=%t", *p.BlockInbound))
	}
	if p.BlockLANAccess != nil {
		args = append(args, fmt.Sprintf("--block-lan-access=%t", *p.BlockLANAccess))
	}
	if p.EnableLocalMetrics != nil {
		args = append(args, fmt.Sprintf("--enable-local-metrics=%t", *p.EnableLocalMetrics))
	}
	if p.LocalMetricsAddress != "" {
		args = append(args, "--local-metrics-address", p.LocalMetricsAddress)
	}
	if p.NoBrowser != nil {
		if *p.NoBrowser {
			args = append(args, "--no-browser")
		}
	} else if p.SetupKey != "" {
		args = append(args, "--no-browser")
	}
	return args
}

func binaryAvailable(ctx context.Context, bin string, runner resources.Runner) bool {
	if _, isProcess := runner.(*resources.ProcessRunner); isProcess {
		_, err := exec.LookPath(bin)
		return err == nil
	}
	res, err := runner.Run(ctx, bin, []string{"version"}, resources.RunOptions{})
	return err == nil && res.ExitCode == 0
}

func installNetBird(ctx context.Context, runner resources.Runner) error {
	if runtime.GOOS == "darwin" {
		if _, err := resources.RequireSuccess(ctx, runner, "brew", []string{"tap", "netbirdio/tap"}, resources.RunOptions{StreamOutput: true}); err != nil {
			return err
		}
		_, err := resources.RequireSuccess(ctx, runner, "brew", []string{"install", "netbirdio/tap/netbird"}, resources.RunOptions{StreamOutput: true})
		return err
	}
	_, err := resources.RequireSuccess(ctx, runner, "/bin/sh", []string{"-c", "curl -fsSL https://pkgs.netbird.io/install.sh | sh"}, resources.RunOptions{StreamOutput: true})
	return err
}

func containsProfile(output, name string) bool {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		if trimmed == name || strings.HasPrefix(trimmed, name+" ") {
			return true
		}
	}
	return false
}

func sameURL(a, b string) bool {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(a)), "/") ==
		strings.TrimRight(strings.ToLower(strings.TrimSpace(b)), "/")
}
