package firecracker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Artifact describes a pinned HTTPS downloadable binary or .tar.gz archive member.
type Artifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Member string `json:"member,omitempty"`
}

// Host selects the macOS Linux host VM provider (`lima` or `orb`).
type Host struct {
	Provider string `json:"provider"`
	Name     string `json:"name,omitempty"`
}

// Guest configures the Workstation binary and config reconciled inside the Firecracker guest.
type Guest struct {
	Workstation Artifact `json:"workstation"`
	Config      string   `json:"config"`
}

// VMOptions holds the validated declaration for one persistent Firecracker microVM.
type VMOptions struct {
	Architecture string   `json:"architecture"`
	Kernel       Artifact `json:"kernel"`
	Rootfs       Artifact `json:"rootfs"`
	Binary       Artifact `json:"binary"`
	Guest        Guest    `json:"guest"`
	CPUs         int      `json:"cpus,omitempty"`
	MemoryMiB    int      `json:"memoryMiB,omitempty"`
	Subnet       string   `json:"subnet"`
	DNS          string   `json:"dns,omitempty"`
	MacOS        *Host    `json:"macos,omitempty"`
}

var (
	sha256Re     = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	memberRe     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./+-]*$`)
	ipv4OctetRe  = regexp.MustCompile(`^(0|[1-9][0-9]{0,2})$`)
)

// ShellQuote quotes one POSIX shell argument safely, including embedded single quotes.
func ShellQuote(value string) (string, error) {
	if strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("NUL is not allowed in Firecracker arguments")
	}
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'", nil
}

// ValidateArtifact validates HTTPS-only URL, SHA-256 digest, and optional tar member path.
func ValidateArtifact(a Artifact) error {
	u, err := url.Parse(a.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || !sha256Re.MatchString(a.SHA256) {
		return fmt.Errorf("Firecracker artifacts require HTTPS and a SHA-256 digest")
	}
	if a.Member != "" && !memberRe.MatchString(a.Member) {
		return fmt.Errorf("invalid artifact archive member %q", a.Member)
	}
	return nil
}

// ParseIPv4 parses a canonical dotted IPv4 address, rejecting leading zeros and out-of-range octets.
func ParseIPv4(value string) ([4]int, error) {
	var octets [4]int
	parts := strings.Split(value, ".")
	if len(parts) != 4 {
		return octets, fmt.Errorf("invalid Firecracker IPv4 address %q", value)
	}
	for i, part := range parts {
		if !ipv4OctetRe.MatchString(part) {
			return octets, fmt.Errorf("invalid Firecracker IPv4 address %q", value)
		}
		n, err := strconv.Atoi(part)
		if err != nil || n > 255 {
			return octets, fmt.Errorf("invalid Firecracker IPv4 address %q", value)
		}
		octets[i] = n
	}
	return octets, nil
}

// GuestConfigFilename selects guest.ts for legacy TypeScript guest configs and guest.ws otherwise.
func GuestConfigFilename(config string) string {
	trimmed := strings.TrimSpace(config)
	if strings.Contains(trimmed, "export default") || strings.HasPrefix(trimmed, "import ") {
		return "guest.ts"
	}
	return "guest.ws"
}

func renderArtifactCall(name string, a Artifact) (string, error) {
	qName, err := ShellQuote(name)
	if err != nil {
		return "", err
	}
	qURL, err := ShellQuote(a.URL)
	if err != nil {
		return "", err
	}
	qDigest, err := ShellQuote(strings.ToLower(a.SHA256))
	if err != nil {
		return "", err
	}
	qMember, err := ShellQuote(a.Member)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("download %s %s %s %s", qName, qURL, qDigest, qMember), nil
}

// RenderMicrovm renders the self-contained Linux Bash lifecycle script for a Firecracker VM,
// transported identically for native Linux, Lima, and OrbStack hosts.
func RenderMicrovm(name, owner string, opts VMOptions) (string, error) {
	if len(owner) < 11 {
		return "", fmt.Errorf("owner digest too short")
	}
	subnetParts := strings.Split(opts.Subnet, "/")
	octets, err := ParseIPv4(subnetParts[0])
	if err != nil {
		return "", err
	}
	hostIP := fmt.Sprintf("%d.%d.%d.%d", octets[0], octets[1], octets[2], octets[3]+1)
	guestIP := fmt.Sprintf("%d.%d.%d.%d", octets[0], octets[1], octets[2], octets[3]+2)
	tap := "wfc" + owner[:11]
	dir := "/var/lib/workstation-firecracker/" + name
	unit := "workstation-firecracker-" + name + ".service"
	network := RenderNetwork(tap, owner, hostIP, guestIP)

	cpus := opts.CPUs
	if cpus == 0 {
		cpus = 2
	}
	memMiB := opts.MemoryMiB
	if memMiB == 0 {
		memMiB = 1024
	}
	dns := opts.DNS
	if dns == "" {
		dns = "1.1.1.1"
	}

	mac := fmt.Sprintf("02:%s:%s:%s:%s:%s", owner[0:2], owner[2:4], owner[4:6], owner[6:8], owner[8:10])
	vmConfigObj := map[string]any{
		"boot-source": map[string]any{
			"kernel_image_path": dir + "/kernel",
			"boot_args":         fmt.Sprintf("console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw ip=%s::%s:255.255.255.252:%s:eth0:off", guestIP, hostIP, name),
		},
		"drives": []map[string]any{{
			"drive_id":       "rootfs",
			"path_on_host":   dir + "/rootfs.ext4",
			"is_root_device": true,
			"is_read_only":   false,
		}},
		"machine-config": map[string]any{
			"vcpu_count":   cpus,
			"mem_size_mib": memMiB,
		},
		"network-interfaces": []map[string]any{{
			"iface_id":      "eth0",
			"guest_mac":     mac,
			"host_dev_name": tap,
		}},
	}
	vmConfigJSON, err := json.Marshal(vmConfigObj)
	if err != nil {
		return "", err
	}

	service := fmt.Sprintf("[Unit]\nDescription=Workstation Firecracker %s\nAfter=network-online.target\nWants=network-online.target\n[Service]\nType=simple\nExecStartPre=%s/network up\nExecStart=%s/firecracker --no-api --config-file %s/vm.json\nExecStopPost=%s/network down\nRestart=no\nTimeoutStopSec=30\nKillMode=control-group\n[Install]\nWantedBy=multi-user.target\n", name, dir, dir, dir, dir)

	optsJSON, err := json.Marshal(opts)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write(optsJSON)
	h.Write([]byte(network))
	h.Write([]byte(service))
	h.Write([]byte("v1"))
	desired := hex.EncodeToString(h.Sum(nil))

	qDir, err := ShellQuote(dir)
	if err != nil {
		return "", err
	}
	qUnit, err := ShellQuote(unit)
	if err != nil {
		return "", err
	}
	qOwner, err := ShellQuote(owner)
	if err != nil {
		return "", err
	}
	qDesired, err := ShellQuote(desired)
	if err != nil {
		return "", err
	}
	qService, err := ShellQuote(service)
	if err != nil {
		return "", err
	}
	qGuest, err := ShellQuote(guestIP)
	if err != nil {
		return "", err
	}
	qArch, err := ShellQuote(opts.Architecture)
	if err != nil {
		return "", err
	}
	qRootfsSHA, err := ShellQuote(strings.ToLower(opts.Rootfs.SHA256))
	if err != nil {
		return "", err
	}
	qGuestConfig, err := ShellQuote(opts.Guest.Config)
	if err != nil {
		return "", err
	}
	qResolvCmd, err := ShellQuote(fmt.Sprintf("printf 'nameserver %%s\\n' '%s' > /etc/resolv.conf", dns))
	if err != nil {
		return "", err
	}
	qSubnet, err := ShellQuote(opts.Subnet)
	if err != nil {
		return "", err
	}
	qDNS, err := ShellQuote(dns)
	if err != nil {
		return "", err
	}
	qNetwork, err := ShellQuote(network)
	if err != nil {
		return "", err
	}
	qVMConfig, err := ShellQuote(string(vmConfigJSON))
	if err != nil {
		return "", err
	}

	dlWorkstation, err := renderArtifactCall("workstation", opts.Guest.Workstation)
	if err != nil {
		return "", err
	}
	dlKernel, err := renderArtifactCall("kernel", opts.Kernel)
	if err != nil {
		return "", err
	}
	dlFirecracker, err := renderArtifactCall("firecracker", opts.Binary)
	if err != nil {
		return "", err
	}
	dlRootfs, err := renderArtifactCall("base.ext4", opts.Rootfs)
	if err != nil {
		return "", err
	}

	guestConfigFile := GuestConfigFilename(opts.Guest.Config)

	script := fmt.Sprintf(`set -euo pipefail
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
umask 077
dir=%s
unit=%s
owner=%s
desired=%s
unit_content=%s
guest=%s
operation=$1
shift
fail() { echo "$*" >&2; exit 1; }
owned() { [ -f "$dir/owner" ] && [ "$(cat "$dir/owner")" = "$owner" ]; }
ssh_guest() { ssh -F /dev/null -i "$dir/id_ed25519" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=3 -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$dir/known_hosts" "root@$guest" "$@"; }
healthy() {
  owned && [ -f "$dir/rootfs.ext4" ] && [ -f "$dir/applied" ] && [ "$(cat "$dir/applied")" = "$desired" ] &&
  systemctl is-active --quiet "$unit" && systemctl is-enabled --quiet "$unit" &&
  cmp -s "$dir/unit" "/etc/systemd/system/$unit" && sha256sum --check --status "$dir/managed.sha256" && "$dir/network" check
}
case "$operation" in
  check|status) healthy; exit $? ;;
  up|stop|destroy|provision|exec) ;;
  *) fail "Unknown Firecracker operation: $operation" ;;
