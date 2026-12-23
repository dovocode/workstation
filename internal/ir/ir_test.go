package ir

import (
	"strings"
	"testing"
)

func TestResourceIDMatchesTSContract(t *testing.T) {
	cases := []struct {
		name string
		res  Resource
		want string
	}{
		{
			name: "mise package",
			res:  Resource{Kind: KindPackage, Manager: ManagerMise, Name: "node"},
			want: "package:mise:node",
		},
		{
			name: "flatpak package defaults",
			res:  Resource{Kind: KindPackage, Manager: ManagerFlatpak, Name: "org.mozilla.firefox"},
			want: "package:flatpak:user:org.mozilla.firefox:stable",
		},
		{
			name: "flatpak package explicit",
			res: Resource{
				Kind: KindPackage, Manager: ManagerFlatpak, Name: "org.mozilla.firefox",
				Flatpak: &FlatpakOptions{Scope: "system", Branch: "beta"},
			},
			want: "package:flatpak:system:org.mozilla.firefox:beta",
		},
		{
			name: "copy-file provision uses file target ID",
			res: Resource{
				Kind: KindProvision, Name: "seed-cfg",
				Operation: &ProvisionOperation{Type: "copy-file", Target: "/tmp/app.conf"},
			},
			want: "file:/tmp/app.conf",
		},
		{
			name: "non-copy provision uses provision name ID",
			res: Resource{
				Kind: KindProvision, Name: "vendor-tap",
				Operation: &ProvisionOperation{Type: "brew-tap", Tap: "org/tap"},
			},
			want: "provision:vendor-tap",
		},
		{
			name: "launch agent",
			res:  Resource{Kind: KindLaunchAgent, Label: "dev.example.worker"},
			want: "launch-agent:dev.example.worker",
		},
		{
			name: "systemd service",
			res:  Resource{Kind: KindSystemdService, Scope: SystemdUser, Name: "example.service"},
			want: "systemd-service:user:example.service",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResourceID(tc.res); got != tc.want {
				t.Fatalf("ResourceID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFingerprintExcludesPackageOwnershipAndIsCanonical(t *testing.T) {
	adopt := Resource{Kind: KindPackage, Manager: ManagerMise, Name: "node", Version: "lts", Ownership: OwnershipAdopt}
	own := Resource{Kind: KindPackage, Manager: ManagerMise, Name: "node", Version: "lts", Ownership: OwnershipOwn}
	fpAdopt, err := Fingerprint(adopt)
	if err != nil {
		t.Fatal(err)
	}
	fpOwn, err := Fingerprint(own)
	if err != nil {
		t.Fatal(err)
	}
	if fpAdopt != fpOwn {
		t.Fatalf("ownership changed fingerprint: adopt=%s own=%s", fpAdopt, fpOwn)
	}

	changed := Resource{Kind: KindPackage, Manager: ManagerMise, Name: "node", Version: "26.8.1", Ownership: OwnershipOwn}
	fpChanged, err := Fingerprint(changed)
	if err != nil {
		t.Fatal(err)
	}
	if fpChanged == fpOwn {
		t.Fatal("version change did not change fingerprint")
	}
}

func TestRenderShellParity(t *testing.T) {
	stmts := []ShellStatement{
		{Kind: ShellStmtZshSetopt, Options: []string{"HIST_IGNORE_DUPS"}},
		{Kind: ShellStmtExport, Name: "EDITOR", Value: &ShellValue{Kind: ShellValLiteral, Literal: "vi"}},
		{Kind: ShellStmtAlias, Name: "ll", CommandStr: "ls -lah"},
		{
			Kind: ShellStmtIf,
			Condition: &ShellCondition{
				Kind:    ShellCondCommandExists,
				Command: "mise",
			},
			Statements: []ShellStatement{
				{
					Kind: ShellStmtEval,
					Command: &ShellCommand{
						Command: "mise",
						Args: []ShellValue{
							{Kind: ShellValLiteral, Literal: "activate"},
							{Kind: ShellValLiteral, Literal: "zsh"},
						},
					},
				},
			},
		},
	}
	out, err := RenderShell(stmts, ShellZsh)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"setopt HIST_IGNORE_DUPS",
		"export EDITOR='vi'",
		"alias ll='ls -lah'",
		"if command -v 'mise' >/dev/null 2>&1; then",
		`  eval "$('mise' 'activate' 'zsh')"`,
		"fi",
		"",
	}, "\n")
	if out != want {
		t.Fatalf("RenderShell mismatch:\ngot:\n%s\nwant:\n%s", out, want)
	}

	if _, err := RenderShell([]ShellStatement{{Kind: ShellStmtZshSetopt, Options: []string{"SHARE_HISTORY"}}}, ShellBash); err == nil {
		t.Fatal("expected setopt in bash to fail")
	}
	if _, err := RenderShell([]ShellStatement{{Kind: ShellStmtKeepPathFirst, Values: []ShellValue{{Kind: ShellValHome, Path: ".local/bin"}}}}, ShellSh); err == nil {
		t.Fatal("expected keep-path-first in sh to fail")
	}
}
