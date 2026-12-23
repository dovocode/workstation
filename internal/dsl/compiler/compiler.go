package compiler

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/dsl/diag"
	"github.com/dovocode/workstation/internal/dsl/parser"
	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/remote"
	"github.com/dovocode/workstation/internal/render"
)

// Options controls compilation behavior.
type Options struct {
	// DetectLinuxManager resolves `tools system` on Linux when managers.linux is omitted.
	// Defaults to checking PATH for apt-get, dnf, yum, pacman (or "apt" if none found in offline check).
	DetectLinuxManager func() ir.PackageManager
	// ReadFile overrides file loading for local imports and copy_file/source_file (used in tests).
	ReadFile func(path string) ([]byte, error)
	// ReadRemote loads and verifies a remote .ws file (`https://...` or `github:owner/repo/path.ws@ref`).
	// When nil, a default remote.Fetcher is created lazily if a remote file is referenced.
	ReadRemote func(uri, expectedSHA256 string) ([]byte, remote.Record, error)
	// EntrySHA256 optionally pins the entry point when entryPath is a remote .ws reference.
	EntrySHA256 string
	// ExtensionSchemas optionally supplies preloaded or cached schemas for static ext resource validation.
	ExtensionSchemas map[string]extensions.Schema
}

// Result contains the compiled IR, all collected diagnostics, loaded remote files, and source texts for error display.
type Result struct {
	Config      *ir.ResolvedConfig
	Bag         *diag.Bag
	Sources     map[string]string
	RemoteFiles []ir.RemoteFile
}

// CompileFile loads, statically type-checks, and evaluates a .ws entry point (local or remote) and all its imports.
func CompileFile(entryPath string, ctx ir.Context, opts Options) *Result {
	isRemoteEntry := remote.IsRemote(entryPath)
	if isRemoteEntry {
		if ref, err := remote.ParseRef(entryPath); err == nil {
			entryPath = ref.Canonical
		}
		if ctx.ConfigDir == "" {
			ctx.ConfigDir = filepath.Dir(ir.DefaultStateFile("", entryPath, ctx.Machine, ctx.Home))
		}
	} else {
		if absEntry, err := filepath.Abs(entryPath); err == nil {
			entryPath = absEntry
		}
		if ctx.ConfigDir == "" {
			ctx.ConfigDir = filepath.Dir(entryPath)
		}
	}
	if opts.ReadFile == nil {
		opts.ReadFile = os.ReadFile
	}
	if opts.DetectLinuxManager == nil {
		opts.DetectLinuxManager = detectLinuxManagerDefault
	}

	c := &compiler{
		entryPath:          entryPath,
		ctx:                ctx,
		opts:               opts,
		bag:                &diag.Bag{},
		sources:            make(map[string]string),
		parsed:             make(map[string]*ast.File),
		remoteFiles:        make(map[string]ir.RemoteFile),
		declaredExtensions: make(map[string]ir.ExtensionSpec),
		activeExtensions:   make(map[string]ir.ExtensionSpec),
		managers:           make(map[ir.Platform]ir.PackageManager),
		ownership:          make(map[ir.PackageManager]ir.PackageOwnership),
		resIndex:           make(map[string]int),
		resScope:           make(map[string]int),
		tasks:              make(map[string]ir.TaskDefinition),
		taskSpans:          make(map[string]diag.Span),
		aliases:            make(map[string]string),
		aliasSpan:          make(map[string]diag.Span),
		miseFiles:          nil,
		depSpans:           make(map[string][]depCheck),
	}

	c.rootEnv = newEnv(nil)
	c.seedBuiltins(c.rootEnv)

	c.compileUnit(entryPath, opts.EntrySHA256, diag.Span{File: entryPath, Line: 1, Col: 1}, true, "", 0, nil, nil, nil)

	if !c.bag.HasErrors() {
		c.finalize()
	}

	remotes := c.sortedRemoteFiles()
	res := &Result{Bag: c.bag, Sources: c.sources, RemoteFiles: remotes}
	if !c.bag.HasErrors() {
		stateFile := c.stateFile
		if stateFile == "" {
			stateFile = ir.DefaultStateFile(c.configID, entryPath, ctx.Machine, ctx.Home)
		} else {
			stateFile = ir.ExpandPath(stateFile, ctx, false)
		}
		cfg := &ir.ResolvedConfig{
			ID:          c.configID,
			Context:     ctx,
			StateFile:   stateFile,
			Resources:   c.resources,
			AfterApply:  c.afterApply,
			RemoteFiles: remotes,
		}
		if len(c.activeExtensions) > 0 {
			cfg.Extensions = c.activeExtensions
		}
		if len(c.tasks) > 0 {
			cfg.Tasks = c.tasks
		}
		if len(c.aliases) > 0 {
			cfg.Aliases = c.aliases
		}
		res.Config = cfg
	}
	return res
}

// CompileMemory compiles an in-memory map of virtual .ws files for hermetic testing.
func CompileMemory(files map[string]string, entry string, ctx ir.Context) *Result {
	return CompileFile(entry, ctx, Options{
		ReadFile: func(path string) ([]byte, error) {
			clean := filepath.Clean(path)
			if data, ok := files[clean]; ok {
				return []byte(data), nil
			}
			if data, ok := files[path]; ok {
				return []byte(data), nil
			}
			return nil, os.ErrNotExist
		},
		DetectLinuxManager: func() ir.PackageManager { return ir.ManagerApt },
	})
}

type depCheck struct {
	ownerID string
	depID   string
	span    diag.Span
}

type miseFileCheck struct {
	target    string
	selectors map[string]string
	span      diag.Span
}

type agentToolsSpec struct {
	resourceIDs []string
	options     render.AgentToolsOptions
}

type env struct {
	parent *env
	vars   map[string]Value
}

func newEnv(parent *env) *env {
	return &env{parent: parent, vars: make(map[string]Value)}
}

func (e *env) get(name string) (Value, bool) {
	for cur := e; cur != nil; cur = cur.parent {
		if v, ok := cur.vars[name]; ok {
			return v, true
		}
	}
	return invalidVal(), false
}

func (e *env) setLocal(name string, v Value) bool {
	if _, exists := e.vars[name]; exists {
		return false
	}
	e.vars[name] = v
	return true
}