esac
if [ "$operation" != exec ] && [ "$#" -ne 0 ]; then fail 'This lifecycle task does not accept extra arguments'; fi
[ "$(uname -s)" = Linux ] || fail 'Firecracker requires Linux'
[ "$(uname -m)" = %s ] || fail 'Firecracker image architecture does not match the Linux host'
[ "$(id -u)" = 0 ] || fail 'Firecracker management requires root'
[ -d /run/systemd/system ] || fail 'Firecracker management requires systemd'
install -d -m 0700 /var/lib/workstation-firecracker
exec 9>/var/lib/workstation-firecracker/lock
flock -x 9
if [ -e "$dir" ]; then owned || fail 'Refusing an unowned Firecracker VM directory';
elif [ "$operation" = up ]; then
  [ ! -e "/etc/systemd/system/$unit" ] || fail 'Refusing an existing unowned service'
  install -d -m 0700 "$dir"
  printf '%%s' "$owner" > "$dir/owner"
else fail 'VM is absent; run build or the up task first'; fi
if [ -e "/etc/systemd/system/$unit" ]; then
  if ! cmp -s "$dir/unit" "/etc/systemd/system/$unit" && ! cmp -s <(printf '%%s' "$unit_content") "/etc/systemd/system/$unit"; then fail 'Managed unit was edited externally'; fi
