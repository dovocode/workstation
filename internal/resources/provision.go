package resources

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dovocode/workstation/internal/ir"
)

var (
	osReleaseLineRe        = regexp.MustCompile(`(?m)^([A-Z_]+)=["']?([a-z0-9._-]+)["']?$`)
	aptSuiteAutoRe         = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	aptArchAutoRe          = regexp.MustCompile(`^[a-z0-9]+$`)
	defaultsMissingRe      = regexp.MustCompile(`(?i)does not exist|not found`)
	launchdPollInterval    = 150 * time.Millisecond
	launchdPollMaxAttempts = 20
)

// IsRepositoryResource reports whether a resource sets up a package repository (must run before locking).
func IsRepositoryResource(res ir.Resource) bool {
	if res.Kind != ir.KindProvision || res.Operation == nil {
		return false
	}
	return res.Operation.Type == "brew-tap" || res.Operation.Type == "apt-repository"
}

// InspectProvision inspects one retained setup operation without mutating the machine.
func InspectProvision(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	if res.Operation == nil {
		return Inspection{}, fmt.Errorf("provision resource %s missing operation", res.Name)
	}
	op := *res.Operation
	if op.Type == "apt-repository" {
		var err error
		op, err = resolveAptRepository(ctx, op, runner)
		if err != nil {
			return Inspection{}, err
		}
	}
	switch op.Type {
	case "copy-file":
		return inspectCopy(op)
	case "brew-tap":
		return inspectTap(ctx, op, runner)
	case "apt-repository":
		return inspectAptRepository(ctx, op, runner)
	case "macos-default":
		return inspectPreference(ctx, op, runner)
	case "macos-installer":
		return inspectMacPackage(ctx, op, runner)
	case "linger":
		out, err := RequireSuccess(ctx, runner, "loginctl", []string{"show-user", op.User, "--property=Linger", "--value"}, RunOptions{})
		if err != nil {
			return Inspection{}, err
		}
		return Inspection{Present: true, Matches: strings.TrimSpace(out.Stdout) == "yes"}, nil
	case "group-member":
		out, err := RequireSuccess(ctx, runner, "id", []string{"-nG", op.User}, RunOptions{})
		if err != nil {
			return Inspection{}, err
		}
		found := false
		for _, g := range strings.Fields(out.Stdout) {
			if g == op.Group {
				found = true
				break
			}
		}
		return Inspection{Present: true, Matches: found}, nil
	case "service":
		return inspectExistingService(ctx, op, runner)
	case "check":
		return inspectCheck(ctx, op, runner)
	case "ssh-include":
		return inspectSSHInclude(op)
	case "git-include":
		return inspectGitInclude(op)
	default:
		return Inspection{}, fmt.Errorf("unsupported provision operation type: %s", op.Type)
	}
}

