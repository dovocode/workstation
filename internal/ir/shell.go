package ir

import (
	"fmt"
	"regexp"
	"strings"
)

// Shell identifies a supported shell rendering target.
type Shell string

const (
	ShellZsh  Shell = "zsh"
	ShellBash Shell = "bash"
	ShellSh   Shell = "sh"
)

// ShellValueKind discriminates literal strings and shell-runtime expressions.
type ShellValueKind string

const (
	ShellValLiteral  ShellValueKind = "literal"
	ShellValVariable ShellValueKind = "variable"
	ShellValHome     ShellValueKind = "home"
	ShellValConcat   ShellValueKind = "concat"
	ShellValCapture  ShellValueKind = "capture"
)

// ShellValue is either a quoted literal string or a shell-runtime expression.
type ShellValue struct {
	Kind    ShellValueKind `json:"kind"`
	Literal string         `json:"literal,omitempty"`
	Name    string         `json:"name,omitempty"`
	Path    string         `json:"path,omitempty"`
	Values  []ShellValue   `json:"values,omitempty"`
	Command *ShellCommand  `json:"command,omitempty"`
}

// ShellCommand represents a command and individually quoted arguments inside a shell script.
type ShellCommand struct {
	Command string       `json:"command"`
	Args    []ShellValue `json:"args,omitempty"`
	Stderr  string       `json:"stderr,omitempty"` // "" | "inherit" | "ignore"
}

// ShellConditionKind discriminates runtime shell test expressions.
type ShellConditionKind string

const (
	ShellCondCommandExists ShellConditionKind = "command-exists"
	ShellCondExecutable    ShellConditionKind = "executable"
	ShellCondFile          ShellConditionKind = "file"
	ShellCondDirectory     ShellConditionKind = "directory"
	ShellCondEmpty         ShellConditionKind = "empty"
	ShellCondNonEmpty      ShellConditionKind = "non-empty"
	ShellCondAnd           ShellConditionKind = "and"
	ShellCondOr            ShellConditionKind = "or"
	ShellCondNot           ShellConditionKind = "not"
)

// ShellCondition represents a condition evaluated when the generated shell file runs.
type ShellCondition struct {
	Kind       ShellConditionKind `json:"kind"`
	Command    string             `json:"command,omitempty"`
	Path       *ShellValue        `json:"path,omitempty"`
	Value      *ShellValue        `json:"value,omitempty"`
	Conditions []ShellCondition   `json:"conditions,omitempty"`
	Condition  *ShellCondition    `json:"condition,omitempty"`
}

// ShellStmtKind discriminates statements in the portable shell AST.
type ShellStmtKind string

const (
	ShellStmtExport        ShellStmtKind = "export"
	ShellStmtAssign        ShellStmtKind = "assign"
	ShellStmtUnset         ShellStmtKind = "unset"
	ShellStmtPrependPath   ShellStmtKind = "prepend-path"
	ShellStmtKeepPathFirst ShellStmtKind = "keep-path-first"
	ShellStmtAlias         ShellStmtKind = "alias"
	ShellStmtEval          ShellStmtKind = "eval"
	ShellStmtSource        ShellStmtKind = "source"
	ShellStmtIf            ShellStmtKind = "if"
	ShellStmtZshSetopt     ShellStmtKind = "zsh-setopt"
	ShellStmtRaw           ShellStmtKind = "raw"
)

// ShellStatement is one statement in a generated shell startup file.
type ShellStatement struct {
	Kind       ShellStmtKind    `json:"kind"`
	Name       string           `json:"name,omitempty"`
	Value      *ShellValue      `json:"value,omitempty"`
	Names      []string         `json:"names,omitempty"`
	Values     []ShellValue     `json:"values,omitempty"`
	CommandStr string           `json:"commandStr,omitempty"`
	Command    *ShellCommand    `json:"command,omitempty"`
	Path       *ShellValue      `json:"path,omitempty"`
	IfExists   bool             `json:"ifExists,omitempty"`
	Condition  *ShellCondition  `json:"condition,omitempty"`
	Statements []ShellStatement `json:"statements,omitempty"`
	Options    []string         `json:"options,omitempty"`
	Code       string           `json:"code,omitempty"`
}

var (
	reShellVar    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reShellAlias  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	reZshSetopt   = regexp.MustCompile(`^[A-Z_]+$`)
)

// ValidateShellVar reports whether name is a valid POSIX shell variable identifier.
func ValidateShellVar(name string) bool { return reShellVar.MatchString(name) }

