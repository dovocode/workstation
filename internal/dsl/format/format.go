package format

import (
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/dsl/diag"
	"github.com/dovocode/workstation/internal/dsl/parser"
)

// Source formats a .ws source string canonically, returning any syntax diagnostics without rewriting on error.
func Source(file, src string) (string, *diag.Bag) {
	bag := &diag.Bag{}
	f := parser.Parse(file, src, bag)
	if bag.HasErrors() {
		return "", bag
	}
	w := &writer{}
	w.writeFile(f)
	return w.buf.String(), bag
}

type writer struct {
	buf strings.Builder
}

func (w *writer) ind(depth int) {
	for i := 0; i < depth; i++ {
		w.buf.WriteString("  ")
	}
}

func (w *writer) writeComments(comments []string, depth int) {
	for _, c := range comments {
		w.ind(depth)
		w.buf.WriteString(c)
		w.buf.WriteByte('\n')
	}
}

func (w *writer) writeFile(f *ast.File) {
	for i, stmt := range f.Stmts {
		if i > 0 {
			w.buf.WriteByte('\n')
		}
		w.writeStmt(stmt, 0)
	}
	if len(f.Trailing) > 0 {
		if len(f.Stmts) > 0 {
			w.buf.WriteByte('\n')
		}
		w.writeComments(f.Trailing, 0)
	}
}

