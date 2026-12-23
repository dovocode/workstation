package parser

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/dsl/diag"
	"github.com/dovocode/workstation/internal/dsl/lexer"
)

// Parse parses a single .ws file into an AST, collecting all syntax errors in bag.
func Parse(file, src string, bag *diag.Bag) *ast.File {
	tokens := lexer.Lex(file, src, bag)
	p := &parser{file: file, src: src, tokens: tokens, bag: bag}
	return p.parseFile()
}

type parser struct {
	file   string
	src    string
	tokens []lexer.Token
	pos    int
	bag    *diag.Bag
}

func (p *parser) cur() lexer.Token {
	if p.pos >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[p.pos]
}

func (p *parser) peek(offset int) lexer.Token {
	idx := p.pos + offset
	if idx >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[idx]
}

func (p *parser) advance() lexer.Token {
	tok := p.cur()
	if p.pos < len(p.tokens)-1 {
		p.pos++
	}
	return tok
}

func (p *parser) skipNewlines() {
	for p.cur().Kind == lexer.Newline {
		p.advance()
	}
}

func (p *parser) collectLeadingComments() []string {
	var comments []string
	for {
		switch p.cur().Kind {
		case lexer.Newline:
			p.advance()
		case lexer.Comment:
			comments = append(comments, p.cur().Text)
			p.advance()
		default:
			return comments
		}
	}
}

func (p *parser) skipNoise() {
	for p.cur().Kind == lexer.Newline || p.cur().Kind == lexer.Comment {
		p.advance()
	}
}

func (p *parser) expect(kind lexer.Kind, hint string) (lexer.Token, bool) {
	if p.cur().Kind == kind {
		return p.advance(), true
	}
	p.bag.Add(p.cur().Span, "E1001", fmt.Sprintf("expected %s, got %s", kind, p.cur().Kind), hint)
	return p.cur(), false
}

func (p *parser) isWordToken(kind lexer.Kind) bool {
	switch kind {
	case lexer.Ident,
		lexer.KwWorkstation, lexer.KwImport, lexer.KwLet,
		lexer.KwOn, lexer.KwWhen, lexer.KwOverride, lexer.KwIf,
		lexer.KwAnd, lexer.KwOr, lexer.KwNot:
		return true
	default:
		return false
	}
}

func (p *parser) syncLine() {
	start := p.pos
	for p.cur().Kind != lexer.EOF && p.cur().Kind != lexer.Newline && p.cur().Kind != lexer.RBrace {
		p.advance()
	}
	if p.cur().Kind == lexer.Newline {
		p.advance()
	} else if p.pos == start && p.cur().Kind != lexer.EOF {
		// Always guarantee forward progress on unexpected closing delimiters.
		p.advance()
	}
}

func (p *parser) parseFile() *ast.File {
	f := &ast.File{Path: p.file}
	for {
		comments := p.collectLeadingComments()
		if p.cur().Kind == lexer.EOF {
			f.Trailing = comments
			break
		}
		stmt := p.parseStmt()
		if stmt != nil {
			stmt.SetComments(comments)
			f.Stmts = append(f.Stmts, stmt)
		} else {
			p.syncLine()
		}
	}
	return f
}

func (p *parser) parseStmtBlock() []ast.Stmt {
	var stmts []ast.Stmt
	if _, ok := p.expect(lexer.LBrace, "open block with '{'"); !ok {
		return nil
	}
	for {
		comments := p.collectLeadingComments()
		if p.cur().Kind == lexer.RBrace || p.cur().Kind == lexer.EOF {
			break
		}
		stmt := p.parseStmt()
		if stmt != nil {
			stmt.SetComments(comments)
			stmts = append(stmts, stmt)
		} else {
			p.syncLine()
		}
	}
	p.expect(lexer.RBrace, "close block with '}'")
	return stmts
}

func (p *parser) parseStmt() ast.Stmt {
	tok := p.cur()
	switch tok.Kind {
	case lexer.KwWorkstation:
		return p.parseWorkstation()
	case lexer.KwImport:
		return p.parseImport()
	case lexer.KwLet:
		return p.parseLet()
	case lexer.KwOn:
		return p.parseOn()
	case lexer.KwWhen:
		return p.parseWhen()
	case lexer.KwOverride:
		p.advance()
		return p.parseResourceOrTask(true, tok.Span)
	case lexer.Ident:
		return p.parseResourceOrTask(false, tok.Span)
	default:
		p.bag.Add(tok.Span, "E1002", fmt.Sprintf("unexpected %s at start of statement", tok.Kind), "")
		return nil
	}
}

func (p *parser) parseWorkstation() ast.Stmt {
	start := p.advance() // workstation
	stmt := &ast.WorkstationStmt{}
	stmt.Span = start.Span
	if p.cur().Kind == lexer.String {
		expr := p.parseExpr()
		stmt.IDExpr = expr
		if sl, ok := expr.(*ast.StringLit); ok && len(sl.Parts) == 0 {
			stmt.ID = sl.Value
		}
	}
	fields, blocks, endSpan := p.parseBlockBody()
	stmt.Fields = fields
	stmt.Blocks = blocks
	stmt.Span.EndLine = endSpan.EndLine
	stmt.Span.EndCol = endSpan.EndCol
	return stmt
}

