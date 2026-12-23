package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dovocode/workstation/internal/resources"
)

// Payload carries the full runtime declaration for an Android emulator or iOS simulator.
type Payload struct {
	Backend                string `json:"backend"` // "android" | "ios"
	Name                   string `json:"name"`
	Owner                  string `json:"owner"`
	Base                   string `json:"base"`
	Timeout                int    `json:"timeout"`
	RuntimeName            string `json:"runtimeName"`
	// iOS fields
	Runtime                string `json:"runtime,omitempty"`
	DeviceType             string `json:"deviceType,omitempty"`
	DownloadRuntimeVersion string `json:"downloadRuntimeVersion,omitempty"`
	DeveloperDir           string `json:"developerDir,omitempty"`
	// Android fields
	SDKRoot        string `json:"sdkRoot,omitempty"`
	ToolsVersion   string `json:"toolsVersion,omitempty"`
	SystemImage    string `json:"systemImage,omitempty"`
	Device         string `json:"device,omitempty"`
	CPUs           int    `json:"cpus,omitempty"`
	MemoryMiB      int    `json:"memoryMiB,omitempty"`
	Port           int    `json:"port,omitempty"`
	Headless       bool   `json:"headless,omitempty"`
	AcceptLicenses bool   `json:"acceptLicenses,omitempty"`
}

// DetachedProcess represents a started background emulator process whose exit state can be polled.
type DetachedProcess interface {
	Exited() bool
}

// Hooks allows tests to inject deterministic architecture, polling interval, port check, and detached process startup.
type Hooks struct {
	HostArch      string
	PollInterval  time.Duration
	StartEmulator func(emulatorPath string, args []string, env map[string]string, logPath string) (DetachedProcess, error)
	SkipPortProbe bool
}

type ownerRecord struct {
	Owner    string `json:"owner"`
	Identity []any  `json:"identity"`
	UDID     string `json:"udid,omitempty"`
}

type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return fmt.Sprintf("exit status %d", e.code)
}

var (
	uuidRe      = regexp.MustCompile(`^[A-Fa-f0-9-]{36}$`)
	shlexSafeRe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)
)

// Run executes one mobile device lifecycle action (`check`, `setup`, `up`, `stop`, `status`, `install`, `exec`, `destroy`).
func Run(ctx context.Context, payloadJSON, action string, extraArgs []string, runner resources.Runner, stdout, stderr io.Writer) int {
	return RunWithHooks(ctx, payloadJSON, action, extraArgs, runner, Hooks{}, stdout, stderr)
}

// RunWithHooks executes one mobile device lifecycle action with optional test hooks.
func RunWithHooks(ctx context.Context, payloadJSON, action string, extraArgs []string, runner resources.Runner, hooks Hooks, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if runner == nil {
		runner = &resources.ProcessRunner{Stdout: stdout, Stderr: stderr}
	}
	if hooks.PollInterval <= 0 {
		hooks.PollInterval = 500 * time.Millisecond
	}
	if hooks.HostArch == "" {
		if runtime.GOARCH == "arm64" {
			hooks.HostArch = "arm64-v8a"
		} else {
			hooks.HostArch = "x86_64"
		}
	}
	if hooks.StartEmulator == nil {
		hooks.StartEmulator = startDetachedEmulator
	}

	var cfg Payload
	if err := json.Unmarshal([]byte(payloadJSON), &cfg); err != nil {
		fmt.Fprintf(stderr, "Mobile device: invalid payload: %v\n", err)
		return 1
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 180
	}

	code, err := execute(ctx, cfg, action, extraArgs, runner, hooks, stdout)
	if err != nil {
		var ex *exitError
		if errors.As(err, &ex) {
			if ex.msg != "" {
				fmt.Fprint(stderr, ex.msg)
				if !strings.HasSuffix(ex.msg, "\n") {
					fmt.Fprintln(stderr)
				}
			}
			if ex.code > 0 {
				return ex.code
			}
			return 1
		}
		fmt.Fprintf(stderr, "Mobile device: %v\n", err)
		return 1
	}
	return code
}

