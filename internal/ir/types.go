package ir

// Platform identifies the host operating system.
type Platform string

const (
	PlatformDarwin Platform = "darwin"
	PlatformLinux  Platform = "linux"
)

// PackageManager identifies a supported package backend.
type PackageManager string

const (
	ManagerMise     PackageManager = "mise"
	ManagerBrew     PackageManager = "brew"
	ManagerBrewCask PackageManager = "brew-cask"
	ManagerApt      PackageManager = "apt"
	ManagerDnf      PackageManager = "dnf"
	ManagerYum      PackageManager = "yum"
	ManagerPacman   PackageManager = "pacman"
	ManagerFlatpak  PackageManager = "flatpak"
	ManagerMas      PackageManager = "mas"
	ManagerSystem   PackageManager = "system"
)

// PackageOwnership controls whether pre-existing packages are adopted or owned for removal.
type PackageOwnership string

const (
	OwnershipAdopt PackageOwnership = "adopt"
	OwnershipOwn   PackageOwnership = "own"
)

// StructuredFormat identifies the output format of a generated file.
type StructuredFormat string

const (
	FormatTOML   StructuredFormat = "toml"
	FormatYAML   StructuredFormat = "yaml"
	FormatJSON   StructuredFormat = "json"
	FormatJSONC  StructuredFormat = "jsonc"
	FormatZsh    StructuredFormat = "zsh"
	FormatBash   StructuredFormat = "bash"
	FormatSh     StructuredFormat = "sh"
	FormatDotenv StructuredFormat = "dotenv"
	FormatText   StructuredFormat = "text"
)

// IfExistsPolicy controls how generated files handle pre-existing files at the target path.
type IfExistsPolicy string

const (
	IfExistsUpdate    IfExistsPolicy = "update"
	IfExistsOverwrite IfExistsPolicy = "overwrite"
	IfExistsIgnore    IfExistsPolicy = "ignore"
	IfExistsInject    IfExistsPolicy = "inject"
	IfExistsMerge     IfExistsPolicy = "merge"
)

// SystemdScope identifies whether a systemd service runs in user or system scope.
type SystemdScope string

const (
	SystemdUser   SystemdScope = "user"
	SystemdSystem SystemdScope = "system"
)

// Context holds machine and path metadata used during configuration resolution.
type Context struct {
	Machine   string   `json:"machine"`
	Hostname  string   `json:"hostname"`
	Platform  Platform `json:"platform"`
	Arch      string   `json:"arch,omitempty"`
	User      string   `json:"user,omitempty"`
	Home      string   `json:"home"`
	ConfigDir string   `json:"configDir"`
}

// FlatpakOptions configures Flatpak installation targeting.
type FlatpakOptions struct {
	Scope  string `json:"scope,omitempty"`
	Remote string `json:"remote,omitempty"`
	Branch string `json:"branch,omitempty"`
}

// BrewCaskUpgradeOptions controls Homebrew cask upgrade behavior.
type BrewCaskUpgradeOptions struct {
	Greedy *bool `json:"greedy,omitempty"`
	Force  *bool `json:"force,omitempty"`
}

// CommandSpec describes a direct process execution without an implicit shell.
type CommandSpec struct {
	Command     string            `json:"command"`
	Args        []string          `json:"args,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
}

// TaskDefinition is a named command invocable via `workstation <task>`.
type TaskDefinition struct {
	Command     string            `json:"command"`
	Args        []string          `json:"args,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
	Description string            `json:"description,omitempty"`
}

// ResourceKind discriminates resource variants in the resolved IR.
type ResourceKind string

const (
	KindPackage        ResourceKind = "package"
	KindSymlink        ResourceKind = "symlink"
	KindGeneratedFile  ResourceKind = "generated-file"
	KindLaunchAgent    ResourceKind = "launch-agent"
	KindSystemdService ResourceKind = "systemd-service"
	KindCustomTool      ResourceKind = "custom-tool"
	KindProvision       ResourceKind = "provision"
	KindExtension       ResourceKind = "extension"
	KindDownload        ResourceKind = "download"
	KindGitRepo         ResourceKind = "git-repo"
	KindEditorExtension ResourceKind = "editor-extension"
)