fi
case "$operation" in
  stop|destroy)
    if [ -e "/etc/systemd/system/$unit" ]; then systemctl disable --now "$unit"; fi
    if [ -x "$dir/network" ]; then "$dir/network" down; fi
    if [ "$operation" = destroy ]; then
      rm -f -- "/etc/systemd/system/$unit"
      systemctl daemon-reload
      rm -rf -- "$dir"
    fi
    exit ;;
  exec)
    [ "$#" -gt 0 ] || fail 'Pass a guest command after --'
    # POSIX shell quoting, independent of the guest login shell's printf implementation.
    remote=$(python3 -c 'import shlex,sys; print(shlex.join(sys.argv[1:]))' "$@")
    ssh_guest "$remote"
    exit ;;
esac
[ -c /dev/kvm ] || fail 'KVM is unavailable; the macOS provider must support nested virtualization'
for tool in curl sha256sum tar ip iptables sysctl systemctl flock ssh scp ssh-keygen debugfs python3; do command -v "$tool" >/dev/null || fail "Missing Linux prerequisite: $tool"; done
python3 -c 'import os,fcntl; fd=os.open("/dev/kvm", os.O_RDWR); assert fcntl.ioctl(fd, 0xAE00, 0) == 12, "Unsupported KVM API"; os.close(fd)'
# Persist the original disk identity; upgrades never replace a writable guest disk.
if [ -f "$dir/rootfs.sha256" ]; then
  [ "$(cat "$dir/rootfs.sha256")" = %s ] || fail 'Rootfs pin changed. Back up the VM and explicitly destroy it before recreating.'
