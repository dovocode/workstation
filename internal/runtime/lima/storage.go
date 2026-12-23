package lima

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
)

// VDOOptions configures optional LZ4 block compression and deduplication beneath XFS/ext4.
type VDOOptions struct {
	Compression    *string // "lz4" or "none" (false); nil defaults to enabled ("lz4")
	Deduplication  *bool   // nil defaults to true
	LogicalSizeGiB int     // 0 defaults to physical data disk sizeGiB
}

// StorageOptions configures a managed Lima data disk filesystem.
type StorageOptions struct {
	MountPoint  string
	Filesystem  string      // "xfs", "ext4", "btrfs"
	Compression *string     // btrfs only: "zstd", "lzo", "zlib", "none"; nil defaults to "zstd"
	VDO         *VDOOptions // xfs/ext4 only
}

// StorageLayout is the immutable layout identity stored in owner.json and /var/lib/workstation/data-storage.
type StorageLayout struct {
	Filesystem string           `json:"filesystem"`
	MountPoint string           `json:"mountPoint"`
	VDO        *VDOLayoutRecord `json:"vdo"`
}

// VDOLayoutRecord captures the immutable VDO logical capacity.
type VDOLayoutRecord struct {
	LogicalSizeGiB int `json:"logicalSizeGiB"`
}

var mountPointRe = regexp.MustCompile(`^/(?:[a-zA-Z0-9_-]+/)*[a-zA-Z0-9_-]+$`)

