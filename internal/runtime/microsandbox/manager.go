package microsandbox

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dovocode/workstation/internal/resources"
)

// Artifact describes a pinned HTTPS downloadable binary or .tar.gz archive member.
type Artifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Member string `json:"member,omitempty"`
}

// GuestSpec describes the guest Workstation binary and config to reconcile inside the microVM.
type GuestSpec struct {
	Workstation Artifact `json:"workstation"`
	Config      string   `json:"config"`
}

// Payload carries the full runtime declaration for a managed Microsandbox VM.
type Payload struct {
	Name         string    `json:"name"`
	Owner        string    `json:"owner"`
	Image        string    `json:"image"`
	Architecture string    `json:"architecture"`
	CPUs         int       `json:"cpus"`
	MemoryMiB    int       `json:"memoryMiB"`
	Guest        GuestSpec `json:"guest"`
	Fingerprint  string    `json:"fingerprint"`
	CLI          string    `json:"cli"`
	Lock         string    `json:"lock"`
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

var semverRe = regexp.MustCompile(`\b(\d+)\.(\d+)\.(\d+)\b`)

// Run executes one Microsandbox lifecycle action (`check`, `status`, `up`, `stop`, `destroy`, `provision`, `exec`).
func Run(ctx context.Context, payloadJSON, action string, extraArgs []string, runner resources.Runner, stdout, stderr io.Writer) int {
	return RunWithClient(ctx, payloadJSON, action, extraArgs, runner, nil, stdout, stderr)
}

// RunWithClient executes one Microsandbox lifecycle action with an optional custom HTTP client (for tests).
func RunWithClient(ctx context.Context, payloadJSON, action string, extraArgs []string, runner resources.Runner, httpClient *http.Client, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if runner == nil {
		runner = &resources.ProcessRunner{Stdout: stdout, Stderr: stderr}
	}

	var cfg Payload
	if err := json.Unmarshal([]byte(payloadJSON), &cfg); err != nil {
		fmt.Fprintf(stderr, "Microsandbox: invalid payload: %v\n", err)
		return 1
	}
	if cfg.CLI == "" {
		cfg.CLI = "msb"
	}

	code, err := execute(ctx, cfg, action, extraArgs, runner, httpClient, stderr)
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
		fmt.Fprintf(stderr, "Microsandbox: %v\n", err)
		return 1
	}
	return code
}

