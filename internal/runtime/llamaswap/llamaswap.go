package llamaswap

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/dovocode/workstation/internal/resources"
)

// Payload describes a managed llama-swap runtime instance invoked via `workstation _runtime llama-swap`.
type Payload struct {
	Name         string `json:"name"`
	Binary       string `json:"binary"`
	ConfigPath   string `json:"configPath"`
	Listen       string `json:"listen"`
	ServiceLabel string `json:"serviceLabel,omitempty"` // darwin LaunchAgent label
	ServiceName  string `json:"serviceName,omitempty"`  // linux systemd user service name
	LogPath      string `json:"logPath,omitempty"`
	TLS          bool   `json:"tls,omitempty"`
}

// Run executes a llama-swap management action (`validate`, `status`, `models`, `logs`, `restart`, `check`).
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
		fmt.Fprintf(stderr, "invalid llama-swap payload: %v\n", err)
		return 1
	}
	if p.Binary == "" {
		p.Binary = "llama-swap"
	}
	if p.Listen == "" {
		p.Listen = "127.0.0.1:8080"
	}

	switch action {
	case "validate":
		res, err := runner.Run(ctx, p.Binary, []string{"-validate", "-config", p.ConfigPath}, resources.RunOptions{})
		if err != nil {
			fmt.Fprintf(stderr, "llama-swap validate failed: %v\n", err)
			return 1
		}
		if res.ExitCode != 0 {
			msg := strings.TrimSpace(res.Stderr)
			if msg == "" {
				msg = strings.TrimSpace(res.Stdout)
			}
			fmt.Fprintf(stderr, "llama-swap config invalid (%d): %s\n", res.ExitCode, msg)
			return 1
		}
		fmt.Fprintf(stdout, "OK %s (%s)\n", p.Name, p.ConfigPath)
		return 0

	case "status", "check":
		res, err := runner.Run(ctx, p.Binary, []string{"-validate", "-config", p.ConfigPath}, resources.RunOptions{})
		if err != nil || res.ExitCode != 0 {
			fmt.Fprintf(stderr, "llama-swap %s config validation failed: %s\n", p.Name, strings.TrimSpace(res.Stderr+res.Stdout))
			return 1
		}
		url := baseURL(p) + "/health"
		body, code, err := httpGet(ctx, url, 3*time.Second)
		if err != nil {
			fmt.Fprintf(stderr, "llama-swap %s unreachable at %s: %v\n", p.Name, url, err)
			return 1
		}
		if code < 200 || code >= 300 {
			fmt.Fprintf(stderr, "llama-swap %s health check returned HTTP %d: %s\n", p.Name, code, strings.TrimSpace(body))
			return 1
		}
		fmt.Fprintf(stdout, "llama-swap %s healthy (%s)\n", p.Name, url)
		return 0

	case "models":
		url := baseURL(p) + "/v1/models"
		body, code, err := httpGet(ctx, url, 5*time.Second)
		if err != nil {
			fmt.Fprintf(stderr, "llama-swap %s models query failed: %v\n", p.Name, err)
			return 1
		}
		if code < 200 || code >= 300 {
			fmt.Fprintf(stderr, "llama-swap %s /v1/models returned HTTP %d: %s\n", p.Name, code, strings.TrimSpace(body))
			return 1
		}
		fmt.Fprintln(stdout, strings.TrimSpace(body))
		return 0

	case "logs":
		if p.LogPath == "" {
			fmt.Fprintln(stderr, "no log path configured for llama-swap")
			return 1
		}
		raw, err := os.ReadFile(p.LogPath)
		if err != nil {
			fmt.Fprintf(stderr, "cannot read llama-swap log %s: %v\n", p.LogPath, err)
			return 1
		}
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(lines) > 100 {
			lines = lines[len(lines)-100:]
		}
		fmt.Fprintln(stdout, strings.Join(lines, "\n"))
		return 0

	case "restart":
		if runtime.GOOS == "darwin" {
			target := fmt.Sprintf("gui/%d/%s", os.Getuid(), p.ServiceLabel)
			res, err := runner.Run(ctx, "launchctl", []string{"kickstart", "-k", target}, resources.RunOptions{})
			if err != nil || res.ExitCode != 0 {
				fmt.Fprintf(stderr, "launchctl kickstart failed: %v %s\n", err, strings.TrimSpace(res.Stderr))
				return 1
			}
			fmt.Fprintf(stdout, "Restarted %s\n", p.ServiceLabel)
			return 0
		}
		res, err := runner.Run(ctx, "systemctl", []string{"--user", "restart", p.ServiceName + ".service"}, resources.SystemdUserRunOptions())
		if err != nil || res.ExitCode != 0 {
			fmt.Fprintf(stderr, "systemctl restart failed: %v %s\n", err, strings.TrimSpace(res.Stderr))
			return 1
		}
		fmt.Fprintf(stdout, "Restarted %s\n", p.ServiceName)
		return 0

	default:
		fmt.Fprintf(stderr, "unknown llama-swap action %q (expected validate, status, models, logs, restart, check)\n", action)
		return 1
	}
}

func baseURL(p Payload) string {
	scheme := "http"
	if p.TLS {
		scheme = "https"
	}
	addr := p.Listen
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	if strings.HasPrefix(addr, "0.0.0.0:") {
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	}
	return scheme + "://" + addr
}

func httpGet(ctx context.Context, url string, timeout time.Duration) (string, int, error) {
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", resp.StatusCode, err
	}
	return string(data), resp.StatusCode, nil
}
