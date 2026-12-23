/**
 * @file Tree-sitter grammar for the Workstation DSL (.ws)
 * @author Dominic Vonk <dominic@dovocode.com>
 * @license MIT
 */

/// <reference types="tree-sitter-cli/dsl" />
// @ts-check

const NAMED_RESOURCE_KINDS = [
  "launch_agent",
  "systemd_service",
  "custom_tool",
  "download",
  "git_repo",
  "llama_swap",
  "mcp_server",
  "agent_tools",
  "ssh_config",
  "git_config",
  "netbird",
  "tailscale",
  "lima",
  "firecracker",
  "microsandbox",
  "microvm",
  "android_emulator",
  "ios_simulator",
  "npm_health",
];

module.exports = grammar({
  name: "workstation",

  extras: ($) => [/\s/, $.comment],

  word: ($) => $.identifier,

  conflicts: ($) => [
    [$.import_statement],
    [$.use_statement],
  ],

  rules: {
    source_file: ($) => repeat($._statement),

    comment: ($) => token(seq("//", /[^\n]*/)),

    _statement: ($) =>
      choice(
        $.workstation_statement,
        $.import_statement,
        $.use_statement,
        $.param_statement,
        $.extension_statement,
        $.let_statement,
        $.on_statement,
        $.when_statement,
        $._resource_statement,
        $.task_statement,
        $.alias_statement,
        $.after_apply_statement
      ),

    _resource_statement: ($) =>
      choice(
        $.tools_statement,
        $.editor_extensions_statement,
        $.file_statement,
        $.shell_statement,
        $.symlink_statement,
        $.provision_statement,
        $.ext_statement,
        $.named_resource_statement
      ),

    workstation_statement: ($) =>
      seq(
        "workstation",
        optional(field("name", $.string)),
        field("body", $.block)
      ),

    import_statement: ($) =>
      seq(
        "import",
        field("path", $.string),
        optional(field("guard", $.guard)),
        optional(field("options", $.block))
      ),

    use_statement: ($) =>
      seq(
        "use",
        field("path", $.string),
        optional(field("guard", $.guard)),
        optional(field("options", $.block))
      ),

    guard: ($) =>
      seq(
        "on",
        choice(
          field("target", alias(choice("darwin", "linux"), $.guard_target)),
          seq(
            field("target", alias("machine", $.guard_target)),
            field("machine", $._expression)
          )
        )
      ),

    on_statement: ($) =>
      seq(field("guard", $.guard), field("body", $.statement_block)),

    when_statement: ($) =>
      seq(
        "when",
        field("condition", $._expression),
        field("body", $.statement_block)
      ),

    statement_block: ($) => seq("{", repeat($._statement), "}"),

    param_statement: ($) =>
      seq(
        "param",
        field("name", $.identifier),
        ":",
        field("type", $.type_ref),
        optional(seq("=", field("default", $._expression)))
      ),

    let_statement: ($) =>
      seq(
        "let",
        field("name", $.identifier),
        optional(seq(":", field("type", $.type_ref))),
        "=",
        field("value", choice($._resource_statement, $._expression))
      ),

    type_ref: ($) =>
      seq(
        field("name", $.identifier),
        optional(
          seq(
            "[",
            $.type_ref,
            repeat(seq(",", $.type_ref)),
            optional(","),
            "]"
          )
        )
      ),

    extension_statement: ($) =>
      seq("extension", field("name", $._expression), field("body", $.block)),

    ext_statement: ($) =>
      seq(
        optional("override"),
        "ext",
        field("extension", $.identifier),
        ".",
        field("resource_type", $.identifier),
        field("name", $._expression),
        optional(field("body", $.block))
      ),

    tools_statement: ($) =>
      seq(
        optional("override"),
        "tools",
        field("manager", $.identifier),
        field("packages", $._expression),
        optional(field("options", $.block))
      ),

    editor_extensions_statement: ($) =>
      seq(
        optional("override"),
        "editor_extensions",
        field("editor", $.identifier),
        field("extensions", $._expression),
        optional(field("options", $.block))
      ),

    file_statement: ($) =>
      seq(
        optional("override"),
        "file",
        field("format", $.identifier),
        field("target", $._expression),
        field("body", $.block)
      ),

    symlink_statement: ($) =>
      seq(
        optional("override"),
        "symlink",
        field("source", $._expression),
        "->",
        field("target", $._expression),
        optional(field("options", $.block))
      ),

    provision_statement: ($) =>
      seq(
        optional("override"),
        "provision",
        field("operation", $.identifier),
        field("name", $._expression),
        field("body", $.block)
      ),

    named_resource_statement: ($) =>
      seq(
        optional("override"),
        field("kind", alias(choice(...NAMED_RESOURCE_KINDS), $.resource_kind)),
        field("name", $._expression),
        field("body", $.block)
      ),

    task_statement: ($) =>
      seq(
        optional("override"),
        "task",
        field("name", $._expression),
        choice(seq("=", field("expr", $._expression)), field("body", $.block))
      ),

    alias_statement: ($) =>
      seq(
        "alias",
        field("name", choice($.identifier, $.string)),
        "=",
        field("target", $._expression)
      ),

    after_apply_statement: ($) => seq("after_apply", field("body", $.block)),

    shell_statement: ($) =>
      seq(
        optional("override"),
        "shell",
        field("target", $.identifier),
        field("body", $.shell_block)
      ),

    shell_block: ($) => seq("{", repeat(choice($.field, $._shell_item)), "}"),

    _shell_item: ($) =>
      choice(
        $.shell_if_statement,
        $.shell_binding_statement,
        $.shell_directive_statement,
        $.shell_eval_statement,
        $.shell_source_statement
      ),

    shell_if_statement: ($) =>
      seq("if", field("condition", $._expression), field("body", $.shell_block)),

    shell_binding_statement: ($) =>
      seq(
        field(
          "directive",
          alias(choice("export", "assign", "alias"), $.shell_directive)
        ),
        field("name", choice($.identifier, $.string)),
        "=",
        field("value", $._expression)
      ),

    shell_directive_statement: ($) =>
      seq(
        field(
          "directive",
          alias(
            choice("unset", "prepend_path", "keep_path_first", "setopt", "raw"),
            $.shell_directive
          )
        ),
        field("value", $._expression)
      ),

    shell_eval_statement: ($) =>
      seq(
        field("directive", alias("eval", $.shell_directive)),
        field("command", $._expression),
        optional(field("args", $.list_expr))
      ),

    shell_source_statement: ($) =>
      seq(
        field("directive", alias("source", $.shell_directive)),
        field("path", $._expression)
      ),

    block: ($) => seq("{", repeat(choice($.field, $.sub_block)), "}"),

    field: ($) =>
      seq(
        field("key", choice($._word, $.string)),
        "=",
        field("value", $._expression),
        optional(",")
      ),

    sub_block: ($) =>
      seq(
        field("name", $._word),
        optional(field("label", $.string)),
        field("body", $.block)
      ),

    _word: ($) =>
      choice(
        $.identifier,
        "workstation",
        "import",
        "let",
        "on",
        "when",
        "override",
        "if",
        "and",
        "or",
        "not"
      ),

    // Expressions

    _expression: ($) =>
      choice(
        $.binary_expr,
        $.unary_expr,
        $.member_expr,
        $.call_expr,
        $._primary_expression
      ),

    binary_expr: ($) =>
      choice(
        prec.left(
          1,
          seq(
            field("left", $._expression),
            field("operator", choice("||", "or")),
            field("right", $._expression)
          )
        ),
        prec.left(
          2,
          seq(
            field("left", $._expression),
            field("operator", choice("&&", "and")),
            field("right", $._expression)
          )
        ),
        prec.left(
          3,
          seq(
            field("left", $._expression),
            field("operator", choice("==", "!=")),
            field("right", $._expression)
          )
        )
      ),

    unary_expr: ($) =>
      prec.right(
        4,
        seq(
          field("operator", choice("!", "not", "-")),
          field("operand", $._expression)
        )
      ),

    member_expr: ($) =>
      prec.left(
        5,
        seq(
          field("object", $._expression),
          ".",
          field("property", $.identifier)
        )
      ),

    call_expr: ($) =>
      prec.left(
        5,
        seq(
          field("function", $._expression),
          "(",
          optional(
            seq(
              $._call_arg,
              repeat(seq(",", $._call_arg)),
              optional(",")
            )
          ),
          ")"
        )
      ),

    _call_arg: ($) => choice($.named_argument, $._expression),

    named_argument: ($) =>
      seq(field("name", $.identifier), "=", field("value", $._expression)),

    _primary_expression: ($) =>
      choice(
        $.string,
        $.raw_string,
        $.octal,
        $.integer,
        $.boolean,
        $.null,
        $.identifier,
        $.parenthesized_expr,
        $.list_expr,
        $.map_expr
      ),

    parenthesized_expr: ($) => seq("(", $._expression, ")"),

    list_expr: ($) => seq("[", repeat(seq($._expression, optional(","))), "]"),

    map_expr: ($) => seq("{", repeat($.field), "}"),

    // Literals

    string_content: ($) =>
      token.immediate(prec(1, /[^"\\$]+/)),

    _string_dollar: ($) =>
      alias(token.immediate("$"), $.string_content),

    string: ($) =>
      seq(
        '"',
        repeat(
          choice(
            $.interpolation,
            $.escape_sequence,
            $.string_content,
            $._string_dollar
          )
        ),
        '"'
      ),

    escape_sequence: ($) =>
      token.immediate(seq("\\", choice('"', "\\", "$", "n", "r", "t", /u\{[0-9a-fA-F]+\}/))),

    interpolation: ($) => seq("${", $._expression, "}"),

    raw_string: ($) =>
      token(seq('"""', repeat(choice(/[^"]+/, /"[^"]/, /""[^"]/)), '"""')),

    octal: ($) => token(/0[oO][0-7]+/),

    integer: ($) => token(/[0-9]+/),

    boolean: ($) => choice("true", "false"),

    null: ($) => "null",

    identifier: ($) => /[A-Za-z_][A-Za-z0-9_]*/,
  },
});
