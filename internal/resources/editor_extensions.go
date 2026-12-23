package resources

import (
	"context"
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

// EditorBinaryFor returns the CLI executable name for a supported editor.
func EditorBinaryFor(editor, override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	switch strings.ToLower(strings.TrimSpace(editor)) {
	case "vscode":
		return "code"
	case "cursor":
		return "cursor"
	case "windsurf":
		return "windsurf"
	case "codium":
		return "codium"
	default:
		return editor
	}
}

// InspectEditorExtension checks whether an editor extension is installed using the phase QueryCache when available.
func InspectEditorExtension(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	bin := EditorBinaryFor(res.Editor, res.EditorBinary)
	if bin == "" {
		return Inspection{}, fmt.Errorf("editor_extension %s missing editor binary", res.Name)
	}
	want := strings.ToLower(strings.TrimSpace(res.Name))
	if qc := QueryCacheFromContext(ctx); qc != nil {
		installed, err := qc.EditorExtensions(ctx, bin, runner)
		if err != nil {
			return Inspection{}, err
		}
		if installed[want] {
			return Inspection{Present: true, Matches: true}, nil
		}
		return Inspection{Present: false, Matches: false}, nil
	}
	installed, err := listEditorExtensions(ctx, bin, runner)
	if err != nil {
		return Inspection{}, err
	}
	if installed[want] {
		return Inspection{Present: true, Matches: true}, nil
	}
	return Inspection{Present: false, Matches: false}, nil
}

// InstallEditorExtension installs the extension via `<editor-cli> --install-extension <id>`.
func InstallEditorExtension(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	bin := EditorBinaryFor(res.Editor, res.EditorBinary)
	if _, err := RequireSuccess(ctx, runner, bin, []string{"--install-extension", res.Name}, RunOptions{}); err != nil {
		return Inspection{}, err
	}
	return Inspection{Present: true, Matches: true}, nil
}

// RemoveEditorExtension uninstalls the extension via `<editor-cli> --uninstall-extension <id>`.
func RemoveEditorExtension(ctx context.Context, res ir.Resource, runner Runner) error {
	bin := EditorBinaryFor(res.Editor, res.EditorBinary)
	_, err := RequireSuccess(ctx, runner, bin, []string{"--uninstall-extension", res.Name}, RunOptions{})
	return err
}

func listEditorExtensions(ctx context.Context, bin string, runner Runner) (map[string]bool, error) {
	out, err := RequireSuccess(ctx, runner, bin, []string{"--list-extensions"}, RunOptions{})
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool)
	for _, line := range strings.Split(out.Stdout, "\n") {
		id := strings.ToLower(strings.TrimSpace(line))
		if id != "" {
			set[id] = true
		}
	}
	return set, nil
}
