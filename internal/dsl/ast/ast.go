package ast

import "github.com/dovocode/workstation/internal/dsl/diag"

// File is the parsed AST of a single .ws source file.
type File struct {
	Path     string
	Stmts    []Stmt
	Trailing []string // trailing comments at end of file
}

// Stmt is a top-level or block-level statement in a .ws file.
type Stmt interface {
	stmtNode()
	GetSpan() diag.Span
	GetComments() []string
	SetComments([]string)
}

// Expr is a value expression in a .ws file.
type Expr interface {
	exprNode()
	GetSpan() diag.Span
}

// Guard represents a platform or machine filter: `on darwin`, `on linux`, `on machine ...`.
type Guard struct {
	Span    diag.Span
	Kind    string // "darwin" | "linux" | "machine"
	Machine Expr   // non-nil when Kind == "machine" (string or list[string])
}

// TypeRef is an optional static type annotation on a `let` binding.
type TypeRef struct {
	Span diag.Span
	Name string    // "string", "int", "octal", "bool", "null", "any", "list", "map"
	Args []TypeRef // 1 arg for list[T], 2 args for map[K, V]
}

// Field is a key = value assignment inside a block.
type Field struct {
	Span     diag.Span
	Comments []string
	Key      string
	Quoted   bool
	KeySpan  diag.Span
	Value    Expr
}

// SubBlock is a nested named block inside a resource/config block, e.g. `build { ... }` or `managers { ... }`.
type SubBlock struct {
	Span     diag.Span
	Comments []string
	Name     string
	Label    string // optional string label
	Fields   []Field
	Blocks   []SubBlock
}

type stmtBase struct {
	Span     diag.Span
	Comments []string
}

func (b *stmtBase) GetSpan() diag.Span     { return b.Span }
func (b *stmtBase) GetComments() []string  { return b.Comments }
func (b *stmtBase) SetComments(c []string) { b.Comments = c }

// WorkstationStmt declares top-level workstation settings: `workstation "id" { ... }`.
type WorkstationStmt struct {
	stmtBase
	ID     string // optional
	IDExpr Expr
	Fields []Field
	Blocks []SubBlock
}

func (*WorkstationStmt) stmtNode() {}

// ImportStmt loads another .ws file (local or remote), optionally guarded by `on ...`
// and optionally pinned with `{ sha256 = "..." }`.
type ImportStmt struct {
	stmtBase
	Path   string
	Guard  *Guard
	Fields []Field
}

func (*ImportStmt) stmtNode() {}

// ParamStmt declares a typed parameter on a reusable .ws module (`param name: Type [= default]`).
type ParamStmt struct {
	stmtBase
	Name    string
	Type    TypeRef
	Default Expr // nil when required
}

func (*ParamStmt) stmtNode() {}

// UseStmt instantiates a parameterized local or remote .ws module:
// `use "./pg.ws" [on darwin] { version = "17" }` or `use "github:..." { sha256 = "...", with { ... } }`.
type UseStmt struct {
	stmtBase
	Path   string
	Guard  *Guard
	Fields []Field
	Blocks []SubBlock
}

func (*UseStmt) stmtNode() {}

// ExtensionStmt declares an opt-in external or in-process extension provider:
// `extension "vscode" { command = "./workstation-ext-vscode", sha256 = "..." }`.
type ExtensionStmt struct {
	stmtBase
	Name   Expr
	Fields []Field
}

func (*ExtensionStmt) stmtNode() {}

// ExtResourceStmt declares a custom resource managed by a declared extension:
// `[override] ext vscode.extension "golang.go" { version = "0.44.0" }`.
type ExtResourceStmt struct {
	stmtBase
	Override  bool
	Extension string
	ExtSpan   diag.Span
	Type      string
	TypeSpan  diag.Span
	Name      Expr
	Fields    []Field
}

func (*ExtResourceStmt) stmtNode() {}

// LetStmt binds a typed value or a resource declaration handle.
type LetStmt struct {
	stmtBase
	Name     string
	Type     *TypeRef // optional
	Value    Expr     // set for value bindings
	Resource Stmt     // set for resource handle bindings (`let cfg = file ...`)
}

func (*LetStmt) stmtNode() {}

// OnStmt scopes nested declarations to a platform or machine.
type OnStmt struct {
	stmtBase
	Guard Guard
	Body  []Stmt
}

func (*OnStmt) stmtNode() {}

// WhenStmt conditionally includes nested declarations based on a boolean expression.
type WhenStmt struct {
	stmtBase
	Cond Expr
	Body []Stmt
}

func (*WhenStmt) stmtNode() {}

// ToolsStmt declares packages for a package manager:
// `tools mise versions`, `tools system ["git"]`, `tools brew_cask ["ghostty"] { greedy = true }`.
type ToolsStmt struct {
	stmtBase
	Override bool
	Manager  string // mise, brew, brew_cask, apt, dnf, yum, pacman, flatpak, mas, system
	Packages Expr   // list or map expression
	Fields   []Field
}

func (*ToolsStmt) stmtNode() {}

// EditorExtensionsStmt declares extensions for an editor CLI:
// `editor_extensions vscode ["golang.go"] { ownership = adopt }`.
type EditorExtensionsStmt struct {
	stmtBase
	Override   bool
	Editor     string // vscode, cursor, windsurf, codium
	Extensions Expr   // list[string]
	Fields     []Field
}

func (*EditorExtensionsStmt) stmtNode() {}

// FileStmt declares a generated file: `file toml "~/.config/..." { ... }`.
type FileStmt struct {
	stmtBase
	Override bool
	Format   string // toml, yaml, json, jsonc, dotenv, mise, inject
	Target   Expr
	Fields   []Field
	Blocks   []SubBlock
}

