package npmhealth

import (
	"strings"
	"testing"
)

func TestBuildCommand(t *testing.T) {
	opts := Options{
		Tool:        "npm:@anthropic-ai/claude-code",
		Package:     "@anthropic-ai/claude-code",
		Executable:  "claude",
		NativePTY:   false,
		Home:        "/Users/test",
		Environment: map[string]string{"FOO": "bar"},
	}

	checkCmd := BuildCommand(opts, false)
	if checkCmd.Command != "mise" {
		t.Fatalf("command = %q, want mise", checkCmd.Command)
	}
	if checkCmd.Cwd != "/Users/test" {
		t.Fatalf("cwd = %q", checkCmd.Cwd)
	}
	if checkCmd.Args[7] != HealthScript {
		t.Fatalf("expected HealthScript at args[7]")
	}
	if !strings.Contains(checkCmd.Args[7], "createRequire") || !strings.Contains(checkCmd.Args[7], "node-pty") {
		t.Fatalf("HealthScript missing expected runtime logic")
	}
	if checkCmd.Args[len(checkCmd.Args)-1] != "false" {
		t.Fatalf("expected repair=false, got %q", checkCmd.Args[len(checkCmd.Args)-1])
	}

	repairCmd := BuildCommand(opts, true)
	if repairCmd.Args[len(repairCmd.Args)-1] != "true" {
		t.Fatalf("expected repair=true, got %q", repairCmd.Args[len(repairCmd.Args)-1])
	}
}