func (p *parser) parseImport() ast.Stmt {
	start := p.advance() // import
	pathTok, ok := p.expect(lexer.String, `specify a .ws file path or remote URL, e.g. import "./macos.ws" or import "github:org/repo/base.ws@v1.0.0"`)
	if !ok {
		return nil
	}
	pathVal, err := unescapeSimpleString(pathTok.Text)
	if err != nil {
		p.bag.Add(pathTok.Span, "E1003", err.Error(), "")
		return nil
	}
	stmt := &ast.ImportStmt{Path: pathVal}
	stmt.Span = mergeSpan(start.Span, pathTok.Span)
	if p.cur().Kind == lexer.KwOn {
		g, ok := p.parseGuard()
		if ok {
			stmt.Guard = &g
			stmt.Span = mergeSpan(stmt.Span, g.Span)
		}
	}
	if p.cur().Kind == lexer.LBrace {
		fields, blocks, endSpan := p.parseBlockBody()
		for _, blk := range blocks {
			p.bag.Add(blk.Span, "E1002", fmt.Sprintf("unexpected nested block %q in import options", blk.Name), "import options only accept fields such as sha256")
		}
		stmt.Fields = fields
		stmt.Span = mergeSpan(stmt.Span, endSpan)
	}
	return stmt
}

func (p *parser) parseGuard() (ast.Guard, bool) {
	onTok := p.advance() // on
	tok := p.cur()
	if tok.Kind != lexer.Ident {
		p.bag.Add(tok.Span, "E1004", fmt.Sprintf("expected 'darwin', 'linux', or 'machine' after 'on', got %s", tok.Kind), "")
		return ast.Guard{}, false
	}
	switch tok.Text {
	case "darwin", "linux":
		p.advance()
		return ast.Guard{Span: mergeSpan(onTok.Span, tok.Span), Kind: tok.Text}, true
	case "machine":
		p.advance()
		expr := p.parseExpr()
		if expr == nil {
			return ast.Guard{}, false
		}
		return ast.Guard{Span: mergeSpan(onTok.Span, expr.GetSpan()), Kind: "machine", Machine: expr}, true
	default:
		p.bag.Add(tok.Span, "E1004", fmt.Sprintf("unknown guard target %q", tok.Text), "use 'on darwin', 'on linux', or 'on machine \"name\"'")
		return ast.Guard{}, false
	}
}

func (p *parser) parseOn() ast.Stmt {
	g, ok := p.parseGuard()
	if !ok {
		return nil
	}
	body := p.parseStmtBlock()
	stmt := &ast.OnStmt{Guard: g, Body: body}
	stmt.Span = g.Span
	return stmt
}

func (p *parser) parseWhen() ast.Stmt {
	start := p.advance() // when
	cond := p.parseExpr()
	if cond == nil {
		return nil
	}
	body := p.parseStmtBlock()
	stmt := &ast.WhenStmt{Cond: cond, Body: body}
	stmt.Span = mergeSpan(start.Span, cond.GetSpan())
	return stmt
}

func (p *parser) parseLet() ast.Stmt {
	start := p.advance() // let
	nameTok, ok := p.expect(lexer.Ident, "provide a variable name after 'let'")
	if !ok {
		return nil
	}
	stmt := &ast.LetStmt{Name: nameTok.Text}
	stmt.Span = start.Span
	if p.cur().Kind == lexer.Colon {
		p.advance()
		tref, ok := p.parseTypeRef()
		if ok {
			stmt.Type = &tref
		}
	}
	if _, ok := p.expect(lexer.Assign, "use '=' to assign a value"); !ok {
		return nil
	}
	if p.looksLikeResourceDecl() {
		override := false
		rStart := p.cur().Span
		if p.cur().Kind == lexer.KwOverride {
			override = true
			p.advance()
		}
		res := p.parseResourceOnly(override, rStart)
		if res == nil {
			return nil
		}
		stmt.Resource = res
		stmt.Span = mergeSpan(start.Span, res.GetSpan())
		return stmt
	}
	val := p.parseExpr()
	if val == nil {
		return nil
	}
	stmt.Value = val
	stmt.Span = mergeSpan(start.Span, val.GetSpan())
	return stmt
}

func (p *parser) parseTypeRef() (ast.TypeRef, bool) {
	tok, ok := p.expect(lexer.Ident, "expected type name (string, int, octal, bool, null, any, list, map)")
	if !ok {
		return ast.TypeRef{}, false
	}
	ref := ast.TypeRef{Span: tok.Span, Name: tok.Text}
	if p.cur().Kind == lexer.LBrack {
		p.advance()
		for p.cur().Kind != lexer.RBrack && p.cur().Kind != lexer.EOF {
			arg, ok := p.parseTypeRef()
			if !ok {
				return ref, false
			}
			ref.Args = append(ref.Args, arg)
			if p.cur().Kind == lexer.Comma {
				p.advance()
			} else {
				break
			}
		}
		end, ok := p.expect(lexer.RBrack, "close type argument list with ']'")
		if ok {
			ref.Span = mergeSpan(ref.Span, end.Span)
		}
	}
	return ref, true
}

func (p *parser) looksLikeResourceDecl() bool {
	offset := 0
	if p.peek(0).Kind == lexer.KwOverride {
		offset = 1
	}
	t0 := p.peek(offset)
	if t0.Kind != lexer.Ident {
		return false
	}
	t1 := p.peek(offset + 1)
	switch t0.Text {
	case "tools", "editor_extensions", "file", "shell", "provision", "ext":
		return t1.Kind == lexer.Ident
	case "symlink", "launch_agent", "systemd_service", "custom_tool",
		"download", "git_repo", "llama_swap", "mcp_server", "agent_tools",
		"ssh_config", "git_config", "netbird", "tailscale",
		"lima", "firecracker", "microsandbox", "microvm",
		"android_emulator", "ios_simulator", "npm_health":
		// Distinguish `microsandbox.exec(...)` expression from `microsandbox "name" { ... }` resource
		return t1.Kind != lexer.Dot && t1.Kind != lexer.LParen && t1.Kind != lexer.EOF && t1.Kind != lexer.Newline
	default:
		return false
	}
}