func execute(ctx context.Context, cfg Payload, action string, extraArgs []string, runner resources.Runner, hooks Hooks, stdout io.Writer) (int, error) {
	switch action {
	case "check", "setup", "up", "stop", "status", "install", "exec", "destroy":
	default:
		return 1, fmt.Errorf("Unknown mobile operation")
	}
	if action == "install" && len(extraArgs) != 1 {
		return 1, fmt.Errorf("Pass exactly one APK or simulator .app path after --")
	}
	if action == "exec" && (len(extraArgs) == 0 || strings.HasPrefix(extraArgs[0], "-")) {
		return 1, fmt.Errorf("Pass a device executable and its arguments after --")
	}
	if action != "install" && action != "exec" && len(extraArgs) != 0 {
		return 1, fmt.Errorf("Unexpected lifecycle arguments")
	}

	op := func() (int, error) {
		if cfg.Backend == "ios" {
			return iosOperation(ctx, cfg, action, extraArgs, runner, stdout)
		}
		if cfg.Backend == "android" {
			return androidOperation(ctx, cfg, action, extraArgs, runner, hooks, stdout)
		}
		return 1, fmt.Errorf("Unsupported mobile backend: %s", cfg.Backend)
	}

	if action == "check" || action == "status" {
		return op()
	}

	if err := os.MkdirAll(cfg.Base, 0o700); err != nil {
		return 1, err
	}
	lockFile, err := os.OpenFile(filepath.Join(cfg.Base, "lock"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 1, err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return 1, err
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()
	return op()
}

func runTool(ctx context.Context, runner resources.Runner, env map[string]string, args []string, capture bool, stdin string, timeout time.Duration) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("empty command")
	}
	res, err := runner.Run(ctx, args[0], args[1:], resources.RunOptions{
		Environment:  env,
		StreamOutput: !capture,
		Stdin:        stdin,
		NullStdin:    stdin == "",
		Timeout:      timeout,
	})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		msg := ""
		if capture {
			msg = res.Stderr
		}
		return "", &exitError{code: res.ExitCode, msg: msg}
	}
	if capture {
		return res.Stdout, nil
	}
	return "", nil
}

func loadOwner(markerPath, expectedOwner string) (*ownerRecord, error) {
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var rec ownerRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if rec.Owner != expectedOwner {
		return nil, fmt.Errorf("Device belongs to another Workstation configuration")
	}
	return &rec, nil
}

