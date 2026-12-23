package resources

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

func sshIncludeLine(pattern string) string {
	return "Include " + strings.TrimSpace(pattern)
}

func inspectSSHInclude(op ir.ProvisionOperation) (Inspection, error) {
	if op.Target == "" || op.Source == "" {
		return Inspection{}, fmt.Errorf("ssh-include requires target and source")
	}
	raw, exists, err := optionalReadFile(op.Target)
	if err != nil {
		return Inspection{}, err
	}
	if !exists {
		return Inspection{Present: false, Matches: false}, nil
	}
	want := sshIncludeLine(op.Source)
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == want {
			return Inspection{Present: true, Matches: true}, nil
		}
	}
	return Inspection{Present: true, Matches: false}, nil
}

func installSSHInclude(op ir.ProvisionOperation) error {
	if op.Target == "" || op.Source == "" {
		return fmt.Errorf("ssh-include requires target and source")
	}
	if err := os.MkdirAll(filepath.Dir(op.Target), 0o700); err != nil {
		return err
	}
	raw, exists, err := optionalReadFile(op.Target)
	if err != nil {
		return err
	}
	want := sshIncludeLine(op.Source)
	if exists {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(line) == want {
				return nil
			}
		}
	}
	// OpenSSH requires global Include directives to appear before any Host block.
	var next string
	if exists && len(raw) > 0 {
		next = want + "\n\n" + string(raw)
	} else {
		next = want + "\n"
	}
	return AtomicWrite(op.Target, next, 0o600)
}

func gitIncludeHeader(condition string) string {
	if strings.TrimSpace(condition) == "" {
		return "[include]"
	}
	return fmt.Sprintf("[includeIf %q]", condition)
}

func gitIncludeBlock(condition, includePath string) string {
	return fmt.Sprintf("%s\n\tpath = %s\n", gitIncludeHeader(condition), includePath)
}

func hasGitInclude(content, condition, includePath string) bool {
	wantHeader := strings.ToLower(gitIncludeHeader(condition))
	wantPath := strings.TrimSpace(includePath)
	inSection := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inSection = strings.ToLower(line) == wantHeader
			continue
		}
		if inSection {
			k, v, ok := strings.Cut(line, "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "path") && strings.TrimSpace(v) == wantPath {
				return true
			}
		}
	}
	return false
}

func inspectGitInclude(op ir.ProvisionOperation) (Inspection, error) {
	if op.Target == "" || op.Source == "" {
		return Inspection{}, fmt.Errorf("git-include requires target and source")
	}
	raw, exists, err := optionalReadFile(op.Target)
	if err != nil {
		return Inspection{}, err
	}
	if !exists {
		return Inspection{Present: false, Matches: false}, nil
	}
	return Inspection{Present: true, Matches: hasGitInclude(string(raw), op.Key, op.Source)}, nil
}

func installGitInclude(op ir.ProvisionOperation) error {
	if op.Target == "" || op.Source == "" {
		return fmt.Errorf("git-include requires target and source")
	}
	raw, exists, err := optionalReadFile(op.Target)
	if err != nil {
		return err
	}
	content := string(raw)
	if exists && hasGitInclude(content, op.Key, op.Source) {
		return nil
	}
	block := gitIncludeBlock(op.Key, op.Source)
	var next string
	if !exists || strings.TrimSpace(content) == "" {
		next = block
	} else {
		if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		next = content + "\n" + block
	}
	return AtomicWrite(op.Target, next, 0o644)
}
