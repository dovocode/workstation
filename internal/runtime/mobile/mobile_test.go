package mobile

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dovocode/workstation/internal/resources"
)

type fakeDetached struct{ exited bool }

func (f *fakeDetached) Exited() bool { return f.exited }

func TestIOSSimulatorLifecycle(t *testing.T) {
	tmp := t.TempDir()
	owner := strings.Repeat("a", 64)
	udid := "11111111-2222-3333-4444-555555555555"
	runtimeID := "com.apple.CoreSimulator.SimRuntime.iOS-18-0"
	deviceType := "com.apple.CoreSimulator.SimDeviceType.iPhone-16"

	payload := Payload{
		Backend:     "ios",
		Name:        "iphone",
		Owner:       owner,
		Base:        filepath.Join(tmp, "ios", "iphone"),
		Timeout:     10,
		RuntimeName: "ws-iphone-aaaaaaaaaaaa",
		Runtime:     runtimeID,
		DeviceType:  deviceType,
	}
	raw, _ := json.Marshal(payload)

	created := false
	state := "Shutdown"
	fake := &resources.FakeRunner{
		Handler: func(_ context.Context, command string, args []string, _ resources.RunOptions) (resources.CommandResult, error) {
			if command != "xcrun" || len(args) < 2 || args[0] != "simctl" {
				t.Fatalf("unexpected command %s %v", command, args)
			}
			switch args[1] {
			case "list":
				if args[2] == "runtimes" {
					return resources.CommandResult{Stdout: `{"runtimes":[{"identifier":"` + runtimeID + `","isAvailable":true}]}`}, nil
				}
				if !created {
					return resources.CommandResult{Stdout: `{"devices":{}}`}, nil
				}
				return resources.CommandResult{Stdout: `{"devices":{"` + runtimeID + `":[{"name":"` + payload.RuntimeName + `","udid":"` + udid + `","deviceTypeIdentifier":"` + deviceType + `","isAvailable":true,"state":"` + state + `"}]}}`}, nil
			case "create":
				created = true
				return resources.CommandResult{Stdout: udid + "\n"}, nil
			case "boot":
				state = "Booted"
				return resources.CommandResult{}, nil
			case "bootstatus":
				return resources.CommandResult{}, nil
			case "shutdown":
				state = "Shutdown"
				return resources.CommandResult{}, nil
			case "delete":
				created = false
				return resources.CommandResult{}, nil
			case "spawn":
				return resources.CommandResult{}, nil
			}
			return resources.CommandResult{}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), string(raw), "check", nil, fake, &stdout, &stderr); code != 1 {
		t.Fatalf("expected check before setup = 1, got %d", code)
	}
	if code := Run(context.Background(), string(raw), "up", nil, fake, &stdout, &stderr); code != 0 {
		t.Fatalf("up failed (%d): %s", code, stderr.String())
	}
	stdout.Reset()
	if code := Run(context.Background(), string(raw), "status", nil, fake, &stdout, &stderr); code != 0 {
		t.Fatalf("status failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"Booted"`) {
		t.Fatalf("unexpected status output: %s", stdout.String())
	}
	if code := Run(context.Background(), string(raw), "exec", []string{"uname", "-a"}, fake, &stdout, &stderr); code != 0 {
		t.Fatalf("exec failed (%d): %s", code, stderr.String())
	}
	if code := Run(context.Background(), string(raw), "destroy", nil, fake, &stdout, &stderr); code != 0 {
		t.Fatalf("destroy failed (%d): %s", code, stderr.String())
	}
	if created {
		t.Fatal("expected simulator to be deleted")
	}
}

func TestAndroidEmulatorLifecycle(t *testing.T) {
	tmp := t.TempDir()
	sdk := filepath.Join(tmp, "sdk")
	base := filepath.Join(tmp, "mobile", "android", "pixel")
	sysImage := "system-images;android-35;google_apis;arm64-v8a"
	runtimeName := "ws-pixel-bbbbbbbbbbbb"

	// Create stub SDK tools and installed packages
	for _, p := range []string{
		filepath.Join(sdk, "cmdline-tools", "latest", "bin", "sdkmanager"),
		filepath.Join(sdk, "cmdline-tools", "latest", "bin", "avdmanager"),
		filepath.Join(sdk, "platform-tools", "adb"),
		filepath.Join(sdk, "platform-tools", "source.properties"),
		filepath.Join(sdk, "emulator", "emulator"),
		filepath.Join(sdk, "emulator", "source.properties"),
		filepath.Join(sdk, "system-images", "android-35", "google_apis", "arm64-v8a", "source.properties"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	payload := Payload{
		Backend:      "android",
		Name:         "pixel",
		Owner:        strings.Repeat("b", 64),
		Base:         base,
		Timeout:      5,
		RuntimeName:  runtimeName,
		SDKRoot:      sdk,
		ToolsVersion: "latest",
		SystemImage:  sysImage,
		Device:       "pixel_7",
		CPUs:         4,
		MemoryMiB:    4096,
		Port:         5554,
		Headless:     true,
	}
	raw, _ := json.Marshal(payload)

	booted := false
	fake := &resources.FakeRunner{
		Handler: func(_ context.Context, command string, args []string, _ resources.RunOptions) (resources.CommandResult, error) {
			if strings.HasSuffix(command, "avdmanager") && len(args) > 0 && args[0] == "create" {
				avdDir := filepath.Join(base, "avd", runtimeName+".avd")
				if err := os.MkdirAll(avdDir, 0o755); err != nil {
					return resources.CommandResult{}, err
				}
				if err := os.WriteFile(filepath.Join(base, "avd", runtimeName+".ini"), []byte("path="+avdDir+"\n"), 0o644); err != nil {
					return resources.CommandResult{}, err
				}
				if err := os.WriteFile(filepath.Join(avdDir, "config.ini"), []byte("image.sysdir.1=system-images/android-35/google_apis/arm64-v8a/\n"), 0o644); err != nil {
					return resources.CommandResult{}, err
				}
				return resources.CommandResult{}, nil
			}
			if strings.HasSuffix(command, "adb") {
				if len(args) == 1 && args[0] == "devices" {
					if booted {
						return resources.CommandResult{Stdout: "List of devices attached\nemulator-5554\tdevice\n"}, nil
					}
					return resources.CommandResult{Stdout: "List of devices attached\n"}, nil
				}
				if len(args) >= 4 && args[2] == "emu" && args[3] == "avd" {
					return resources.CommandResult{Stdout: runtimeName + "\nOK\n"}, nil
				}
				if len(args) >= 4 && args[2] == "emu" && args[3] == "kill" {
					booted = false
					return resources.CommandResult{}, nil
				}
				if len(args) >= 4 && args[2] == "shell" && strings.Contains(args[3], "sys.boot_completed") {
					return resources.CommandResult{Stdout: "1\n"}, nil
				}
			}
			return resources.CommandResult{}, nil
		},
	}

	hooks := Hooks{
		HostArch:      "arm64-v8a",
		PollInterval:  5 * time.Millisecond,
		SkipPortProbe: true,
		StartEmulator: func(_ string, _ []string, _ map[string]string, _ string) (DetachedProcess, error) {
			booted = true
			return &fakeDetached{}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	if code := RunWithHooks(context.Background(), string(raw), "setup", nil, fake, hooks, &stdout, &stderr); code != 0 {
		t.Fatalf("setup failed (%d): %s", code, stderr.String())
	}
	if code := RunWithHooks(context.Background(), string(raw), "check", nil, fake, hooks, &stdout, &stderr); code != 0 {
		t.Fatalf("check failed (%d): %s", code, stderr.String())
	}
	if code := RunWithHooks(context.Background(), string(raw), "up", nil, fake, hooks, &stdout, &stderr); code != 0 {
		t.Fatalf("up failed (%d): %s", code, stderr.String())
	}
	if code := RunWithHooks(context.Background(), string(raw), "exec", []string{"echo", "hello world"}, fake, hooks, &stdout, &stderr); code != 0 {
		t.Fatalf("exec failed (%d): %s", code, stderr.String())
	}
	if code := RunWithHooks(context.Background(), string(raw), "stop", nil, fake, hooks, &stdout, &stderr); code != 0 {
		t.Fatalf("stop failed (%d): %s", code, stderr.String())
	}
	if booted {
		t.Fatal("expected emulator to be stopped")
	}
}