func saveOwner(base, markerPath string, rec *ownerRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := filepath.Join(base, "owner.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, markerPath)
}

func identityEqual(a, b []any) bool {
	return reflect.DeepEqual(normalizeIdentity(a), normalizeIdentity(b))
}

func normalizeIdentity(items []any) []any {
	out := make([]any, len(items))
	for i, v := range items {
		switch n := v.(type) {
		case int:
			out[i] = float64(n)
		case int64:
			out[i] = float64(n)
		default:
			out[i] = v
		}
	}
	return out
}

func claimOwner(base, markerPath, owner string, identity []any) (*ownerRecord, error) {
	data, err := loadOwner(markerPath, owner)
	if err != nil {
		return nil, err
	}
	if data != nil && !identityEqual(data.Identity, identity) {
		return nil, fmt.Errorf("Device image, runtime or hardware changed; explicitly destroy it before recreating")
	}
	if data == nil {
		data = &ownerRecord{Owner: owner, Identity: identity}
		if err := saveOwner(base, markerPath, data); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// --- iOS Simulator ---

func iosOperation(ctx context.Context, cfg Payload, action string, extraArgs []string, runner resources.Runner, stdout io.Writer) (int, error) {
	markerPath := filepath.Join(cfg.Base, "owner.json")
	env := map[string]string{}
	if cfg.DeveloperDir != "" {
		env["DEVELOPER_DIR"] = cfg.DeveloperDir
	}
	sim := func(args []string, capture bool, timeout time.Duration) (string, error) {
		return runTool(ctx, runner, env, append([]string{"xcrun", "simctl"}, args...), capture, "", timeout)
	}

	iosInfo := func(data *ownerRecord) (map[string]any, error) {
		out, err := sim([]string{"list", "devices", "--json"}, true, 0)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Devices map[string][]map[string]any `json:"devices"`
		}
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			return nil, err
		}
		type match struct {
			runtime string
			device  map[string]any
		}
		var matches []match
		for rt, group := range parsed.Devices {
			for _, dev := range group {
				name, _ := dev["name"].(string)
				udid, _ := dev["udid"].(string)
				if name == cfg.RuntimeName || (data != nil && data.UDID != "" && udid == data.UDID) {
					matches = append(matches, match{runtime: rt, device: dev})
				}
			}
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("Ambiguous simulator identity")
		}
		if len(matches) == 0 {
			return nil, nil
		}
		m := matches[0]
		devUDID, _ := m.device["udid"].(string)
		devName, _ := m.device["name"].(string)
		devType, _ := m.device["deviceTypeIdentifier"].(string)
		if data == nil || (data.UDID != "" && data.UDID != devUDID) || devName != cfg.RuntimeName {
			return nil, fmt.Errorf("Refusing to adopt an existing simulator")
		}
		if !identityEqual([]any{m.runtime, devType}, data.Identity) {
			return nil, fmt.Errorf("Simulator identity was externally modified")
		}
		return m.device, nil
	}

	runtimeAvailable := func() (bool, error) {
		out, err := sim([]string{"list", "runtimes", "--json"}, true, 0)
		if err != nil {
			return false, err
		}
		var parsed struct {
			Runtimes []struct {
				Identifier  string `json:"identifier"`
				IsAvailable bool   `json:"isAvailable"`
			} `json:"runtimes"`
		}
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			return false, err
		}
		for _, rt := range parsed.Runtimes {
			if rt.Identifier == cfg.Runtime && rt.IsAvailable {
				return true, nil
			}
		}
		return false, nil
	}

	iosSetup := func() (map[string]any, error) {
		identity := []any{cfg.Runtime, cfg.DeviceType}
		data, err := loadOwner(markerPath, cfg.Owner)
		if err != nil {
			return nil, err
		}
		info, err := iosInfo(data)
		if err != nil {
			return nil, err
		}
		if data != nil && !identityEqual(data.Identity, identity) {
			return nil, fmt.Errorf("Simulator runtime or hardware changed; explicitly destroy it before recreating")
		}
		avail, err := runtimeAvailable()
		if err != nil {
			return nil, err
		}
		if !avail {
			if cfg.DownloadRuntimeVersion == "" {
				return nil, fmt.Errorf("Install the selected iOS runtime in Xcode or set downloadRuntimeVersion")
			}
			if _, err := runTool(ctx, runner, env, []string{"xcodebuild", "-downloadPlatform", "iOS", "-buildVersion", cfg.DownloadRuntimeVersion}, false, "", 0); err != nil {
				return nil, err
			}
			avail, err = runtimeAvailable()
			if err != nil {
				return nil, err
			}
			if !avail {
				return nil, fmt.Errorf("Downloaded runtime is not available in the selected Xcode")
			}
		}
		data, err = claimOwner(cfg.Base, markerPath, cfg.Owner, identity)
		if err != nil {
			return nil, err
		}
		if info == nil {
			udidOut, err := sim([]string{"create", cfg.RuntimeName, cfg.DeviceType, cfg.Runtime}, true, 0)
			if err != nil {
				return nil, err
			}
			udid := strings.TrimSpace(udidOut)
			if !uuidRe.MatchString(udid) {
				return nil, fmt.Errorf("simctl returned an invalid device identifier")
			}
			data.UDID = udid
			if err := saveOwner(cfg.Base, markerPath, data); err != nil {
				return nil, err
			}
		} else if data.UDID == "" {
			data.UDID, _ = info["udid"].(string)
			if err := saveOwner(cfg.Base, markerPath, data); err != nil {
				return nil, err
			}
		}
		info, err = iosInfo(data)
		if err != nil {
			return nil, err
		}
		isAvail, _ := info["isAvailable"].(bool)
		if info == nil || !isAvail {
			return nil, fmt.Errorf("Simulator is unavailable after setup")
		}
		return info, nil
	}

	timeout := time.Duration(cfg.Timeout) * time.Second
	if action == "setup" || action == "up" {
		info, err := iosSetup()
		if err != nil {
			return 1, err
		}
		if action == "up" {
			state, _ := info["state"].(string)
			udid, _ := info["udid"].(string)
			if state == "Shutdown" {
				if _, err := sim([]string{"boot", udid}, false, 0); err != nil {
					return 1, err
				}
			} else if state != "Booted" {
				return 1, fmt.Errorf("Simulator is transitioning; wait before booting")
			}
			if _, err := sim([]string{"bootstatus", udid}, false, timeout); err != nil {
				return 1, err
			}
		}
		return 0, nil
	}

	data, err := loadOwner(markerPath, cfg.Owner)
	if err != nil {
		return 1, err
	}
	info, err := iosInfo(data)
	if err != nil {
		return 1, err
	}

	if action == "check" || action == "status" {
		isAvail := false
		if info != nil {
			isAvail, _ = info["isAvailable"].(bool)
		}
		ready := info != nil && isAvail && data != nil && identityEqual(data.Identity, []any{cfg.Runtime, cfg.DeviceType})
		if action == "status" {
			outObj := any(map[string]any{"state": "Absent"})
			if info != nil {
				outObj = info
			}
			b, _ := json.Marshal(outObj)
			fmt.Fprintln(stdout, string(b))
			state, _ := info["state"].(string)
			ready = ready && state == "Booted"
		}
		if ready {
			return 0, nil
		}
		return 1, nil
	}

	if action == "stop" || action == "destroy" {
		if info != nil {
			state, _ := info["state"].(string)
			udid, _ := info["udid"].(string)
			if state == "Booted" {
				if _, err := sim([]string{"shutdown", udid}, false, timeout); err != nil {
					return 1, err
				}
			} else if state != "Shutdown" {
				return 1, fmt.Errorf("Simulator is transitioning; wait before stopping or deleting")
			}
			if action == "destroy" {
				if _, err := sim([]string{"delete", udid}, false, 0); err != nil {
					return 1, err
				}
			}
		}
		if action == "destroy" && data != nil {
			if err := os.Remove(markerPath); err != nil && !os.IsNotExist(err) {
				return 1, err
			}
		}
		return 0, nil
	}

	state := ""
	udid := ""
	if info != nil {
		state, _ = info["state"].(string)
		udid, _ = info["udid"].(string)
	}
	if info == nil || state != "Booted" {
		return 1, fmt.Errorf("Simulator is not booted; invoke its up task first")
	}
	if action == "install" {
		absPath, err := filepath.Abs(extraArgs[0])
		if err != nil {
			return 1, err
		}
		if _, err := sim([]string{"install", udid, absPath}, false, 0); err != nil {
			return 1, err
		}
		return 0, nil
	}
	// action == "exec"
	if _, err := sim(append([]string{"spawn", udid}, extraArgs...), false, 0); err != nil {
		return 1, err
	}
	return 0, nil
}