func (w *writer) writeStmt(stmt ast.Stmt, depth int) {
	w.writeComments(stmt.GetComments(), depth)
	switch s := stmt.(type) {
	case *ast.WorkstationStmt:
		w.ind(depth)
		w.buf.WriteString("workstation")
		if s.IDExpr != nil {
			w.buf.WriteByte(' ')
			w.writeExpr(s.IDExpr, depth)
		}
		w.buf.WriteString(" {\n")
		w.writeFieldsAndBlocks(s.Fields, s.Blocks, depth+1)
		w.ind(depth)
		w.buf.WriteString("}\n")

	case *ast.ImportStmt:
		w.ind(depth)
		fmt.Fprintf(&w.buf, "import %s", quoteString(s.Path))
		if s.Guard != nil {
			w.buf.WriteByte(' ')
			w.writeGuard(*s.Guard, depth)
		}
		if len(s.Fields) > 0 {
			w.buf.WriteString(" {\n")
			w.writeFieldsAndBlocks(s.Fields, nil, depth+1)
			w.ind(depth)
			w.buf.WriteString("}\n")
		} else {
			w.buf.WriteByte('\n')
		}

	case *ast.ParamStmt:
		w.ind(depth)
		fmt.Fprintf(&w.buf, "param %s: ", s.Name)
		w.writeTypeRef(s.Type)
		if s.Default != nil {
			w.buf.WriteString(" = ")
			w.writeExpr(s.Default, depth)
		}
		w.buf.WriteByte('\n')

	case *ast.UseStmt:
		w.ind(depth)
		fmt.Fprintf(&w.buf, "use %s", quoteString(s.Path))
		if s.Guard != nil {
			w.buf.WriteByte(' ')
			w.writeGuard(*s.Guard, depth)
		}
		if len(s.Fields) > 0 || len(s.Blocks) > 0 {
			w.buf.WriteString(" {\n")
			w.writeFieldsAndBlocks(s.Fields, s.Blocks, depth+1)
			w.ind(depth)
			w.buf.WriteString("}\n")
		} else {
			w.buf.WriteByte('\n')
		}

	case *ast.ExtensionStmt:
		w.ind(depth)
		w.buf.WriteString("extension ")
		w.writeExpr(s.Name, depth)
		w.buf.WriteString(" {\n")
		w.writeFields(s.Fields, depth+1)
		w.ind(depth)
		w.buf.WriteString("}\n")

	case *ast.ExtResourceStmt:
		w.ind(depth)
		w.writeExtResourceInline(s, depth)

	case *ast.LetStmt:
		w.ind(depth)
		fmt.Fprintf(&w.buf, "let %s", s.Name)
		if s.Type != nil {
			w.buf.WriteString(": ")
			w.writeTypeRef(*s.Type)
		}
		w.buf.WriteString(" = ")
		if s.Resource != nil {
			w.writeStmtInline(s.Resource, depth)
		} else {
			w.writeExpr(s.Value, depth)
			w.buf.WriteByte('\n')
		}

	case *ast.OnStmt:
		w.ind(depth)
		w.writeGuard(s.Guard, depth)
		w.buf.WriteString(" {\n")
		for i, child := range s.Body {
			if i > 0 {
				w.buf.WriteByte('\n')
			}
			w.writeStmt(child, depth+1)
		}
		w.ind(depth)
		w.buf.WriteString("}\n")

	case *ast.WhenStmt:
		w.ind(depth)
		w.buf.WriteString("when ")
		w.writeExpr(s.Cond, depth)
		w.buf.WriteString(" {\n")
		for i, child := range s.Body {
			if i > 0 {
				w.buf.WriteByte('\n')
			}
			w.writeStmt(child, depth+1)
		}
		w.ind(depth)
		w.buf.WriteString("}\n")

	case *ast.ToolsStmt:
		w.ind(depth)
		w.writeToolsInline(s, depth)

	case *ast.EditorExtensionsStmt:
		w.ind(depth)
		w.writeEditorExtensionsInline(s, depth)

	case *ast.FileStmt:
		w.ind(depth)
		w.writeFileInline(s, depth)

	case *ast.ShellStmt:
		w.ind(depth)
		w.writeShellInline(s, depth)

	case *ast.SymlinkStmt:
		w.ind(depth)
		w.writeSymlinkInline(s, depth)

	case *ast.ResourceBlockStmt:
		w.ind(depth)
		w.writeResourceBlockInline(s, depth)

	case *ast.TaskStmt:
		w.ind(depth)
		if s.Override {
			w.buf.WriteString("override ")
		}
		w.buf.WriteString("task ")
		w.writeExpr(s.Name, depth)
		if s.Expr != nil {
			w.buf.WriteString(" = ")
			w.writeExpr(s.Expr, depth)
			w.buf.WriteByte('\n')
		} else {
			w.buf.WriteString(" {\n")
			w.writeFieldsAndBlocks(s.Fields, s.Blocks, depth+1)
			w.ind(depth)
			w.buf.WriteString("}\n")
		}

	case *ast.AliasStmt:
		w.ind(depth)
		fmt.Fprintf(&w.buf, "alias %s = ", formatKey(s.Name, false))
		w.writeExpr(s.Target, depth)
		w.buf.WriteByte('\n')

	case *ast.AfterApplyStmt:
		w.ind(depth)
		w.buf.WriteString("after_apply {\n")
		w.writeFields(s.Fields, depth+1)
		w.ind(depth)
		w.buf.WriteString("}\n")
	}
}

func (w *writer) writeStmtInline(stmt ast.Stmt, depth int) {
	switch s := stmt.(type) {
	case *ast.ToolsStmt:
		w.writeToolsInline(s, depth)
	case *ast.EditorExtensionsStmt:
		w.writeEditorExtensionsInline(s, depth)
	case *ast.FileStmt:
		w.writeFileInline(s, depth)
	case *ast.ShellStmt:
		w.writeShellInline(s, depth)
	case *ast.SymlinkStmt:
		w.writeSymlinkInline(s, depth)
	case *ast.ResourceBlockStmt:
		w.writeResourceBlockInline(s, depth)
	case *ast.ExtResourceStmt:
		w.writeExtResourceInline(s, depth)
	}
}

func (w *writer) writeExtResourceInline(s *ast.ExtResourceStmt, depth int) {
	if s.Override {
		w.buf.WriteString("override ")
	}
	fmt.Fprintf(&w.buf, "ext %s.%s ", s.Extension, s.Type)
	w.writeExpr(s.Name, depth)
	if len(s.Fields) > 0 {
		w.buf.WriteString(" {\n")
		w.writeFields(s.Fields, depth+1)
		w.ind(depth)
		w.buf.WriteString("}")
	}
	w.buf.WriteByte('\n')
}

