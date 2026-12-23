package firecracker

import (
	"strings"
	"testing"
)

func TestRenderMicrovmAndHostResources(t *testing.T) {
	owner := "0123456789abcdef" + strings.Repeat("0", 48)
	opts := VMOptions{
		Architecture: "aarch64",
		Kernel:       Artifact{URL: "https://example.com/vmlinux", SHA256: strings.Repeat("a", 64)},
		Rootfs:       Artifact{URL: "https://example.com/rootfs.ext4", SHA256: strings.Repeat("b", 64)},
		Binary:       Artifact{URL: "https://example.com/fc.tgz", SHA256: strings.Repeat("c", 64), Member: "firecracker"},
		Guest: Guest{
			Workstation: Artifact{URL: "https://example.com/ws", SHA256: strings.Repeat("d", 64)},
			Config:      `workstation "guest" { }`,
		},
		CPUs:      2,
		MemoryMiB: 1024,
		Subnet:    "172.16.0.0/30",
		DNS:       "1.1.1.1",
	}

	script, err := RenderMicrovm("devvm", owner, opts)
	if err != nil {
		t.Fatalf("RenderMicrovm failed: %v", err)
	}
	for _, want := range []string{
		"dir='/var/lib/workstation-firecracker/devvm'",
		"unit='workstation-firecracker-devvm.service'",
		"guest='172.16.0.2'",
		"wfc0123456789a",
		"02:01:23:45:67:89",
		"guest.ws",
		"workstation build --config /root/guest.ws",
		"ip=172.16.0.2::172.16.0.1:255.255.255.252:devvm:eth0:off",
		"workstation-firecracker-" + owner,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("generated script missing %q", want)
		}
	}

	// Native Linux host
	nativeCmd, err := HostCommand(nil, script, "up")
	if err != nil {
		t.Fatal(err)
	}
	if nativeCmd.Command != "sudo" || nativeCmd.Args[0] != "--" || nativeCmd.Args[1] != "bash" {
		t.Fatalf("unexpected native host command: %+v", nativeCmd)
	}
	nativeRes, err := HostResources(nil)
	if err != nil || len(nativeRes) != 1 || nativeRes[0].Name != "firecracker-host-native" {
		t.Fatalf("unexpected native host resources: %+v err=%v", nativeRes, err)
	}

	// macOS Lima host
	limaHost := &Host{Provider: "lima", Name: "fc-linux"}
	limaCmd, err := HostCommand(limaHost, script, "check")
	if err != nil {
		t.Fatal(err)
	}
	if limaCmd.Command != "bash" || !strings.Contains(limaCmd.Args[1], "limactl list") || !strings.Contains(limaCmd.Args[1], "limactl' 'shell' 'fc-linux'") {
		t.Fatalf("unexpected lima host command: %+v", limaCmd)
	}
	limaRes, err := HostResources(limaHost)
	if err != nil || len(limaRes) != 1 || limaRes[0].Name != "firecracker-host-lima-fc-linux" {
		t.Fatalf("unexpected lima host resources: %+v err=%v", limaRes, err)
	}

	// macOS OrbStack host
	orbHost := &Host{Provider: "orb"}
	orbRes, err := HostResources(orbHost)
	if err != nil || len(orbRes) != 1 || orbRes[0].Name != "firecracker-host-orb-workstation-firecracker" {
		t.Fatalf("unexpected orb host resources: %+v err=%v", orbRes, err)
	}
}