// InstallProvision applies one setup operation and verifies convergence via a fresh inspection.
func InstallProvision(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	if res.Operation == nil {
		return Inspection{}, fmt.Errorf("provision resource %s missing operation", res.Name)
	}
	op := *res.Operation
	if op.Type == "apt-repository" {
		var err error
		op, err = resolveAptRepository(ctx, op, runner)
		if err != nil {
			return Inspection{}, err
		}
	}
	var err error
	switch op.Type {
	case "copy-file":
		err = installCopy(ctx, op, runner)
	case "brew-tap":
		err = installTap(ctx, op, runner)
	case "apt-repository":
		err = installAptRepository(ctx, op, runner)
	case "macos-default":
		err = installPreference(ctx, op, runner)
	case "macos-installer":
		err = installMacPackage(ctx, op, runner)
	case "linger":
		_, err = RequireSuccess(ctx, runner, "sudo", []string{"loginctl", "enable-linger", op.User}, RunOptions{StreamOutput: true})
	case "group-member":
		_, err = RequireSuccess(ctx, runner, "sudo", []string{"usermod", "-aG", op.Group, op.User}, RunOptions{StreamOutput: true})
		if err == nil {
			runner.Report(fmt.Sprintf("New group membership takes effect at the next login (%s)", op.User))
		}
	case "service":
		err = startExistingService(ctx, op, runner)
	case "check":
		err = repairCheck(ctx, op, runner)
	case "ssh-include":
		err = installSSHInclude(op)
	case "git-include":
		err = installGitInclude(op)
	default:
		return Inspection{}, fmt.Errorf("unsupported provision operation type: %s", op.Type)
	}
	if err != nil {
		return Inspection{}, err
	}
	after, err := InspectProvision(ctx, res, runner)
	if err != nil {
		return Inspection{}, err
	}
	if !after.Matches {
		return Inspection{}, fmt.Errorf("setup verification failed: %s", res.Name)
	}
	return after, nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func optionalReadFile(path string) ([]byte, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return raw, true, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func copyBytes(op ir.ProvisionOperation) ([]byte, error) {
	if op.Content == "" && op.Source != "" {
		return os.ReadFile(op.Source)
	}
	if op.Content == "" {
		return nil, fmt.Errorf("copy source must be resolved before applying")
	}
	return base64.StdEncoding.DecodeString(op.Content)
}

func inspectCopy(op ir.ProvisionOperation) (Inspection, error) {
	info, err := os.Lstat(op.Target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Inspection{Present: false, Matches: false}, nil
		}
		return Inspection{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 && op.MigrateSymlink != nil && *op.MigrateSymlink {
		return Inspection{Present: true, Matches: false}, nil
	}
	if !info.Mode().IsRegular() {
		return Inspection{}, fmt.Errorf("refusing non-regular copy target: %s", op.Target)
	}
	if op.Seed != nil && *op.Seed {
		return Inspection{Present: true, Matches: true}, nil
	}
	wantBytes, err := copyBytes(op)
	if err != nil {
		return Inspection{}, err
	}
	actualBytes, err := os.ReadFile(op.Target)
	if err != nil {
		return Inspection{}, err
	}
	wantMode := os.FileMode(0o644)
	if op.Mode != nil {
		wantMode = os.FileMode(*op.Mode)
	}
	return Inspection{Present: true, Matches: bytes.Equal(actualBytes, wantBytes) && info.Mode().Perm() == wantMode}, nil
}

func installCopy(ctx context.Context, op ir.ProvisionOperation, runner Runner) error {
	info, err := os.Lstat(op.Target)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	seed := op.Seed != nil && *op.Seed
	migrateSymlink := op.MigrateSymlink != nil && *op.MigrateSymlink
	privileged := op.Privileged != nil && *op.Privileged

	if info != nil && info.Mode().IsRegular() && seed {
		return nil
	}
	if info != nil && !info.Mode().IsRegular() && !(info.Mode()&os.ModeSymlink != 0 && migrateSymlink) {
		return fmt.Errorf("refusing non-regular copy target: %s", op.Target)
	}
	if info != nil && info.Mode()&os.ModeSymlink != 0 && privileged {
		return fmt.Errorf("privileged symlink migration requires explicit manual migration: %s", op.Target)
	}

	data, err := copyBytes(op)
	if err != nil {
		return err
	}
	if info != nil && info.Mode()&os.ModeSymlink != 0 && migrateSymlink && seed {
		if existing, ok, readErr := optionalReadFile(op.Target); readErr != nil {
			return readErr
		} else if ok {
			data = existing
		}
	}

	mode := os.FileMode(0o644)
	if op.Mode != nil {
		mode = os.FileMode(*op.Mode)
	}

	return withTempSetupDir(func(root string) error {
		tmp := filepath.Join(root, "file")
		if err := os.WriteFile(tmp, data, mode); err != nil {
			return err
		}
		if privileged {
			if _, err := RequireSuccess(ctx, runner, "sudo", []string{"install", "-d", "-m", "0755", filepath.Dir(op.Target)}, RunOptions{}); err != nil {
				return err
			}
			_, err := RequireSuccess(ctx, runner, "sudo", []string{"install", "-m", fmt.Sprintf("%o", mode), tmp, op.Target}, RunOptions{})
			return err
		}
		if err := os.MkdirAll(filepath.Dir(op.Target), 0o700); err != nil {
			return err
		}
		sibling := fmt.Sprintf("%s.%d.copy.tmp", op.Target, os.Getpid())
		f, err := os.OpenFile(sibling, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(sibling) }()
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := os.Chmod(sibling, mode); err != nil {
			return err
		}
		return os.Rename(sibling, op.Target)
	})
}

func aptSourceContent(op ir.ProvisionOperation) string {
	return fmt.Sprintf("Types: deb\nURIs: %s\nSuites: %s\nComponents: %s\nArchitectures: %s\nSigned-By: /etc/apt/keyrings/%s.asc\n",
		op.URI, op.Suite, strings.Join(op.Components, " "), op.Architecture, op.Name)
}

func resolveAptRepository(ctx context.Context, op ir.ProvisionOperation, runner Runner) (ir.ProvisionOperation, error) {
	if op.Suite != "auto" && op.Architecture != "auto" && !strings.Contains(op.URI, "{distribution}") {
		return op, nil
	}
	releaseOut, err := RequireSuccess(ctx, runner, "cat", []string{"/etc/os-release"}, RunOptions{})
	if err != nil {
		return ir.ProvisionOperation{}, err
	}
	fields := map[string]string{}
	for _, m := range osReleaseLineRe.FindAllStringSubmatch(releaseOut.Stdout, -1) {
		fields[m[1]] = m[2]
	}
	distro := fields["ID"]
	suite := fields["UBUNTU_CODENAME"]
	if suite == "" {
		suite = fields["VERSION_CODENAME"]
	}
	if (distro != "ubuntu" && distro != "debian") || !aptSuiteAutoRe.MatchString(suite) {
		return ir.ProvisionOperation{}, fmt.Errorf("automatic APT repository setup requires Ubuntu or Debian with a valid codename")
	}
	arch := op.Architecture
	if arch == "auto" {
		archOut, err := RequireSuccess(ctx, runner, "dpkg", []string{"--print-architecture"}, RunOptions{})
		if err != nil {
			return ir.ProvisionOperation{}, err
		}
		arch = strings.TrimSpace(archOut.Stdout)
	}
	if !aptArchAutoRe.MatchString(arch) {
		return ir.ProvisionOperation{}, fmt.Errorf("invalid APT architecture")
	}
	op.URI = strings.ReplaceAll(op.URI, "{distribution}", distro)
	op.KeyURL = strings.ReplaceAll(op.KeyURL, "{distribution}", distro)
	if op.Suite == "auto" {
		op.Suite = suite
	}
	op.Architecture = arch
	return op, nil
}

func checkAptConflicts(ctx context.Context, op ir.ProvisionOperation, runner Runner) error {
	for _, name := range op.Conflicts {
		out, err := runner.Run(ctx, "dpkg-query", []string{"-W", "-f=${Status}", name}, RunOptions{})
		if err != nil {
			return err
		}
		if out.ExitCode == 0 && strings.TrimSpace(out.Stdout) == "install ok installed" {
			return fmt.Errorf("%s conflicts with repository %s; migrate it explicitly first", name, op.Name)
		}
		if out.ExitCode != 0 && out.ExitCode != 1 {
			return fmt.Errorf("could not inspect conflicting package %s: %s", name, out.Stderr)
		}
	}
	return nil
}

func inspectAptRepository(ctx context.Context, op ir.ProvisionOperation, runner Runner) (Inspection, error) {
	if err := checkAptConflicts(ctx, op, runner); err != nil {
		return Inspection{}, err
	}
	src, hasSrc, err := optionalReadFile(fmt.Sprintf("/etc/apt/sources.list.d/%s.sources", op.Name))
	if err != nil {
		return Inspection{}, err
	}
	key, hasKey, err := optionalReadFile(fmt.Sprintf("/etc/apt/keyrings/%s.asc", op.Name))
	if err != nil {
		return Inspection{}, err
	}
	matches := hasSrc && string(src) == aptSourceContent(op) && hasKey && sha256Hex(key) == strings.ToLower(op.KeySHA256)
	return Inspection{Present: hasSrc, Matches: matches}, nil
}

func installAptRepository(ctx context.Context, op ir.ProvisionOperation, runner Runner) error {
	if err := checkAptConflicts(ctx, op, runner); err != nil {
		return err
	}
	return withTempSetupDir(func(root string) error {
		keyPath := filepath.Join(root, "key.asc")
		if err := downloadHTTPS(ctx, op.KeyURL, keyPath, runner); err != nil {
			return err
		}
		keyBytes, err := os.ReadFile(keyPath)
		if err != nil {
			return err
		}
		if sha256Hex(keyBytes) != strings.ToLower(op.KeySHA256) {
			return fmt.Errorf("repository key digest mismatch: %s", op.Name)
		}
		sourcePath := filepath.Join(root, "repository.sources")
		if err := os.WriteFile(sourcePath, []byte(aptSourceContent(op)), 0o600); err != nil {
			return err
		}
		if _, err := RequireSuccess(ctx, runner, "sudo", []string{"install", "-d", "-m", "0755", "/etc/apt/keyrings", "/etc/apt/sources.list.d"}, RunOptions{}); err != nil {
			return err
		}
		if _, err := RequireSuccess(ctx, runner, "sudo", []string{"install", "-m", "0644", keyPath, fmt.Sprintf("/etc/apt/keyrings/%s.asc", op.Name)}, RunOptions{}); err != nil {
			return err
		}
		if _, err := RequireSuccess(ctx, runner, "sudo", []string{"install", "-m", "0644", sourcePath, fmt.Sprintf("/etc/apt/sources.list.d/%s.sources", op.Name)}, RunOptions{}); err != nil {
			return err
		}
		_, err = RequireSuccess(ctx, runner, "sudo", []string{"apt-get", "update"}, RunOptions{StreamOutput: true})
		return err
	})
}

func inspectTap(ctx context.Context, op ir.ProvisionOperation, runner Runner) (Inspection, error) {
	tapsOut, err := RequireSuccess(ctx, runner, "brew", []string{"tap"}, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	present := false
	for _, t := range strings.Fields(tapsOut.Stdout) {
		if t == op.Tap {
			present = true
			break
		}
	}
	if !present {
		return Inspection{Present: false, Matches: false}, nil
	}
	if op.URL != "" {
		repoOut, err := RequireSuccess(ctx, runner, "brew", []string{"--repository", op.Tap}, RunOptions{})
		if err != nil {
			return Inspection{}, err
		}
		remoteOut, err := RequireSuccess(ctx, runner, "git", []string{"-C", strings.TrimSpace(repoOut.Stdout), "remote", "get-url", "origin"}, RunOptions{})
		if err != nil {
			return Inspection{}, err
		}
		got := strings.TrimSuffix(strings.TrimSpace(remoteOut.Stdout), ".git")
		want := strings.TrimSuffix(op.URL, ".git")
		if got != want {
			return Inspection{}, fmt.Errorf("tap %s has an unexpected origin", op.Tap)
		}
	}
	if op.Trust == nil || !*op.Trust {
		return Inspection{Present: true, Matches: true}, nil
	}
	infoOut, err := RequireSuccess(ctx, runner, "brew", []string{"tap-info", "--json", op.Tap}, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	var entries []map[string]any
	if err := json.Unmarshal([]byte(infoOut.Stdout), &entries); err != nil || len(entries) != 1 {
		return Inspection{}, fmt.Errorf("homebrew did not report trust status for %s", op.Tap)
	}
	name, _ := entries[0]["name"].(string)
	trusted, ok := entries[0]["trusted"].(bool)
	if name != op.Tap || !ok {
		return Inspection{}, fmt.Errorf("homebrew did not report trust status for %s", op.Tap)
	}
	return Inspection{Present: true, Matches: trusted}, nil
}

func installTap(ctx context.Context, op ir.ProvisionOperation, runner Runner) error {
	args := []string{"tap", op.Tap}
	if op.URL != "" {
		args = append(args, op.URL)
	}
	if _, err := RequireSuccess(ctx, runner, "brew", args, RunOptions{StreamOutput: true}); err != nil {
		return err
	}
	if op.Trust != nil && *op.Trust {
		if _, err := RequireSuccess(ctx, runner, "brew", []string{"trust", op.Tap}, RunOptions{StreamOutput: true}); err != nil {
			return err
		}
	}
	return nil
}

func inspectPreference(ctx context.Context, op ir.ProvisionOperation, runner Runner) (Inspection, error) {
	out, err := runner.Run(ctx, "defaults", []string{"read", op.Domain, op.Key}, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	if out.ExitCode != 0 {
		if !defaultsMissingRe.MatchString(out.Stderr) {
			return Inspection{}, fmt.Errorf("cannot read preference: %s", out.Stderr)
		}
		return Inspection{Present: false, Matches: false}, nil
	}
	want := formatDefaultsExpected(op.Value)
	return Inspection{Present: true, Matches: strings.TrimSpace(out.Stdout) == want}, nil
}

func formatDefaultsExpected(val any) string {
	switch v := val.(type) {
	case bool:
		if v {
			return "1"
		}
		return "0"
	case float64:
		return fmt.Sprintf("%d", int64(v))
	case int:
		return fmt.Sprintf("%d", v)
	case int64:
		return fmt.Sprintf("%d", v)
	default:
		return fmt.Sprint(v)
	}
}

func installPreference(ctx context.Context, op ir.ProvisionOperation, runner Runner) error {
	typeFlag := "-string"
	valStr := fmt.Sprint(op.Value)
	switch v := op.Value.(type) {
	case bool:
		typeFlag = "-bool"
		valStr = fmt.Sprintf("%t", v)
	case int:
		typeFlag = "-int"
		valStr = fmt.Sprintf("%d", v)
	case int64:
		typeFlag = "-int"
		valStr = fmt.Sprintf("%d", v)
	case float64:
		typeFlag = "-int"
		valStr = fmt.Sprintf("%d", int64(v))
	}
	_, err := RequireSuccess(ctx, runner, "defaults", []string{"write", op.Domain, op.Key, typeFlag, valStr}, RunOptions{})
	return err
}

func inspectMacPackage(ctx context.Context, op ir.ProvisionOperation, runner Runner) (Inspection, error) {
	exists, err := pathExists(op.InstalledPath)
	if err != nil {
		return Inspection{}, err
	}
	if !exists {
		return Inspection{Present: false, Matches: false}, nil
	}
	if op.Version == "" {
		return Inspection{Present: true, Matches: true}, nil
	}
	out, err := RequireSuccess(ctx, runner, "defaults", []string{"read", filepath.Join(op.InstalledPath, "Contents", "Info"), "CFBundleShortVersionString"}, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	ver := strings.TrimSpace(out.Stdout)
	return Inspection{Present: true, Matches: ver == op.Version, InstalledVersion: ver}, nil
}

func installMacPackage(ctx context.Context, op ir.ProvisionOperation, runner Runner) error {
	return withTempSetupDir(func(root string) error {
		pkg := filepath.Join(root, "installer.pkg")
		if err := downloadHTTPS(ctx, op.URL, pkg, runner); err != nil {
			return err
		}
		if op.SHA256 != "" {
			raw, err := os.ReadFile(pkg)
			if err != nil {
				return err
			}
			if sha256Hex(raw) != strings.ToLower(op.SHA256) {
				return fmt.Errorf("installer digest mismatch")
			}
		}
		sig, err := RequireSuccess(ctx, runner, "pkgutil", []string{"--check-signature", pkg}, RunOptions{})
		if err != nil {
			return err
		}
		signerRe := regexp.MustCompile(`(?m)^\s*1\. Developer ID Installer: .+ \(` + regexp.QuoteMeta(op.TeamID) + `\)$`)
		if !signerRe.MatchString(sig.Stdout) {
			return fmt.Errorf("installer signer mismatch")
		}
		if _, err := RequireSuccess(ctx, runner, "spctl", []string{"--assess", "--type", "install", pkg}, RunOptions{}); err != nil {
			return err
		}
		_, err = RequireSuccess(ctx, runner, "sudo", []string{"installer", "-pkg", pkg, "-target", "/"}, RunOptions{StreamOutput: true})
		return err
	})
}

func serviceLaunchdDomain(op ir.ProvisionOperation) string {
	if op.Scope == "system" {
		return "system"
	}
	return fmt.Sprintf("gui/%d", os.Getuid())
}

func inspectExistingService(ctx context.Context, op ir.ProvisionOperation, runner Runner) (Inspection, error) {
	if op.Manager == "systemd" {
		scopeArgs := []string{}
		runOpts := RunOptions{}
		if op.Scope == "user" {
			scopeArgs = []string{"--user"}
			runOpts = SystemdUserRunOptions()
		}
		active, err := runner.Run(ctx, "systemctl", append(append([]string(nil), scopeArgs...), "is-active", "--quiet", op.Name), runOpts)
		if err != nil {
			return Inspection{}, err
		}
		enabled, err := runner.Run(ctx, "systemctl", append(append([]string(nil), scopeArgs...), "is-enabled", op.Name), runOpts)
		if err != nil {
			return Inspection{}, err
		}
		if !intIn(active.ExitCode, 0, 3, 4) || !intIn(enabled.ExitCode, 0, 1, 3, 4) {
			return Inspection{}, fmt.Errorf("cannot inspect service %s", op.Name)
		}
		return Inspection{Present: true, Matches: active.ExitCode == 0 && enabled.ExitCode == 0}, nil
	}
	dom := serviceLaunchdDomain(op)
	optSession := op.OptionalSession != nil && *op.OptionalSession
	if optSession {
		domRes, err := runner.Run(ctx, "launchctl", []string{"print", dom}, RunOptions{})
		if err != nil {
			return Inspection{}, err
		}
		if domRes.ExitCode != 0 {
			return Inspection{Present: true, Matches: true}, nil
		}
		if op.Plist != "" {
			ok, err := pathExists(op.Plist)
			if err != nil {
				return Inspection{}, err
			}
			if !ok {
				return Inspection{Present: true, Matches: true}, nil
			}
		}
	}
	res, err := runner.Run(ctx, "launchctl", []string{"print", dom + "/" + op.Name}, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	return Inspection{
		Present: res.ExitCode == 0,
		Matches: res.ExitCode == 0 && strings.Contains(res.Stdout, "state = running"),
	}, nil
}

func startExistingService(ctx context.Context, op ir.ProvisionOperation, runner Runner) error {
	if op.Manager == "systemd" {
		if op.Scope == "system" {
			if _, err := RequireSuccess(ctx, runner, "sudo", []string{"systemctl", "enable", "--now", op.Name}, RunOptions{}); err != nil {
				return err
			}
			_, err := RequireSuccess(ctx, runner, "sudo", []string{"systemctl", "restart", op.Name}, RunOptions{})
			return err
		}
		userOpts := SystemdUserRunOptions()
		if _, err := RequireSuccess(ctx, runner, "systemctl", []string{"--user", "enable", "--now", op.Name}, userOpts); err != nil {
			return err
		}
		_, err := RequireSuccess(ctx, runner, "systemctl", []string{"--user", "restart", op.Name}, userOpts)
		return err
	}
	dom := serviceLaunchdDomain(op)
	optSession := op.OptionalSession != nil && *op.OptionalSession
	if optSession {
		domRes, err := runner.Run(ctx, "launchctl", []string{"print", dom}, RunOptions{})
		if err != nil {
			return err
		}
		if domRes.ExitCode != 0 {
			return nil
		}
		if op.Plist != "" {
			ok, err := pathExists(op.Plist)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}
	}
	target := dom + "/" + op.Name
	loaded, err := runner.Run(ctx, "launchctl", []string{"print", target}, RunOptions{})
	if err != nil {
		return err
	}
	var args []string
	if loaded.ExitCode == 0 {
		args = []string{"kickstart", "-k", target}
	} else {
		args = []string{"bootstrap", dom, op.Plist}
	}
	if op.Scope == "system" {
		if _, err = RequireSuccess(ctx, runner, "sudo", append([]string{"launchctl"}, args...), RunOptions{}); err != nil {
			return err
		}
	} else {
		if _, err = RequireSuccess(ctx, runner, "launchctl", args, RunOptions{}); err != nil {
			return err
		}
	}
	return waitForLaunchdRunning(ctx, target, runner)
}

func waitForLaunchdRunning(ctx context.Context, target string, runner Runner) error {
	for attempt := 0; attempt < launchdPollMaxAttempts; attempt++ {
		res, err := runner.Run(ctx, "launchctl", []string{"print", target}, RunOptions{})
		if err != nil {
			return err
		}
		if res.ExitCode == 0 && strings.Contains(res.Stdout, "state = running") {
			return nil
		}
		if attempt+1 == launchdPollMaxAttempts || launchdPollInterval <= 0 {
			continue
		}
		timer := time.NewTimer(launchdPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

func inspectCheck(ctx context.Context, op ir.ProvisionOperation, runner Runner) (Inspection, error) {
	if op.RequiresFile != "" {
		ok, err := pathExists(op.RequiresFile)
		if err != nil {
			return Inspection{}, err
		}
		if !ok {
			return Inspection{Present: true, Matches: true, InstalledVersion: "prerequisite absent"}, nil
		}
	}
	if op.Check == nil {
		return Inspection{}, fmt.Errorf("check provision missing check command")
	}
	res, err := runner.Run(ctx, op.Check.Command, op.Check.Args, RunOptions{Cwd: op.Check.Cwd, Environment: op.Check.Environment})
	if err != nil {
		return Inspection{}, err
	}
	return Inspection{Present: true, Matches: res.ExitCode == 0}, nil
}

func repairCheck(ctx context.Context, op ir.ProvisionOperation, runner Runner) error {
	if op.RequiresFile != "" {
		ok, err := pathExists(op.RequiresFile)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}
	for _, spec := range op.Repair {
		if _, err := RequireSuccess(ctx, runner, spec.Command, spec.Args, RunOptions{
			Cwd:          spec.Cwd,
			Environment:  spec.Environment,
			StreamOutput: true,
		}); err != nil {
			return err
		}
	}
	return nil
}

func downloadHTTPS(ctx context.Context, url, dest string, runner Runner) error {
	_, err := RequireSuccess(ctx, runner, "curl", []string{
		"--fail", "--location", "--proto", "=https", "--proto-redir", "=https",
		"--connect-timeout", "20", "--max-time", "600", url, "--output", dest,
	}, RunOptions{StreamOutput: true})
	return err
}

func withTempSetupDir(fn func(root string) error) error {
	root, err := os.MkdirTemp("", "workstation-setup-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(root) }()
	return fn(root)
}