// ValidateShellAlias reports whether name is a valid shell alias identifier.
func ValidateShellAlias(name string) bool { return reShellAlias.MatchString(name) }

// ValidateZshSetopt reports whether opt is a valid uppercase Zsh option name.
func ValidateZshSetopt(opt string) bool { return reZshSetopt.MatchString(opt) }

// RenderShell renders statements to shell source matching src/api/shell.ts byte-for-byte.
func RenderShell(statements []ShellStatement, target Shell) (string, error) {
	lines := make([]string, 0, len(statements))
	for _, stmt := range statements {
		rendered, err := renderShellStatement(stmt, target, 0)
		if err != nil {
			return "", err
		}
		lines = append(lines, rendered)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func renderShellStatement(stmt ShellStatement, target Shell, depth int) (string, error) {
	indent := strings.Repeat("  ", depth)
	switch stmt.Kind {
	case ShellStmtExport:
		return fmt.Sprintf("%sexport %s=%s", indent, stmt.Name, renderShellValue(*stmt.Value)), nil
	case ShellStmtAssign:
		return fmt.Sprintf("%s%s=%s", indent, stmt.Name, renderShellValue(*stmt.Value)), nil
	case ShellStmtUnset:
		return fmt.Sprintf("%sunset %s", indent, strings.Join(stmt.Names, " ")), nil
	case ShellStmtPrependPath:
		body := renderPrependPath(stmt.Values)
		parts := strings.Split(body, "\n")
		for i, line := range parts {
			parts[i] = indent + line
		}
		return strings.Join(parts, "\n"), nil
	case ShellStmtKeepPathFirst:
		return renderPathHook(stmt.Values, target)
	case ShellStmtAlias:
		return fmt.Sprintf("%salias %s=%s", indent, stmt.Name, shellQuote(stmt.CommandStr)), nil
	case ShellStmtEval:
		return fmt.Sprintf(`%seval "$(%s)"`, indent, renderShellCommand(*stmt.Command)), nil
	case ShellStmtSource:
		kw := "source"
		if target == ShellSh {
			kw = "."
		}
		src := fmt.Sprintf("%s %s", kw, renderShellValue(*stmt.Path))
		if stmt.IfExists {
			return fmt.Sprintf("%sif [ -r %s ]; then %s; fi", indent, renderShellValue(*stmt.Path), src), nil
		}
		return indent + src, nil
	case ShellStmtIf:
		out := []string{fmt.Sprintf("%sif %s; then", indent, renderShellCondition(*stmt.Condition))}
		for _, child := range stmt.Statements {
			rendered, err := renderShellStatement(child, target, depth+1)
			if err != nil {
				return "", err
			}
			out = append(out, rendered)
		}
		out = append(out, indent+"fi")
		return strings.Join(out, "\n"), nil
	case ShellStmtZshSetopt:
		if target != ShellZsh {
			return "", fmt.Errorf("setopt is only valid in Zsh configuration")
		}
		return fmt.Sprintf("%ssetopt %s", indent, strings.Join(stmt.Options, " ")), nil
	case ShellStmtRaw:
		parts := strings.Split(stmt.Code, "\n")
		for i, line := range parts {
			parts[i] = indent + line
		}
		return strings.Join(parts, "\n"), nil
	default:
		return "", fmt.Errorf("unsupported shell statement kind: %s", stmt.Kind)
	}
}

func renderShellCondition(cond ShellCondition) string {
	switch cond.Kind {
	case ShellCondCommandExists:
		return fmt.Sprintf("command -v %s >/dev/null 2>&1", shellQuote(cond.Command))
	case ShellCondExecutable:
		return fmt.Sprintf("[ -x %s ]", renderShellValue(*cond.Path))
	case ShellCondFile:
		return fmt.Sprintf("[ -f %s ]", renderShellValue(*cond.Path))
	case ShellCondDirectory:
		return fmt.Sprintf("[ -d %s ]", renderShellValue(*cond.Path))
	case ShellCondEmpty:
		return fmt.Sprintf("[ -z %s ]", renderShellValue(*cond.Value))
	case ShellCondNonEmpty:
		return fmt.Sprintf("[ -n %s ]", renderShellValue(*cond.Value))
	case ShellCondAnd:
		parts := make([]string, len(cond.Conditions))
		for i, c := range cond.Conditions {
			parts[i] = fmt.Sprintf("( %s )", renderShellCondition(c))
		}
		return strings.Join(parts, " && ")
	case ShellCondOr:
		parts := make([]string, len(cond.Conditions))
		for i, c := range cond.Conditions {
			parts[i] = fmt.Sprintf("( %s )", renderShellCondition(c))
		}
		return strings.Join(parts, " || ")
	case ShellCondNot:
		return fmt.Sprintf("! ( %s )", renderShellCondition(*cond.Condition))
	default:
		return "false"
	}
}

func renderShellCommand(cmd ShellCommand) string {
	parts := make([]string, 0, 1+len(cmd.Args))
	parts = append(parts, shellQuote(cmd.Command))
	for _, arg := range cmd.Args {
		parts = append(parts, renderShellValue(arg))
	}
	out := strings.Join(parts, " ")
	if cmd.Stderr == "ignore" {
		out += " 2>/dev/null"
	}
	return out
}

func renderShellValue(v ShellValue) string {
	switch v.Kind {
	case ShellValLiteral:
		return shellQuote(v.Literal)
	case ShellValVariable:
		return fmt.Sprintf(`"${%s}"`, v.Name)
	case ShellValHome:
		if v.Path == "" {
			return `"${HOME}"`
		}
		return fmt.Sprintf(`"${HOME}/%s"`, escapeShellDouble(strings.TrimPrefix(v.Path, "/")))
	case ShellValConcat:
		var buf strings.Builder
		buf.WriteByte('"')
		for _, item := range v.Values {
			buf.WriteString(renderInsideDoubleQuotes(item))
		}
		buf.WriteByte('"')
		return buf.String()
	case ShellValCapture:
		return fmt.Sprintf(`"$(%s)"`, renderShellCommand(*v.Command))
	default:
		return "''"
	}
}

func renderInsideDoubleQuotes(v ShellValue) string {
	if v.Kind == ShellValLiteral {
		return escapeShellDouble(v.Literal)
	}
	rendered := renderShellValue(v)
	if strings.HasPrefix(rendered, `"`) && strings.HasSuffix(rendered, `"`) && len(rendered) >= 2 {
		return rendered[1 : len(rendered)-1]
	}
	return rendered
}

func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func escapeShellDouble(v string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`$`, `\$`,
		"`", "\\`",
	)
	return r.Replace(v)
}

func renderPrependPath(values []ShellValue) string {
	if len(values) == 0 {
		return ":"
	}
	rev := make([]string, len(values))
	for i := range values {
		rev[i] = renderShellValue(values[len(values)-1-i])
	}
	return fmt.Sprintf(`for _ws_prepend in %s; do
  _ws_rest="$PATH"
  _ws_path="$_ws_prepend"
  while :; do
    _ws_entry="${_ws_rest%%%%:*}"
    if [ -n "$_ws_entry" ] && [ "$_ws_entry" != "$_ws_prepend" ]; then
      _ws_path="$_ws_path:$_ws_entry"
    fi
    case "$_ws_rest" in
      (*:*) _ws_rest="${_ws_rest#*:}" ;;
      (*) break ;;
    esac
  done
  PATH="$_ws_path"
done
export PATH
unset _ws_prepend _ws_rest _ws_path _ws_entry`, strings.Join(rev, " "))
}

func renderPathHook(values []ShellValue, target Shell) (string, error) {
	if target == ShellSh {
		return "", fmt.Errorf("interactive PATH hooks require Bash or Zsh")
	}
	body := fmt.Sprintf("_workstation_local_bin_first() {\n%s\n}\n", renderPrependPath(values))
	if target == ShellZsh {
		return body + `autoload -Uz add-zsh-hook
add-zsh-hook -d precmd _workstation_local_bin_first
add-zsh-hook -d chpwd _workstation_local_bin_first
add-zsh-hook precmd _workstation_local_bin_first
add-zsh-hook chpwd _workstation_local_bin_first
_workstation_local_bin_first`, nil
	}
	return body + `if [[ " ${PROMPT_COMMAND[*]-} " != *"_workstation_local_bin_first"* ]]; then
  if [[ "$(declare -p PROMPT_COMMAND 2>/dev/null)" == "declare -a "* ]]; then
    PROMPT_COMMAND+=(_workstation_local_bin_first)
  else
    PROMPT_COMMAND="${PROMPT_COMMAND:+${PROMPT_COMMAND}; }_workstation_local_bin_first"
  fi
fi
_workstation_local_bin_first`, nil
}
