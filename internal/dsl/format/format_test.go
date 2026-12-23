package format

import (
	"strings"
	"testing"
)

func TestFormatIdempotentAndPreservesComments(t *testing.T) {
	input := `// Top comment
workstation "dev" {
managers {
darwin=brew
linux = apt
}
}
let versions: map[string, string] = {
node="26.8.1"
pnpm = "12.3.4"
}
tools mise versions
// Shell section
on darwin {
shell zshrc {
setopt ["HIST_IGNORE_DUPS"]
if command_exists("mise") {
eval "mise" ["activate", "zsh"]
}
export EDITOR = "vi"
}
}
`
	first, bag := Source("workstation.ws", input)
	if bag.HasErrors() {
		t.Fatalf("unexpected format errors: %s", bag.FormatPretty(map[string]string{"workstation.ws": input}))
	}
	if !strings.Contains(first, "// Top comment") || !strings.Contains(first, "// Shell section") {
		t.Fatalf("comments were lost:\n%s", first)
	}
	second, bag2 := Source("workstation.ws", first)
	if bag2.HasErrors() {
		t.Fatalf("second pass failed: %s", bag2.FormatPretty(map[string]string{"workstation.ws": first}))
	}
	if first != second {
		t.Fatalf("formatter is not idempotent:\n--- first ---\n%s\n--- second ---\n%s", first, second)
	}
}

func TestFormatRejectsSyntaxError(t *testing.T) {
	_, bag := Source("bad.ws", `workstation "dev" {`)
	if !bag.HasErrors() {
		t.Fatal("expected syntax error on unclosed block")
	}
	_, bag2 := Source("stray.ws", `}}}`)
	if !bag2.HasErrors() {
		t.Fatal("expected syntax error on stray closing braces")
	}
}

func TestFormatRemoteImportWithOptions(t *testing.T) {
	input := `import "github:dovocode/profiles/macos.ws@v1.0.0" on darwin {
sha256="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}
`
	first, bag := Source("workstation.ws", input)
	if bag.HasErrors() {
		t.Fatalf("unexpected format errors: %s", bag.FormatPretty(map[string]string{"workstation.ws": input}))
	}
	want := `import "github:dovocode/profiles/macos.ws@v1.0.0" on darwin {
  sha256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}
`
	if first != want {
		t.Fatalf("unexpected formatted output:\n--- got ---\n%s\n--- want ---\n%s", first, want)
	}
	second, bag2 := Source("workstation.ws", first)
	if bag2.HasErrors() || second != first {
		t.Fatalf("remote import formatting not idempotent:\n%s", second)
	}
}

func TestFormatModulesAndExtensions(t *testing.T) {
	input := `param env:string="dev"
param port:int
extension "acme" {
command="./bin/acme-ext"
args=["--stdio"]
env={LOG="info"}
sha256="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}
use "./pg.ws" on darwin {
version="17"
port=5432
}
use "github:org/repo/pg.ws@v1.0.0" {
sha256="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
with {
version="17"
}
}
let w = ext acme.widget "primary" {
title="hello"
}
override ext acme.widget "primary" {
title="world"
depends_on=[w]
}
`
	first, bag := Source("workstation.ws", input)
	if bag.HasErrors() {
		t.Fatalf("unexpected format errors:\n%s", bag.FormatPretty(map[string]string{"workstation.ws": input}))
	}
	for _, wantSub := range []string{
		`param env: string = "dev"`,
		`param port: int`,
		`extension "acme" {`,
		`use "./pg.ws" on darwin {`,
		`with {`,
		`let w = ext acme.widget "primary" {`,
		`override ext acme.widget "primary" {`,
	} {
		if !strings.Contains(first, wantSub) {
			t.Fatalf("formatted output missing %q:\n%s", wantSub, first)
		}
	}
	second, bag2 := Source("workstation.ws", first)
	if bag2.HasErrors() || second != first {
		t.Fatalf("module/extension formatting not idempotent:\n--- first ---\n%s\n--- second ---\n%s", first, second)
	}
}
