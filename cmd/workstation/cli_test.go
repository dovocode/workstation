package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/resources"
)

func TestCLIEndToEndWorkflowInIsolatedTempHome(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", home)

	// Fake bin dir with stub mise & brew so doctor/bootstrap pass without touching real tools.
	fakeBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"mise", "brew", "apt-get", "apt-cache", "dpkg-query", "sudo"} {
		if err := os.WriteFile(filepath.Join(fakeBin, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	installedMise := map[string]bool{}
	var taskLog []string
	runner := &resources.FakeRunner{
		Handler: func(ctx context.Context, cmd string, args []string, opts resources.RunOptions) (resources.CommandResult, error) {
			if cmd == "mise" {
				switch args[0] {
				case "latest":
					return resources.CommandResult{ExitCode: 0, Stdout: "22.14.0\n"}, nil
				case "where":
					if installedMise[args[1]] {
						return resources.CommandResult{ExitCode: 0, Stdout: "/mise/installs/node/22.14.0\n"}, nil
					}
					return resources.CommandResult{ExitCode: 1}, nil
				case "install":
					for _, s := range args[1:] {
						installedMise[s] = true
					}
					return resources.CommandResult{ExitCode: 0}, nil
				}
			}
			if cmd == "echo" {
				taskLog = append(taskLog, strings.Join(args, " "))
				return resources.CommandResult{ExitCode: 0}, nil
			}
			return resources.CommandResult{ExitCode: 0}, nil
		},
	}

	invoke := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runCLI(context.Background(), args, cliDeps{
			Stdout: &stdout,
			Stderr: &stderr,
			NewRunner: func(progress, verbose bool) resources.Runner {
				return runner
			},
		})
		return code, stdout.String(), stderr.String()
	}

	cfgPath := filepath.Join(workDir, "workstation.ws")
	wsSource := `workstation "e2e-test" {
  managers {
    darwin = brew
    linux  = apt
  }
}

let versions: map[string, string] = { node = "22" }

tools mise versions

file mise "~/.config/mise/config.toml" {
  tools = versions
}

file json "~/.config/app.json" {
  value = { greeting = "hi ${ctx.machine}" }
}

task "say" {
  description = "Say hello"
  command     = "echo"
  args        = ["hello"]
}

alias s = "say"
`
	if err := os.WriteFile(cfgPath, []byte(wsSource), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. check
	if code, out, errOut := invoke("check", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "OK ") {
		t.Fatalf("check failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 2. --list-tasks
	if code, out, errOut := invoke("--config", cfgPath, "--list-tasks"); code != 0 || !strings.Contains(out, "say  Say hello") || !strings.Contains(out, "s -> say") {
		t.Fatalf("--list-tasks failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 3. plan (dry run — writes no lock or files)
	if code, out, errOut := invoke("plan", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "No changes applied") {
		t.Fatalf("plan failed (%d): out=%q err=%q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(workDir, "workstation.lock")); !os.IsNotExist(err) {
		t.Fatal("plan must not write workstation.lock")
	}

	// 4. lock update
	if code, out, errOut := invoke("lock", "update", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "Lock updated") {
		t.Fatalf("lock update failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 5. build --frozen-lockfile
	if code, out, errOut := invoke("build", "--config", cfgPath, "--machine", "devbox", "--frozen-lockfile"); code != 0 || !strings.Contains(out, "Reconciled 3 action(s)") {
		t.Fatalf("build failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 6. status & doctor
	if code, out, errOut := invoke("status", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "3/3 resources converged") {
		t.Fatalf("status failed (%d): out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := invoke("doctor", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "OK mise (mise)") {
		t.Fatalf("doctor failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 7. history
	if code, out, errOut := invoke("history", "--config", cfgPath, "--machine", "devbox"); code != 0 || strings.Contains(out, "No recovery snapshots") {
		t.Fatalf("history failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 8. Run task via alias with literal passthrough flags (--foo --config should NOT be eaten by CLI)
	if code, _, errOut := invoke("--config", cfgPath, "s", "--", "--config", "literal-arg"); code != 0 {
		t.Fatalf("alias task run failed (%d): err=%q", code, errOut)
	}
	if len(taskLog) != 1 || taskLog[0] != "hello --config literal-arg" {
		t.Fatalf("unexpected task args passed: %v", taskLog)
	}
}

func TestCLIInternalRuntimeDispatch(t *testing.T) {
	fake := &resources.FakeRunner{
		Handler: func(_ context.Context, _ string, args []string, _ resources.RunOptions) (resources.CommandResult, error) {
			if len(args) == 1 && args[0] == "--version" {
				return resources.CommandResult{Stdout: "msb 0.7.2\n"}, nil
			}
			if len(args) >= 2 && args[0] == "ls" {
				return resources.CommandResult{Stdout: "[]"}, nil
			}
			return resources.CommandResult{}, nil
		},
	}

	invoke := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runCLI(context.Background(), args, cliDeps{
			Stdout:    &stdout,
			Stderr:    &stderr,
			NewRunner: func(_, _ bool) resources.Runner { return fake },
		})
		return code, stdout.String(), stderr.String()
	}

	if code, _, errOut := invoke("_runtime", "unknown", "{}", "check"); code == 0 || !strings.Contains(errOut, "unknown internal runtime") {
		t.Fatalf("expected unknown runtime error, got code=%d err=%q", code, errOut)
	}
	if code, _, errOut := invoke("_runtime", "lima", `{"name":"vm","state":"`+filepath.Join(t.TempDir(), "s")+`"}`, "check"); code == 0 || !strings.Contains(errOut, "not managed yet") {
		t.Fatalf("expected lima unmanaged error, got code=%d err=%q", code, errOut)
	}
	if code, _, errOut := invoke("_runtime", "microsandbox", `{"name":"sb","cli":"msb"}`, "check"); code != 1 || errOut != "" {
		t.Fatalf("expected absent microsandbox check exit 1 with no error, got code=%d err=%q", code, errOut)
	}
	if code, _, errOut := invoke("_runtime", "mobile", `{"backend":"android","name":"px","base":"`+filepath.Join(t.TempDir(), "m")+`"}`, "check"); code != 1 || errOut != "" {
		t.Fatalf("expected absent android check exit 1 with no error, got code=%d err=%q", code, errOut)
	}
}

func TestCLIRemoteImportsAndRemoteConfig(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	cacheRoot := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WORKSTATION_CACHE_DIR", cacheRoot)

	remoteChild := `task "ping" {
  description = "Remote ping"
  command     = "echo"
  args        = ["pong"]
}
`
	remoteBase := `import "./child.ws"

file json "~/.config/remote-app.json" {
  value = { from = "remote-v1" }
}
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/profiles/base.ws":
			_, _ = w.Write([]byte(remoteBase))
		case "/profiles/child.ws":
			_, _ = w.Write([]byte(remoteChild))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	invoke := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runCLI(context.Background(), args, cliDeps{
			Stdout: &stdout,
			Stderr: &stderr,
			NewRunner: func(_, _ bool) resources.Runner {
				return &resources.FakeRunner{}
			},
		})
		return code, stdout.String(), stderr.String()
	}

	// 1. Local config importing remote base.ws (which imports relative ./child.ws).
	localCfg := filepath.Join(workDir, "workstation.ws")
	localSrc := "workstation \"remote-cli\" {}\nimport \"" + srv.URL + "/profiles/base.ws\"\n"
	if err := os.WriteFile(localCfg, []byte(localSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// lock update fetches and records both remote files in workstation.lock.
	if code, out, errOut := invoke("lock", "update", "--config", localCfg, "--machine", "devbox"); code != 0 || !strings.Contains(out, "Lock updated") {
		t.Fatalf("lock update failed (%d): out=%q err=%q", code, out, errOut)
	}
	lockRaw, err := os.ReadFile(filepath.Join(workDir, "workstation.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lockRaw), "[[remote_files]]") || !strings.Contains(string(lockRaw), "/profiles/child.ws") {
		t.Fatalf("expected remote_files entries in workstation.lock, got:\n%s", lockRaw)
	}

	// 2. Remote --config entry point with --sha256 pin works end-to-end.
	sum := sha256.Sum256([]byte(remoteBase))
	baseHash := hex.EncodeToString(sum[:])
	if code, out, errOut := invoke("check", "--config", srv.URL+"/profiles/base.ws", "--sha256", baseHash, "--machine", "devbox"); code != 0 || !strings.Contains(out, "1 resource(s), 1 task(s)") {
		t.Fatalf("remote --config check failed (%d): out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := invoke("--config", srv.URL+"/profiles/base.ws", "--list-tasks", "--machine", "devbox"); code != 0 || !strings.Contains(out, "ping  Remote ping") {
		t.Fatalf("remote --list-tasks failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 3. Upstream drifts + cache cleared -> frozen check/plan fails, --refresh-remote succeeds.
	remoteBase = `import "./child.ws"

file json "~/.config/remote-app.json" {
  value = { from = "remote-v2" }
}
`
	if err := os.RemoveAll(filepath.Join(cacheRoot, "remote", "blobs")); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := invoke("plan", "--config", localCfg, "--machine", "devbox", "--frozen-lockfile"); code == 0 || !strings.Contains(errOut, "frozen lock mismatch") {
		t.Fatalf("expected frozen lock mismatch after upstream drift, got code=%d err=%q", code, errOut)
	}
	if code, out, errOut := invoke("check", "--config", localCfg, "--machine", "devbox", "--refresh-remote"); code != 0 || !strings.Contains(out, "OK ") {
		t.Fatalf("expected --refresh-remote check to succeed, got code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestCLIExternalExtensionEndToEndLifecycle(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	cacheRoot := t.TempDir()
	extStateDir := filepath.Join(workDir, "ext-state")
	t.Setenv("HOME", home)
	t.Setenv("WORKSTATION_CACHE_DIR", cacheRoot)

	// Create a real executable extension script speaking protocol v1.
	exePath := filepath.Join(workDir, "ext-kv.sh")
	script := `#!/bin/sh
set -eu
REQ=$(cat)
MARKER="${EXT_STATE_DIR}/greeting.txt"
case "$REQ" in
  *'"action":"describe"'*)
    printf '%s\n' '{"protocol":1,"name":"kv","version":"1.0.0","resources":{"entry":{"fields":{"value":{"type":"string","required":true}}}}}'
    ;;
  *'"action":"inspect"'*)
    if [ -f "$MARKER" ]; then
      CUR=$(cat "$MARKER")
      case "$REQ" in
        *"\"value\":\"$CUR\""*)
          printf '%s\n' '{"protocol":1,"present":true,"matches":true,"installedHash":"kv-ok"}'
          ;;
        *)
          printf '%s\n' '{"protocol":1,"present":true,"matches":false,"installedHash":"kv-drift"}'
          ;;
      esac
    else
      printf '%s\n' '{"protocol":1,"present":false,"matches":false}'
    fi
    ;;
  *'"action":"apply"'*)
    mkdir -p "${EXT_STATE_DIR}"
    VAL=$(printf '%s' "$REQ" | sed -n 's/.*"value":"\([^"]*\)".*/\1/p')
    printf '%s' "$VAL" > "$MARKER"
    printf '%s\n' '{"protocol":1,"changed":true,"installedHash":"kv-ok"}'
    ;;
  *'"action":"remove"'*)
    rm -f "$MARKER"
    printf '%s\n' '{"protocol":1,"removed":true}'
    ;;
esac
`
	if err := os.WriteFile(exePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(script))
	digest := hex.EncodeToString(sum[:])

	invoke := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runCLI(context.Background(), args, cliDeps{
			Stdout: &stdout,
			Stderr: &stderr,
			NewRunner: func(_, _ bool) resources.Runner {
				return &resources.FakeRunner{}
			},
		})
		return code, stdout.String(), stderr.String()
	}

	cfgPath := filepath.Join(workDir, "workstation.ws")
	srcV1 := `workstation "ext-cli" {}

extension "kv" {
  command = "` + exePath + `"
  sha256  = "` + digest + `"
  env     = { EXT_STATE_DIR = "` + extStateDir + `" }
}

ext kv.entry "greeting" {
  value = "hello-ext"
}
`
	if err := os.WriteFile(cfgPath, []byte(srcV1), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. check --verify-extensions validates schema and caches it
	if code, out, errOut := invoke("check", "--config", cfgPath, "--machine", "devbox", "--verify-extensions"); code != 0 || !strings.Contains(out, "OK ") {
		t.Fatalf("check --verify-extensions failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 2. doctor reports OK ext:kv
	if code, out, errOut := invoke("doctor", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "OK ext:kv") {
		t.Fatalf("doctor failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 3. plan -> build -> status -> second build (converged)
	if code, out, errOut := invoke("plan", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "ext:kv:entry:greeting") {
		t.Fatalf("plan failed (%d): out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := invoke("build", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "Reconciled 1 action(s)") {
		t.Fatalf("build failed (%d): out=%q err=%q", code, out, errOut)
	}
	markerBytes, err := os.ReadFile(filepath.Join(extStateDir, "greeting.txt"))
	if err != nil || string(markerBytes) != "hello-ext" {
		t.Fatalf("expected extension apply to write greeting.txt, got %q err=%v", string(markerBytes), err)
	}
	if code, out, errOut := invoke("status", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "1/1 resources converged") {
		t.Fatalf("status failed (%d): out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := invoke("build", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "already converged") {
		t.Fatalf("second build should be converged (%d): out=%q err=%q", code, out, errOut)
	}

	// 4. Remove ext declaration -> build runs extension's remove action cleanly!
	srcV2 := "workstation \"ext-cli\" {}\n"
	if err := os.WriteFile(cfgPath, []byte(srcV2), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := invoke("build", "--config", cfgPath, "--machine", "devbox"); code != 0 || !strings.Contains(out, "Reconciled 1 action(s)") {
		t.Fatalf("removal build failed (%d): out=%q err=%q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(extStateDir, "greeting.txt")); !os.IsNotExist(err) {
		t.Fatal("expected extension remove to delete greeting.txt")
	}

	// 5. Tamper with executable -> check --verify-extensions fails closed on sha256 mismatch
	if err := os.WriteFile(cfgPath, []byte(srcV1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exePath, []byte(script+"\n# tampered\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := invoke("check", "--config", cfgPath, "--machine", "devbox", "--verify-extensions"); code == 0 || !strings.Contains(errOut, "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch after tampering, got code=%d err=%q", code, errOut)
	}
}

func TestCLIMigrateStateFromFlag(t *testing.T) {
	// Flag parsing accepts --from as alias for --from-state and rejects it on non-migrate commands.
	opts, err := parseCLIArgs([]string{"migrate-state", "--config", "workstation.ws", "--from", "/tmp/old-state.json"})
	if err != nil {
		t.Fatalf("parseCLIArgs migrate-state --from failed: %v", err)
	}
	if opts.Command != "migrate-state" || opts.FromStateFile != "/tmp/old-state.json" {
		t.Fatalf("unexpected parsed opts: %+v", opts)
	}
	if _, err := parseCLIArgs([]string{"plan", "--from", "/tmp/old-state.json"}); err == nil {
		t.Fatal("expected error when using --from with plan")
	}

	// End-to-end migrate-state with --from migrates a v1 state file into the v2 target state.
	home := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", home)

	cfgPath := filepath.Join(workDir, "workstation.ws")
	if err := os.WriteFile(cfgPath, []byte("workstation \"migrated-demo\" {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldStatePath := filepath.Join(workDir, "v1-state.json")
	oldState := `{"version":1,"machine":"devbox","updatedAt":"2026-01-01T00:00:00Z","resources":{"file:/tmp/demo":{"id":"file:/tmp/demo","kind":"generated-file","owned":true,"fingerprint":"abc","resource":{"kind":"generated-file","target":"/tmp/demo","format":"json","value":{"a":1},"ifExists":"overwrite"}}}}`
	if err := os.WriteFile(oldStatePath, []byte(oldState), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runCLI(context.Background(), []string{
		"migrate-state",
		"--config", cfgPath,
		"--machine", "devbox",
		"--from", oldStatePath,
	}, cliDeps{
		Stdout: &stdout,
		Stderr: &stderr,
		NewRunner: func(_, _ bool) resources.Runner {
			return &resources.FakeRunner{}
		},
	})
	if code != 0 || !strings.Contains(stdout.String(), "Migrated 1 resource(s)") {
		t.Fatalf("migrate-state --from failed (%d): out=%q err=%q", code, stdout.String(), stderr.String())
	}
}
