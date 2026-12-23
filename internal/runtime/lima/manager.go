package lima

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"

	"github.com/dovocode/workstation/internal/resources"
)

// VMConfig is the serialized Lima vm.yaml specification written when creating a VM.
type VMConfig struct {
	VMType          string               `json:"vmType"`
	Plain           bool                 `json:"plain"`
	Arch            string               `json:"arch"`
	CPUs            int                  `json:"cpus"`
	Memory          string               `json:"memory"`
	Disk            string               `json:"disk"`
	Images          []VMImage            `json:"images"`
	Mounts          []any                `json:"mounts"`
	Containerd      VMContainerd         `json:"containerd"`
	AdditionalDisks []VMAdditionalDisk   `json:"additionalDisks"`
	User            *VMUserConfig        `json:"user,omitempty"`
}

// VMImage describes a pinned Lima cloud image.
type VMImage struct {
	Location string `json:"location"`
	Arch     string `json:"arch"`
	Digest   string `json:"digest"`
}

// VMContainerd disables containerd inside managed VMs by default.
type VMContainerd struct {
	User   bool `json:"user"`
	System bool `json:"system"`
}

// VMAdditionalDisk declares the attached raw data disk.
type VMAdditionalDisk struct {
	Name   string `json:"name"`
	Format bool   `json:"format"`
}

// VMUserConfig overrides the guest user home directory when explicitly configured.
type VMUserConfig struct {
	Home string `json:"home"`
}

// Payload carries the full runtime declaration for a managed Lima VM.
type Payload struct {
	Name     string         `json:"name"`
	DiskName string         `json:"diskName"`
	Config   VMConfig       `json:"config"`
	Owner    string         `json:"owner"`
	Path     string         `json:"path"`
	Bytes    int64          `json:"bytes"`
	Guest    string         `json:"guest"`
	Storage  *StorageLayout `json:"storage"`
	CLI      string         `json:"cli"`
	LimaHome string         `json:"limaHome"`
	State    string         `json:"state"`
}

