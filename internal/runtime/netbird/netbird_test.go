package netbird

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/internal/secrets"
)

func TestNetBirdCheckAndEphemeralSetupKeyFile(t *testing.T) {
	var seenSetupKeyFile string
	var seenKeyContent string
	var seenArgs []string
	connected := false

	runner := &resources.FakeRunner{
		Handler: func(_ context.Context, command string, args []string, _ resources.RunOptions) (resources.CommandResult, error) {
			if command != "netbird" || len(args) == 0 {
				return resources.CommandResult{ExitCode: 1, Stderr: "unexpected"}, nil
			}
			switch args[0] {
			case "version":
				return resources.CommandResult{ExitCode: 0, Stdout: "0.85.2\n"}, nil
			case "service":
				return resources.CommandResult{ExitCode: 0, Stdout: "Running\n"}, nil
			case "profile":
				if args[1] == "list" {
					return resources.CommandResult{ExitCode: 0, Stdout: "default\n"}, nil
				}
				return resources.CommandResult{ExitCode: 0}, nil
			case "status":
				if connected {
					return resources.CommandResult{
						ExitCode: 0,
						Stdout:   `{"management":{"url":"https://api.netbird.io:443","connected":true}}`,
					}, nil
				}
				return resources.CommandResult{
					ExitCode: 0,
					Stdout:   `{"management":{"url":"https://api.netbird.io:443","connected":false}}`,
				}, nil
			case "up":
				seenArgs = append([]string{}, args...)
				for i := 0; i < len(args)-1; i++ {
					if args[i] == "--setup-key-file" {
						seenSetupKeyFile = args[i+1]
						raw, err := os.ReadFile(seenSetupKeyFile)
						if err == nil {
							seenKeyContent = string(raw)
						}
					}
					if args[i] == "-k" || args[i] == "--setup-key" {
						t.Errorf("setup key must never be passed via argv flag %s", args[i])
					}
				}
				connected = true
				return resources.CommandResult{ExitCode: 0}, nil
			default:
				return resources.CommandResult{ExitCode: 0}, nil
			}
		},
	}

	allowSSH := true
	payload, _ := json.Marshal(Payload{
		Name:           "mesh",
		Install:        true,
		Service:        true,
		Profile:        "work",
		ManagementURL:  "https://api.netbird.io:443",
		Hostname:       "studio",
		SetupKey:       secrets.Encode(secrets.Ref{Provider: secrets.ProviderOp, Key: "op://Dev/NetBird/setup-key"}),
		AllowServerSSH: &allowSSH,
	})

	ctx := secrets.WithResolver(context.Background(), secrets.ResolverFunc(func(_ context.Context, _ secrets.Ref) (string, error) {
		return "NB-SETUP-KEY-1234", nil
	}))

	var out, errBuf bytes.Buffer
	if rc := Run(ctx, string(payload), "check", nil, runner, &out, &errBuf); rc == 0 {
		t.Fatalf("expected check to fail before login")
	}

	out.Reset()
	errBuf.Reset()
	if rc := Run(ctx, string(payload), "setup", nil, runner, &out, &errBuf); rc != 0 {
		t.Fatalf("setup rc=%d stderr=%s", rc, errBuf.String())
	}
	if seenSetupKeyFile == "" || seenKeyContent != "NB-SETUP-KEY-1234" {
		t.Fatalf("expected ephemeral setup-key-file with resolved key, got path=%q content=%q", seenSetupKeyFile, seenKeyContent)
	}
	if _, err := os.Stat(seenSetupKeyFile); !os.IsNotExist(err) {
		t.Fatalf("ephemeral setup key file must be removed after netbird up, err=%v", err)
	}
	if !strings.Contains(strings.Join(seenArgs, " "), "--allow-server-ssh=true") || !strings.Contains(strings.Join(seenArgs, " "), "--no-browser") {
		t.Fatalf("unexpected netbird up args: %v", seenArgs)
	}

	out.Reset()
	errBuf.Reset()
	if rc := Run(ctx, string(payload), "check", nil, runner, &out, &errBuf); rc != 0 {
		t.Fatalf("expected check to pass after setup, rc=%d stderr=%s", rc, errBuf.String())
	}
}