func (w *writer) writeToolsInline(s *ast.ToolsStmt, depth int) {
	if s.Override {
		w.buf.WriteString("override ")
	}
	fmt.Fprintf(&w.buf, "tools %s ", s.Manager)
	w.writeExpr(s.Packages, depth)
	if len(s.Fields) > 0 {
		w.buf.WriteString(" {\n")
		w.writeFields(s.Fields, depth+1)
		w.ind(depth)
		w.buf.WriteString("}")
	}
	w.buf.WriteByte('\n')
}

func (w *writer) writeEditorExtensionsInline(s *ast.EditorExtensionsStmt, depth int) {
	if s.Override {
		w.buf.WriteString("override ")
	}
	fmt.Fprintf(&w.buf, "editor_extensions %s ", s.Editor)
	w.writeExpr(s.Extensions, depth)
	if len(s.Fields) > 0 {
		w.buf.WriteString(" {\n")
		w.writeFields(s.Fields, depth+1)
		w.ind(depth)
		w.buf.WriteString("}")
	}
	w.buf.WriteByte('\n')
}

func (w *writer) writeFileInline(s *ast.FileStmt, depth int) {
	if s.Override {
		w.buf.WriteString("override ")
	}
	fmt.Fprintf(&w.buf, "file %s ", s.Format)
	w.writeExpr(s.Target, depth)
	w.buf.WriteString(" {\n")
	w.writeFieldsAndBlocks(s.Fields, s.Blocks, depth+1)
	w.ind(depth)
	w.buf.WriteString("}\n")
}

func (w *writer) writeSymlinkInline(s *ast.SymlinkStmt, depth int) {
	if s.Override {
		w.buf.WriteString("override ")
	}
	w.buf.WriteString("symlink ")
	w.writeExpr(s.Source, depth)
	w.buf.WriteString(" -> ")
	w.writeExpr(s.Target, depth)
	if len(s.Fields) > 0 {
		w.buf.WriteString(" {\n")
		w.writeFields(s.Fields, depth+1)
		w.ind(depth)
		w.buf.WriteString("}")
	}
	w.buf.WriteByte('\n')
}

func (w *writer) writeShellInline(s *ast.ShellStmt, depth int) {
	if s.Override {
		w.buf.WriteString("override ")
	}
	fmt.Fprintf(&w.buf, "shell %s {\n", s.Target)
	if len(s.Fields) > 0 {
		w.writeFields(s.Fields, depth+1)
		if len(s.Body) > 0 {
			w.buf.WriteByte('\n')
		}
	}
	for _, item := range s.Body {
		w.writeShellItem(item, depth+1)
	}
	w.ind(depth)
	w.buf.WriteString("}\n")
}

func (w *writer) writeShellItem(item ast.ShellItem, depth int) {
	w.writeComments(item.Comments, depth)
	w.ind(depth)
	switch item.Kind {
	case "export", "assign", "alias":
		fmt.Fprintf(&w.buf, "%s %s = ", item.Kind, item.Name)
		w.writeExpr(item.Expr, depth)
		w.buf.WriteByte('\n')
	case "unset", "prepend_path", "keep_path_first", "setopt", "raw":
		fmt.Fprintf(&w.buf, "%s ", item.Kind)
		w.writeExpr(item.Expr, depth)
		w.buf.WriteByte('\n')
	case "eval":
		w.buf.WriteString("eval ")
		w.writeExpr(item.Expr, depth)
		if item.Args != nil {
			w.buf.WriteByte(' ')
			w.writeExpr(item.Args, depth)
		}
		for _, f := range item.Fields {
			fmt.Fprintf(&w.buf, " %s = ", f.Key)
			w.writeExpr(f.Value, depth)
		}
		w.buf.WriteByte('\n')
	case "source":
		w.buf.WriteString("source ")
		w.writeExpr(item.Expr, depth)
		for _, f := range item.Fields {
			fmt.Fprintf(&w.buf, " %s = ", f.Key)
			w.writeExpr(f.Value, depth)
		}
		w.buf.WriteByte('\n')
	case "if":
		w.buf.WriteString("if ")
		w.writeExpr(item.Cond, depth)
		w.buf.WriteString(" {\n")
		for _, child := range item.Body {
			w.writeShellItem(child, depth+1)
		}
		w.ind(depth)
		w.buf.WriteString("}\n")
	}
}