fi
download() {
  local name=$1 url=$2 digest=$3 member=$4
  local target="$dir/$name" temporary="$dir/download.tmp"
  if [ -f "$target" ] && [ -f "$target.source" ] && [ "$(cat "$target.source")" = "$digest:$member" ] && sha256sum --check --status "$target.sha256"; then return; fi
  curl --fail --location --proto '=https' --proto-redir '=https' --silent --show-error "$url" -o "$temporary"
  printf '%%s  %%s\n' "$digest" "$temporary" | sha256sum --check --status || fail "Checksum mismatch: $name"
  if [ -n "$member" ]; then tar -xzOf "$temporary" -- "$member" > "$target.new"; else mv "$temporary" "$target.new"; fi
  mv "$target.new" "$target"
  sha256sum "$target" > "$target.sha256"
  printf '%%s' "$digest:$member" > "$target.source"
  rm -f "$temporary"
}
wait_guest() {
  local deadline=$((SECONDS + 120))
  until ssh_guest true 2>"$dir/ssh-error"; do
    systemctl is-active --quiet "$unit" || fail "VM exited; inspect journalctl -u $unit"
    [ "$SECONDS" -lt "$deadline" ] || { cat "$dir/ssh-error" >&2; fail 'Timed out waiting for guest SSH (120 seconds)'; }
    sleep 1
  done
}
provision_guest() {
  %s
  printf '%%s' %s > "$dir/%s"
  chmod 0755 "$dir/workstation"
  scp -F /dev/null -i "$dir/id_ed25519" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$dir/known_hosts" "$dir/workstation" "$dir/%s" "root@$guest:/root/"
  ssh_guest %s
  ssh_guest 'install -m 0755 /root/workstation /usr/local/bin/workstation && workstation build --config /root/%s'
}
if [ "$operation" = provision ]; then wait_guest; provision_guest; exit; fi
if healthy; then exit; fi
if [ -e "/etc/systemd/system/$unit" ]; then systemctl stop "$unit"; fi
if [ -x "$dir/network" ]; then "$dir/network" down; fi
# Reserve the requested /30 across all managed machines, including stopped VMs.
for other in /var/lib/workstation-firecracker/*/subnet; do
  [ -f "$other" ] || continue
  if [ "$other" != "$dir/subnet" ] && [ "$(cat "$other")" = %s ]; then fail 'Firecracker subnet is already reserved by another VM'; fi
done
routes=$(ip -j -4 route show table all)
python3 -c 'import ipaddress,json,sys; subnet=ipaddress.ip_network(sys.argv[1]); routes=json.loads(sys.argv[2]); conflicts=[r for r in routes if r.get("dst", "default") != "default" and subnet.overlaps(ipaddress.ip_network(r["dst"], strict=False))]; sys.exit("Requested subnet overlaps a host route; choose an unused /30" if conflicts else 0)' %s "$routes"
printf '%%s' %s > "$dir/subnet"
%s
%s
chmod 0755 "$dir/firecracker"
if [ ! -f "$dir/rootfs.ext4" ]; then
  %s
  cp --sparse=always "$dir/base.ext4" "$dir/rootfs.new"
  rm -f "$dir/id_ed25519" "$dir/id_ed25519.pub" "$dir/host_ed25519" "$dir/host_ed25519.pub"
  ssh-keygen -q -t ed25519 -N '' -f "$dir/id_ed25519"
  ssh-keygen -q -t ed25519 -N '' -f "$dir/host_ed25519"
  debugfs -w -R 'mkdir /root/.ssh' "$dir/rootfs.new"
  # debugfs can exit zero on errors; read back each write and compare it.
  disk_write() {
    local source=$1 target=$2 mode=$3
    debugfs -w -R "rm $target" "$dir/rootfs.new" 2>/dev/null
    debugfs -w -R "write $source $target" "$dir/rootfs.new"
    debugfs -w -R "set_inode_field $target mode $mode" "$dir/rootfs.new"
    debugfs -R "cat $target" "$dir/rootfs.new" > "$dir/disk-check"
    cmp -s "$source" "$dir/disk-check" || fail "Cannot prepare rootfs: $target"
  }
  disk_write "$dir/id_ed25519.pub" /root/.ssh/authorized_keys 0100600
  disk_write "$dir/host_ed25519" /etc/ssh/ssh_host_ed25519_key 0100600
  disk_write "$dir/host_ed25519.pub" /etc/ssh/ssh_host_ed25519_key.pub 0100644
  printf 'nameserver %%s\n' %s > "$dir/resolv.conf"
  disk_write "$dir/resolv.conf" /etc/resolv.conf 0100644
  printf '%%s' %s > "$dir/rootfs.sha256"
  mv "$dir/rootfs.new" "$dir/rootfs.ext4"
fi
printf '%%s ' "$guest" > "$dir/known_hosts"
cat "$dir/host_ed25519.pub" >> "$dir/known_hosts"
printf '%%s' %s > "$dir/network"
chmod 0700 "$dir/network"
printf '%%s' %s > "$dir/vm.json"
printf '%%s' "$unit_content" > "$dir/unit.new"
sha256sum "$dir/network" "$dir/vm.json" "$dir/kernel" "$dir/firecracker" > "$dir/managed.sha256"
install -m 0644 "$dir/unit.new" "/etc/systemd/system/$unit"
mv "$dir/unit.new" "$dir/unit"
systemctl daemon-reload
systemctl enable --now "$unit"
wait_guest
provision_guest
printf '%%s' "$desired" > "$dir/applied.new"
mv "$dir/applied.new" "$dir/applied"
healthy
`,
		qDir, qUnit, qOwner, qDesired, qService, qGuest,
		qArch,
		qRootfsSHA,
		dlWorkstation, qGuestConfig, guestConfigFile, guestConfigFile, qResolvCmd, guestConfigFile,
		qSubnet, qSubnet, qSubnet,
		dlKernel, dlFirecracker,
		dlRootfs,
		qDNS, qRootfsSHA,
		qNetwork, qVMConfig,
	)

	return script, nil
}