// --- Android Emulator ---

func androidOperation(ctx context.Context, cfg Payload, action string, extraArgs []string, runner resources.Runner, hooks Hooks, stdout io.Writer) (int, error) {
	markerPath := filepath.Join(cfg.Base, "owner.json")
	sdk := cfg.SDKRoot
	if sdk == "" {
		sdk = "."
	}
	toolsVersion := cfg.ToolsVersion
	if toolsVersion == "" {
		toolsVersion = "latest"
	}
	toolsDir := filepath.Join(sdk, "cmdline-tools", toolsVersion, "bin")
	adbPath := filepath.Join(sdk, "platform-tools", "adb")
	emulatorPath := filepath.Join(sdk, "emulator", "emulator")
	avdHome := filepath.Join(cfg.Base, "avd")
	avdDir := filepath.Join(avdHome, cfg.RuntimeName+".avd")
	iniPath := filepath.Join(avdHome, cfg.RuntimeName+".ini")

	env := map[string]string{
		"ANDROID_HOME":     sdk,
		"ANDROID_SDK_ROOT": sdk,
		"ANDROID_AVD_HOME": avdHome,
	}

	identity := func() []any {
		return []any{sdk, cfg.SystemImage, cfg.Device, cfg.Port}
	}

	readProps := func(path string) (map[string]string, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return map[string]string{}, nil
			}
			return nil, err
		}
		props := map[string]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimRight(line, "\r")
			if strings.HasPrefix(line, "#") {
				continue
			}
			if k, v, ok := strings.Cut(line, "="); ok {
				props[k] = v
			}
		}
		return props, nil
	}

	validatePaths := func(data *ownerRecord) error {
		for _, p := range []string{avdHome, avdDir, iniPath, filepath.Join(avdDir, "config.ini")} {
			if isSymlink(p) {
				return fmt.Errorf("Refusing redirected AVD paths")
			}
		}
		if data == nil && (exists(avdDir) || exists(iniPath)) {
			return fmt.Errorf("Refusing to adopt an existing AVD")
		}
		if exists(iniPath) {
			vals, err := readProps(iniPath)
			if err != nil {
				return err
			}
			if vals["path"] != avdDir {
				return fmt.Errorf("AVD path was externally modified; refusing to operate on it")
			}
		}
		return nil
	}

	pkgSourceProps := func(pkg string) string {
		parts := append([]string{sdk}, strings.Split(pkg, ";")...)
		parts = append(parts, "source.properties")
		return filepath.Join(parts...)
	}

	androidReady := func(data *ownerRecord) (bool, error) {
		if err := validatePaths(data); err != nil {
			return false, err
		}
		vals, err := readProps(filepath.Join(avdDir, "config.ini"))
		if err != nil {
			return false, err
		}
		wantSysdir := strings.Join(strings.Split(cfg.SystemImage, ";"), "/")
		ready := data != nil &&
			identityEqual(data.Identity, identity()) &&
			len(vals) > 0 &&
			vals["hw.cpu.ncore"] == strconv.Itoa(cfg.CPUs) &&
			vals["hw.ramSize"] == strconv.Itoa(cfg.MemoryMiB) &&
			strings.TrimRight(vals["image.sysdir.1"], "/") == wantSysdir &&
			isRegularFile(adbPath) &&
			isRegularFile(emulatorPath) &&
			isRegularFile(pkgSourceProps(cfg.SystemImage))
		return ready, nil
	}

	connected := func() (string, error) {
		listing, err := runTool(ctx, runner, env, []string{adbPath, "devices"}, true, "", 15*time.Second)
		if err != nil {
			return "", err
		}
		serial := "emulator-" + strconv.Itoa(cfg.Port)
		entries := parseADBDevices(listing)
		state, ok := entries[serial]
		if !ok {
			return "", nil
		}
		if state != "device" {
			return "", fmt.Errorf("Emulator port is offline or unavailable; wait for it to settle")
		}
		nameOut, err := runTool(ctx, runner, env, []string{adbPath, "-s", serial, "emu", "avd", "name"}, true, "", 15*time.Second)
		if err != nil {
			return "", err
		}
		lines := strings.Split(strings.TrimSpace(nameOut), "\n")
		if len(lines) == 0 || strings.TrimSpace(lines[0]) != cfg.RuntimeName {
			return "", fmt.Errorf("Selected emulator port belongs to another AVD")
		}
		return serial, nil
	}

	androidSetup := func() error {
		data, err := loadOwner(markerPath, cfg.Owner)
		if err != nil {
			return err
		}
		if data != nil && !identityEqual(data.Identity, identity()) {
			return fmt.Errorf("Android image or hardware changed; explicitly destroy it before recreating")
		}
		if data == nil && (exists(avdDir) || exists(iniPath)) {
			return fmt.Errorf("Refusing to adopt an existing AVD")
		}
		ready, err := androidReady(data)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		imgParts := strings.Split(cfg.SystemImage, ";")
		if imgParts[len(imgParts)-1] != hooks.HostArch {
			return fmt.Errorf("Android system image must match the host CPU architecture")
		}
		for _, tool := range []string{"sdkmanager", "avdmanager"} {
			p := filepath.Join(toolsDir, tool)
			if !isRegularFile(p) {
				return fmt.Errorf("Install Android command-line tools and Java first; missing %s", p)
			}
		}
		if isRegularFile(adbPath) && exists(avdDir) {
			serial, err := connected()
			if err != nil {
				return err
			}
			if serial != "" {
				return fmt.Errorf("Stop the emulator before changing its configuration")
			}
		}
		packages := []string{"platform-tools", "emulator", cfg.SystemImage}
		missingPkgs := func() []string {
			var out []string
			for _, pkg := range packages {
				if !isRegularFile(pkgSourceProps(pkg)) {
					out = append(out, pkg)
				}
			}
			return out
		}
		if len(missingPkgs()) > 0 {
			if err := os.MkdirAll(sdk, 0o755); err != nil {
				return err
			}
			pkgLock, err := os.OpenFile(filepath.Join(sdk, ".workstation-packages.lock"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			if err := syscall.Flock(int(pkgLock.Fd()), syscall.LOCK_EX); err != nil {
				_ = pkgLock.Close()
				return err
			}
			missing := missingPkgs()
			var installErr error
			if len(missing) > 0 {
				if cfg.AcceptLicenses {
					_, installErr = runTool(ctx, runner, env, []string{filepath.Join(toolsDir, "sdkmanager"), "--sdk_root=" + sdk, "--licenses"}, false, strings.Repeat("y\n", 1000), 0)
				}
				if installErr == nil {
					args := append([]string{filepath.Join(toolsDir, "sdkmanager"), "--sdk_root=" + sdk}, missing...)
					_, installErr = runTool(ctx, runner, env, args, false, "", 0)
				}
			}
			_ = syscall.Flock(int(pkgLock.Fd()), syscall.LOCK_UN)
			_ = pkgLock.Close()
			if installErr != nil {
				return installErr
			}
			if len(missingPkgs()) > 0 {
				return fmt.Errorf("SDK packages were not installed; review SDK licenses and download errors")
			}
		}
		if _, err := claimOwner(cfg.Base, markerPath, cfg.Owner, identity()); err != nil {
			return err
		}
		if err := os.MkdirAll(avdHome, 0o755); err != nil {
			return err
		}
		if !exists(avdDir) {
			_, err := runTool(ctx, runner, env, []string{
				filepath.Join(toolsDir, "avdmanager"), "create", "avd",
				"--name", cfg.RuntimeName,
				"--package", cfg.SystemImage,
				"--device", cfg.Device,
				"--path", avdDir,
			}, false, "no\n", 0)
			if err != nil {
				return err
			}
		}
		vals, err := readProps(filepath.Join(avdDir, "config.ini"))
		if err != nil {
			return err
		}
		if len(vals) == 0 {
			return fmt.Errorf("AVD creation is incomplete; inspect it before explicitly destroying and retrying")
		}
		vals["hw.cpu.ncore"] = strconv.Itoa(cfg.CPUs)
		vals["hw.ramSize"] = strconv.Itoa(cfg.MemoryMiB)
		keys := make([]string, 0, len(vals))
		for k := range vals {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(vals[k])
			b.WriteByte('\n')
		}
		tmpIni := filepath.Join(avdDir, "config.ini.workstation")
		if err := os.WriteFile(tmpIni, []byte(b.String()), 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmpIni, filepath.Join(avdDir, "config.ini")); err != nil {
			return err
		}
		reloaded, err := loadOwner(markerPath, cfg.Owner)
		if err != nil {
			return err
		}
		ready, err = androidReady(reloaded)
		if err != nil {
			return err
		}
		if !ready {
			return fmt.Errorf("AVD does not match the requested system image or tools")
		}
		return nil
	}

	androidStop := func() error {
		if !isRegularFile(adbPath) {
			return nil
		}
		serial, err := connected()
		if err != nil || serial == "" {
			return err
		}
		if _, err := runTool(ctx, runner, env, []string{adbPath, "-s", serial, "emu", "kill"}, false, "", 15*time.Second); err != nil {
			return err
		}
		deadline := time.Now().Add(time.Duration(cfg.Timeout) * time.Second)
		for time.Now().Before(deadline) {
			listing, err := runTool(ctx, runner, env, []string{adbPath, "devices"}, true, "", 15*time.Second)
			if err != nil {
				return err
			}
			entries := parseADBDevices(listing)
			if _, still := entries[serial]; !still {
				return nil
			}
			time.Sleep(hooks.PollInterval)
		}
		return fmt.Errorf("Emulator shutdown timed out; retained its data")
	}

	data, err := loadOwner(markerPath, cfg.Owner)
	if err != nil {
		return 1, err
	}
	if err := validatePaths(data); err != nil {
		return 1, err
	}
	if data != nil && action != "check" && action != "setup" && action != "status" && !identityEqual(data.Identity, identity()) {
		return 1, fmt.Errorf("Restore the original SDK, image, device and port settings before operating on this AVD")
	}

	if action == "check" {
		ready, err := androidReady(data)
		if err != nil {
			return 1, err
		}
		if ready {
			return 0, nil
		}
		return 1, nil
	}

	if action == "setup" || action == "up" {
		if err := androidSetup(); err != nil {
			return 1, err
		}
		if action == "setup" {
			return 0, nil
		}
		serial, err := connected()
		if err != nil {
			return 1, err
		}
		var proc DetachedProcess
		if serial == "" {
			if !hooks.SkipPortProbe {
				for _, port := range []int{cfg.Port, cfg.Port + 1} {
					ln, bindErr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
					if bindErr != nil {
						return 1, bindErr
					}
					_ = ln.Close()
				}
			}
			emuArgs := []string{"-avd", cfg.RuntimeName, "-port", strconv.Itoa(cfg.Port), "-no-snapshot"}
			if cfg.Headless {
				emuArgs = append(emuArgs, "-no-window", "-no-audio")
			}
			proc, err = hooks.StartEmulator(emulatorPath, emuArgs, env, filepath.Join(cfg.Base, "emulator.log"))
			if err != nil {
				return 1, err
			}
		}
		deadline := time.Now().Add(time.Duration(cfg.Timeout) * time.Second)
		serial = "emulator-" + strconv.Itoa(cfg.Port)
		for time.Now().Before(deadline) {
			if proc != nil && proc.Exited() {
				return 1, fmt.Errorf("Emulator exited during boot; inspect %s", filepath.Join(cfg.Base, "emulator.log"))
			}
			listing, err := runTool(ctx, runner, env, []string{adbPath, "devices"}, true, "", 15*time.Second)
			if err != nil {
				return 1, err
			}
			if parseADBDevices(listing)[serial] == "device" {
				if _, err := connected(); err != nil {
					return 1, err
				}
				prop, err := runTool(ctx, runner, env, []string{adbPath, "-s", serial, "shell", "getprop sys.boot_completed"}, true, "", 15*time.Second)
				if err != nil {
					return 1, err
				}
				if strings.TrimSpace(prop) == "1" {
					return 0, nil
				}
			}
			time.Sleep(hooks.PollInterval)
		}
		return 1, fmt.Errorf("Emulator boot timed out; inspect emulator.log and use stop before retrying")
	}

	if action == "status" {
		var serial any
		if data != nil && isRegularFile(adbPath) {
			s, err := connected()
			if err != nil {
				return 1, err
			}
			if s != "" {
				serial = s
			}
		}
		ready, err := androidReady(data)
		if err != nil {
			return 1, err
		}
		b, _ := json.Marshal(map[string]any{
			"name":       cfg.RuntimeName,
			"serial":     serial,
			"configured": ready,
		})
		fmt.Fprintln(stdout, string(b))
		if serial != nil && ready {
			return 0, nil
		}
		return 1, nil
	}

	if data == nil {
		if action == "stop" || action == "destroy" {
			return 0, nil
		}
		return 1, fmt.Errorf("AVD is not managed; invoke its setup task first")
	}

	if action == "stop" || action == "destroy" {
		if err := androidStop(); err != nil {
			return 1, err
		}
		if action == "destroy" {
			if exists(avdDir) || exists(iniPath) {
				if _, err := runTool(ctx, runner, env, []string{filepath.Join(toolsDir, "avdmanager"), "delete", "avd", "--name", cfg.RuntimeName}, false, "", 0); err != nil {
					return 1, err
				}
			}
			if err := os.Remove(markerPath); err != nil && !os.IsNotExist(err) {
				return 1, err
			}
		}
		return 0, nil
	}

	serial, err := connected()
	if err != nil {
		return 1, err
	}
	if serial == "" {
		return 1, fmt.Errorf("Emulator is not running; invoke its up task first")
	}
	if action == "install" {
		absPath, err := filepath.Abs(extraArgs[0])
		if err != nil {
			return 1, err
		}
		if _, err := runTool(ctx, runner, env, []string{adbPath, "-s", serial, "install", "-r", absPath}, false, "", 0); err != nil {
			return 1, err
		}
		return 0, nil
	}
	// action == "exec"
	if _, err := runTool(ctx, runner, env, []string{adbPath, "-s", serial, "shell", shlexJoin(extraArgs)}, false, "", 0); err != nil {
		return 1, err
	}
	return 0, nil
}

type realDetachedProcess struct {
	done <-chan struct{}
}

func (p *realDetachedProcess) Exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func startDetachedEmulator(emulatorPath string, args []string, env map[string]string, logPath string) (DetachedProcess, error) {
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(emulatorPath, args...)
	fullEnv := os.Environ()
	for k, v := range env {
		fullEnv = append(fullEnv, k+"="+v)
	}
	cmd.Env = fullEnv
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
		close(done)
	}()
	return &realDetachedProcess{done: done}, nil
}

func parseADBDevices(listing string) map[string]string {
	entries := map[string]string{}
	lines := strings.Split(listing, "\n")
	if len(lines) <= 1 {
		return entries
	}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			entries[fields[0]] = fields[1]
		}
	}
	return entries
}

func shlexJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		if a == "" {
			quoted[i] = "''"
		} else if shlexSafeRe.MatchString(a) {
			quoted[i] = a
		} else {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", `'"'"'`) + "'"
		}
	}
	return strings.Join(quoted, " ")
}

func isSymlink(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSymlink != 0
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