func (w *writer) writeResourceBlockInline(s *ast.ResourceBlockStmt, depth int) {
	if s.Override {
		w.buf.WriteString("override ")
	}
	w.buf.WriteString(s.Kind)
	if s.SubKind != "" {
		w.buf.WriteByte(' ')
		w.buf.WriteString(s.SubKind)
	}
	w.buf.WriteByte(' ')
	w.writeExpr(s.Name, depth)
	w.buf.WriteString(" {\n")
	w.writeFieldsAndBlocks(s.Fields, s.Blocks, depth+1)
	w.ind(depth)
	w.buf.WriteString("}\n")
}

func (w *writer) writeGuard(g ast.Guard, depth int) {
	if g.Kind == "machine" {
		w.buf.WriteString("on machine ")
		w.writeExpr(g.Machine, depth)
		return
	}
	fmt.Fprintf(&w.buf, "on %s", g.Kind)
}

func (w *writer) writeTypeRef(ref ast.TypeRef) {
	w.buf.WriteString(ref.Name)
	if len(ref.Args) > 0 {
		w.buf.WriteByte('[')
		for i, a := range ref.Args {
			if i > 0 {
				w.buf.WriteString(", ")
			}
			w.writeTypeRef(a)
		}
		w.buf.WriteByte(']')
	}
}

func (w *writer) writeFieldsAndBlocks(fields []ast.Field, blocks []ast.SubBlock, depth int) {
	if len(fields) > 0 {
		w.writeFields(fields, depth)
	}
	for i, blk := range blocks {
		if i > 0 || len(fields) > 0 {
			w.buf.WriteByte('\n')
		}
		w.writeComments(blk.Comments, depth)
		w.ind(depth)
		w.buf.WriteString(blk.Name)
		if blk.Label != "" {
			w.buf.WriteByte(' ')
			w.buf.WriteString(quoteString(blk.Label))
		}
		w.buf.WriteString(" {\n")
		w.writeFieldsAndBlocks(blk.Fields, blk.Blocks, depth+1)
		w.ind(depth)
		w.buf.WriteString("}\n")
	}
}

func (w *writer) writeFields(fields []ast.Field, depth int) {
	maxKey := 0
	for _, f := range fields {
		k := formatKey(f.Key, f.Quoted)
		if len(k) > maxKey {
			maxKey = len(k)
		}
	}
	for _, f := range fields {
		w.writeComments(f.Comments, depth)
		w.ind(depth)
		k := formatKey(f.Key, f.Quoted)
		w.buf.WriteString(k)
		w.buf.WriteString(strings.Repeat(" ", maxKey-len(k)))
		w.buf.WriteString(" = ")
		w.writeExpr(f.Value, depth)
		w.buf.WriteByte('\n')
	}
}