func execute(ctx context.Context, cfg Payload, action string, extraArgs []string, runner resources.Runner, httpClient *http.Client, stderr io.Writer) (int, error) {
	switch action {
	case "check", "status", "up", "stop", "destroy", "provision", "exec":
	default:
		return 1, fmt.Errorf("Unknown microVM operation")
	}
	if action != "exec" && len(extraArgs) != 0 {
		return 1, fmt.Errorf("This lifecycle task does not accept extra arguments")
	}
	if action == "exec" && len(extraArgs) == 0 {
		return 1, fmt.Errorf("Pass a guest command after --")
	}

	env := map[string]string{"MSB_BACKEND": "local"}
	runMSB := func(args []string, capture bool) (string, error) {
		res, err := runner.Run(ctx, cfg.CLI, args, resources.RunOptions{
			Environment:  env,
			StreamOutput: !capture,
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

	versionOut, err := runMSB([]string{"--version"}, true)
	if err != nil {
		return 1, err
	}
	if !meetsMinVersion(versionOut, 0, 7, 1) {
		return 1, fmt.Errorf("Managed microVMs require Microsandbox 0.7.1 or newer")
	}

	inspect := func() (map[string]any, error) {
		rawInv, err := runMSB([]string{"ls", "--format", "json"}, true)
		if err != nil {
			return nil, err
		}
		var inventory []any
		if err := json.Unmarshal([]byte(rawInv), &inventory); err != nil {
			return nil, fmt.Errorf("Unsupported Microsandbox inventory schema")
		}
		matches := 0
		for _, item := range inventory {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("Unsupported Microsandbox inventory schema")
			}
			nameVal, ok := m["name"].(string)
			if !ok {
				return nil, fmt.Errorf("Unsupported Microsandbox inventory schema")
			}
			if nameVal == cfg.Name {
				matches++
			}
		}
		if matches == 0 {
			return nil, nil
		}
		if matches > 1 {
			return nil, fmt.Errorf("Ambiguous Microsandbox identity")
		}

		rawInfo, err := runMSB([]string{"inspect", cfg.Name, "--format", "json"}, true)
		if err != nil {
			return nil, err
		}
		var info map[string]any
		if err := json.Unmarshal([]byte(rawInfo), &info); err != nil {
			return nil, fmt.Errorf("Unsupported Microsandbox inspection schema")
		}
		if nameVal, _ := info["name"].(string); nameVal != cfg.Name {
			return nil, fmt.Errorf("Unsupported Microsandbox inspection schema")
		}
		spec, ok := info["config"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("Unsupported Microsandbox inspection schema")
		}
		labels, okLabels := spec["labels"].(map[string]any)
		_, okRes := spec["resources"].(map[string]any)
		_, okImg := spec["image"].(map[string]any)
		if !okLabels || !okRes || !okImg {
			return nil, fmt.Errorf("Unsupported Microsandbox configuration schema")
		}
		if ownerVal, _ := labels["workstation.owner"].(string); ownerVal != cfg.Owner {
			return nil, fmt.Errorf("Refusing an unowned Microsandbox VM: %s", cfg.Name)
		}
		return info, nil
	}

	resourceMatch := func(spec map[string]any) bool {
		resMap, ok := spec["resources"].(map[string]any)
		if !ok {
			return false
		}
		cpus, ok1 := asInt(resMap["cpus"])
		mem, ok2 := asInt(resMap["memory_mib"])
		return ok1 && ok2 && cpus == cfg.CPUs && mem == cfg.MemoryMiB
	}

	imageMatch := func(info map[string]any) bool {
		spec, ok := info["config"].(map[string]any)
		if !ok {
			return false
		}
		img, ok := spec["image"].(map[string]any)
		if !ok {
			return false
		}
		oci, ok := img["Oci"].(map[string]any)
		if !ok {
			return false
		}
		ref, _ := oci["reference"].(string)
		return ref == cfg.Image
	}

	healthy := func(info map[string]any) bool {
		if info == nil {
			return false
		}
		if status, _ := info["status"].(string); status != "Running" {
			return false
		}
		if !imageMatch(info) {
			return false
		}
		spec, ok := info["config"].(map[string]any)
		if !ok || !resourceMatch(spec) {
			return false
		}
		active, ok := info["active_config"].(map[string]any)
		if !ok || !resourceMatch(active) {
			return false
		}
		labels, ok := spec["labels"].(map[string]any)
		if !ok {
			return false
		}
		applied, _ := labels["workstation.applied"].(string)
		return applied == cfg.Fingerprint
	}

	if action == "check" || action == "status" {
		info, err := inspect()
		if err != nil {
			return 1, err
		}
		if healthy(info) {
			return 0, nil
		}
		return 1, nil
	}

	lockDir := filepath.Dir(cfg.Lock)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return 1, err
	}
	lockFile, err := os.OpenFile(cfg.Lock, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 1, err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return 1, err
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	guestExec := func(args []string, capture bool) (string, error) {
		full := append([]string{"exec", "--no-tty", "--user", "root", cfg.Name, "--"}, args...)
		return runMSB(full, capture)
	}

	provision := func() error {
		archOut, err := guestExec([]string{"uname", "-m"}, true)
		if err != nil {
			return err
		}
		if strings.TrimSpace(archOut) != cfg.Architecture {
			return fmt.Errorf("Guest architecture does not match the declared Workstation binary")
		}
		tmpDir, err := os.MkdirTemp("", "workstation-microvm-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)

		binaryPath, err := downloadArtifact(ctx, cfg.Guest.Workstation, tmpDir, httpClient)
		if err != nil {
			return err
		}
		configName := GuestConfigFilename(cfg.Guest.Config)
		configPath := filepath.Join(tmpDir, configName)
		if err := os.WriteFile(configPath, []byte(cfg.Guest.Config), 0o600); err != nil {
			return err
		}
		if _, err := guestExec([]string{"mkdir", "-p", "/root", "/usr/local/bin"}, false); err != nil {
			return err
		}
		if _, err := runMSB([]string{"copy", binaryPath, cfg.Name + ":/root/workstation"}, false); err != nil {
			return err
		}
		if _, err := runMSB([]string{"copy", configPath, cfg.Name + ":/root/" + configName}, false); err != nil {
			return err
		}
		if _, err := guestExec([]string{"install", "-m", "0755", "/root/workstation", "/usr/local/bin/workstation"}, false); err != nil {
			return err
		}
		_, err = guestExec([]string{"/usr/local/bin/workstation", "build", "--config", "/root/" + configName}, false)
		return err
	}

	info, err := inspect()
	if err != nil {
		return 1, err
	}

	switch action {
	case "destroy":
		if info != nil {
			if _, err := runMSB([]string{"rm", "--force", cfg.Name}, false); err != nil {
				return 1, err
			}
		}
		return 0, nil
	case "stop":
		if info != nil {
			if status, _ := info["status"].(string); status != "Stopped" {
				if _, err := runMSB([]string{"stop", cfg.Name}, false); err != nil {
					return 1, err
				}
			}
		}
		return 0, nil
	case "exec", "provision":
		if info == nil {
			return 1, fmt.Errorf("VM is not running; invoke its up task first")
		}
		if status, _ := info["status"].(string); status != "Running" {
			return 1, fmt.Errorf("VM is not running; invoke its up task first")
		}
		if action == "exec" {
			if _, err := guestExec(extraArgs, false); err != nil {
				return 1, err
			}
			return 0, nil
		}
		if err := provision(); err != nil {
			return 1, err
		}
		return 0, nil
	}

	// action == "up"
	if info != nil && !imageMatch(info) {
		return 1, fmt.Errorf("OCI image changed. Back up the VM and explicitly destroy it before recreating.")
	}
	if healthy(info) {
		return 0, nil
	}
	resFlags := []string{
		"--cpus", strconv.Itoa(cfg.CPUs),
		"--memory", strconv.Itoa(cfg.MemoryMiB) + "M",
		"--max-cpus", strconv.Itoa(cfg.CPUs),
		"--max-memory", strconv.Itoa(cfg.MemoryMiB) + "M",
	}
	if info == nil {
		args := append([]string{"create", "--name", cfg.Name, "--label", "workstation.owner=" + cfg.Owner}, resFlags...)
		args = append(args, cfg.Image)
		if _, err := runMSB(args, false); err != nil {
			return 1, err
		}
	} else {
		status, _ := info["status"].(string)
		switch status {
		case "Running", "Stopped", "Crashed":
		default:
			return 1, fmt.Errorf("Unsupported VM state: %s", status)
		}
		spec := info["config"].(map[string]any)
		active, hasActive := info["active_config"].(map[string]any)
		if !resourceMatch(spec) || (hasActive && !resourceMatch(active)) {
			if status == "Running" {
				if _, err := runMSB([]string{"stop", cfg.Name}, false); err != nil {
					return 1, err
				}
			}
			modArgs := append([]string{"modify", cfg.Name}, resFlags...)
			modArgs = append(modArgs, "--next-start")
			if _, err := runMSB(modArgs, false); err != nil {
				return 1, err
			}
			if _, err := runMSB([]string{"start", cfg.Name}, false); err != nil {
				return 1, err
			}
		} else if status != "Running" {
			if _, err := runMSB([]string{"start", cfg.Name}, false); err != nil {
				return 1, err
			}
		}
	}

	current, err := inspect()
	if err != nil {
		return 1, err
	}
	if current == nil {
		return 1, fmt.Errorf("Microsandbox did not reach the requested running configuration")
	}
	if status, _ := current["status"].(string); status != "Running" || !resourceMatch(current["config"].(map[string]any)) {
		return 1, fmt.Errorf("Microsandbox did not reach the requested running configuration")
	}

	if err := provision(); err != nil {
		return 1, err
	}
	if _, err := runMSB([]string{"modify", cfg.Name, "--label", "workstation.applied=" + cfg.Fingerprint}, false); err != nil {
		return 1, err
	}
	verified, err := inspect()
	if err != nil {
		return 1, err
	}
	if !healthy(verified) {
		return 1, fmt.Errorf("Microsandbox verification failed after provisioning")
	}
	_ = stderr
	return 0, nil
}

// GuestConfigFilename selects guest.ts for legacy TypeScript guest configs and guest.ws for Workstation DSL configs.
func GuestConfigFilename(config string) string {
	trimmed := strings.TrimSpace(config)
	if strings.Contains(trimmed, "export default") || strings.HasPrefix(trimmed, "import ") {
		return "guest.ts"
	}
	return "guest.ws"
}

func downloadArtifact(ctx context.Context, artifact Artifact, dir string, baseClient *http.Client) (string, error) {
	if !strings.HasPrefix(artifact.URL, "https://") {
		return "", fmt.Errorf("artifact URL must use HTTPS")
	}
	var client http.Client
	if baseClient != nil {
		client = *baseClient
	} else {
		client = http.Client{Timeout: 60 * time.Second}
	}
	if client.Timeout == 0 {
		client.Timeout = 60 * time.Second
	}
	prevRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("Artifact redirects must use HTTPS")
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("download failed with HTTP %d", resp.StatusCode)
	}

	archivePath := filepath.Join(dir, "download")
	outFile, err := os.OpenFile(archivePath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(outFile, hasher), resp.Body); err != nil {
		_ = outFile.Close()
		return "", err
	}
	if err := outFile.Close(); err != nil {
		return "", err
	}
	if hex.EncodeToString(hasher.Sum(nil)) != strings.ToLower(artifact.SHA256) {
		return "", fmt.Errorf("Guest Workstation checksum mismatch")
	}

	binaryPath := filepath.Join(dir, "workstation")
	if artifact.Member != "" {
		if err := extractTarGzMember(archivePath, artifact.Member, binaryPath); err != nil {
			return "", err
		}
	} else {
		if err := os.Rename(archivePath, binaryPath); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(binaryPath, 0o755); err != nil {
		return "", err
	}
	return binaryPath, nil
}

func extractTarGzMember(archivePath, memberName, targetPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("Workstation archive member not found: %s", memberName)
		}
		if err != nil {
			return err
		}
		if hdr.Name == memberName {
			if hdr.Typeflag != tar.TypeReg {
				return fmt.Errorf("Workstation archive member must be a regular file")
			}
			out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			return out.Close()
		}
	}
}

func meetsMinVersion(output string, minMajor, minMinor, minPatch int) bool {
	m := semverRe.FindStringSubmatch(output)
	if len(m) != 4 {
		return false
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	pat, _ := strconv.Atoi(m[3])
	if maj != minMajor {
		return maj > minMajor
	}
	if min != minMinor {
		return min > minMinor
	}
	return pat >= minPatch
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if float64(int(n)) == n {
			return int(n), true
		}
	case int:
		return n, true
	}
	return 0, false
}
