package cua

import (
	"strings"
	"testing"
)

func TestBuildComputerArgs(t *testing.T) {
	args, err := BuildComputerArgs("desktop", "click", []any{100, 200, "left"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(args) != 5 {
		t.Fatalf("len(args) = %d, want 5", len(args))
	}
	if args[0] != "-c" || args[1] != ComputerScript {
		t.Fatalf("expected -c ComputerScript")
	}
	if !strings.Contains(ComputerScript, "Sandbox.connect(name, local=True)") {
		t.Fatalf("ComputerScript missing Sandbox.connect")
	}
	if args[2] != "desktop" || args[3] != "click" || args[4] != `[100,200,"left"]` {
		t.Fatalf("unexpected args: %v", args[2:])
	}
	if DefaultPython("") != "python3" {
		t.Fatalf("expected default python3")
	}
	if DefaultPython("/opt/venv/bin/python") != "/opt/venv/bin/python" {
		t.Fatalf("expected custom python preserved")
	}
}