type compiler struct {
	entryPath          string
	ctx                ir.Context
	opts               Options
	defaultFetcher     *remote.Fetcher
	bag                *diag.Bag
	sources            map[string]string
	parsed             map[string]*ast.File
	remoteFiles        map[string]ir.RemoteFile
	declaredExtensions map[string]ir.ExtensionSpec
	activeExtensions   map[string]ir.ExtensionSpec
	rootEnv            *env
	configID           string
	stateFile          string
	managers           map[ir.Platform]ir.PackageManager
	ownership          map[ir.PackageManager]ir.PackageOwnership
	resources          []ir.Resource
	resIndex           map[string]int
	resScope           map[string]int // specificity depth where resource was declared
	tasks              map[string]ir.TaskDefinition
	taskSpans          map[string]diag.Span
	aliases            map[string]string
	aliasSpan          map[string]diag.Span
	afterApply         []ir.TaskDefinition
	miseFiles          []miseFileCheck
	agentTools         []agentToolsSpec
	depSpans           map[string][]depCheck
}

type evalScope struct {
	env           *env
	active        bool        // whether this branch emits into the resolved output
	guardPlatform ir.Platform // "", "darwin", or "linux" if inside an `on darwin|linux` guard
	depth         int         // nesting depth of `on` / `when` guards for override specificity
	filePath      string
	importStack   []string
	params        map[string]Value
	paramSpans    map[string]diag.Span
	callSpan      diag.Span
	seenParams    map[string]bool
}

func (c *compiler) seedBuiltins(e *env) {
	e.vars["ctx"] = nsVal("ctx")
	e.vars["sh"] = nsVal("sh")
	e.vars["secret"] = nsVal("secret")
	e.vars["docker"] = nsVal("docker")
	e.vars["sbx"] = nsVal("sbx")
	e.vars["cua"] = nsVal("cua")
	e.vars["microsandbox"] = nsVal("microsandbox")
	e.vars["read_json"] = fnVal("read_json")
	e.vars["read_toml"] = fnVal("read_toml")
}

func (c *compiler) readRemote(uri, expectedSHA256 string) ([]byte, remote.Record, error) {
	if c.opts.ReadRemote != nil {
		return c.opts.ReadRemote(uri, expectedSHA256)
	}
	if c.defaultFetcher == nil {
		c.defaultFetcher = remote.NewFetcher(remote.FetcherOptions{
			CacheDir: remote.DefaultCacheDir(c.ctx.Home),
		})
	}
	return c.defaultFetcher.ReadRemote(uri, expectedSHA256)
}

func (c *compiler) sortedRemoteFiles() []ir.RemoteFile {
	if len(c.remoteFiles) == 0 {
		return nil
	}
	out := make([]ir.RemoteFile, 0, len(c.remoteFiles))
	for _, rf := range c.remoteFiles {
		out = append(out, rf)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].URI < out[j].URI
	})
	return out
}

func (c *compiler) loadAST(filePath, expectedSHA256 string, span diag.Span) (*ast.File, string) {
	if remote.IsRemote(filePath) {
		key := filePath
		if ref, err := remote.ParseRef(filePath); err == nil {
			key = ref.Canonical
		}
		if f, ok := c.parsed[key]; ok {
			if expectedSHA256 != "" {
				norm := remote.NormalizeSHA256(expectedSHA256)
				if rec, exists := c.remoteFiles[key]; exists && rec.SHA256 != norm {
					c.bag.Add(span, "E2030", fmt.Sprintf("sha256 mismatch for %s: expected %s, got %s", key, norm, rec.SHA256), "")
					return nil, key
				}
			}
			return f, key
		}
		raw, rec, err := c.readRemote(filePath, expectedSHA256)
		if err != nil {
			c.bag.Add(span, "E2001", fmt.Sprintf("cannot load remote file %q: %v", filePath, err), "")
			return nil, key
		}
		if rec.URI != "" {
			key = rec.URI
		}
		if rec.SHA256 == "" {
			sum := sha256.Sum256(raw)
			rec.SHA256 = hex.EncodeToString(sum[:])
		}
		if expectedSHA256 != "" {
			norm := remote.NormalizeSHA256(expectedSHA256)
			if rec.SHA256 != norm {
				c.bag.Add(span, "E2030", fmt.Sprintf("sha256 mismatch for %s: expected %s, got %s", key, norm, rec.SHA256), "")
				return nil, key
			}
		}
		c.remoteFiles[key] = ir.RemoteFile{
			URI:    key,
			URL:    rec.URL,
			SHA256: rec.SHA256,
		}
		src := string(raw)
		c.sources[key] = src
		f := parser.Parse(key, src, c.bag)
		c.parsed[key] = f
		return f, key
	}

	clean := filepath.Clean(filePath)
	if f, ok := c.parsed[clean]; ok {
		if expectedSHA256 != "" {
			norm := remote.NormalizeSHA256(expectedSHA256)
			sum := sha256.Sum256([]byte(c.sources[clean]))
			actual := hex.EncodeToString(sum[:])
			if actual != norm {
				c.bag.Add(span, "E2030", fmt.Sprintf("sha256 mismatch for %s: expected %s, got %s", clean, norm, actual), "")
				return nil, clean
			}
		}
		return f, clean
	}
	raw, err := c.opts.ReadFile(clean)
	if err != nil {
		c.bag.Add(span, "E2001", fmt.Sprintf("cannot read file %q: %v", filePath, err), "")
		return nil, clean
	}
	if expectedSHA256 != "" {
		norm := remote.NormalizeSHA256(expectedSHA256)
		sum := sha256.Sum256(raw)
		actual := hex.EncodeToString(sum[:])
		if actual != norm {
			c.bag.Add(span, "E2030", fmt.Sprintf("sha256 mismatch for %s: expected %s, got %s", clean, norm, actual), "")
			return nil, clean
		}
	}
	src := string(raw)
	c.sources[clean] = src
	f := parser.Parse(clean, src, c.bag)
	c.parsed[clean] = f
	return f, clean
}