func (p *parser) parseResourceOrTask(override bool, startSpan diag.Span) ast.Stmt {
	tok := p.cur()
	if tok.Kind != lexer.Ident {
		p.bag.Add(tok.Span, "E1005", fmt.Sprintf("expected declaration keyword, got %s", tok.Kind), "")
		return nil
	}
	switch tok.Text {
	case "param":
		if override {
			p.bag.Add(startSpan, "E1006", "'override' is not supported on param declarations", "")
		}
		return p.parseParam()
	case "use":
		if override {
			p.bag.Add(startSpan, "E1006", "'override' is not supported on use declarations", "")
		}
		return p.parseUse()
	case "extension":
		if override {
			p.bag.Add(startSpan, "E1006", "'override' is not supported on extension declarations", "")
		}
		return p.parseExtension()
	case "task":
		return p.parseTask(override, startSpan)
	case "alias":
		if override {
			p.bag.Add(startSpan, "E1006", "'override' is not supported on alias declarations", "")
		}
		return p.parseAlias()
	case "after_apply":
		if override {
			p.bag.Add(startSpan, "E1006", "'override' is not supported on after_apply hooks", "")
		}
		return p.parseAfterApply()
	default:
		return p.parseResourceOnly(override, startSpan)
	}
}

func (p *parser) parseResourceOnly(override bool, startSpan diag.Span) ast.Stmt {
	tok := p.cur()
	if tok.Kind != lexer.Ident {
		p.bag.Add(tok.Span, "E1005", fmt.Sprintf("expected resource keyword, got %s", tok.Kind), "")
		return nil
	}
	switch tok.Text {
	case "tools":
		return p.parseTools(override, startSpan)
	case "editor_extensions":
		return p.parseEditorExtensions(override, startSpan)
	case "file":
		return p.parseFileResource(override, startSpan)
	case "shell":
		return p.parseShell(override, startSpan)
	case "symlink":
		return p.parseSymlink(override, startSpan)
	case "provision":
		return p.parseProvision(override, startSpan)
	case "ext":
		return p.parseExtResource(override, startSpan)
	case "launch_agent", "systemd_service", "custom_tool",
		"download", "git_repo", "llama_swap", "mcp_server", "agent_tools",
		"ssh_config", "git_config", "netbird", "tailscale",
		"lima", "firecracker", "microsandbox", "microvm",
		"android_emulator", "ios_simulator", "npm_health":
		return p.parseNamedResourceBlock(override, startSpan)
	default:
		p.bag.Add(tok.Span, "E1007", fmt.Sprintf("unknown declaration %q", tok.Text), "valid declarations: workstation, import, param, use, extension, ext, let, on, when, tools, editor_extensions, file, shell, symlink, download, git_repo, launch_agent, systemd_service, custom_tool, provision, llama_swap, mcp_server, agent_tools, ssh_config, git_config, netbird, tailscale, lima, firecracker, microsandbox, microvm, android_emulator, ios_simulator, npm_health, task, alias, after_apply")
		return nil
	}
}

func (p *parser) parseParam() ast.Stmt {
	start := p.advance() // param
	nameTok, ok := p.expect(lexer.Ident, "provide a parameter name after 'param'")
	if !ok {
		return nil
	}
	if _, ok := p.expect(lexer.Colon, "param declarations require an explicit type, e.g. param version: string = \"16\""); !ok {
		return nil
	}
	tref, ok := p.parseTypeRef()
	if !ok {
		return nil
	}
	stmt := &ast.ParamStmt{Name: nameTok.Text, Type: tref}
	stmt.Span = mergeSpan(start.Span, tref.Span)
	if p.cur().Kind == lexer.Assign {
		p.advance()
		def := p.parseExpr()
		if def != nil {
			stmt.Default = def
			stmt.Span = mergeSpan(stmt.Span, def.GetSpan())
		}
	}
	return stmt
}

func (p *parser) parseUse() ast.Stmt {
	start := p.advance() // use
	pathTok, ok := p.expect(lexer.String, `specify a module path or remote URL, e.g. use "./postgres.ws" { version = "17" }`)
	if !ok {
		return nil
	}
	pathVal, err := unescapeSimpleString(pathTok.Text)
	if err != nil {
		p.bag.Add(pathTok.Span, "E1003", err.Error(), "")
		return nil
	}
	stmt := &ast.UseStmt{Path: pathVal}
	stmt.Span = mergeSpan(start.Span, pathTok.Span)
	if p.cur().Kind == lexer.KwOn {
		g, ok := p.parseGuard()
		if ok {
			stmt.Guard = &g
			stmt.Span = mergeSpan(stmt.Span, g.Span)
		}
	}
	if p.cur().Kind == lexer.LBrace {
		fields, blocks, endSpan := p.parseBlockBody()
		stmt.Fields = fields
		stmt.Blocks = blocks
		stmt.Span = mergeSpan(stmt.Span, endSpan)
	}
	return stmt
}

func (p *parser) parseExtension() ast.Stmt {
	start := p.advance() // extension
	nameExpr := p.parseExpr()
	if nameExpr == nil {
		return nil
	}
	fields, blocks, endSpan := p.parseBlockBody()
	for _, blk := range blocks {
		p.bag.Add(blk.Span, "E1008", fmt.Sprintf("unexpected nested block %q in extension declaration", blk.Name), "")
	}
	stmt := &ast.ExtensionStmt{
		Name:   nameExpr,
		Fields: fields,
	}
	stmt.Span = mergeSpan(start.Span, endSpan)
	return stmt
}