func (*FileStmt) stmtNode() {}

// SymlinkStmt declares a symlink: `symlink "src" -> "dst" [{ depends_on = [...] }]`.
type SymlinkStmt struct {
	stmtBase
	Override bool
	Source   Expr
	Target   Expr
	Fields   []Field
}

func (*SymlinkStmt) stmtNode() {}

// ShellStmt declares a shell startup file (`zshenv`, `zprofile`, `zshrc`, `bashrc`, `bash_profile`, `profile`).
type ShellStmt struct {
	stmtBase
	Override bool
	Target   string // zshenv, zprofile, zshrc, bashrc, bash_profile, profile
	Fields   []Field
	Body     []ShellItem
}

func (*ShellStmt) stmtNode() {}

// ShellItem is one statement inside a `shell <target> { ... }` block.
type ShellItem struct {
	Span     diag.Span
	Comments []string
	Kind     string // export, assign, unset, prepend_path, keep_path_first, alias, eval, source, if, setopt, raw
	Name     string // export/assign/alias name
	Expr     Expr   // value/path/list/raw/command
	Args     Expr   // optional eval args list
	Fields   []Field // optional modifiers: stderr = ignore, if_exists = true
	Cond     Expr   // for `if`
	Body     []ShellItem
}

// ResourceBlockStmt covers named typed resource blocks:
// launch_agent, systemd_service, custom_tool, provision <op>, lima, firecracker,
// microsandbox, microvm, android_emulator, ios_simulator, npm_health.
type ResourceBlockStmt struct {
	stmtBase
	Override bool
	Kind     string
	SubKind  string // e.g., provision operation type ("brew_tap", "copy_file", ...)
	Name     Expr
	Fields   []Field
	Blocks   []SubBlock
}

func (*ResourceBlockStmt) stmtNode() {}

// TaskStmt declares a named task either as a block or via a task builder expression (`docker.run(...)`).
type TaskStmt struct {
	stmtBase
	Override bool
	Name     Expr
	Expr     Expr // non-nil when `task "name" = docker.run(...)`
	Fields   []Field
	Blocks   []SubBlock
}

func (*TaskStmt) stmtNode() {}

// AliasStmt declares a CLI task alias: `alias t = "app:test"`.
type AliasStmt struct {
	stmtBase
	Name   string
	Target Expr
}

func (*AliasStmt) stmtNode() {}

// AfterApplyStmt declares a post-apply hook command.
type AfterApplyStmt struct {
	stmtBase
	Fields []Field
}

func (*AfterApplyStmt) stmtNode() {}

// --- Expressions ---

type StringPart struct {
	IsExpr bool
	Text   string
	Expr   Expr
}

type StringLit struct {
	Span  diag.Span
	Value string
	Raw   bool         // true for triple-quoted """..."""
	Parts []StringPart // non-empty when interpolated (`"hello ${name}"`)
}

func (*StringLit) exprNode()          {}
func (e *StringLit) GetSpan() diag.Span { return e.Span }

type IntLit struct {
	Span  diag.Span
	Value int64
	Raw   string
}

func (*IntLit) exprNode()          {}
func (e *IntLit) GetSpan() diag.Span { return e.Span }

type OctalLit struct {
	Span  diag.Span
	Value int64
	Raw   string
}

func (*OctalLit) exprNode()          {}
func (e *OctalLit) GetSpan() diag.Span { return e.Span }

type BoolLit struct {
	Span  diag.Span
	Value bool
}

func (*BoolLit) exprNode()          {}
func (e *BoolLit) GetSpan() diag.Span { return e.Span }

type NullLit struct {
	Span diag.Span
}

func (*NullLit) exprNode()          {}
func (e *NullLit) GetSpan() diag.Span { return e.Span }

type IdentExpr struct {
	Span diag.Span
	Name string
}

func (*IdentExpr) exprNode()          {}
func (e *IdentExpr) GetSpan() diag.Span { return e.Span }

type MemberExpr struct {
	Span   diag.Span
	Object Expr
	Field  string
}

func (*MemberExpr) exprNode()          {}
func (e *MemberExpr) GetSpan() diag.Span { return e.Span }

type CallExpr struct {
	Span   diag.Span
	Callee Expr
	Args   []Expr
	Named  []Field // optional keyword arguments: `docker.run("a", "img", detach = true)`
}

func (*CallExpr) exprNode()          {}
func (e *CallExpr) GetSpan() diag.Span { return e.Span }

type ListExpr struct {
	Span  diag.Span
	Items []Expr
}

func (*ListExpr) exprNode()          {}
func (e *ListExpr) GetSpan() diag.Span { return e.Span }

type MapEntry struct {
	Span     diag.Span
	Comments []string
	Key      string
	Quoted   bool
	KeySpan  diag.Span
	Value    Expr
}

type MapExpr struct {
	Span    diag.Span
	Entries []MapEntry
}

func (*MapExpr) exprNode()          {}
func (e *MapExpr) GetSpan() diag.Span { return e.Span }

type UnaryExpr struct {
	Span diag.Span
	Op   string // "!", "not", "-"
	Expr Expr
}

func (*UnaryExpr) exprNode()          {}
func (e *UnaryExpr) GetSpan() diag.Span { return e.Span }

type BinaryExpr struct {
	Span  diag.Span
	Op    string // "&&", "||", "and", "or", "==", "!="
	Left  Expr
	Right Expr
}

func (*BinaryExpr) exprNode()          {}
func (e *BinaryExpr) GetSpan() diag.Span { return e.Span }