func (w *writer) writeExpr(expr ast.Expr, depth int) {
	switch e := expr.(type) {
	case *ast.StringLit:
		if e.Raw {
			w.buf.WriteString("\"\"\"\n")
			for _, line := range strings.Split(e.Value, "\n") {
				if line != "" {
					w.ind(depth + 1)
					w.buf.WriteString(line)
				}
				w.buf.WriteByte('\n')
			}
			w.ind(depth)
			w.buf.WriteString("\"\"\"")
			return
		}
		if len(e.Parts) > 0 {
			w.buf.WriteByte('"')
			for _, part := range e.Parts {
				if !part.IsExpr {
					w.buf.WriteString(escapeStringBody(part.Text))
				} else {
					w.buf.WriteString("${")
					w.writeExpr(part.Expr, depth)
					w.buf.WriteByte('}')
				}
			}
			w.buf.WriteByte('"')
			return
		}
		w.buf.WriteString(quoteString(e.Value))

	case *ast.IntLit:
		w.buf.WriteString(e.Raw)

	case *ast.OctalLit:
		w.buf.WriteString(e.Raw)

	case *ast.BoolLit:
		if e.Value {
			w.buf.WriteString("true")
		} else {
			w.buf.WriteString("false")
		}

	case *ast.NullLit:
		w.buf.WriteString("null")

	case *ast.IdentExpr:
		w.buf.WriteString(e.Name)

	case *ast.MemberExpr:
		w.writeExpr(e.Object, depth)
		w.buf.WriteByte('.')
		w.buf.WriteString(e.Field)

	case *ast.CallExpr:
		w.writeExpr(e.Callee, depth)
		w.buf.WriteByte('(')
		first := true
		for _, a := range e.Args {
			if !first {
				w.buf.WriteString(", ")
			}
			first = false
			w.writeExpr(a, depth)
		}
		for _, f := range e.Named {
			if !first {
				w.buf.WriteString(", ")
			}
			first = false
			fmt.Fprintf(&w.buf, "%s = ", f.Key)
			w.writeExpr(f.Value, depth)
		}
		w.buf.WriteByte(')')

	case *ast.ListExpr:
		w.buf.WriteByte('[')
		for i, item := range e.Items {
			if i > 0 {
				w.buf.WriteString(", ")
			}
			w.writeExpr(item, depth)
		}
		w.buf.WriteByte(']')

	case *ast.MapExpr:
		if len(e.Entries) == 0 {
			w.buf.WriteString("{}")
			return
		}
		if len(e.Entries) == 1 && len(e.Entries[0].Comments) == 0 && isSimpleExpr(e.Entries[0].Value) {
			entry := e.Entries[0]
			fmt.Fprintf(&w.buf, "{ %s = ", formatKey(entry.Key, entry.Quoted))
			w.writeExpr(entry.Value, depth)
			w.buf.WriteString(" }")
			return
		}
		w.buf.WriteString("{\n")
		maxKey := 0
		for _, entry := range e.Entries {
			k := formatKey(entry.Key, entry.Quoted)
			if len(k) > maxKey {
				maxKey = len(k)
			}
		}
		for _, entry := range e.Entries {
			w.writeComments(entry.Comments, depth+1)
			w.ind(depth + 1)
			k := formatKey(entry.Key, entry.Quoted)
			w.buf.WriteString(k)
			w.buf.WriteString(strings.Repeat(" ", maxKey-len(k)))
			w.buf.WriteString(" = ")
			w.writeExpr(entry.Value, depth+1)
			w.buf.WriteByte('\n')
		}
		w.ind(depth)
		w.buf.WriteByte('}')

	case *ast.UnaryExpr:
		w.buf.WriteString(e.Op)
		if e.Op == "not" {
			w.buf.WriteByte(' ')
		}
		w.writeExpr(e.Expr, depth)

	case *ast.BinaryExpr:
		w.writeExpr(e.Left, depth)
		fmt.Fprintf(&w.buf, " %s ", e.Op)
		w.writeExpr(e.Right, depth)
	}
}

func isSimpleExpr(e ast.Expr) bool {
	switch e.(type) {
	case *ast.StringLit, *ast.IntLit, *ast.OctalLit, *ast.BoolLit, *ast.NullLit, *ast.IdentExpr, *ast.MemberExpr:
		if s, ok := e.(*ast.StringLit); ok && s.Raw {
			return false
		}
		return true
	default:
		return false
	}
}

func formatKey(key string, quoted bool) string {
	if !quoted && isBareIdent(key) {
		return key
	}
	return quoteString(key)
}

func isBareIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_') {
				return false
			}
		} else {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
				return false
			}
		}
	}
	return true
}

func quoteString(s string) string {
	return `"` + escapeStringBody(s) + `"`
}

func escapeStringBody(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		"${", `\${`,
		"\n", `\n`,
		"\r", `\r`,
		"\t", `\t`,
	)
	return r.Replace(s)
}