func (p *parser) parseExtResource(override bool, startSpan diag.Span) ast.Stmt {
	p.advance() // ext
	extTok, ok := p.expect(lexer.Ident, "specify an extension name after 'ext', e.g. ext vscode.extension \"golang.go\" { ... }")
	if !ok {
		return nil
	}
	if _, ok := p.expect(lexer.Dot, "use '<extension>.<type>' after 'ext', e.g. ext vscode.extension"); !ok {
		return nil
	}
	typeTok, ok := p.expect(lexer.Ident, "specify a resource type after '.', e.g. ext vscode.extension")
	if !ok {
		return nil
	}
	nameExpr := p.parseExpr()
	if nameExpr == nil {
		return nil
	}
	stmt := &ast.ExtResourceStmt{
		Override:  override,
		Extension: extTok.Text,
		ExtSpan:   extTok.Span,
		Type:      typeTok.Text,
		TypeSpan:  typeTok.Span,
		Name:      nameExpr,
	}
	stmt.Span = mergeSpan(startSpan, nameExpr.GetSpan())
	if p.cur().Kind == lexer.LBrace {
		fields, blocks, endSpan := p.parseBlockBody()
		for _, blk := range blocks {
			p.bag.Add(blk.Span, "E1008", fmt.Sprintf("unexpected nested block %q in ext resource", blk.Name), "")
		}
		stmt.Fields = fields
		stmt.Span = mergeSpan(stmt.Span, endSpan)
	}
	return stmt
}

func (p *parser) parseTools(override bool, startSpan diag.Span) ast.Stmt {
	p.advance() // tools
	mgrTok, ok := p.expect(lexer.Ident, "specify a package manager, e.g. mise, brew, brew_cask, apt, system")
	if !ok {
		return nil
	}
	pkgExpr := p.parseExpr()
	if pkgExpr == nil {
		return nil
	}
	stmt := &ast.ToolsStmt{
		Override: override,
		Manager:  mgrTok.Text,
		Packages: pkgExpr,
	}
	stmt.Span = mergeSpan(startSpan, pkgExpr.GetSpan())
	if p.cur().Kind == lexer.LBrace {
		fields, blocks, endSpan := p.parseBlockBody()
		if len(blocks) > 0 {
			p.bag.Add(blocks[0].Span, "E1008", fmt.Sprintf("unexpected nested block %q in tools options", blocks[0].Name), "")
		}
		stmt.Fields = fields
		stmt.Span = mergeSpan(stmt.Span, endSpan)
	}
	return stmt
}

func (p *parser) parseEditorExtensions(override bool, startSpan diag.Span) ast.Stmt {
	p.advance() // editor_extensions
	editorTok, ok := p.expect(lexer.Ident, "specify an editor: vscode, cursor, windsurf, or codium")
	if !ok {
		return nil
	}
	extExpr := p.parseExpr()
	if extExpr == nil {
		return nil
	}
	stmt := &ast.EditorExtensionsStmt{
		Override:   override,
		Editor:     editorTok.Text,
		Extensions: extExpr,
	}
	stmt.Span = mergeSpan(startSpan, extExpr.GetSpan())
	if p.cur().Kind == lexer.LBrace {
		fields, blocks, endSpan := p.parseBlockBody()
		if len(blocks) > 0 {
			p.bag.Add(blocks[0].Span, "E1008", fmt.Sprintf("unexpected nested block %q in editor_extensions options", blocks[0].Name), "")
		}
		stmt.Fields = fields
		stmt.Span = mergeSpan(stmt.Span, endSpan)
	}
	return stmt
}

func (p *parser) parseFileResource(override bool, startSpan diag.Span) ast.Stmt {
	p.advance() // file
	fmtTok, ok := p.expect(lexer.Ident, "specify file format: toml, yaml, json, jsonc, dotenv, mise, or inject")
	if !ok {
		return nil
	}
	target := p.parseExpr()
	if target == nil {
		return nil
	}
	fields, blocks, endSpan := p.parseBlockBody()
	stmt := &ast.FileStmt{
		Override: override,
		Format:   fmtTok.Text,
		Target:   target,
		Fields:   fields,
		Blocks:   blocks,
	}
	stmt.Span = mergeSpan(startSpan, endSpan)
	return stmt
}

func (p *parser) parseSymlink(override bool, startSpan diag.Span) ast.Stmt {
	p.advance() // symlink
	src := p.parseExpr()
	if src == nil {
		return nil
	}
	if _, ok := p.expect(lexer.Arrow, `use '->' between symlink source and target, e.g. symlink "dotfiles/gitconfig" -> "~/.gitconfig"`); !ok {
		return nil
	}
	dst := p.parseExpr()
	if dst == nil {
		return nil
	}
	stmt := &ast.SymlinkStmt{
		Override: override,
		Source:   src,
		Target:   dst,
	}
	stmt.Span = mergeSpan(startSpan, dst.GetSpan())
	if p.cur().Kind == lexer.LBrace {
		fields, blocks, endSpan := p.parseBlockBody()
		if len(blocks) > 0 {
			p.bag.Add(blocks[0].Span, "E1008", fmt.Sprintf("unexpected nested block %q in symlink options", blocks[0].Name), "")
		}
		stmt.Fields = fields
		stmt.Span = mergeSpan(stmt.Span, endSpan)
	}
	return stmt
}

func (p *parser) parseProvision(override bool, startSpan diag.Span) ast.Stmt {
	p.advance() // provision
	opTok, ok := p.expect(lexer.Ident, "specify provision operation: brew_tap, apt_repository, copy_file, macos_default, macos_installer, linger, group_member, service, or check")
	if !ok {
		return nil
	}
	name := p.parseExpr()
	if name == nil {
		return nil
	}
	fields, blocks, endSpan := p.parseBlockBody()
	stmt := &ast.ResourceBlockStmt{
		Override: override,
		Kind:     "provision",
		SubKind:  opTok.Text,
		Name:     name,
		Fields:   fields,
		Blocks:   blocks,
	}
	stmt.Span = mergeSpan(startSpan, endSpan)
	return stmt
}

func (p *parser) parseNamedResourceBlock(override bool, startSpan diag.Span) ast.Stmt {
	kindTok := p.advance()
	name := p.parseExpr()
	if name == nil {
		return nil
	}
	fields, blocks, endSpan := p.parseBlockBody()
	stmt := &ast.ResourceBlockStmt{
		Override: override,
		Kind:     kindTok.Text,
		Name:     name,
		Fields:   fields,
		Blocks:   blocks,
	}
	stmt.Span = mergeSpan(startSpan, endSpan)
	return stmt
}

