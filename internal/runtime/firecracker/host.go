package firecracker

import (
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

const hostPrerequisites = `for tool in bash curl sha256sum tar ip iptables sysctl systemctl flock ssh scp ssh-keygen debugfs python3; do command -v "$tool" >/dev/null || exit 1; done; test -c /dev/kvm && test -d /run/systemd/system`

func hostName(host *Host) string {
	if host != nil && host.Name != "" {
		return host.Name
	}
	return "workstation-firecracker"
}

func runningCheck(host *Host) (string, error) {
	name := hostName(host)
	qName, err := ShellQuote(name)
	if err != nil {
		return "", err
	}
	listCmd := "orb list --running --quiet"
	if host.Provider == "lima" {
		listCmd = `limactl list --format '{{if eq .Status "Running"}}{{.Name}}{{end}}'`
	}
	return fmt.Sprintf("names=$(%s)\nfound=false\nwhile IFS= read -r item; do if [ \"$item\" = %s ]; then found=true; fi; done <<< \"$names\"\n$found || { echo 'Firecracker Linux host is stopped or absent; run workstation build first.' >&2; exit 1; }", listCmd, qName), nil
}

// HostCommand wraps a Firecracker lifecycle script for execution on either the native Linux host
// (via sudo) or a macOS Linux host VM (via limactl shell or orb).
func HostCommand(host *Host, script, operation string) (ir.CommandSpec, error) {
	args := []string{"bash", "-c", script, "workstation-firecracker", operation}
	if host == nil {
		return ir.CommandSpec{
			Command: "sudo",
			Args:    append([]string{"--"}, args...),
		}, nil
	}
	name := hostName(host)
	var invocation []string
	if host.Provider == "orb" {
		invocation = append([]string{"orb", "-m", name, "-u", "root", "--"}, args...)
	} else {
		invocation = append([]string{"limactl", "shell", name, "sudo", "--"}, args...)
	}
	quoted := make([]string, len(invocation))
	for i, part := range invocation {
		q, err := ShellQuote(part)
		if err != nil {
			return ir.CommandSpec{}, err
		}
		quoted[i] = q
	}
	rc, err := runningCheck(host)
	if err != nil {
		return ir.CommandSpec{}, err
	}
	return ir.CommandSpec{
		Command: "bash",
		Args: []string{
			"-c",
			fmt.Sprintf("set -euo pipefail\n%s\nexec %s \"$@\"", rc, strings.Join(quoted, " ")),
			"workstation-firecracker-host",
		},
	}, nil
}

// HostResources returns the prerequisite provision resource(s) ensuring Linux KVM/systemd
// tooling (or the dedicated macOS Lima/OrbStack Linux host VM) is ready before VM creation.
func HostResources(host *Host) ([]ir.Resource, error) {
	if host == nil {
		repairScript := fmt.Sprintf(`set -euo pipefail
[ -c /dev/kvm ] && [ -d /run/systemd/system ] || { echo 'Firecracker requires Linux with KVM and systemd.' >&2; exit 1; }
if command -v apt-get >/dev/null; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update
  apt-get install -y curl ca-certificates iproute2 iptables openssh-client e2fsprogs python3 util-linux
elif command -v dnf >/dev/null; then
  dnf install -y curl ca-certificates iproute iptables openssh-clients e2fsprogs python3 util-linux
elif command -v pacman >/dev/null; then
  pacman -S --needed --noconfirm curl ca-certificates iproute2 iptables openssh e2fsprogs python util-linux
else echo 'Install curl, iproute2, iptables, OpenSSH, e2fsprogs, Python 3 and util-linux using your package manager.' >&2; exit 1; fi
%s`, hostPrerequisites)
		return []ir.Resource{{
			Kind: ir.KindProvision,
			Name: "firecracker-host-native",
			Operation: &ir.ProvisionOperation{
				Type: "check",
				Check: &ir.CommandSpec{
					Command: "bash",
					Args:    []string{"-c", hostPrerequisites},
				},
				Repair: []ir.CommandSpec{{
					Command: "sudo",
					Args:    []string{"--", "bash", "-c", repairScript},
				}},
			},
		}}, nil
	}

	name := hostName(host)
	qName, err := ShellQuote(name)
	if err != nil {
		return nil, err
	}
	checkExec, err := HostCommand(host, hostPrerequisites, "check")
	if err != nil {
		return nil, err
	}
	checkParts := make([]string, 0, 1+len(checkExec.Args))
	qCmd, err := ShellQuote(checkExec.Command)
	if err != nil {
		return nil, err
	}
	checkParts = append(checkParts, qCmd)
	for _, a := range checkExec.Args {
		qa, err := ShellQuote(a)
		if err != nil {
			return nil, err
		}
		checkParts = append(checkParts, qa)
	}

	var createScript string
	if host.Provider == "lima" {
		createScript = fmt.Sprintf(`names=$(limactl list --format '{{.Name}}')
found=false
while IFS= read -r item; do if [ "$item" = %s ]; then found=true; fi; done <<< "$names"
if ! $found; then limactl create --tty=false --name=%s --vm-type=vz --set '.nestedVirtualization = true | .mounts = [] | .containerd.user = false | .containerd.system = false' template:ubuntu; fi
limactl start --tty=false %s`, qName, qName, qName)
	} else {
		createScript = fmt.Sprintf(`names=$(orb list --quiet)
found=false
while IFS= read -r item; do if [ "$item" = %s ]; then found=true; fi; done <<< "$names"
if ! $found; then orb create --isolated ubuntu:24.04 %s; fi
orb start %s`, qName, qName, qName)
	}

	setupScript := fmt.Sprintf(`set -euo pipefail
if [ ! -c /dev/kvm ]; then echo 'This %s machine does not expose KVM. Firecracker needs nested virtualization; use Lima vz on supported M3+ / macOS 15+ hardware if OrbStack cannot expose it.' >&2; exit 1; fi
if ! (%s); then export DEBIAN_FRONTEND=noninteractive; apt-get update; apt-get install -y curl ca-certificates iproute2 iptables openssh-client e2fsprogs python3 util-linux; fi
%s`, host.Provider, hostPrerequisites, hostPrerequisites)
	setupCmd, err := HostCommand(host, setupScript, "setup")
	if err != nil {
		return nil, err
	}

	return []ir.Resource{{
		Kind: ir.KindProvision,
		Name: fmt.Sprintf("firecracker-host-%s-%s", host.Provider, name),
		Operation: &ir.ProvisionOperation{
			Type: "check",
			Check: &ir.CommandSpec{
				Command: "bash",
				Args:    []string{"-c", "set -euo pipefail\n" + strings.Join(checkParts, " ")},
			},
			Repair: []ir.CommandSpec{
				{
					Command: "bash",
					Args:    []string{"-c", "set -euo pipefail\n" + createScript},
				},
				setupCmd,
			},
		},
	}}, nil
}