func (c *compiler) compileUnit(
	filePath, expectedSHA256 string,
	span diag.Span,
	active bool,
	guardPlatform ir.Platform,
	depth int,
	importStack []string,
	callParams map[string]Value,
	callParamSpans map[string]diag.Span,
) {
	canonicalKey := filePath
	if remote.IsRemote(filePath) {
		if ref, err := remote.ParseRef(filePath); err == nil {
			canonicalKey = ref.Canonical
		}
	} else {
		canonicalKey = filepath.Clean(filePath)
	}
	for _, seen := range importStack {
		if seen == canonicalKey {
			chain := append(append([]string{}, importStack...), canonicalKey)
			c.bag.Add(span, "E2002", fmt.Sprintf("import cycle detected: %s", strings.Join(chain, " -> ")), "")
			return
		}
	}
	f, loadedKey := c.loadAST(filePath, expectedSHA256, span)
	if f == nil {
		return
	}

	// Validate passed parameters against declared `param` statements in the target module.
	declaredParams := make(map[string]bool)
	var declaredNames []string
	for _, st := range f.Stmts {
		if ps, ok := st.(*ast.ParamStmt); ok {
			if !declaredParams[ps.Name] {
				declaredParams[ps.Name] = true
				declaredNames = append(declaredNames, ps.Name)
			}
		}
	}
	sort.Strings(declaredNames)
	if len(callParams) > 0 {
		providedKeys := make([]string, 0, len(callParams))
		for k := range callParams {
			providedKeys = append(providedKeys, k)
		}
		sort.Strings(providedKeys)
		for _, k := range providedKeys {
			if !declaredParams[k] {
				pSpan := span
				if sp, ok := callParamSpans[k]; ok {
					pSpan = sp
				}
				hint := "this module declares no parameters"
				if len(declaredNames) > 0 {
					hint = "valid parameters: " + strings.Join(declaredNames, ", ")
				}
				c.bag.Add(pSpan, "E2036", fmt.Sprintf("unknown parameter %q for module %q", k, loadedKey), hint)
			}
		}
	}

	unitEnv := newEnv(c.rootEnv)
	sc := &evalScope{
		env:           unitEnv,
		active:        active,
		guardPlatform: guardPlatform,
		depth:         depth,
		filePath:      loadedKey,
		importStack:   append(append([]string{}, importStack...), loadedKey),
		params:        callParams,
		paramSpans:    callParamSpans,
		callSpan:      span,
		seenParams:    make(map[string]bool),
	}
	c.evalStmts(f.Stmts, sc)
}

func (c *compiler) evalStmts(stmts []ast.Stmt, sc *evalScope) {
	for _, stmt := range stmts {
		c.evalStmt(stmt, sc)
	}
}

func (c *compiler) evalStmt(stmt ast.Stmt, sc *evalScope) {
	switch s := stmt.(type) {
	case *ast.WorkstationStmt:
		c.evalWorkstation(s, sc)
	case *ast.ImportStmt:
		c.evalImport(s, sc)
	case *ast.ParamStmt:
		c.evalParam(s, sc)
	case *ast.UseStmt:
		c.evalUse(s, sc)
	case *ast.ExtensionStmt:
		c.evalExtension(s, sc)
	case *ast.ExtResourceStmt:
		c.evalExtResource(s, sc)
	case *ast.LetStmt:
		c.evalLet(s, sc)
	case *ast.OnStmt:
		c.evalOn(s, sc)
	case *ast.WhenStmt:
		c.evalWhen(s, sc)
	case *ast.ToolsStmt:
		c.evalTools(s, sc)
	case *ast.EditorExtensionsStmt:
		c.evalEditorExtensions(s, sc)
	case *ast.FileStmt:
		c.evalFile(s, sc)
	case *ast.ShellStmt:
		c.evalShell(s, sc)
	case *ast.SymlinkStmt:
		c.evalSymlink(s, sc)
	case *ast.ResourceBlockStmt:
		c.evalResourceBlock(s, sc)
	case *ast.TaskStmt:
		c.evalTask(s, sc)
	case *ast.AliasStmt:
		c.evalAlias(s, sc)
	case *ast.AfterApplyStmt:
		c.evalAfterApply(s, sc)
	}
}

func (c *compiler) evalWorkstation(s *ast.WorkstationStmt, sc *evalScope) {
	if s.IDExpr != nil {
		idVal := c.evalExpr(s.IDExpr, sc)
		if idVal.Kind == ValString {
			if !ir.ValidConfigID(idVal.Str) {
				c.bag.Add(s.IDExpr.GetSpan(), "E2003", fmt.Sprintf("invalid workstation id %q", idVal.Str), "use letters, digits, '_', '.', or '-'")
			} else if sc.active {
				c.configID = idVal.Str
			}
		} else if idVal.Kind != ValInvalid {
			c.bag.Add(s.IDExpr.GetSpan(), "E2003", fmt.Sprintf("workstation id must be string, got %s", idVal.Kind), "")
		}
	}
	for _, f := range s.Fields {
		switch f.Key {
		case "id":
			v := c.evalExpr(f.Value, sc)
			if v.Kind != ValString {
				if v.Kind != ValInvalid {
					c.bag.Add(f.Value.GetSpan(), "E2003", fmt.Sprintf("workstation.id must be string, got %s", v.Kind), "")
				}
				continue
			}
			if !ir.ValidConfigID(v.Str) {
				c.bag.Add(f.Value.GetSpan(), "E2003", fmt.Sprintf("invalid workstation id %q", v.Str), "use letters, digits, '_', '.', or '-'")
				continue
			}
			if sc.active {
				c.configID = v.Str
			}
		case "state_file":
			v := c.evalExpr(f.Value, sc)
			if v.Kind != ValString {
				if v.Kind != ValInvalid {
					c.bag.Add(f.Value.GetSpan(), "E2004", fmt.Sprintf("state_file must be string, got %s", v.Kind), "")
				}
				continue
			}
			if v.Str == "" {
				c.bag.Add(f.Value.GetSpan(), "E2004", "state_file cannot be empty", "")
				continue
			}
			if sc.active {
				c.stateFile = v.Str
			}
		default:
			c.bag.Add(f.KeySpan, "E2005", fmt.Sprintf("unknown field %q in workstation block", f.Key), "valid fields: id, state_file; blocks: managers, package_ownership")
		}
	}
	for _, blk := range s.Blocks {
		switch blk.Name {
		case "managers":
			for _, f := range blk.Fields {
				var plat ir.Platform
				switch f.Key {
				case "darwin":
					plat = ir.PlatformDarwin
				case "linux":
					plat = ir.PlatformLinux
				default:
					c.bag.Add(f.KeySpan, "E2005", fmt.Sprintf("unknown platform %q in managers", f.Key), "valid platforms: darwin, linux")
					continue
				}
				mgr, ok := c.evalEnum(f.Value, sc, []string{"mise", "brew", "brew_cask", "apt", "dnf", "yum", "pacman", "flatpak", "mas"})
				if !ok {
					continue
				}
				if sc.active {
					c.managers[plat] = normalizeManagerName(mgr)
				}
			}
		case "package_ownership":
			for _, f := range blk.Fields {
				mgr := normalizeManagerName(f.Key)
				if !isConcreteManager(mgr) {
					c.bag.Add(f.KeySpan, "E2005", fmt.Sprintf("unknown package manager %q in package_ownership", f.Key), "valid managers: mise, brew, brew_cask, apt, dnf, yum, pacman, flatpak, mas")
					continue
				}
				pol, ok := c.evalEnum(f.Value, sc, []string{"adopt", "own"})
				if !ok {
					continue
				}
				if sc.active {
					c.ownership[mgr] = ir.PackageOwnership(pol)
				}
			}
		default:
			c.bag.Add(blk.Span, "E2005", fmt.Sprintf("unknown block %q in workstation", blk.Name), "valid blocks: managers, package_ownership")
		}
	}
}