func (p *parser) parseTask(override bool, startSpan diag.Span) ast.Stmt {
	p.advance() // task
	name := p.parseExpr()
	if name == nil {
		return nil
	}
	stmt := &ast.TaskStmt{Override: override, Name: name}
	if p.cur().Kind == lexer.Assign {
		p.advance()
		expr := p.parseExpr()
		if expr == nil {
			return nil
		}
		stmt.Expr = expr
		stmt.Span = mergeSpan(startSpan, expr.GetSpan())
		return stmt
	}
	fields, blocks, endSpan := p.parseBlockBody()
	stmt.Fields = fields
	stmt.Blocks = blocks
	stmt.Span = mergeSpan(startSpan, endSpan)
	return stmt
}

func (p *parser) parseAlias() ast.Stmt {
	start := p.advance() // alias
	var name string
	switch p.cur().Kind {
	case lexer.Ident:
		name = p.advance().Text
	case lexer.String:
		tok := p.advance()
		v, err := unescapeSimpleString(tok.Text)
		if err != nil {
			p.bag.Add(tok.Span, "E1003", err.Error(), "")
			return nil
		}
		name = v
	default:
		p.bag.Add(p.cur().Span, "E1009", "expected alias name", "")
		return nil
	}
	if _, ok := p.expect(lexer.Assign, "use '=' between alias name and target task"); !ok {
		return nil
	}
	target := p.parseExpr()
	if target == nil {
		return nil
	}
	stmt := &ast.AliasStmt{Name: name, Target: target}
	stmt.Span = mergeSpan(start.Span, target.GetSpan())
	return stmt
}

func (p *parser) parseAfterApply() ast.Stmt {
	start := p.advance() // after_apply
	fields, blocks, endSpan := p.parseBlockBody()
	if len(blocks) > 0 {
		p.bag.Add(blocks[0].Span, "E1008", fmt.Sprintf("unexpected nested block %q in after_apply", blocks[0].Name), "")
	}
	stmt := &ast.AfterApplyStmt{Fields: fields}
	stmt.Span = mergeSpan(start.Span, endSpan)
	return stmt
}

func (p *parser) parseShell(override bool, startSpan diag.Span) ast.Stmt {
	p.advance() // shell
	targetTok, ok := p.expect(lexer.Ident, "specify shell target: zshenv, zprofile, zshrc, bashrc, bash_profile, or profile")
	if !ok {
		return nil
	}
	if _, ok := p.expect(lexer.LBrace, "open shell block with '{'"); !ok {
		return nil
	}
	stmt := &ast.ShellStmt{Override: override, Target: targetTok.Text}
	for {
		comments := p.collectLeadingComments()
		if p.cur().Kind == lexer.RBrace || p.cur().Kind == lexer.EOF {
			break
		}
		if p.cur().Kind == lexer.Ident && p.peek(1).Kind == lexer.Assign {
			keyTok := p.advance()
			p.advance() // =
			val := p.parseExpr()
			if val != nil {
				stmt.Fields = append(stmt.Fields, ast.Field{
					Span:     mergeSpan(keyTok.Span, val.GetSpan()),
					Comments: comments,
					Key:      keyTok.Text,
					KeySpan:  keyTok.Span,
					Value:    val,
				})
			}
			continue
		}
		item, ok := p.parseShellItem(comments)
		if ok {
			stmt.Body = append(stmt.Body, item)
		} else {
			p.syncLine()
		}
	}
	endTok, _ := p.expect(lexer.RBrace, "close shell block with '}'")
	stmt.Span = mergeSpan(startSpan, endTok.Span)
	return stmt
}

