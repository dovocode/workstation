(workstation_statement
  "workstation" @context
  name: (string)? @name) @item

(import_statement
  "import" @context
  path: (string) @name) @item

(use_statement
  "use" @context
  path: (string) @name) @item

(param_statement
  "param" @context
  name: (identifier) @name) @item

(let_statement
  "let" @context
  name: (identifier) @name) @item

(on_statement
  (guard) @name) @item

(when_statement
  "when" @context
  condition: (_) @name) @item

(tools_statement
  "tools" @context
  manager: (identifier) @name) @item

(editor_extensions_statement
  "editor_extensions" @context
  editor: (identifier) @name) @item

(file_statement
  "file" @context
  format: (identifier) @context
  target: (_) @name) @item

(shell_statement
  "shell" @context
  target: (identifier) @name) @item

(symlink_statement
  "symlink" @context
  target: (_) @name) @item

(provision_statement
  "provision" @context
  operation: (identifier) @context
  name: (_) @name) @item

(named_resource_statement
  kind: (resource_kind) @context
  name: (_) @name) @item

(task_statement
  "task" @context
  name: (_) @name) @item

(alias_statement
  "alias" @context
  name: (_) @name) @item

(after_apply_statement
  "after_apply" @name) @item