func (c *compiler) evalImport(s *ast.ImportStmt, sc *evalScope) {
	importActive := sc.active
	guardPlat := sc.guardPlatform
	nextDepth := sc.depth
	if s.Guard != nil {
		matched, gp := c.evalGuard(*s.Guard, sc)
		importActive = sc.active && matched
		if gp != "" {
			guardPlat = gp
		}
		nextDepth++
	}
	var expectedSHA256 string
	for _, f := range s.Fields {
		switch f.Key {
		case "sha256":
			v := c.evalExpr(f.Value, sc)
			if v.Kind != ValString {
				if v.Kind != ValInvalid {
					c.bag.Add(f.Value.GetSpan(), "E2030", fmt.Sprintf("import.sha256 must be string, got %s", v.Kind), "")
				}
				continue
			}
			if !remote.ValidSHA256(v.Str) {
				c.bag.Add(f.Value.GetSpan(), "E2030", fmt.Sprintf("invalid sha256 %q", v.Str), "sha256 must be a 64-character hexadecimal digest")
				continue
			}
			expectedSHA256 = remote.NormalizeSHA256(v.Str)
		default:
			c.bag.Add(f.KeySpan, "E2005", fmt.Sprintf("unknown field %q in import options", f.Key), "valid field: sha256")
		}
	}
	target, err := remote.ResolveImport(sc.filePath, s.Path)
	if err != nil {
		c.bag.Add(s.Span, "E2001", err.Error(), "")
		return
	}
	c.compileUnit(target, expectedSHA256, s.Span, importActive, guardPlat, nextDepth, sc.importStack, nil, nil)
}

func (c *compiler) evalParam(s *ast.ParamStmt, sc *evalScope) {
	if sc.seenParams == nil {
		sc.seenParams = make(map[string]bool)
	}
	if sc.seenParams[s.Name] {
		c.bag.Add(s.Span, "E2038", fmt.Sprintf("duplicate parameter %q in %q", s.Name, sc.filePath), "")
		return
	}
	sc.seenParams[s.Name] = true

	var val Value
	if provided, ok := sc.params[s.Name]; ok {
		val = provided
		pSpan := sc.callSpan
		if sp, has := sc.paramSpans[s.Name]; has {
			pSpan = sp
		}
		if err := CheckType(val, s.Type); err != nil {
			c.bag.Add(pSpan, "E2037", fmt.Sprintf("parameter %q (%s) type mismatch: %v", s.Name, formatTypeRef(s.Type), err), "")
			val = invalidVal()
		}
	} else if s.Default != nil {
		val = c.evalExpr(s.Default, sc)
		if err := CheckType(val, s.Type); err != nil {
			c.bag.Add(s.Default.GetSpan(), "E2037", fmt.Sprintf("default for parameter %q (%s) type mismatch: %v", s.Name, formatTypeRef(s.Type), err), "")
			val = invalidVal()
		}
	} else {
		c.bag.Add(sc.callSpan, "E2035", fmt.Sprintf("missing required parameter %q (%s) for module %q", s.Name, formatTypeRef(s.Type), sc.filePath), "")
		val = invalidVal()
	}
	if !sc.env.setLocal(s.Name, val) {
		c.bag.Add(s.Span, "E2038", fmt.Sprintf("parameter %q conflicts with an existing binding in the same scope", s.Name), "")
	}
}

func (c *compiler) evalUse(s *ast.UseStmt, sc *evalScope) {
	useActive := sc.active
	guardPlat := sc.guardPlatform
	nextDepth := sc.depth
	if s.Guard != nil {
		matched, gp := c.evalGuard(*s.Guard, sc)
		useActive = sc.active && matched
		if gp != "" {
			guardPlat = gp
		}
		nextDepth++
	}

	var expectedSHA256 string
	callParams := make(map[string]Value)
	callParamSpans := make(map[string]diag.Span)

	var withBlock *ast.SubBlock
	for i := range s.Blocks {
		blk := &s.Blocks[i]
		if blk.Name == "with" {
			if withBlock != nil {
				c.bag.Add(blk.Span, "E2005", "duplicate 'with' block in use statement", "")
				continue
			}
			withBlock = blk
		} else {
			c.bag.Add(blk.Span, "E2005", fmt.Sprintf("unknown block %q in use statement", blk.Name), "valid nested block: with")
		}
	}

	if withBlock != nil {
		for _, f := range s.Fields {
			switch f.Key {
			case "sha256":
				v := c.evalExpr(f.Value, sc)
				if v.Kind != ValString {
					if v.Kind != ValInvalid {
						c.bag.Add(f.Value.GetSpan(), "E2030", fmt.Sprintf("use.sha256 must be string, got %s", v.Kind), "")
					}
					continue
				}
				if !remote.ValidSHA256(v.Str) {
					c.bag.Add(f.Value.GetSpan(), "E2030", fmt.Sprintf("invalid sha256 %q", v.Str), "sha256 must be a 64-character hexadecimal digest")
					continue
				}
				expectedSHA256 = remote.NormalizeSHA256(v.Str)
			default:
				c.bag.Add(f.KeySpan, "E2005", fmt.Sprintf("unknown option %q in use block (pass module parameters inside 'with { ... }')", f.Key), "valid option: sha256")
			}
		}
		for _, f := range withBlock.Fields {
			callParams[f.Key] = c.evalExpr(f.Value, sc)
			callParamSpans[f.Key] = f.Value.GetSpan()
		}
	} else {
		for _, f := range s.Fields {
			if f.Key == "sha256" && remote.IsRemote(s.Path) {
				v := c.evalExpr(f.Value, sc)
				if v.Kind != ValString {
					if v.Kind != ValInvalid {
						c.bag.Add(f.Value.GetSpan(), "E2030", fmt.Sprintf("use.sha256 must be string, got %s", v.Kind), "")
					}
					continue
				}
				if !remote.ValidSHA256(v.Str) {
					c.bag.Add(f.Value.GetSpan(), "E2030", fmt.Sprintf("invalid sha256 %q", v.Str), "sha256 must be a 64-character hexadecimal digest")
					continue
				}
				expectedSHA256 = remote.NormalizeSHA256(v.Str)
				continue
			}
			callParams[f.Key] = c.evalExpr(f.Value, sc)
			callParamSpans[f.Key] = f.Value.GetSpan()
		}
	}

	target, err := remote.ResolveImport(sc.filePath, s.Path)
	if err != nil {
		c.bag.Add(s.Span, "E2001", err.Error(), "")
		return
	}
	c.compileUnit(target, expectedSHA256, s.Span, useActive, guardPlat, nextDepth, sc.importStack, callParams, callParamSpans)
}