func (p *parser) parseShellItem(comments []string) (ast.ShellItem, bool) {
	tok := p.cur()
	if tok.Kind == lexer.KwIf {
		p.advance()
		cond := p.parseExpr()
		if cond == nil {
			return ast.ShellItem{}, false
		}
		if _, ok := p.expect(lexer.LBrace, "open 'if' body with '{'"); !ok {
			return ast.ShellItem{}, false
		}
		var body []ast.ShellItem
		for {
			c := p.collectLeadingComments()
			if p.cur().Kind == lexer.RBrace || p.cur().Kind == lexer.EOF {
				break
			}
			child, ok := p.parseShellItem(c)
			if ok {
				body = append(body, child)
			} else {
				p.syncLine()
			}
		}
		endTok, _ := p.expect(lexer.RBrace, "close 'if' body with '}'")
		return ast.ShellItem{
			Span:     mergeSpan(tok.Span, endTok.Span),
			Comments: comments,
			Kind:     "if",
			Cond:     cond,
			Body:     body,
		}, true
	}
	if tok.Kind != lexer.Ident {
		p.bag.Add(tok.Span, "E1010", fmt.Sprintf("expected shell statement, got %s", tok.Kind), "")
		return ast.ShellItem{}, false
	}
	p.advance()
	switch tok.Text {
	case "export", "assign", "alias":
		var name string
		switch p.cur().Kind {
		case lexer.Ident:
			name = p.advance().Text
		case lexer.String:
			st := p.advance()
			v, err := unescapeSimpleString(st.Text)
			if err != nil {
				p.bag.Add(st.Span, "E1003", err.Error(), "")
				return ast.ShellItem{}, false
			}
			name = v
		default:
			p.bag.Add(p.cur().Span, "E1010", fmt.Sprintf("expected name after %q", tok.Text), "")
			return ast.ShellItem{}, false
		}
		if _, ok := p.expect(lexer.Assign, "use '=' in shell statement"); !ok {
			return ast.ShellItem{}, false
		}
		val := p.parseExpr()
		if val == nil {
			return ast.ShellItem{}, false
		}
		return ast.ShellItem{
			Span:     mergeSpan(tok.Span, val.GetSpan()),
			Comments: comments,
			Kind:     tok.Text,
			Name:     name,
			Expr:     val,
		}, true
	case "unset", "prepend_path", "keep_path_first", "setopt", "raw":
		val := p.parseExpr()
		if val == nil {
			return ast.ShellItem{}, false
		}
		return ast.ShellItem{
			Span:     mergeSpan(tok.Span, val.GetSpan()),
			Comments: comments,
			Kind:     tok.Text,
			Expr:     val,
		}, true
	case "eval":
		cmd := p.parseExpr()
		if cmd == nil {
			return ast.ShellItem{}, false
		}
		item := ast.ShellItem{
			Span:     mergeSpan(tok.Span, cmd.GetSpan()),
			Comments: comments,
			Kind:     "eval",
			Expr:     cmd,
		}
		if p.cur().Kind == lexer.LBrack {
			args := p.parseExpr()
			if args != nil {
				item.Args = args
				item.Span = mergeSpan(item.Span, args.GetSpan())
			}
		}
		for p.cur().Kind == lexer.Ident && p.peek(1).Kind == lexer.Assign {
			f, ok := p.parseInlineField()
			if !ok {
				break
			}
			item.Fields = append(item.Fields, f)
			item.Span = mergeSpan(item.Span, f.Span)
		}
		return item, true
	case "source":
		pathExpr := p.parseExpr()
		if pathExpr == nil {
			return ast.ShellItem{}, false
		}
		item := ast.ShellItem{
			Span:     mergeSpan(tok.Span, pathExpr.GetSpan()),
			Comments: comments,
			Kind:     "source",
			Expr:     pathExpr,
		}
		for p.cur().Kind == lexer.Ident && p.peek(1).Kind == lexer.Assign {
			f, ok := p.parseInlineField()
			if !ok {
				break
			}
			item.Fields = append(item.Fields, f)
			item.Span = mergeSpan(item.Span, f.Span)
		}
		return item, true
	default:
		p.bag.Add(tok.Span, "E1011", fmt.Sprintf("unknown shell statement %q", tok.Text), "valid shell statements: export, assign, unset, prepend_path, keep_path_first, alias, eval, source, if, setopt, raw")
		return ast.ShellItem{}, false
	}
}

func (p *parser) parseInlineField() (ast.Field, bool) {
	keyTok := p.advance()
	p.advance() // =
	val := p.parseExpr()
	if val == nil {
		return ast.Field{}, false
	}
	return ast.Field{
		Span:    mergeSpan(keyTok.Span, val.GetSpan()),
		Key:     keyTok.Text,
		KeySpan: keyTok.Span,
		Value:   val,
	}, true
}

func (p *parser) parseBlockBody() ([]ast.Field, []ast.SubBlock, diag.Span) {
	openTok, ok := p.expect(lexer.LBrace, "open block with '{'")
	if !ok {
		return nil, nil, openTok.Span
	}
	var fields []ast.Field
	var blocks []ast.SubBlock
	for {
		comments := p.collectLeadingComments()
		if p.cur().Kind == lexer.RBrace || p.cur().Kind == lexer.EOF {
			break
		}
		tok := p.cur()
		// Field: word = expr  OR  "string" = expr
		if (p.isWordToken(tok.Kind) || tok.Kind == lexer.String) && p.peek(1).Kind == lexer.Assign {
			p.advance()
			p.advance() // =
			key := tok.Text
			quoted := tok.Kind == lexer.String
			if quoted {
				var err error
				key, err = unescapeSimpleString(tok.Text)
				if err != nil {
					p.bag.Add(tok.Span, "E1003", err.Error(), "")
				}
			}
			val := p.parseExpr()
			if val != nil {
				fields = append(fields, ast.Field{
					Span:     mergeSpan(tok.Span, val.GetSpan()),
					Comments: comments,
					Key:      key,
					Quoted:   quoted,
					KeySpan:  tok.Span,
					Value:    val,
				})
			}
			if p.cur().Kind == lexer.Comma {
				p.advance()
			}
			continue
		}
		// SubBlock: word { ... }  OR  word "label" { ... }
		if p.isWordToken(tok.Kind) && (p.peek(1).Kind == lexer.LBrace || (p.peek(1).Kind == lexer.String && p.peek(2).Kind == lexer.LBrace)) {
			p.advance()
			label := ""
			if p.cur().Kind == lexer.String {
				lt := p.advance()
				v, err := unescapeSimpleString(lt.Text)
				if err != nil {
					p.bag.Add(lt.Span, "E1003", err.Error(), "")
				} else {
					label = v
				}
			}
			subFields, subBlocks, endSpan := p.parseBlockBody()
			blocks = append(blocks, ast.SubBlock{
				Span:     mergeSpan(tok.Span, endSpan),
				Comments: comments,
				Name:     tok.Text,
				Label:    label,
				Fields:   subFields,
				Blocks:   subBlocks,
			})
			continue
		}
		p.bag.Add(tok.Span, "E1012", fmt.Sprintf("expected field assignment or nested block, got %s", tok.Kind), "use 'key = value' or 'block { ... }'")
		p.syncLine()
	}
	endTok, _ := p.expect(lexer.RBrace, "close block with '}'")
	return fields, blocks, endTok.Span
}

// --- Expressions ---

func (p *parser) parseExpr() ast.Expr {
	return p.parseOr()
}

func (p *parser) parseOr() ast.Expr {
	left := p.parseAnd()
	if left == nil {
		return nil
	}
	for p.cur().Kind == lexer.OrOr || p.cur().Kind == lexer.KwOr {
		opTok := p.advance()
		p.skipNoise()
		right := p.parseAnd()
		if right == nil {
			return left
		}
		left = &ast.BinaryExpr{
			Span:  mergeSpan(left.GetSpan(), right.GetSpan()),
			Op:    opTok.Text,
			Left:  left,
			Right: right,
		}
	}
	return left
}

