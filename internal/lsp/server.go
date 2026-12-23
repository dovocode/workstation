package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/dovocode/workstation/internal/dsl/compiler"
	"github.com/dovocode/workstation/internal/dsl/diag"
	"github.com/dovocode/workstation/internal/dsl/format"
	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/remote"
)

// Options configures the LSP server's context defaults.
type Options struct {
	Machine  string
	Platform ir.Platform
	Home     string
	CacheDir string
	Version  string
}

// Server implements a Language Server Protocol 3.17 server for Workstation `.ws` files.
type Server struct {
	opts Options

	mu             sync.RWMutex
	docs           map[string]string // clean file path -> text
	docRoots       map[string]string // clean file path -> resolved root workstation.ws path
	workspaceRoots []string          // clean workspace folder roots from initialize
	publishedFiles map[string]bool   // clean file paths with active diagnostics
	shutdown       bool

	writeMu sync.Mutex
	out     io.Writer
}

// NewServer creates a new `.ws` LSP server instance.
func NewServer(opts Options) *Server {
	if opts.Home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			opts.Home = h
		}
	}
	if opts.Machine == "" {
		if host, err := os.Hostname(); err == nil {
			opts.Machine = strings.Split(host, ".")[0]
		} else {
			opts.Machine = "localhost"
		}
	}
	if opts.Platform == "" {
		if runtime.GOOS == "linux" {
			opts.Platform = ir.PlatformLinux
		} else {
			opts.Platform = ir.PlatformDarwin
		}
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	return &Server{
		opts:           opts,
		docs:           make(map[string]string),
		docRoots:       make(map[string]string),
		publishedFiles: make(map[string]bool),
	}
}

// Serve runs the JSON-RPC loop reading from in and writing responses/notifications to out.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	s.out = out
	reader := bufio.NewReader(in)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		raw, err := readMessage(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var req rpcMessage
		if err := json.Unmarshal(raw, &req); err != nil {
			continue
		}
		if req.Method == "exit" {
			return nil
		}
		s.handleMessage(&req)
	}
}

func (s *Server) send(msg any) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.out != nil {
		_ = writeMessage(s.out, msg)
	}
}

func (s *Server) reply(id *json.RawMessage, result any, rpcErr *rpcError) {
	if id == nil {
		return
	}
	s.send(rpcMessage{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
		Error:   rpcErr,
	})
}

func (s *Server) notify(method string, params any) {
	raw, err := json.Marshal(params)
	if err != nil {
		return
	}
	s.send(rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  raw,
	})
}

