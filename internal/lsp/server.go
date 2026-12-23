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
}

// Server implements a Language Server Protocol 3.17 server for Workstation `.ws` files.
type Server struct {
	opts Options

	mu             sync.RWMutex
	docs           map[string]string // clean file path -> text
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
	return &Server{
		opts:           opts,
		docs:           make(map[string]string),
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
				"version": "0.8.1",
			},
		}, nil)

	case "initialized":
		// no-op notification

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
			s.mu.Lock()
			delete(s.docs, path)
			delete(s.publishedFiles, path)
			s.mu.Unlock()
			s.notify("textDocument/publishDiagnostics", map[string]any{
				"uri":         params.TextDocument.URI,
				"diagnostics": []Diagnostic{},
			})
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
		s.reply(req.ID, computeDefinition(path, text, params.Position, s.offlineFetcher(path)), nil)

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

func (s *Server) publishDiagnosticsFor(entryPath string) {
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
	res := compiler.CompileFile(cleanEntry, irCtx, compiler.Options{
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

	byFile := map[string][]Diagnostic{
		cleanEntry: {},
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