// ExtensionSpec declares an opt-in external executable or in-process extension provider.
type ExtensionSpec struct {
	Name        string            `json:"name" toml:"name"`
	Command     string            `json:"command,omitempty" toml:"command,omitempty"`
	Args        []string          `json:"args,omitempty" toml:"args,omitempty"`
	Environment map[string]string `json:"environment,omitempty" toml:"environment,omitempty"`
	SHA256      string            `json:"sha256,omitempty" toml:"sha256,omitempty"`
}

// Resource is the canonical resolved declaration for any managed resource.
// Exactly one payload variant matches Kind.
type Resource struct {
	Kind      ResourceKind `json:"kind"`
	DependsOn []string     `json:"dependsOn,omitempty"`

	// Package fields
	Manager       PackageManager          `json:"manager,omitempty"`
	Name          string                  `json:"name,omitempty"`
	Version       string                  `json:"version,omitempty"`
	LockedVersion string                  `json:"lockedVersion,omitempty"`
	Ownership     PackageOwnership        `json:"ownership,omitempty"`
	Upgrade       *BrewCaskUpgradeOptions `json:"upgrade,omitempty"`
	Flatpak       *FlatpakOptions         `json:"flatpak,omitempty"`

	// Symlink / CustomTool / GeneratedFile shared paths
	Source string `json:"source,omitempty"`
	Target string `json:"target,omitempty"`

	// GeneratedFile fields
	Format          StructuredFormat  `json:"format,omitempty"`
	Value           any               `json:"value,omitempty"`
	IfExists        IfExistsPolicy    `json:"ifExists,omitempty"`
	Mode            *int              `json:"mode,omitempty"`
	MiseSelectors   map[string]string `json:"miseSelectors,omitempty"`
	RenderedContent *string           `json:"renderedContent,omitempty"`
	HasSecrets      bool              `json:"hasSecrets,omitempty"`
	MergePath       []string          `json:"mergePath,omitempty"`     // optional nested key path for JSON/TOML merge (e.g. ["mcpServers", "github"])
	DeleteKeys      []string          `json:"deleteKeys,omitempty"`    // optional keys or dot-paths removed before deep-merging JSON/TOML
	MergeDefaults   map[string]any    `json:"mergeDefaults,omitempty"` // optional default keys applied only when absent during JSON/TOML merge

	// LaunchAgent fields
	Label       string            `json:"label,omitempty"`
	Program     string            `json:"program,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
	RunAtLoad   *bool             `json:"runAtLoad,omitempty"`
	KeepAlive   *bool             `json:"keepAlive,omitempty"`
	StdoutPath  string            `json:"stdoutPath,omitempty"`
	StderrPath  string            `json:"stderrPath,omitempty"`

	// SystemdService fields
	Description string       `json:"description,omitempty"`
	Restart     string       `json:"restart,omitempty"`
	WantedBy    string       `json:"wantedBy,omitempty"`
	Scope       SystemdScope `json:"scope,omitempty"`

	// CustomTool fields
	SourceHash string       `json:"sourceHash,omitempty"`
	Build      *CommandSpec `json:"build,omitempty"`

	// Provision fields
	Operation *ProvisionOperation `json:"operation,omitempty"`

	// Extension resource fields
	Extension     string         `json:"extension,omitempty"`
	ExtensionType string         `json:"extensionType,omitempty"`
	Properties    map[string]any `json:"properties,omitempty"`
	ExtensionSpec *ExtensionSpec `json:"extensionSpec,omitempty"`
	ExtensionCtx  *Context       `json:"extensionContext,omitempty"`

	// Download fields (uses Name, Source, Target, LockedVersion for locked SHA256, Mode)
	SHA256  string   `json:"sha256,omitempty"`
	Extract string   `json:"extract,omitempty"` // "", "none", "tar-gz", "tar-xz", "zip"
	Include []string `json:"include,omitempty"`
	Token   string   `json:"token,omitempty"` // optional secret ref for private downloads

	// GitRepo fields (uses Name, Target, LockedVersion for locked commit SHA)
	URL        string `json:"url,omitempty"`
	Ref        string `json:"ref,omitempty"`
	Depth      int    `json:"depth,omitempty"`
	Submodules bool   `json:"submodules,omitempty"`

	// EditorExtension fields (uses Name, Ownership)
	Editor       string `json:"editor,omitempty"`       // vscode, cursor, windsurf, codium
	EditorBinary string `json:"editorBinary,omitempty"` // optional CLI override
}

// ProvisionOperation describes one retained native setup operation.
type ProvisionOperation struct {
	Type string `json:"type"`

	// brew-tap
	Tap   string `json:"tap,omitempty"`
	URL   string `json:"url,omitempty"`
	Trust *bool  `json:"trust,omitempty"`

	// apt-repository
	Name         string   `json:"name,omitempty"`
	URI          string   `json:"uri,omitempty"`
	Suite        string   `json:"suite,omitempty"`
	Components   []string `json:"components,omitempty"`
	Architecture string   `json:"architecture,omitempty"`
	KeyURL       string   `json:"keyUrl,omitempty"`
	KeySHA256    string   `json:"keySha256,omitempty"`
	Conflicts    []string `json:"conflicts,omitempty"`

	// copy-file
	Source         string `json:"source,omitempty"`
	Target         string `json:"target,omitempty"`
	Mode           *int   `json:"mode,omitempty"`
	Seed           *bool  `json:"seed,omitempty"`
	MigrateSymlink *bool  `json:"migrateSymlink,omitempty"`
	Privileged     *bool  `json:"privileged,omitempty"`
	Content        string `json:"content,omitempty"`

	// macos-default
	Domain string `json:"domain,omitempty"`
	Key    string `json:"key,omitempty"`
	Value  any    `json:"value,omitempty"`

	// macos-installer
	TeamID        string `json:"teamId,omitempty"`
	InstalledPath string `json:"installedPath,omitempty"`
	Version       string `json:"version,omitempty"`
	SHA256        string `json:"sha256,omitempty"`

	// linger / group-member
	User  string `json:"user,omitempty"`
	Group string `json:"group,omitempty"`

	// service
	Manager         string `json:"manager,omitempty"`
	Scope           string `json:"scope,omitempty"`
	Plist           string `json:"plist,omitempty"`
	OptionalSession *bool  `json:"optionalSession,omitempty"`

	// check
	Check           *CommandSpec  `json:"check,omitempty"`
	Repair          []CommandSpec `json:"repair,omitempty"`
	RequiresFile    string        `json:"requiresFile,omitempty"`
	RestartOnChange *bool         `json:"restartOnChange,omitempty"`
}

// RemoteFile records a verified remote .ws file resolved during compilation.
type RemoteFile struct {
	URI    string `json:"uri" toml:"uri"`
	URL    string `json:"url,omitempty" toml:"url,omitempty"`
	SHA256 string `json:"sha256" toml:"sha256"`
}

// ResolvedConfig is the language-agnostic configuration output consumed by the reconciler.
type ResolvedConfig struct {
	ID          string                    `json:"id,omitempty"`
	Context     Context                   `json:"context"`
	StateFile   string                    `json:"stateFile"`
	Resources   []Resource                `json:"resources"`
	Tasks       map[string]TaskDefinition `json:"tasks,omitempty"`
	Aliases     map[string]string         `json:"aliases,omitempty"`
	AfterApply  []TaskDefinition          `json:"afterApply,omitempty"`
	RemoteFiles []RemoteFile              `json:"remoteFiles,omitempty"`
	Extensions  map[string]ExtensionSpec  `json:"extensions,omitempty"`
}

// BuiltinCommands lists CLI command names reserved by Workstation.
var BuiltinCommands = map[string]bool{
	"help":     true,
	"init":     true,
	"check":         true,
	"fmt":           true,
	"lsp":           true,
	"tools":         true,
	"build":    true,
	"upgrade":  true,
	"plan":     true,
	"status":   true,
	"doctor":   true,
	"history":       true,
	"rollback":      true,
	"lock":          true,
	"update":        true,
	"migrate-state": true,
	"_runtime":      true,
}