func (c *compiler) evalExtension(s *ast.ExtensionStmt, sc *evalScope) {
	nameVal := c.evalExpr(s.Name, sc)
	if nameVal.Kind != ValString {
		if nameVal.Kind != ValInvalid {
			c.bag.Add(s.Name.GetSpan(), "E2080", fmt.Sprintf("extension name must be string, got %s", nameVal.Kind), "")
		}
		return
	}
	name := nameVal.Str
	if !ir.ValidExtensionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2080", fmt.Sprintf("invalid extension name %q", name), "use letters, digits, '_', or '-' starting with a letter or '_'")
		return
	}
	spec := ir.ExtensionSpec{Name: name}
	for _, f := range s.Fields {
		switch f.Key {
		case "command":
			cmd, ok := c.evalString(f.Value, sc, "command")
			if !ok {
				continue
			}
			if cmd == "" {
				c.bag.Add(f.Value.GetSpan(), "E2080", "extension command cannot be empty", "")
				continue
			}
			if strings.ContainsRune(cmd, '/') || strings.HasPrefix(cmd, ".") || strings.HasPrefix(cmd, "~") {
				cmd = ir.ExpandPath(cmd, c.ctx, true)
			}
			spec.Command = cmd
		case "args":
			args, ok := c.evalStringList(f.Value, sc, "args")
			if ok {
				spec.Args = args
			}
		case "env":
			envMap, ok := c.evalStringMap(f.Value, sc, "env")
			if ok {
				spec.Environment = envMap
			}
		case "sha256":
			h, ok := c.evalString(f.Value, sc, "sha256")
			if !ok {
				continue
			}
			if !remote.ValidSHA256(h) {
				c.bag.Add(f.Value.GetSpan(), "E2080", fmt.Sprintf("invalid extension sha256 %q", h), "sha256 must be a 64-character hexadecimal digest")
				continue
			}
			spec.SHA256 = remote.NormalizeSHA256(h)
		default:
			c.bag.Add(f.KeySpan, "E2005", fmt.Sprintf("unknown field %q in extension %q", f.Key, name), "valid fields: command, args, env, sha256")
		}
	}
	_, hasPreloadedSchema := c.opts.ExtensionSchemas[name]
	if spec.Command == "" && !hasPreloadedSchema {
		c.bag.Add(s.Span, "E2080", fmt.Sprintf("extension %q requires a 'command' executable path or name", name), "specify command = \"./path/to/extension\" or a binary on PATH")
		return
	}
	c.declaredExtensions[name] = spec
	if sc.active {
		c.activeExtensions[name] = spec
	}
}

