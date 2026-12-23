package resources

import "github.com/dovocode/workstation/internal/ir"

// PackageCapabilities describes supported Workstation behavior for a package manager.
type PackageCapabilities struct {
	Commands  []string
	Pins      string // "exact", "available-version", "commit", "none"
	Bootstrap bool
	Recovery  string
}

// PackageCapabilityMap describes every concrete package backend.
var PackageCapabilityMap = map[ir.PackageManager]PackageCapabilities{
	ir.ManagerMise: {
		Commands:  []string{"mise"},
		Pins:      "exact",
		Bootstrap: true,
		Recovery:  "Rollback supports existing exactly pinned mise updates when the old version remains installed or downloadable.",
	},
	ir.ManagerBrew: {
		Commands:  []string{"brew"},
		Pins:      "available-version",
		Bootstrap: true,
		Recovery:  "Locked version must match available tap metadata; arbitrary downgrade is not supported.",
	},
	ir.ManagerBrewCask: {
		Commands:  []string{"brew"},
		Pins:      "available-version",
		Bootstrap: true,
		Recovery:  "Version availability and cask artifacts constrain recovery; automatic rollback is not implemented.",
	},
	ir.ManagerApt: {
		Commands:  []string{"apt-get", "apt-cache", "dpkg-query", "sudo"},
		Pins:      "exact",
		Bootstrap: false,
		Recovery:  "Exact versions must still exist in configured repositories; automatic rollback is not implemented.",
	},
	ir.ManagerDnf: {
		Commands:  []string{"dnf", "rpm", "sudo"},
		Pins:      "exact",
		Bootstrap: false,
		Recovery:  "Backend supports downgrade to available RPM versions; automatic snapshot rollback is not implemented.",
	},
	ir.ManagerYum: {
		Commands:  []string{"yum", "rpm", "sudo"},
		Pins:      "exact",
		Bootstrap: false,
		Recovery:  "Backend supports downgrade to available RPM versions; automatic snapshot rollback is not implemented.",
	},
	ir.ManagerPacman: {
		Commands:  []string{"pacman", "sudo"},
		Pins:      "available-version",
		Bootstrap: false,
		Recovery:  "Repository version must match the lock; historical package archive rollback is not implemented.",
	},
	ir.ManagerFlatpak: {
		Commands:  []string{"flatpak"},
		Pins:      "commit",
		Bootstrap: false,
		Recovery:  "Locked commit must remain available from the selected remote; automatic rollback is not implemented.",
	},
	ir.ManagerMas: {
		Commands:  []string{"mas"},
		Pins:      "none",
		Bootstrap: false,
		Recovery:  "Follows available App Store updates; requires account access and acquired apps.",
	},
}
