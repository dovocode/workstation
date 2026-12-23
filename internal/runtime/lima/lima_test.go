package lima

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/resources"
)

func TestRenderStorageAndValidation(t *testing.T) {
	lz4 := "lz4"
	dedup := true
	script, err := RenderStorage(&StorageOptions{
		MountPoint: "/srv/data",
		Filesystem: "xfs",
		VDO: &VDOOptions{
			Compression:    &lz4,
			Deduplication:  &dedup,
			LogicalSizeGiB: 64,
		},
	}, 16)
	if err != nil {
		t.Fatalf("RenderStorage failed: %v", err)
	}
	for _, want := range []string{
		"filesystem='xfs'",
		"mountpoint='/srv/data'",
		"vdo='yes'",
		"vdo_compression='enabled'",
		"vdo_deduplication='enabled'",
		"logical_size='64G'",
		`layout='{"filesystem":"xfs","mountPoint":"/srv/data","vdo":{"logicalSizeGiB":64}}'`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("rendered storage script missing %q", want)
		}
	}

	if err := ValidateStorage(&StorageOptions{
		MountPoint: "/srv/data",
		Filesystem: "btrfs",
		VDO:        &VDOOptions{},
	}, 16); err == nil {
		t.Fatal("expected error when combining btrfs with VDO")
	}

	if err := ValidateStorage(&StorageOptions{
		MountPoint: "/srv/data",
		Filesystem: "xfs",
		VDO:        &VDOOptions{},
	}, 4); err == nil {
		t.Fatal("expected error when VDO disk < 8 GiB")
	}
}

func TestLimaLifecycle(t *testing.T) {
	tmp := t.TempDir()
	limaHome := filepath.Join(tmp, ".lima")
	stateDir := filepath.Join(tmp, "state")
	diskPath := filepath.Join(tmp, "data.raw")

	payload := Payload{
		Name:     "devbox",
		DiskName: "ws-devbox",
		Config: VMConfig{
			VMType: "vz",
			Plain:  true,
			Arch:   "aarch64",
			CPUs:   4,
			Memory: "8GiB",
			Disk:   "32GiB",
			Images: []VMImage{{
				Location: "https://example.com/ubuntu.img",
				Arch:     "aarch64",
				Digest:   "sha256:" + strings.Repeat("a", 64),
			}},
			Mounts:          []any{},
			Containerd:      VMContainerd{User: false, System: false},
			AdditionalDisks: []VMAdditionalDisk{{Name: "ws-devbox", Format: false}},
		},
		Owner:    strings.Repeat("b", 64),
		Path:     diskPath,
		Bytes:    4096,
		Guest:    "echo ok",
		Storage:  &StorageLayout{Filesystem: "ext4", MountPoint: "/srv/data"},
		CLI:      "limactl",
		LimaHome: limaHome,
		State:    stateDir,
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	running := false
	fake := &resources.FakeRunner{
		Handler: func(_ context.Context, command string, args []string, opts resources.RunOptions) (resources.CommandResult, error) {
			if command != "limactl" {
				t.Fatalf("unexpected command %q", command)
			}
			if opts.Environment["LIMA_HOME"] != limaHome {
				t.Fatalf("LIMA_HOME = %q, want %q", opts.Environment["LIMA_HOME"], limaHome)
			}
			if len(args) > 0 && args[0] == "create" {
				instDir := filepath.Join(limaHome, "devbox")
				if err := os.MkdirAll(instDir, 0o755); err != nil {
					return resources.CommandResult{}, err
				}
				if err := os.WriteFile(filepath.Join(instDir, "lima.yaml"), []byte("vmType: vz\n"), 0o600); err != nil {
					return resources.CommandResult{}, err
				}
				return resources.CommandResult{ExitCode: 0}, nil
			}
			if len(args) > 0 && args[0] == "start" {
				running = true
				return resources.CommandResult{ExitCode: 0}, nil
			}
			if len(args) > 0 && args[0] == "stop" {
				running = false
				return resources.CommandResult{ExitCode: 0}, nil
			}
			if len(args) >= 2 && args[0] == "list" && args[1] == "--json" {
				status := "Stopped"
				if running {
					status = "Running"
				}
				return resources.CommandResult{ExitCode: 0, Stdout: `{"name":"devbox","status":"` + status + `"}` + "\n"}, nil
			}
			if len(args) >= 2 && args[0] == "shell" {
				return resources.CommandResult{ExitCode: 0}, nil
			}
			return resources.CommandResult{ExitCode: 0}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	// 1. check before up fails
	if code := Run(context.Background(), string(rawPayload), "check", nil, fake, &stdout, &stderr); code == 0 {
		t.Fatal("expected check before up to fail")
	}

	// 2. up creates disk, symlink, instance, starts, runs guest setup & check
	stderr.Reset()
	if code := Run(context.Background(), string(rawPayload), "up", nil, fake, &stdout, &stderr); code != 0 {
		t.Fatalf("up failed (code %d): %s", code, stderr.String())
	}

	info, err := os.Stat(diskPath)
	if err != nil || info.Size() != 4096 {
		t.Fatalf("expected 4096-byte raw disk, got err=%v size=%v", err, info)
	}

	// 3. status passes and prints healthy summary
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), string(rawPayload), "status", nil, fake, &stdout, &stderr); code != 0 {
		t.Fatalf("status failed (code %d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "devbox: running; guest storage healthy") {
		t.Fatalf("unexpected status output: %q", stdout.String())
	}

	// 4. exec forwards extra args
	if code := Run(context.Background(), string(rawPayload), "exec", []string{"uname", "-a"}, fake, &stdout, &stderr); code != 0 {
		t.Fatalf("exec failed (code %d): %s", code, stderr.String())
	}

	// 5. external lima.yaml tamper is rejected
	if err := os.WriteFile(filepath.Join(limaHome, "devbox", "lima.yaml"), []byte("vmType: qemu\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := Run(context.Background(), string(rawPayload), "check", nil, fake, &stdout, &stderr); code == 0 {
		t.Fatal("expected check to reject modified lima.yaml")
	}
	if !strings.Contains(stderr.String(), "Lima configuration changed outside Workstation") {
		t.Fatalf("unexpected error: %q", stderr.String())
	}
}
