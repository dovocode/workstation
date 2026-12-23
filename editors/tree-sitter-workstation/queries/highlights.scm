; Comments
(comment) @comment

; Strings and interpolations
(string) @string
(raw_string) @string
(escape_sequence) @string.escape

(interpolation
  "${" @punctuation.special
  "}" @punctuation.special)

; Numbers and literals
(integer) @number
(octal) @number
(boolean) @boolean
(null) @constant.builtin

; Top-level and control keywords
[
  "workstation"
  "import"
  "use"
  "on"
  "when"
  "if"
  "and"
  "or"
  "not"
] @keyword.control

[
  "let"
  "param"
  "override"
] @keyword.storage

[
  "extension"
  "ext"
  "tools"
  "editor_extensions"
  "file"
  "shell"
  "symlink"
  "provision"
  "task"
  "alias"
  "after_apply"
] @keyword

(resource_kind) @keyword
(guard_target) @constant.builtin
(shell_directive) @function.builtin

; Types
(type_ref
  name: (identifier) @type)

; Declarations & properties
(let_statement
  name: (identifier) @variable)

(param_statement
  name: (identifier) @variable.parameter)

(alias_statement
  name: (identifier) @function)

(shell_binding_statement
  name: (identifier) @variable)

(tools_statement
  manager: (identifier) @constant.builtin)

(editor_extensions_statement
  editor: (identifier) @constant.builtin)

(file_statement
  format: (identifier) @constant.builtin)

(shell_statement
  target: (identifier) @constant.builtin)

(provision_statement
  operation: (identifier) @constant.builtin)

(ext_statement
  extension: (identifier) @type
  resource_type: (identifier) @type)

(field
  key: (identifier) @property)

(sub_block
  name: (identifier) @property)

(named_argument
  name: (identifier) @variable.parameter)

; Member access & function calls
(member_expr
  object: (identifier) @variable.special
  (#any-of? @variable.special "ctx" "sh" "secret" "docker" "sbx" "cua" "microsandbox"))

(member_expr
  property: (identifier) @property)

(call_expr
  function: (identifier) @function.builtin
  (#any-of? @function.builtin "command_exists" "file_exists" "dir_exists" "empty" "read_json" "read_toml"))

(call_expr
  function: (identifier) @function)

(call_expr
  function: (member_expr
    property: (identifier) @function.method))

; Known enum values in field values
((identifier) @constant.builtin
  (#any-of? @constant.builtin
    "darwin" "linux" "machine" "system" "mise" "brew" "brew_cask" "apt" "dnf" "yum" "pacman" "flatpak" "mas"
    "dotenv" "json" "jsonc" "toml" "yaml" "inject"
    "zshenv" "zprofile" "zshrc" "bashrc" "bash_profile" "profile"
    "own" "adopt" "merge" "overwrite" "update" "ignore" "auto" "user"
    "xfs" "ext4" "btrfs" "lz4" "zstd" "lzo" "zlib" "aarch64" "x86_64"
    "on_failure" "always" "no" "inherit" "left" "right" "middle"
    "up" "down" "ps" "logs" "pull" "check"
    "brew_tap" "apt_repository" "copy_file" "macos_default" "macos_installer"
    "linger" "group_member" "service" "systemd" "launchd" "orb"))

; Operators
[
  "="
  "->"
  "&&"
  "||"
  "=="
  "!="
  "!"
  "-"
] @operator

; Punctuation
[
  "("
  ")"
  "["
  "]"
  "{"
  "}"
] @punctuation.bracket

[
  ","
  "."
  ":"
] @punctuation.delimiter
