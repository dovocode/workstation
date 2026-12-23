package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/internal/secrets"
)

func TestTailscaleCheckSetupAndServeRoutes(t *testing.T) {
	running := false
	served := false
	var gotAuthKeyEnv string
	var serveArgs []string

	runner := &resources.FakeRunner{
		Handler: func(_ context.Context, command string, args []string, opts resources.RunOptions) (resources.CommandResult, error) {
			if command != "tailscale" || len(args) == 0 {
				return resources.CommandResult{ExitCode: 1}, nil
			}
			switch args[0] {
			case "version":
				return resources.CommandResult{ExitCode: 0, Stdout: "1.80.0\n"}, nil
			case "status":
				if running {
					return resources.CommandResult{ExitCode: 0, Stdout: `{"BackendState":"Running"}`}, nil
				}
				return resources.CommandResult{ExitCode: 0, Stdout: `{"BackendState":"NeedsLogin"}`}, nil
			case "up":
				gotAuthKeyEnv = opts.Environment["TS_AUTHKEY"]
				running = true
				return resources.CommandResult{ExitCode: 0}, nil
			case "serve":
				if len(args) >= 2 && args[1] == "status" {
					if served {
						return resources.CommandResult{ExitCode: 0, Stdout: `{"Web":{"host:8443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8080"}}}}}`}, nil
					}
					return resources.CommandResult{ExitCode: 0, Stdout: `{}`}, nil
				}
				serveArgs = append([]string{}, args...)
				served = true
				return resources.CommandResult{ExitCode: 0}, nil
			default:
				return resources.CommandResult{ExitCode: 0}, nil
			}
		},
	}

	payload, _ := json.Marshal(Payload{
		Name:     "mesh",
		Install:  true,
		Hostname: "studio",
		AuthKey:  secrets.Encode(secrets.Ref{Provider: secrets.ProviderOp, Key: "op://Dev/Tailscale/auth-key"}),
		Routes: []ServeRoute{
			{Name: "llm", HTTPSPort: 8443, Target: "http://127.0.0.1:8080"},
		},
	})

	ctx := secrets.WithResolver(context.Background(), secrets.ResolverFunc(func(_ context.Context, _ secrets.Ref) (string, error) {
		return "tskey-auth-xyz", nil
	}))

	var out, errBuf bytes.Buffer
	if rc := Run(ctx, string(payload), "check", nil, runner, &out, &errBuf); rc == 0 {
		t.Fatalf("expected check to fail before setup")
	}

	out.Reset()
	errBuf.Reset()
	if rc := Run(ctx, string(payload), "setup", nil, runner, &out, &errBuf); rc != 0 {
		t.Fatalf("setup rc=%d stderr=%s", rc, errBuf.String())
	}
	if gotAuthKeyEnv != "tskey-auth-xyz" {
		t.Fatalf("expected TS_AUTHKEY env, got %q", gotAuthKeyEnv)
	}
	if !strings.Contains(strings.Join(serveArgs, " "), "--https=8443") {
		t.Fatalf("unexpected serve args: %v", serveArgs)
	}

	out.Reset()
	errBuf.Reset()
	if rc := Run(ctx, string(payload), "check", nil, runner, &out, &errBuf); rc != 0 {
		t.Fatalf("expected check to pass after setup, rc=%d stderr=%s", rc, errBuf.String())
	}
}