func (c *compiler) evalExtResource(s *ast.ExtResourceStmt, sc *evalScope) Value {
	if !ir.ValidExtensionName(s.Extension) {
		c.bag.Add(s.ExtSpan, "E2080", fmt.Sprintf("invalid extension name %q", s.Extension), "")
		return invalidVal()
	}
	if !ir.ValidExtensionType(s.Type) {
		c.bag.Add(s.TypeSpan, "E2080", fmt.Sprintf("invalid extension resource type %q", s.Type), "")
		return invalidVal()
	}
	spec, declared := c.declaredExtensions[s.Extension]
	schema, hasSchema := c.opts.ExtensionSchemas[s.Extension]
	if !declared && !hasSchema {
		c.bag.Add(s.ExtSpan, "E2080", fmt.Sprintf("undeclared extension %q", s.Extension), fmt.Sprintf("declare extension %q { command = \"...\" } before using ext %s.%s", s.Extension, s.Extension, s.Type))
		return invalidVal()
	}
	if !declared {
		spec = ir.ExtensionSpec{Name: s.Extension}
		if sc.active {
			c.activeExtensions[s.Extension] = spec
		}
	}
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok || name == "" {
		if ok && name == "" {
			c.bag.Add(s.Name.GetSpan(), "E2080", "ext resource name cannot be empty", "")
		}
		return invalidVal()
	}

	props := make(map[string]any)
	fieldSpans := make(map[string]diag.Span)
	var deps []string
	for _, f := range s.Fields {
		if f.Key == "depends_on" {
			deps = c.evalDependsOn(f.Value, sc)
			continue
		}
		v := c.evalExpr(f.Value, sc)
		if v.Kind == ValInvalid {
			continue
		}
		cv, err := v.ToConfigValue(true)
		if err != nil {
			c.bag.Add(f.Value.GetSpan(), "E2081", fmt.Sprintf("invalid value for field %q on ext %s.%s: %v", f.Key, s.Extension, s.Type, err), "")
			continue
		}
		props[f.Key] = cv
		fieldSpans[f.Key] = f.Value.GetSpan()
	}

	if hasSchema {
		for _, issue := range extensions.ValidateProperties(schema, s.Type, props) {
			sp := s.Span
			if issue.Field != "" {
				if fs, ok := fieldSpans[issue.Field]; ok {
					sp = fs
				}
			}
			c.bag.Add(sp, "E2081", issue.Message, issue.Hint)
		}
	}

	specCopy := spec
	ctxCopy := c.ctx
	res := ir.Resource{
		Kind:          ir.KindExtension,
		Extension:     s.Extension,
		ExtensionType: s.Type,
		Name:          name,
		Properties:    props,
		DependsOn:     deps,
		ExtensionSpec: &specCopy,
		ExtensionCtx:  &ctxCopy,
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalGuard(g ast.Guard, sc *evalScope) (bool, ir.Platform) {
	switch g.Kind {
	case "darwin":
		if sc.guardPlatform == ir.PlatformLinux {
			c.bag.Add(g.Span, "E2006", "'on darwin' inside 'on linux' can never match", "")
		}
		return c.ctx.Platform == ir.PlatformDarwin, ir.PlatformDarwin
	case "linux":
		if sc.guardPlatform == ir.PlatformDarwin {
			c.bag.Add(g.Span, "E2006", "'on linux' inside 'on darwin' can never match", "")
		}
		return c.ctx.Platform == ir.PlatformLinux, ir.PlatformLinux
	case "machine":
		v := c.evalExpr(g.Machine, sc)
		switch v.Kind {
		case ValString:
			return v.Str == c.ctx.Machine, ""
		case ValList:
			matched := false
			for _, item := range v.List {
				if item.Kind != ValString {
					if item.Kind != ValInvalid {
						c.bag.Add(g.Machine.GetSpan(), "E2007", fmt.Sprintf("machine selector list must contain strings, got %s", item.Kind), "")
					}
					continue
				}
				if item.Str == c.ctx.Machine {
					matched = true
				}
			}
			return matched, ""
		case ValInvalid:
			return false, ""
		default:
			c.bag.Add(g.Machine.GetSpan(), "E2007", fmt.Sprintf("machine guard expects string or list[string], got %s", v.Kind), "")
			return false, ""
		}
	default:
		return false, ""
	}
}

func (c *compiler) evalOn(s *ast.OnStmt, sc *evalScope) {
	matched, gp := c.evalGuard(s.Guard, sc)
	childPlat := sc.guardPlatform
	if gp != "" {
		childPlat = gp
	}
	child := &evalScope{
		env:           newEnv(sc.env),
		active:        sc.active && matched,
		guardPlatform: childPlat,
		depth:         sc.depth + 1,
		filePath:      sc.filePath,
		importStack:   sc.importStack,
	}
	c.evalStmts(s.Body, child)
}

func (c *compiler) evalWhen(s *ast.WhenStmt, sc *evalScope) {
	v := c.evalExpr(s.Cond, sc)
	matched := false
	if v.Kind == ValBool {
		matched = v.Bool
	} else if v.Kind != ValInvalid {
		c.bag.Add(s.Cond.GetSpan(), "E2008", fmt.Sprintf("'when' condition must be bool, got %s", v.Kind), "")
	}
	child := &evalScope{
		env:           newEnv(sc.env),
		active:        sc.active && matched,
		guardPlatform: sc.guardPlatform,
		depth:         sc.depth + 1,
		filePath:      sc.filePath,
		importStack:   sc.importStack,
	}
	c.evalStmts(s.Body, child)
}

func (c *compiler) evalLet(s *ast.LetStmt, sc *evalScope) {
	var val Value
	if s.Resource != nil {
		if s.Type != nil {
			c.bag.Add(s.Type.Span, "E2009", "resource bindings infer their handle type automatically; omit the type annotation", "")
		}
		val = c.evalResourceForHandle(s.Resource, sc)
	} else {
		val = c.evalExpr(s.Value, sc)
		if s.Type != nil {
			if err := CheckType(val, *s.Type); err != nil {
				c.bag.Add(s.Value.GetSpan(), "E2009", fmt.Sprintf("type mismatch for %q (%s): %v", s.Name, formatTypeRef(*s.Type), err), "")
			}
		}
	}
	if !sc.env.setLocal(s.Name, val) {
		c.bag.Add(s.Span, "E2010", fmt.Sprintf("duplicate binding %q in the same scope", s.Name), "choose a distinct variable name")
	}
}

// effectivePlatform returns the platform to validate against in the current scope.
func (c *compiler) effectivePlatform(sc *evalScope) ir.Platform {
	if sc.guardPlatform != "" {
		return sc.guardPlatform
	}
	return c.ctx.Platform
}

// requirePlatform validates that a platform-specific declaration is permitted in the current scope.
func (c *compiler) requirePlatform(required ir.Platform, what string, span diag.Span, sc *evalScope) bool {
	if sc.guardPlatform != "" && sc.guardPlatform != required {
		c.bag.Add(span, "E2011", fmt.Sprintf("%s requires %s, but is inside 'on %s'", what, required, sc.guardPlatform), fmt.Sprintf("move it inside 'on %s { ... }'", required))
		return false
	}
	if sc.guardPlatform == "" && c.ctx.Platform != required {
		c.bag.Add(span, "E2011", fmt.Sprintf("%s requires %s (current platform is %s)", what, required, c.ctx.Platform), fmt.Sprintf("wrap it inside 'on %s { ... }'", required))
		return false
	}
	return true
}

func (c *compiler) addResource(r ir.Resource, override bool, span diag.Span, sc *evalScope) string {
	id := ir.ResourceID(r)
	if !sc.active {
		return id
	}
	for _, dep := range r.DependsOn {
		c.depSpans[id] = append(c.depSpans[id], depCheck{ownerID: id, depID: dep, span: span})
	}
	if existingIdx, exists := c.resIndex[id]; exists {
		prevDepth := c.resScope[id]
		if !override && sc.depth <= prevDepth {
			c.bag.Add(span, "E2030", fmt.Sprintf("duplicate resource %q", id), "add 'override' before the declaration if replacing it is intentional")
			return id
		}
		c.resources[existingIdx] = r
		c.resScope[id] = sc.depth
		return id
	}
	c.resIndex[id] = len(c.resources)
	c.resScope[id] = sc.depth
	c.resources = append(c.resources, r)
	return id
}

func (c *compiler) addTask(name string, def ir.TaskDefinition, override bool, span diag.Span, sc *evalScope) {
	if ir.BuiltinCommands[name] {
		c.bag.Add(span, "E2031", fmt.Sprintf("task name %q conflicts with a built-in CLI command", name), "choose another task name")
		return
	}
	if !sc.active {
		return
	}
	if _, exists := c.tasks[name]; exists && !override && sc.depth == 0 {
		c.bag.Add(span, "E2032", fmt.Sprintf("duplicate task %q", name), "add 'override' if replacing it is intentional")
		return
	}
	c.tasks[name] = def
	c.taskSpans[name] = span
}

func (c *compiler) finalize() {
	// 1. Validate mise file activation pins against declared mise packages.
	misePkgs := make(map[string]bool)
	knownIDs := make(map[string]ir.Resource, len(c.resources))
	for _, r := range c.resources {
		id := ir.ResourceID(r)
		knownIDs[id] = r
		if r.Kind == ir.KindPackage && r.Manager == ir.ManagerMise {
			misePkgs[r.Name] = true
		}
	}
	for _, mf := range c.miseFiles {
		keys := make([]string, 0, len(mf.selectors))
		for k := range mf.selectors {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !misePkgs[k] {
				c.bag.Add(mf.span, "E2040", fmt.Sprintf("mise activation file %q references undeclared mise tool %q", mf.target, k), fmt.Sprintf("declare %q in 'tools mise { ... }'", k))
			}
		}
	}

	// 2. Validate depends_on targets exist and contain no cycles.
	for _, checks := range c.depSpans {
		for _, dc := range checks {
			if _, ok := knownIDs[dc.depID]; !ok {
				c.bag.Add(dc.span, "E2041", fmt.Sprintf("resource %q depends on unknown resource %q", dc.ownerID, dc.depID), "ensure the referenced resource is declared in the active configuration")
			}
		}
	}
	visiting := make(map[string]bool)
	visited := make(map[string]bool)
	var checkCycle func(id string, path []string)
	checkCycle = func(id string, path []string) {
		if visiting[id] {
			chain := append(append([]string{}, path...), id)
			var sp diag.Span
			if checks := c.depSpans[id]; len(checks) > 0 {
				sp = checks[0].span
			}
			c.bag.Add(sp, "E2042", fmt.Sprintf("resource dependency cycle: %s", strings.Join(chain, " -> ")), "")
			return
		}
		if visited[id] {
			return
		}
		res, ok := knownIDs[id]
		if !ok {
			return
		}
		visiting[id] = true
		for _, dep := range res.DependsOn {
			checkCycle(dep, append(path, id))
		}
		visiting[id] = false
		visited[id] = true
	}
	for _, r := range c.resources {
		checkCycle(ir.ResourceID(r), nil)
	}

	// 3. Validate aliases target existing tasks/aliases without cycles or built-in collisions.
	aliasNames := make([]string, 0, len(c.aliases))
	for name := range c.aliases {
		aliasNames = append(aliasNames, name)
	}
	sort.Strings(aliasNames)
	for _, name := range aliasNames {
		sp := c.aliasSpan[name]
		if ir.BuiltinCommands[name] {
			c.bag.Add(sp, "E2043", fmt.Sprintf("alias %q conflicts with a built-in CLI command", name), "")
			continue
		}
		if _, isTask := c.tasks[name]; isTask {
			c.bag.Add(sp, "E2043", fmt.Sprintf("alias %q conflicts with a task of the same name", name), "")
			continue
		}
		seen := map[string]bool{name: true}
		cur := c.aliases[name]
		for {
			if _, ok := c.tasks[cur]; ok {
				break
			}
			next, isAlias := c.aliases[cur]
			if !isAlias {
				c.bag.Add(sp, "E2044", fmt.Sprintf("alias %q targets unknown task %q", name, cur), "declare the target task or fix the alias name")
				break
			}
			if seen[cur] {
				c.bag.Add(sp, "E2045", fmt.Sprintf("alias cycle detected involving %q", name), "")
				break
			}
			seen[cur] = true
			cur = next
		}
	}

	// 4. Render deferred agent_tools (TOOLS.md) resources from the full resolved inventory.
	if len(c.agentTools) > 0 {
		snapshot := ir.ResolvedConfig{
			ID:        c.configID,
			Context:   c.ctx,
			Resources: c.resources,
			Tasks:     c.tasks,
			Aliases:   c.aliases,
		}
		for _, spec := range c.agentTools {
			content := render.AgentToolsMarkdown(snapshot, spec.options)
			for _, id := range spec.resourceIDs {
				if idx, ok := c.resIndex[id]; ok {
					c.resources[idx].Value = content
				}
			}
		}
	}
}

// --- Expression Evaluator ---

func (c *compiler) evalExpr(expr ast.Expr, sc *evalScope) Value {
	if expr == nil {
		return invalidVal()
	}
	switch e := expr.(type) {
	case *ast.StringLit:
		if len(e.Parts) == 0 {
			return strVal(e.Value)
		}
		var buf strings.Builder
		for _, part := range e.Parts {
			if !part.IsExpr {
				buf.WriteString(part.Text)
				continue
			}
			v := c.evalExpr(part.Expr, sc)
			switch v.Kind {
			case ValString:
				buf.WriteString(v.Str)
			case ValInt:
				buf.WriteString(fmt.Sprintf("%d", v.Int))
			case ValBool:
				buf.WriteString(fmt.Sprintf("%t", v.Bool))
			case ValResource:
				buf.WriteString(v.ResourceID)
			case ValInvalid:
				return invalidVal()
			default:
				c.bag.Add(part.Expr.GetSpan(), "E2020", fmt.Sprintf("cannot interpolate value of type %s into string", v.Kind), "interpolations accept string, int, bool, or a single resource handle")
				return invalidVal()
			}
		}
		return strVal(buf.String())

	case *ast.IntLit:
		return intVal(e.Value)

	case *ast.OctalLit:
		return octalVal(e.Value)

	case *ast.BoolLit:
		return boolVal(e.Value)

	case *ast.NullLit:
		return nullVal()

	case *ast.IdentExpr:
		if v, ok := sc.env.get(e.Name); ok {
			return v
		}
		c.bag.Add(e.Span, "E2021", fmt.Sprintf("undefined identifier %q", e.Name), "")
		return invalidVal()

	case *ast.ListExpr:
		items := make([]Value, 0, len(e.Items))
		for _, item := range e.Items {
			items = append(items, c.evalExpr(item, sc))
		}
		return Value{Kind: ValList, List: items}

	case *ast.MapExpr:
		m := make(map[string]Value, len(e.Entries))
		keys := make([]string, 0, len(e.Entries))
		for _, entry := range e.Entries {
			if _, dup := m[entry.Key]; dup {
				c.bag.Add(entry.KeySpan, "E2022", fmt.Sprintf("duplicate map key %q", entry.Key), "")
				continue
			}
			m[entry.Key] = c.evalExpr(entry.Value, sc)
			keys = append(keys, entry.Key)
		}
		return Value{Kind: ValMap, Map: m, MapKeys: keys}

	case *ast.MemberExpr:
		obj := c.evalExpr(e.Object, sc)
		return c.evalMember(obj, e.Field, e.Span, sc)

	case *ast.CallExpr:
		return c.evalCall(e, sc)

	case *ast.UnaryExpr:
		v := c.evalExpr(e.Expr, sc)
		if v.Kind == ValInvalid {
			return invalidVal()
		}
		switch e.Op {
		case "!", "not":
			if v.Kind != ValBool {
				c.bag.Add(e.Span, "E2023", fmt.Sprintf("operator %q requires bool, got %s", e.Op, v.Kind), "")
				return invalidVal()
			}
			return boolVal(!v.Bool)
		case "-":
			if v.Kind != ValInt {
				c.bag.Add(e.Span, "E2023", fmt.Sprintf("unary '-' requires int, got %s", v.Kind), "")
				return invalidVal()
			}
			return intVal(-v.Int)
		}

	case *ast.BinaryExpr:
		left := c.evalExpr(e.Left, sc)
		right := c.evalExpr(e.Right, sc)
		if left.Kind == ValInvalid || right.Kind == ValInvalid {
			return invalidVal()
		}
		switch e.Op {
		case "&&", "and":
			if left.Kind != ValBool || right.Kind != ValBool {
				c.bag.Add(e.Span, "E2023", fmt.Sprintf("operator %q requires bool operands, got %s and %s", e.Op, left.Kind, right.Kind), "")
				return invalidVal()
			}
			return boolVal(left.Bool && right.Bool)
		case "||", "or":
			if left.Kind != ValBool || right.Kind != ValBool {
				c.bag.Add(e.Span, "E2023", fmt.Sprintf("operator %q requires bool operands, got %s and %s", e.Op, left.Kind, right.Kind), "")
				return invalidVal()
			}
			return boolVal(left.Bool || right.Bool)
		case "==", "!=":
			if left.Kind != right.Kind {
				c.bag.Add(e.Span, "E2023", fmt.Sprintf("cannot compare %s with %s", left.Kind, right.Kind), "")
				return invalidVal()
			}
			eq := false
			switch left.Kind {
			case ValString:
				eq = left.Str == right.Str
			case ValInt, ValOctal:
				eq = left.Int == right.Int
			case ValBool:
				eq = left.Bool == right.Bool
			case ValNull:
				eq = true
			default:
				c.bag.Add(e.Span, "E2023", fmt.Sprintf("equality not supported for type %s", left.Kind), "")
				return invalidVal()
			}
			if e.Op == "!=" {
				eq = !eq
			}
			return boolVal(eq)
		}
	}
	return invalidVal()
}

func (c *compiler) evalMember(obj Value, field string, span diag.Span, sc *evalScope) Value {
	if obj.Kind == ValInvalid {
		return invalidVal()
	}
	switch obj.Kind {
	case ValNamespace:
		switch obj.Namespace {
		case "ctx":
			switch field {
			case "machine":
				return strVal(c.ctx.Machine)
			case "hostname":
				return strVal(c.ctx.Hostname)
			case "platform":
				return strVal(string(c.effectivePlatform(sc)))
			case "arch":
				if c.ctx.Arch != "" {
					return strVal(c.ctx.Arch)
				}
				return strVal(ir.DefaultArch())
			case "user":
				if c.ctx.User != "" {
					return strVal(c.ctx.User)
				}
				return strVal(ir.CurrentUsername())
			case "home":
				return strVal(c.ctx.Home)
			case "config_dir":
				return strVal(c.ctx.ConfigDir)
			default:
				c.bag.Add(span, "E2024", fmt.Sprintf("unknown ctx field %q", field), "valid ctx fields: machine, hostname, platform, arch, user, home, config_dir")
				return invalidVal()
			}
		case "sh":
			switch field {
			case "var", "home", "concat", "capture":
				return fnVal("sh." + field)
			default:
				c.bag.Add(span, "E2024", fmt.Sprintf("unknown sh helper %q", field), "valid sh helpers: sh.var, sh.home, sh.concat, sh.capture")
				return invalidVal()
			}
		case "secret":
			switch field {
			case "op", "keychain", "pass", "env":
				return fnVal("secret." + field)
			default:
				c.bag.Add(span, "E2024", fmt.Sprintf("unknown secret helper %q", field), "valid secret helpers: secret.op, secret.keychain, secret.pass, secret.env")
				return invalidVal()
			}
		case "docker", "sbx", "cua", "microsandbox":
			return fnVal(obj.Namespace + "." + field)
		}
	case ValResourceGroup:
		if id, ok := obj.ResourceBy[field]; ok {
			return Value{Kind: ValResource, ResourceID: id}
		}
		c.bag.Add(span, "E2024", fmt.Sprintf("resource group has no member %q", field), "")
		return invalidVal()
	case ValMap:
		if v, ok := obj.Map[field]; ok {
			return v
		}
		c.bag.Add(span, "E2024", fmt.Sprintf("map has no key %q", field), "")
		return invalidVal()
	default:
		c.bag.Add(span, "E2024", fmt.Sprintf("cannot access field %q on value of type %s", field, obj.Kind), "")
	}
	return invalidVal()
}

// evalEnum evaluates a bare keyword identifier (or string) against an allowed set.
func (c *compiler) evalEnum(expr ast.Expr, sc *evalScope, allowed []string) (string, bool) {
	if expr == nil {
		return "", false
	}
	var candidate string
	if id, ok := expr.(*ast.IdentExpr); ok {
		candidate = id.Name
	} else {
		v := c.evalExpr(expr, sc)
		if v.Kind == ValInvalid {
			return "", false
		}
		if v.Kind != ValString {
			c.bag.Add(expr.GetSpan(), "E2025", fmt.Sprintf("expected one of [%s], got %s", strings.Join(allowed, ", "), v.Kind), "")
			return "", false
		}
		candidate = v.Str
	}
	for _, a := range allowed {
		if candidate == a {
			return candidate, true
		}
	}
	c.bag.Add(expr.GetSpan(), "E2025", fmt.Sprintf("invalid value %q; expected one of [%s]", candidate, strings.Join(allowed, ", ")), "")
	return "", false
}

func detectLinuxManagerDefault() ir.PackageManager {
	for _, candidate := range []struct {
		bin string
		mgr ir.PackageManager
	}{
		{"apt-get", ir.ManagerApt},
		{"dnf", ir.ManagerDnf},
		{"yum", ir.ManagerYum},
		{"pacman", ir.ManagerPacman},
	} {
		if _, err := lookPath(candidate.bin); err == nil {
			return candidate.mgr
		}
	}
	return ir.ManagerApt
}

func lookPath(bin string) (string, error) {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		full := filepath.Join(dir, bin)
		info, err := os.Stat(full)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return full, nil
		}
	}
	return "", os.ErrNotExist
}

func normalizeManagerName(name string) ir.PackageManager {
	if name == "brew_cask" {
		return ir.ManagerBrewCask
	}
	return ir.PackageManager(name)
}

func isConcreteManager(m ir.PackageManager) bool {
	switch m {
	case ir.ManagerMise, ir.ManagerBrew, ir.ManagerBrewCask,
		ir.ManagerApt, ir.ManagerDnf, ir.ManagerYum,
		ir.ManagerPacman, ir.ManagerFlatpak, ir.ManagerMas:
		return true
	default:
		return false
	}
}