func (p *parser) parseAnd() ast.Expr {
	left := p.parseEquality()
	if left == nil {
		return nil
	}
	for p.cur().Kind == lexer.AndAnd || p.cur().Kind == lexer.KwAnd {
		opTok := p.advance()
		p.skipNoise()
		right := p.parseEquality()
		if right == nil {
			return left
		}
		left = &ast.BinaryExpr{
			Span:  mergeSpan(left.GetSpan(), right.GetSpan()),
			Op:    opTok.Text,
			Left:  left,
			Right: right,
		}
	}
	return left
}

func (p *parser) parseEquality() ast.Expr {
	left := p.parseUnary()
	if left == nil {
		return nil
	}
	for p.cur().Kind == lexer.EqEq || p.cur().Kind == lexer.BangEq {
		opTok := p.advance()
		p.skipNoise()
		right := p.parseUnary()
		if right == nil {
			return left
		}
		left = &ast.BinaryExpr{
			Span:  mergeSpan(left.GetSpan(), right.GetSpan()),
			Op:    opTok.Text,
			Left:  left,
			Right: right,
		}
	}
	return left
}

func (p *parser) parseUnary() ast.Expr {
	tok := p.cur()
	if tok.Kind == lexer.Bang || tok.Kind == lexer.KwNot || tok.Kind == lexer.Minus {
		p.advance()
		inner := p.parseUnary()
		if inner == nil {
			return nil
		}
		return &ast.UnaryExpr{
			Span: mergeSpan(tok.Span, inner.GetSpan()),
			Op:   tok.Text,
			Expr: inner,
		}
	}
	return p.parsePostfix()
}

func (p *parser) parsePostfix() ast.Expr {
	expr := p.parsePrimary()
	if expr == nil {
		return nil
	}
	for {
		switch p.cur().Kind {
		case lexer.Dot:
			p.advance()
			fieldTok, ok := p.expect(lexer.Ident, "expected field name after '.'")
			if !ok {
				return expr
			}
			expr = &ast.MemberExpr{
				Span:   mergeSpan(expr.GetSpan(), fieldTok.Span),
				Object: expr,
				Field:  fieldTok.Text,
			}
		case lexer.LParen:
			p.advance()
			var args []ast.Expr
			var named []ast.Field
			for {
				p.skipNoise()
				if p.cur().Kind == lexer.RParen || p.cur().Kind == lexer.EOF {
					break
				}
				if p.cur().Kind == lexer.Ident && p.peek(1).Kind == lexer.Assign {
					f, ok := p.parseInlineField()
					if ok {
						named = append(named, f)
					}
				} else {
					arg := p.parseExpr()
					if arg != nil {
						args = append(args, arg)
					}
				}
				p.skipNoise()
				if p.cur().Kind == lexer.Comma {
					p.advance()
				} else {
					break
				}
			}
			endTok, _ := p.expect(lexer.RParen, "close argument list with ')'")
			expr = &ast.CallExpr{
				Span:   mergeSpan(expr.GetSpan(), endTok.Span),
				Callee: expr,
				Args:   args,
				Named:  named,
			}
		default:
			return expr
		}
	}
}

func (p *parser) parsePrimary() ast.Expr {
	tok := p.cur()
	switch tok.Kind {
	case lexer.String:
		p.advance()
		return p.parseStringLit(tok)
	case lexer.RawString:
		p.advance()
		return &ast.StringLit{Span: tok.Span, Value: tok.Text, Raw: true}
	case lexer.Int:
		p.advance()
		v, err := strconv.ParseInt(tok.Text, 10, 64)
		if err != nil {
			p.bag.Add(tok.Span, "E1013", fmt.Sprintf("invalid integer literal %q", tok.Text), "")
		}
		return &ast.IntLit{Span: tok.Span, Value: v, Raw: tok.Text}
	case lexer.Octal:
		p.advance()
		v, err := strconv.ParseInt(tok.Text[2:], 8, 64)
		if err != nil {
			p.bag.Add(tok.Span, "E1013", fmt.Sprintf("invalid octal literal %q", tok.Text), "")
		}
		return &ast.OctalLit{Span: tok.Span, Value: v, Raw: tok.Text}
	case lexer.KwTrue:
		p.advance()
		return &ast.BoolLit{Span: tok.Span, Value: true}
	case lexer.KwFalse:
		p.advance()
		return &ast.BoolLit{Span: tok.Span, Value: false}
	case lexer.KwNull:
		p.advance()
		return &ast.NullLit{Span: tok.Span}
	case lexer.Ident:
		p.advance()
		return &ast.IdentExpr{Span: tok.Span, Name: tok.Text}
	case lexer.LParen:
		p.advance()
		p.skipNoise()
		inner := p.parseExpr()
		p.skipNoise()
		p.expect(lexer.RParen, "close grouped expression with ')'")
		return inner
	case lexer.LBrack:
		return p.parseList()
	case lexer.LBrace:
		return p.parseMap()
	default:
		p.bag.Add(tok.Span, "E1014", fmt.Sprintf("expected expression, got %s", tok.Kind), "")
		return nil
	}
}

func (p *parser) parseList() ast.Expr {
	start := p.advance() // [
	var items []ast.Expr
	for {
		p.skipNoise()
		if p.cur().Kind == lexer.RBrack || p.cur().Kind == lexer.EOF {
			break
		}
		item := p.parseExpr()
		if item == nil {
			break
		}
		items = append(items, item)
		if p.cur().Kind == lexer.Comma {
			p.advance()
		} else if p.cur().Kind == lexer.Newline || p.cur().Kind == lexer.Comment {
			continue
		} else {
			break
		}
	}
	end, _ := p.expect(lexer.RBrack, "close list with ']'")
	return &ast.ListExpr{Span: mergeSpan(start.Span, end.Span), Items: items}
}