func (s *Server) handleMessage(req *rpcMessage) {
	switch req.Method {
	case "initialize":
		var params struct {
			RootURI          string `json:"rootUri"`
			RootPath         string `json:"rootPath"`
			WorkspaceFolders []struct {
				URI string `json:"uri"`
			} `json:"workspaceFolders"`
		}
		if json.Unmarshal(req.Params, &params) == nil {
			var roots []string
			for _, f := range params.WorkspaceFolders {
				if f.URI != "" {
					roots = appendUniquePath(roots, uriToPath(f.URI))
				}
			}
			if params.RootURI != "" {
				roots = appendUniquePath(roots, uriToPath(params.RootURI))
			} else if params.RootPath != "" {
				roots = appendUniquePath(roots, filepath.Clean(params.RootPath))
			}
			s.mu.Lock()
			s.workspaceRoots = roots
			s.mu.Unlock()
		}
		s.reply(req.ID, map[string]any{
			"capabilities": map[string]any{
				"textDocumentSync":           1, // Full sync
				"hoverProvider":              true,
				"definitionProvider":         true,
				"documentSymbolProvider":     true,
				"documentFormattingProvider": true,
				"completionProvider": map[string]any{
					"triggerCharacters": []string{".", " "},
				},
			},
			"serverInfo": map[string]any{
				"name":    "workstation-lsp",
				"version": s.opts.Version,
			},
		}, nil)

	case "initialized":
		// no-op notification

	case "workspace/didChangeWorkspaceFolders":
		var params struct {
			Event struct {
				Added []struct {
					URI string `json:"uri"`
				} `json:"added"`
				Removed []struct {
					URI string `json:"uri"`
				} `json:"removed"`
			} `json:"event"`
		}
		if json.Unmarshal(req.Params, &params) == nil {
			s.mu.Lock()
			removed := make(map[string]bool, len(params.Event.Removed))
			for _, f := range params.Event.Removed {
				if f.URI != "" {
					removed[uriToPath(f.URI)] = true
				}
			}
			kept := s.workspaceRoots[:0]
			for _, r := range s.workspaceRoots {
				if !removed[r] {
					kept = append(kept, r)
				}
			}
			for _, f := range params.Event.Added {
				if f.URI != "" {
					kept = appendUniquePath(kept, uriToPath(f.URI))
				}
			}
			s.workspaceRoots = kept
			s.mu.Unlock()
		}

	case "shutdown":
		s.mu.Lock()
		s.shutdown = true
		s.mu.Unlock()
		s.reply(req.ID, nil, nil)

	case "textDocument/didOpen":
		var params struct {
			TextDocument struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"textDocument"`
		}
		if json.Unmarshal(req.Params, &params) == nil {
			path := uriToPath(params.TextDocument.URI)
			s.setDoc(path, params.TextDocument.Text)
			s.publishDiagnosticsFor(path)
		}

	case "textDocument/didChange":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			ContentChanges []struct {
				Text string `json:"text"`
			} `json:"contentChanges"`
		}
		if json.Unmarshal(req.Params, &params) == nil && len(params.ContentChanges) > 0 {
			path := uriToPath(params.TextDocument.URI)
			text := params.ContentChanges[len(params.ContentChanges)-1].Text
			s.setDoc(path, text)
			s.publishDiagnosticsFor(path)
		}

	case "textDocument/didSave":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Text *string `json:"text,omitempty"`
		}
		if json.Unmarshal(req.Params, &params) == nil {
			path := uriToPath(params.TextDocument.URI)
			if params.Text != nil {
				s.setDoc(path, *params.Text)
			}
			s.publishDiagnosticsFor(path)
		}

	case "textDocument/didClose":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		if json.Unmarshal(req.Params, &params) == nil {
			path := uriToPath(params.TextDocument.URI)
			var siblingOpen string
			s.mu.Lock()
			prevRoot := s.docRoots[path]
			delete(s.docs, path)
			delete(s.docRoots, path)
			if prevRoot != "" {
				for openDoc, root := range s.docRoots {
					if root == prevRoot {
						siblingOpen = openDoc
						break
					}
				}
			}
			if siblingOpen == "" {
				delete(s.publishedFiles, path)
			}
			s.mu.Unlock()
			if siblingOpen != "" {
				s.publishDiagnosticsFor(siblingOpen)
			} else {
				s.notify("textDocument/publishDiagnostics", map[string]any{
					"uri":         params.TextDocument.URI,
					"diagnostics": []Diagnostic{},
				})
			}
		}

	case "textDocument/formatting":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		if json.Unmarshal(req.Params, &params) != nil {
			s.reply(req.ID, []TextEdit{}, nil)
			return
		}
		path := uriToPath(params.TextDocument.URI)
		text, ok := s.getDoc(path)
		if !ok {
			s.reply(req.ID, []TextEdit{}, nil)
			return
		}
		formatted, bag := format.Source(path, text)
		if bag.HasErrors() || formatted == text {
			s.reply(req.ID, []TextEdit{}, nil)
			return
		}
		s.reply(req.ID, []TextEdit{{
			Range:   fullDocumentRange(text),
			NewText: formatted,
		}}, nil)

	case "textDocument/documentSymbol":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		if json.Unmarshal(req.Params, &params) != nil {
			s.reply(req.ID, []DocumentSymbol{}, nil)
			return
		}
		path := uriToPath(params.TextDocument.URI)
		text, ok := s.getDoc(path)
		if !ok {
			s.reply(req.ID, []DocumentSymbol{}, nil)
			return
		}
		s.reply(req.ID, extractDocumentSymbols(path, text), nil)

	case "textDocument/hover":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Position Position `json:"position"`
		}
		if json.Unmarshal(req.Params, &params) != nil {
			s.reply(req.ID, nil, nil)
			return
		}
		path := uriToPath(params.TextDocument.URI)
		text, ok := s.getDoc(path)
		if !ok {
			s.reply(req.ID, nil, nil)
			return
		}
		s.reply(req.ID, computeHover(path, text, params.Position), nil)

	case "textDocument/completion":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Position Position `json:"position"`
		}
		if json.Unmarshal(req.Params, &params) != nil {
			s.reply(req.ID, []CompletionItem{}, nil)
			return
		}
		path := uriToPath(params.TextDocument.URI)
		text, ok := s.getDoc(path)
		if !ok {
			s.reply(req.ID, []CompletionItem{}, nil)
			return
		}
		s.reply(req.ID, computeCompletions(path, text, params.Position), nil)

	case "textDocument/definition":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Position Position `json:"position"`
		}
		if json.Unmarshal(req.Params, &params) != nil {
			s.reply(req.ID, nil, nil)
			return
		}
		path := uriToPath(params.TextDocument.URI)
		text, ok := s.getDoc(path)
		if !ok {
			s.reply(req.ID, nil, nil)
			return
		}
		s.reply(req.ID, computeDefinition(path, text, params.Position, s.offlineFetcher(s.rootFor(path))), nil)

	default:
		if req.ID != nil {
			s.reply(req.ID, nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method})
		}
	}
}

func (s *Server) setDoc(path, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docs[filepath.Clean(path)] = text
}

func (s *Server) getDoc(path string) (string, bool) {
	s.mu.RLock()
	text, ok := s.docs[filepath.Clean(path)]
	s.mu.RUnlock()
	if ok {
		return text, true
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(raw), true
}

func (s *Server) offlineFetcher(entryPath string) *remote.Fetcher {
	cacheDir := s.opts.CacheDir
	if cacheDir == "" {
		cacheDir = remote.DefaultCacheDir(s.opts.Home)
	}
	lockedPins, _ := persistence.ReadLockedRemotes(persistence.LockPath(entryPath))
	return remote.NewFetcher(remote.FetcherOptions{
		CacheDir:   cacheDir,
		LockedPins: lockedPins,
		Offline:    true,
	})
}

func (s *Server) rootFor(path string) string {
	clean := filepath.Clean(path)
	s.mu.RLock()
	root := s.docRoots[clean]
	s.mu.RUnlock()
	if root != "" {
		return root
	}
	return clean
}

func (s *Server) fileExists(path string) bool {
	clean := filepath.Clean(path)
	s.mu.RLock()
	_, open := s.docs[clean]
	s.mu.RUnlock()
	if open {
		return true
	}
	info, err := os.Stat(clean)
	return err == nil && !info.IsDir()
}

func (s *Server) findCandidateRoots(cleanOpen string) []string {
	if filepath.Base(cleanOpen) == "workstation.ws" {
		return []string{cleanOpen}
	}
	s.mu.RLock()
	wsRoots := append([]string(nil), s.workspaceRoots...)
	s.mu.RUnlock()

	wsRootSet := make(map[string]bool, len(wsRoots))
	for _, r := range wsRoots {
		wsRootSet[filepath.Clean(r)] = true
	}

	var candidates []string
	dir := filepath.Dir(cleanOpen)
	home := filepath.Clean(s.opts.Home)
	for depth := 0; depth < 16; depth++ {
		cand := filepath.Join(dir, "workstation.ws")
		if s.fileExists(cand) {
			candidates = appendUniquePath(candidates, cand)
		}
		if wsRootSet[dir] || hasGitMarker(dir) || (home != "" && dir == home) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	for _, r := range wsRoots {
		if isWithinDir(cleanOpen, r) {
			cand := filepath.Join(r, "workstation.ws")
			if s.fileExists(cand) {
				candidates = appendUniquePath(candidates, cand)
			}
		}
	}
	return candidates
}

func (s *Server) compileEntry(entryPath string) *compiler.Result {
	cleanEntry := filepath.Clean(entryPath)
	irCtx := ir.Context{
		Machine:   s.opts.Machine,
		Hostname:  s.opts.Machine + ".local",
		Platform:  s.opts.Platform,
		Arch:      ir.DefaultArch(),
		User:      ir.CurrentUsername(),
		Home:      s.opts.Home,
		ConfigDir: filepath.Dir(cleanEntry),
	}
	fetcher := s.offlineFetcher(cleanEntry)
	extCacheDir := extensions.DefaultSchemaCacheDir(s.opts.Home)
	return compiler.CompileFile(cleanEntry, irCtx, compiler.Options{
		ReadFile: func(p string) ([]byte, error) {
			cp := filepath.Clean(p)
			s.mu.RLock()
			text, ok := s.docs[cp]
			s.mu.RUnlock()
			if ok {
				return []byte(text), nil
			}
			return os.ReadFile(cp)
		},
		ReadRemote:       fetcher.ReadRemote,
		ExtensionSchemas: extensions.LoadAllCachedSchemas(extCacheDir),
	})
}

func (s *Server) compileForFile(openPath string) (string, *compiler.Result) {
	cleanOpen := filepath.Clean(openPath)
	for _, cand := range s.findCandidateRoots(cleanOpen) {
		res := s.compileEntry(cand)
		if cand == cleanOpen || sourcesContain(res.Sources, cleanOpen) {
			return cand, res
		}
	}
	return cleanOpen, s.compileEntry(cleanOpen)
}

func (s *Server) publishDiagnosticsFor(openPath string) {
	cleanOpen := filepath.Clean(openPath)
	cleanEntry, res := s.compileForFile(cleanOpen)

	byFile := map[string][]Diagnostic{
		cleanEntry: {},
		cleanOpen:  {},
	}
	for srcFile := range res.Sources {
		if remote.IsRemote(srcFile) {
			continue
		}
		byFile[filepath.Clean(srcFile)] = []Diagnostic{}
	}
	for _, item := range res.Bag.Items {
		target := item.Span.File
		msg := item.Message
		if item.Hint != "" {
			msg += "\nHint: " + item.Hint
		}
		if remote.IsRemote(target) {
			msg = fmt.Sprintf("[%s:%d:%d] %s", target, item.Span.Line, item.Span.Col, msg)
			target = cleanEntry
		} else {
			target = filepath.Clean(target)
			if target == "" || target == "." {
				target = cleanEntry
			}
		}
		byFile[target] = append(byFile[target], Diagnostic{
			Range:    spanToRange(item.Span),
			Severity: 1,
			Code:     item.Code,
			Source:   "workstation",
			Message:  msg,
		})
	}

	s.mu.Lock()
	if _, open := s.docs[cleanOpen]; open {
		s.docRoots[cleanOpen] = cleanEntry
	}
	for prev := range s.publishedFiles {
		if _, ok := byFile[prev]; !ok {
			// Leave other open independent files untouched; only clear if not open.
			if _, stillOpen := s.docs[prev]; !stillOpen {
				byFile[prev] = []Diagnostic{}
				delete(s.publishedFiles, prev)
			}
		}
	}
	for f := range byFile {
		s.publishedFiles[f] = true
	}
	s.mu.Unlock()

	for file, diags := range byFile {
		s.notify("textDocument/publishDiagnostics", map[string]any{
			"uri":         pathToURI(file),
			"diagnostics": diags,
		})
	}
}

func appendUniquePath(paths []string, candidate string) []string {
	clean := filepath.Clean(candidate)
	if clean == "" || clean == "." {
		return paths
	}
	for _, existing := range paths {
		if existing == clean {
			return paths
		}
	}
	return append(paths, clean)
}

func hasGitMarker(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func isWithinDir(path, root string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func sourcesContain(sources map[string]string, target string) bool {
	cleanTarget := filepath.Clean(target)
	if _, ok := sources[cleanTarget]; ok {
		return true
	}
	realTarget, err := filepath.EvalSymlinks(cleanTarget)
	if err != nil {
		return false
	}
	for src := range sources {
		if remote.IsRemote(src) {
			continue
		}
		if realSrc, err := filepath.EvalSymlinks(src); err == nil && realSrc == realTarget {
			return true
		}
	}
	return false
}

func spanToRange(sp diag.Span) Range {
	startLine := max(sp.Line-1, 0)
	startCol := max(sp.Col-1, 0)
	endLine := sp.EndLine - 1
	endCol := sp.EndCol - 1
	if endLine < startLine || (endLine == startLine && endCol <= startCol) {
		endLine = startLine
		endCol = startCol + 1
	}
	return Range{
		Start: Position{Line: startLine, Character: startCol},
		End:   Position{Line: endLine, Character: endCol},
	}
}

func fullDocumentRange(text string) Range {
	lines := strings.Split(text, "\n")
	lastLine := len(lines) - 1
	return Range{
		Start: Position{Line: 0, Character: 0},
		End:   Position{Line: lastLine, Character: len(lines[lastLine])},
	}
}