// ValidateStorage validates destructive layout choices before any runtime command is generated.
func ValidateStorage(storage *StorageOptions, sizeGiB int) error {
	if storage == nil {
		return nil
	}
	if !mountPointRe.MatchString(storage.MountPoint) {
		return fmt.Errorf("storage mountPoint must be an absolute non-root path without spaces")
	}
	switch storage.Filesystem {
	case "btrfs":
		if storage.VDO != nil {
			return fmt.Errorf("btrfs uses native compression, not VDO")
		}
		comp := "zstd"
		if storage.Compression != nil {
			comp = *storage.Compression
		}
		switch comp {
		case "zstd", "lzo", "zlib", "none", "false", "":
		default:
			return fmt.Errorf("unsupported Btrfs compression %q; LZ4 is a VDO setting", comp)
		}
	case "xfs", "ext4":
		if storage.Compression != nil {
			return fmt.Errorf("XFS/ext4 compression must be configured through VDO")
		}
		if storage.VDO != nil {
			if err := validateVDO(storage.VDO, sizeGiB); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported data filesystem %q", storage.Filesystem)
	}
	return nil
}

func validateVDO(vdo *VDOOptions, sizeGiB int) error {
	if sizeGiB < 8 {
		return fmt.Errorf("VDO data disk must be at least 8 GiB")
	}
	if vdo.Compression != nil {
		switch *vdo.Compression {
		case "lz4", "none", "false", "":
		default:
			return fmt.Errorf("VDO supports LZ4 compression")
		}
	}
	logical := vdo.LogicalSizeGiB
	if logical == 0 {
		logical = sizeGiB
	}
	if logical < 1 || logical > 65536 {
		return fmt.Errorf("invalid VDO logical size %d", logical)
	}
	return nil
}

// Layout returns the immutable layout identity for a storage configuration.
func Layout(storage *StorageOptions, sizeGiB int) *StorageLayout {
	if storage == nil {
		return nil
	}
	var vdoRec *VDOLayoutRecord
	if storage.VDO != nil {
		logical := storage.VDO.LogicalSizeGiB
		if logical == 0 {
			logical = sizeGiB
		}
		vdoRec = &VDOLayoutRecord{LogicalSizeGiB: logical}
	}
	return &StorageLayout{
		Filesystem: storage.Filesystem,
		MountPoint: storage.MountPoint,
		VDO:        vdoRec,
	}
}

// RenderStorage generates the guest-only root Bash script for checking or initializing
// the Lima data block device (/dev/vdb).
func RenderStorage(storage *StorageOptions, sizeGiB int) (string, error) {
	if storage == nil {
		return "", fmt.Errorf("storage options are required")
	}
	if err := ValidateStorage(storage, sizeGiB); err != nil {
		return "", err
	}
	vdoFlag := "no"
	vdoCompression := "enabled"
	vdoDeduplication := "enabled"
	logicalSize := sizeGiB
	if storage.VDO != nil {
		vdoFlag = "yes"
		if storage.VDO.Compression != nil && (*storage.VDO.Compression == "none" || *storage.VDO.Compression == "false" || *storage.VDO.Compression == "") {
			vdoCompression = "disabled"
		}
		if storage.VDO.Deduplication != nil && !*storage.VDO.Deduplication {
			vdoDeduplication = "disabled"
		}
		if storage.VDO.LogicalSizeGiB > 0 {
			logicalSize = storage.VDO.LogicalSizeGiB
		}
	}
	compression := "none"
	if storage.Filesystem == "btrfs" {
		compression = "zstd"
		if storage.Compression != nil {
			switch *storage.Compression {
			case "none", "false", "":
				compression = "none"
			default:
				compression = *storage.Compression
			}
		}
	}
	layoutBytes, err := json.Marshal(Layout(storage, sizeGiB))
	if err != nil {
		return "", err
	}
	expectedBytes := int64(sizeGiB) * 1024 * 1024 * 1024
	header := "set -euo pipefail\n" +
		"filesystem='" + storage.Filesystem + "'\n" +
		"mountpoint='" + storage.MountPoint + "'\n" +
		"vdo='" + vdoFlag + "'\n" +
		"vdo_compression='" + vdoCompression + "'\n" +
		"vdo_deduplication='" + vdoDeduplication + "'\n" +
		"logical_size='" + strconv.Itoa(logicalSize) + "G'\n" +
		"compression='" + compression + "'\n" +
		"expected_bytes='" + strconv.FormatInt(expectedBytes, 10) + "'\n" +
		"layout='" + string(layoutBytes) + "'\n"
	return header + storageScript, nil
}

const storageScript = `
mode=${1:?Expected check or setup}
device=${2:?Expected data disk}
bytes=${3:?Expected data disk size}
vg=ws_data
lv=/dev/ws_data/data
marker=/var/lib/workstation/data-storage
fail() { echo "$*" >&2; exit 1; }
[[ $mode == check || $mode == setup ]] || fail 'Expected check or setup'
[[ $device == /dev/vdb && $bytes == "$expected_bytes" ]] || fail 'Unexpected data disk declaration'
[[ $(id -u) == 0 ]] || fail 'Run guest storage setup as root'
[[ -b $device ]] || fail 'Expected Lima data block device /dev/vdb'
[[ $(blockdev --getsize64 "$device") == "$bytes" ]] || fail 'Data disk size mismatch'
if [[ -e $marker ]]; then
  [[ $(cat "$marker") == "$layout" ]] || fail 'Filesystem/layout changed; explicit migration required'
fi
if [[ $vdo == no ]]; then lv=$device; fi
mount_options=defaults,x-systemd.device-timeout=120
fsck_pass=0
if [[ $filesystem == ext4 ]]; then fsck_pass=2; fi
if [[ $filesystem == btrfs ]]; then mount_options+=",compress=$compression"; fi

mount_entry() {
  printf 'UUID=%s %s %s %s 0 %s' "$(blkid -s UUID -o value "$lv")" "$mountpoint" "$filesystem" "$mount_options" "$fsck_pass"
}

check_storage() {
  [[ -f $marker ]] || fail 'Storage is not initialized'
  [[ $(findmnt -n -M "$mountpoint" -o FSTYPE) == "$filesystem" ]] || fail 'Wrong or missing data filesystem'
  [[ $(findmnt -n -M "$mountpoint" -o UUID) == "$(blkid -s UUID -o value "$lv")" ]] || fail 'Mount uses another device'
  if [[ $vdo == yes ]]; then
    [[ $(lvs --noheadings -o segtype "$vg/data" | xargs) == vdo ]] || fail 'Expected VDO logical volume'
    [[ $(lvs --noheadings -o vdo_compression "$vg/pool" | xargs) == "$vdo_compression" ]] || fail 'VDO compression drift'
    [[ $(lvs --noheadings -o vdo_deduplication "$vg/pool" | xargs) == "$vdo_deduplication" ]] || fail 'VDO deduplication drift'
    [[ $(pvs --noheadings -o pv_name --select "vg_name=$vg" | xargs) == "$device" ]] || fail 'Unexpected VDO backing device'
  fi
  if [[ $filesystem == btrfs ]]; then
    local options
    options=",$(findmnt -n -M "$mountpoint" -o OPTIONS),"
    if [[ $compression == none ]]; then
      [[ $options != *,compress=* && $options != *,compress-force=* ]] || fail 'Btrfs compression still enabled'
    else
      [[ $options == *",compress=$compression,"* || $options == *",compress=$compression:"* ]] || fail 'Btrfs compression drift'
    fi
  fi
  grep -Fqx "$(mount_entry)" /etc/fstab || fail 'Persistent mount is missing or changed'
}
if [[ $mode == check ]]; then check_storage; exit; fi

case $filesystem in
  xfs) packages=(xfsprogs) ;;
  ext4) packages=(e2fsprogs) ;;
  btrfs) packages=(btrfs-progs) ;;
esac
if [[ $vdo == yes ]]; then packages+=(vdo lvm2 thin-provisioning-tools); fi
missing=false
for package in "${packages[@]}"; do
  if [[ $(dpkg-query -W -f='${db:Status-Status}' "$package" 2>/dev/null) != installed ]]; then missing=true; fi
done
if $missing; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update
  apt-get install -y "${packages[@]}"
fi
if [[ $vdo == yes ]]; then
  if ! modprobe dm_vdo; then
    apt-get update
    apt-get install -y "linux-modules-extra-$(uname -r)"
    modprobe dm_vdo
  fi
  [[ $(getconf PAGESIZE) == 4096 ]] || fail 'VDO requires a 4 KiB page kernel'
fi
modprobe "$filesystem"

if [[ ! -e $marker ]]; then
  [[ -z $(wipefs --noheadings --output TYPE "$device") ]] || fail 'Refusing to format a disk with existing signatures'
  [[ $(lsblk -nr -o TYPE "$device") == disk ]] || fail 'Data disk already has partitions or holders'
  if [[ $vdo == yes ]] && vgs "$vg" >/dev/null 2>&1; then fail 'Refusing to adopt an existing volume group'; fi
  if findmnt -rn -M "$mountpoint" >/dev/null; then fail 'Mountpoint already in use'; fi
  if [[ -d $mountpoint && -n $(find "$mountpoint" -mindepth 1 -maxdepth 1 -print -quit) ]]; then fail 'Mountpoint is not empty'; fi
  install -d -m 700 /var/lib/workstation
  printf '%s\n' "$layout" > "$marker"
fi
# Resume partially completed initialization without destroying existing storage.
if [[ $vdo == yes ]]; then
  if ! pvs "$device" >/dev/null 2>&1; then
    [[ -z $(wipefs --noheadings --output TYPE "$device") ]] || fail 'Unexpected data disk signature'
    pvcreate "$device"
  fi
  existing_vg=$(pvs --noheadings -o vg_name "$device" | xargs)
  [[ -z $existing_vg || $existing_vg == "$vg" ]] || fail 'Data disk belongs to another volume group'
  if ! vgs "$vg" >/dev/null 2>&1; then vgcreate "$vg" "$device"; fi
  [[ $(pvs --noheadings -o pv_name --select "vg_name=$vg" | xargs) == "$device" ]] || fail 'Unexpected physical volumes'
  compression_flag=y; deduplication_flag=y
  if [[ $vdo_compression == disabled ]]; then compression_flag=n; fi
  if [[ $vdo_deduplication == disabled ]]; then deduplication_flag=n; fi
  if ! lvs "$vg/data" >/dev/null 2>&1; then
    lvcreate --type vdo --name data --vdopool pool -l 100%FREE -V "$logical_size" --compression "$compression_flag" --deduplication "$deduplication_flag" "$vg"
  fi
  [[ $(lvs --noheadings -o segtype "$vg/data" | xargs) == vdo ]] || fail 'Expected VDO logical volume'
  vgchange -ay "$vg"
  if [[ $(lvs --noheadings -o vdo_compression "$vg/pool" | xargs) != "$vdo_compression" || $(lvs --noheadings -o vdo_deduplication "$vg/pool" | xargs) != "$vdo_deduplication" ]]; then
    lvchange --compression "$compression_flag" --deduplication "$deduplication_flag" "$vg/pool"
  fi
fi
existing_fs=$(blkid -s TYPE -o value "$lv" || test "$?" = 2)
if [[ -z $existing_fs ]]; then
  case $filesystem in
    xfs) mkfs.xfs -K "$lv" ;;
    ext4) mkfs.ext4 -E nodiscard "$lv" ;;
    btrfs) mkfs.btrfs -K "$lv" ;;
  esac
elif [[ $existing_fs != "$filesystem" ]]; then fail 'Refusing filesystem conversion'; fi
entry=$(mount_entry)
# Only a matching UUID, target and filesystem may have its mount options updated.
if ! grep -Fqx "$entry" /etc/fstab; then
  uuid=$(blkid -s UUID -o value "$lv")
  if awk -v target="$mountpoint" -v source="UUID=$uuid" -v fs="$filesystem" '$1 !~ /^#/ && $2 == target && ($1 != source || $3 != fs) { conflict=1 } END { exit !conflict }' /etc/fstab; then fail 'Conflicting fstab entry'; fi
  temporary=$(mktemp /etc/fstab.workstation.XXXXXX)
  awk -v target="$mountpoint" '$1 ~ /^#/ || $2 != target' /etc/fstab > "$temporary"
  printf '%s\n' "$entry" >> "$temporary"
  chmod --reference=/etc/fstab "$temporary"
  chown --reference=/etc/fstab "$temporary"
  mv "$temporary" /etc/fstab
fi
mkdir -p "$mountpoint"
systemctl daemon-reload
if ! findmnt -rn -M "$mountpoint" >/dev/null; then
  mount "$mountpoint"
elif [[ $(findmnt -n -M "$mountpoint" -o UUID) != "$(blkid -s UUID -o value "$lv")" ]]; then
  fail 'Mountpoint uses another device'
elif [[ $filesystem == btrfs ]]; then
  mount -o "remount,compress=$compression" "$mountpoint"
fi
check_storage
if [[ -n ${SUDO_USER:-} && $SUDO_USER != root ]]; then chown "$SUDO_USER:$(id -gn "$SUDO_USER")" "$mountpoint"; fi
`