func (p *parser) parseMap() ast.Expr {
	start := p.advance() // {
	var entries []ast.MapEntry
	for {
		comments := p.collectLeadingComments()
		if p.cur().Kind == lexer.RBrace || p.cur().Kind == lexer.EOF {
			break
		}
		keyTok := p.cur()
		var key string
		quoted := false
		if p.isWordToken(keyTok.Kind) {
			p.advance()
			key = keyTok.Text
		} else if keyTok.Kind == lexer.String {
			p.advance()
			quoted = true
			var err error
			key, err = unescapeSimpleString(keyTok.Text)
			if err != nil {
				p.bag.Add(keyTok.Span, "E1003", err.Error(), "")
			}
		} else {
			p.bag.Add(keyTok.Span, "E1015", fmt.Sprintf("expected map key, got %s", keyTok.Kind), "")
			p.syncLine()
			continue
		}
		if _, ok := p.expect(lexer.Assign, "use '=' between map key and value"); !ok {
			p.syncLine()
			continue
		}
		val := p.parseExpr()
		if val != nil {
			entries = append(entries, ast.MapEntry{
				Span:     mergeSpan(keyTok.Span, val.GetSpan()),
				Comments: comments,
				Key:      key,
				Quoted:   quoted,
				KeySpan:  keyTok.Span,
				Value:    val,
			})
		}
		if p.cur().Kind == lexer.Comma {
			p.advance()
		}
	}
	end, _ := p.expect(lexer.RBrace, "close map with '}'")
	return &ast.MapExpr{Span: mergeSpan(start.Span, end.Span), Entries: entries}
}

func (p *parser) parseStringLit(tok lexer.Token) *ast.StringLit {
	raw := tok.Text
	if !strings.Contains(raw, "${") {
		val, err := unescapeSimpleString(raw)
		if err != nil {
			p.bag.Add(tok.Span, "E1003", err.Error(), "")
		}
		return &ast.StringLit{Span: tok.Span, Value: val}
	}

	// Parse literal segments and ${expr} interpolations.
	var parts []ast.StringPart
	var literal strings.Builder
	i := 0
	for i < len(raw) {
		if raw[i] == '\\' && i+1 < len(raw) {
			ch, step, err := decodeEscape(raw[i:])
			if err != nil {
				p.bag.Add(tok.Span, "E1003", err.Error(), "")
				i++
				continue
			}
			literal.WriteString(ch)
			i += step
			continue
		}
		if raw[i] == '$' && i+1 < len(raw) && raw[i+1] == '{' {
			if literal.Len() > 0 {
				parts = append(parts, ast.StringPart{Text: literal.String()})
				literal.Reset()
			}
			i += 2
			exprStart := i
			depth := 1
			for i < len(raw) && depth > 0 {
				if raw[i] == '"' {
					i++
					for i < len(raw) && raw[i] != '"' {
						if raw[i] == '\\' && i+1 < len(raw) {
							i += 2
							continue
						}
						i++
					}
					if i < len(raw) {
						i++
					}
					continue
				}
				if raw[i] == '{' {
					depth++
				} else if raw[i] == '}' {
					depth--
					if depth == 0 {
						break
					}
				}
				i++
			}
			if depth != 0 {
				p.bag.Add(tok.Span, "E1016", "unterminated '${...}' interpolation in string", "")
				break
			}
			exprText := raw[exprStart:i]
			i++ // closing }
			subBag := &diag.Bag{}
			subTokens := lexer.Lex(p.file, exprText, subBag)
			for _, d := range subBag.Items {
				d.Span.Line = tok.Span.Line
				d.Span.Col = tok.Span.Col + exprStart + d.Span.Col
				d.Span.EndLine = tok.Span.Line
				d.Span.EndCol = d.Span.Col + 1
				p.bag.Items = append(p.bag.Items, d)
			}
			subParser := &parser{file: p.file, src: exprText, tokens: subTokens, bag: subBag}
			subExpr := subParser.parseExpr()
			if subExpr != nil {
				parts = append(parts, ast.StringPart{IsExpr: true, Expr: subExpr})
			}
			continue
		}
		literal.WriteByte(raw[i])
		i++
	}
	if literal.Len() > 0 {
		parts = append(parts, ast.StringPart{Text: literal.String()})
	}
	if len(parts) == 1 && !parts[0].IsExpr {
		return &ast.StringLit{Span: tok.Span, Value: parts[0].Text}
	}
	return &ast.StringLit{Span: tok.Span, Value: raw, Parts: parts}
}

func unescapeSimpleString(raw string) (string, error) {
	if !strings.ContainsRune(raw, '\\') {
		return raw, nil
	}
	var buf strings.Builder
	buf.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] != '\\' {
			buf.WriteByte(raw[i])
			i++
			continue
		}
		ch, step, err := decodeEscape(raw[i:])
		if err != nil {
			return "", err
		}
		buf.WriteString(ch)
		i += step
	}
	return buf.String(), nil
}

func decodeEscape(s string) (string, int, error) {
	if len(s) < 2 {
		return "", 1, fmt.Errorf("dangling escape sequence at end of string")
	}
	switch s[1] {
	case '"':
		return `"`, 2, nil
	case '\\':
		return `\`, 2, nil
	case '$':
		return `$`, 2, nil
	case 'n':
		return "\n", 2, nil
	case 'r':
		return "\r", 2, nil
	case 't':
		return "\t", 2, nil
	default:
		return "", 2, fmt.Errorf("unknown escape sequence \\%c", s[1])
	}
}

func mergeSpan(a, b diag.Span) diag.Span {
	if a.File == "" {
		return b
	}
	if b.File == "" {
		return a
	}
	return diag.Span{
		File:    a.File,
		Line:    a.Line,
		Col:     a.Col,
		EndLine: b.EndLine,
		EndCol:  b.EndCol,
	}
}