type ownerRecord struct {
	Owner   string         `json:"owner"`
	Config  VMConfig       `json:"config"`
	Path    string         `json:"path"`
	Bytes   int64          `json:"bytes"`
	Inode   uint64         `json:"inode"`
	Storage *StorageLayout `json:"storage"`
	YAML    string         `json:"yaml,omitempty"`
	Guest   string         `json:"guest,omitempty"`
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

// Run executes one Lima VM lifecycle action (`up`, `stop`, `status`, `exec`, `provision`, `check`).
// It returns a process exit code (0 on success) and prints errors to stderr.
func Run(ctx context.Context, payloadJSON, action string, extraArgs []string, runner resources.Runner, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if runner == nil {
		runner = &resources.ProcessRunner{Stdout: stdout, Stderr: stderr}
	}

	var p Payload
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
		fmt.Fprintf(stderr, "invalid Lima payload: %v\n", err)
		return 1
	}
	if p.CLI == "" {
		p.CLI = "limactl"
	}

	switch action {
	case "up", "stop", "status", "exec", "provision", "check":
	default:
		fmt.Fprintln(stderr, "Unknown Lima action")
		return 1
	}

	var err error
	if action == "check" || action == "status" || action == "exec" {
		err = operate(ctx, p, action, extraArgs, runner, stdout)
	} else {
		if mkErr := os.MkdirAll(p.State, 0o755); mkErr != nil {
			fmt.Fprintln(stderr, mkErr)
			return 1
		}
		lockFile, openErr := os.OpenFile(filepath.Join(p.State, "lock"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if openErr != nil {
			fmt.Fprintln(stderr, openErr)
			return 1
		}
		defer lockFile.Close()
		if lockErr := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); lockErr != nil {
			fmt.Fprintln(stderr, lockErr)
			return 1
		}
		defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()
		err = operate(ctx, p, action, extraArgs, runner, stdout)
	}

	if err != nil {
		var ex *exitError
		if errors.As(err, &ex) {
			if ex.msg != "" {
				fmt.Fprintln(stderr, ex.msg)
			}
			if ex.code > 0 {
				return ex.code
			}
			return 1
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func operate(ctx context.Context, p Payload, action string, extraArgs []string, runner resources.Runner, stdout io.Writer) error {
	recordPath := filepath.Join(p.State, "owner.json")
	instanceDir := filepath.Join(p.LimaHome, p.Name)
	registryDir := filepath.Join(p.LimaHome, "_disks", p.DiskName)
	env := map[string]string{"LIMA_HOME": p.LimaHome}

	runCLI := func(args []string, capture bool, stdin string) (string, error) {
		res, err := runner.Run(ctx, p.CLI, args, resources.RunOptions{
			Environment:  env,
			StreamOutput: !capture,
			Stdin:        stdin,
		})
		if err != nil {
			return "", err
		}
		if res.ExitCode != 0 {
			return "", &exitError{code: res.ExitCode, msg: strings.TrimSpace(res.Stderr)}
		}
		if capture {
			return res.Stdout, nil
		}
		return "", nil
	}

	saveRecord := func(r ownerRecord) error {
		data, err := json.Marshal(r)
		if err != nil {
			return err
		}
		tmp := filepath.Join(p.State, "owner.tmp")
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, recordPath)
	}

	readRecord := func() (ownerRecord, error) {
		raw, err := os.ReadFile(recordPath)
		if err != nil {
			if os.IsNotExist(err) {
				return ownerRecord{}, fmt.Errorf("VM is not managed yet; run its up task")
			}
			return ownerRecord{}, err
		}
		var r ownerRecord
		if err := json.Unmarshal(raw, &r); err != nil {
			return ownerRecord{}, err
		}
		if r.Owner != p.Owner {
			return ownerRecord{}, fmt.Errorf("VM belongs to another workstation declaration")
		}
		if !reflect.DeepEqual(r.Config, p.Config) || r.Path != p.Path || r.Bytes != p.Bytes || !reflect.DeepEqual(r.Storage, p.Storage) {
			return ownerRecord{}, fmt.Errorf("VM image, hardware or disk declaration changed; explicit migration is required")
		}
		return r, nil
	}

	diskCheck := func(r ownerRecord) error {
		linfo, err := os.Lstat(p.Path)
		if err != nil {
			return fmt.Errorf("Managed raw disk is missing or replaced")
		}
		if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			return fmt.Errorf("Managed raw disk is missing or replaced")
		}
		st, ok := linfo.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("unable to inspect raw disk inode")
		}
		if linfo.Size() != p.Bytes || st.Ino != r.Inode {
			return fmt.Errorf("Managed raw disk size or identity changed")
		}
		return nil
	}

	attachmentCheck := func() error {
		link := filepath.Join(registryDir, "datadisk")
		target, err := os.Readlink(link)
		if err != nil || target != p.Path {
			return fmt.Errorf("Lima data disk attachment changed")
		}
		return nil
	}

	configCheck := func(r ownerRecord) error {
		yamlPath := filepath.Join(instanceDir, "lima.yaml")
		data, err := os.ReadFile(yamlPath)
		if err != nil {
			return fmt.Errorf("Managed Lima instance is missing")
		}
		sum := sha256Hex(data)
		if sum != r.YAML {
			return fmt.Errorf("Lima configuration changed outside Workstation")
		}
		return nil
	}

	isRunning := func() (bool, error) {
		out, err := runCLI([]string{"list", "--json"}, true, "")
		if err != nil {
			return false, err
		}
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var item struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			}
			if err := json.Unmarshal([]byte(line), &item); err != nil {
				return false, err
			}
			if item.Name == p.Name && item.Status == "Running" {
				return true, nil
			}
		}
		return false, nil
	}

	runGuest := func(mode string) error {
		_, err := runCLI([]string{"shell", p.Name, "sudo", "--", "bash", "-s", "--", mode, "/dev/vdb", strconv.FormatInt(p.Bytes, 10)}, false, p.Guest)
		return err
	}

	if action == "up" && !pathExists(recordPath) {
		if pathLexists(instanceDir) || pathLexists(registryDir) || pathLexists(p.Path) {
			return fmt.Errorf("Refusing to adopt an existing VM, disk registry or raw file")
		}
		parent := filepath.Dir(p.Path)
		parentInfo, err := os.Stat(parent)
		if err != nil || !parentInfo.IsDir() {
			return fmt.Errorf("External disk volume must already be mounted")
		}
		if strings.HasPrefix(p.Path, "/Volumes/") {
			parts := strings.Split(strings.TrimPrefix(p.Path, "/"), "/")
			if len(parts) < 2 || !isMountPoint(filepath.Join("/Volumes", parts[1])) {
				return fmt.Errorf("External disk volume must already be mounted")
			}
		}
		f, err := os.OpenFile(p.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Truncate(p.Bytes); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		st, err := statInode(p.Path)
		if err != nil {
			return err
		}
		if err := saveRecord(ownerRecord{
			Owner:   p.Owner,
			Config:  p.Config,
			Path:    p.Path,
			Bytes:   p.Bytes,
			Inode:   st,
			Storage: p.Storage,
		}); err != nil {
			return err
		}
	}

	r, err := readRecord()
	if err != nil {
		return err
	}
	if err := diskCheck(r); err != nil {
		return err
	}

	if action == "up" {
		if err := os.MkdirAll(registryDir, 0o755); err != nil {
			return err
		}
		link := filepath.Join(registryDir, "datadisk")
		if !pathLexists(link) {
			if err := os.Symlink(p.Path, link); err != nil {
				return err
			}
		}
		if err := attachmentCheck(); err != nil {
			return err
		}
		if !pathExists(instanceDir) {
			defBytes, err := json.Marshal(p.Config)
			if err != nil {
				return err
			}
			defPath := filepath.Join(p.State, "vm.yaml")
			if err := os.WriteFile(defPath, defBytes, 0o600); err != nil {
				return err
			}
			if _, err := runCLI([]string{"create", "--tty=false", "--name=" + p.Name, defPath}, false, ""); err != nil {
				return err
			}
			yamlBytes, err := os.ReadFile(filepath.Join(instanceDir, "lima.yaml"))
			if err != nil {
				return err
			}
			r.YAML = sha256Hex(yamlBytes)
			if err := saveRecord(r); err != nil {
				return err
			}
		}
		if err := configCheck(r); err != nil {
			return err
		}
		if _, err := runCLI([]string{"start", "--tty=false", p.Name}, false, ""); err != nil {
			return err
		}
		if err := runGuest("setup"); err != nil {
			return err
		}
		if err := runGuest("check"); err != nil {
			return err
		}
		r.Guest = sha256Hex([]byte(p.Guest))
		return saveRecord(r)
	}

	if err := attachmentCheck(); err != nil {
		return err
	}
	if err := configCheck(r); err != nil {
		return err
	}
	if action == "stop" {
		_, err := runCLI([]string{"stop", p.Name}, false, "")
		return err
	}
	running, err := isRunning()
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("VM is stopped")
	}

	switch action {
	case "exec":
		if len(extraArgs) == 0 {
			return fmt.Errorf("Pass a guest command after --")
		}
		args := append([]string{"shell", p.Name}, extraArgs...)
		_, err := runCLI(args, false, "")
		return err
	case "provision":
		if err := runGuest("setup"); err != nil {
			return err
		}
		if err := runGuest("check"); err != nil {
			return err
		}
		r.Guest = sha256Hex([]byte(p.Guest))
		return saveRecord(r)
	case "check", "status":
		if r.Guest != sha256Hex([]byte(p.Guest)) {
			return fmt.Errorf("Guest setup changed")
		}
		if err := runGuest("check"); err != nil {
			return err
		}
		if action == "status" {
			fmt.Fprintf(stdout, "%s: running; guest storage healthy\n", p.Name)
		}
		return nil
	default:
		return fmt.Errorf("Unknown Lima action")
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func pathLexists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func statInode(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("unable to stat inode for %s", path)
	}
	return st.Ino, nil
}

func isMountPoint(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	parentInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return false
	}
	st, ok1 := info.Sys().(*syscall.Stat_t)
	pst, ok2 := parentInfo.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		return false
	}
	return st.Dev != pst.Dev || st.Ino == pst.Ino
}
