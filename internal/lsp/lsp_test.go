package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/remote"
)

func TestLSPFullSession(t *testing.T) {
	tmp := t.TempDir()
	wsPath := filepath.Join(tmp, "workstation.ws")
	wsURI := pathToURI(wsPath)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	srv := NewServer(Options{
		Machine:  "mac",
		Platform: ir.PlatformDarwin,
		Home:     tmp,
	})
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background(), inR, outW)
	}()

	reader := bufio.NewReader(outR)
	send := func(msg any) {
		t.Helper()
		if err := writeMessage(inW, msg); err != nil {
			t.Fatalf("writeMessage: %v", err)
		}
	}
	readNext := func() rpcMessage {
		t.Helper()
		raw, err := readMessage(reader)
		if err != nil {
			t.Fatalf("readMessage: %v", err)
		}
		var m rpcMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return m
	}

	// 1. initialize
	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	initResp := readNext()
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}

	// 2. didOpen with an intentional type error (decimal mode instead of octal)
	badDoc := "workstation \"demo\" {\n}\nlet versions: map[string, string] = { node = \"22\" }\nfile dotenv \"~/.env\" {\n  mode = 600\n  values = { A = \"1\" }\n}\ntask \"hi\" {\n  command = \"echo\"\n  args = [ctx.machine]\n}\nalias h = \"hi\"\n"
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri":        wsURI,
				"languageId": "workstation",
				"version":    1,
				"text":       badDoc,
			},
		},
	})
	diagNotif := readNext()
	if diagNotif.Method != "textDocument/publishDiagnostics" {
		t.Fatalf("expected publishDiagnostics, got %q", diagNotif.Method)
	}
	var diagParams struct {
		URI         string       `json:"uri"`
		Diagnostics []Diagnostic `json:"diagnostics"`
	}
	_ = json.Unmarshal(diagNotif.Params, &diagParams)
	if len(diagParams.Diagnostics) == 0 || diagParams.Diagnostics[0].Code != "E2093" {
		t.Fatalf("expected E2093 octal mode diagnostic, got %+v", diagParams.Diagnostics)
	}

	// 3. didChange fixes the error -> diagnostics clear
	goodDoc := strings.Replace(badDoc, "mode = 600", "mode = 0o600", 1)
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": wsURI, "version": 2},
			"contentChanges": []map[string]any{{"text": goodDoc}},
		},
	})
	diagNotif = readNext()
	_ = json.Unmarshal(diagNotif.Params, &diagParams)
	if len(diagParams.Diagnostics) != 0 {
		t.Fatalf("expected 0 diagnostics after fix, got %+v", diagParams.Diagnostics)
	}

	// 4. hover on `ctx.machine`
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "textDocument/hover",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": wsURI},
			"position":     map[string]any{"line": 9, "character": 15},
		},
	})
	hoverResp := readNext()
	rawHover, _ := json.Marshal(hoverResp.Result)
	if !strings.Contains(string(rawHover), "ctx.machine") {
		t.Fatalf("expected ctx.machine hover docs, got %s", rawHover)
	}

	// 5. completion after `ctx.`
	compDoc := goodDoc + "let m = ctx.\n"
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": wsURI, "version": 3},
			"contentChanges": []map[string]any{{"text": compDoc}},
		},
	})
	_ = readNext() // diagnostics for incomplete line
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "textDocument/completion",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": wsURI},
			"position":     map[string]any{"line": 12, "character": 12},
		},
	})
	compResp := readNext()
	rawComp, _ := json.Marshal(compResp.Result)
	if !strings.Contains(string(rawComp), `"machine"`) || !strings.Contains(string(rawComp), `"config_dir"`) {
		t.Fatalf("expected ctx.* completions, got %s", rawComp)
	}

	// 6. documentSymbol + formatting + definition on goodDoc
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": wsURI, "version": 4},
			"contentChanges": []map[string]any{{"text": goodDoc}},
		},
	})
	_ = readNext()

	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "textDocument/documentSymbol",
		"params":  map[string]any{"textDocument": map[string]any{"uri": wsURI}},
	})
	symResp := readNext()
	rawSym, _ := json.Marshal(symResp.Result)
	if !strings.Contains(string(rawSym), `"versions"`) || !strings.Contains(string(rawSym), `"task hi"`) {
		t.Fatalf("expected document symbols, got %s", rawSym)
	}

	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "textDocument/formatting",
		"params":  map[string]any{"textDocument": map[string]any{"uri": wsURI}},
	})
	fmtResp := readNext()
	rawFmt, _ := json.Marshal(fmtResp.Result)
	if !bytes.Contains(rawFmt, []byte("newText")) {
		t.Fatalf("expected formatting edit, got %s", rawFmt)
	}

	// 7. definition on `alias h = "hi"` jumps to `task "hi"` (line 7)
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "textDocument/definition",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": wsURI},
			"position":     map[string]any{"line": 11, "character": 11},
		},
	})
	defResp := readNext()
	rawDef, _ := json.Marshal(defResp.Result)
	if !strings.Contains(string(rawDef), `"line":7`) {
		t.Fatalf("expected alias definition to jump to task line 7, got %s", rawDef)
	}

	// 8. shutdown + exit
	send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "shutdown"})
	_ = readNext()
	send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	_ = inW.Close()

	if err := <-done; err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}
}

func TestLSPRemoteImportUsesCacheAndJumpsToBlob(t *testing.T) {
	dir := t.TempDir()
	cacheDir := t.TempDir()
	wsPath := filepath.Join(dir, "workstation.ws")
	wsURI := pathToURI(wsPath)

	// Pre-populate the local remote cache blob via Fetcher so LSP stays strictly offline.
	remoteBody := `task "remote_hi" {
  command = "echo"
  args    = ["hi"]
}
`
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(remoteBody))
	}))
	defer httpSrv.Close()
	cachedURL := httpSrv.URL + "/cached.ws"
	f := remote.NewFetcher(remote.FetcherOptions{CacheDir: cacheDir})
	if _, _, err := f.ReadRemote(cachedURL, ""); err != nil {
		t.Fatalf("seed cache failed: %v", err)
	}
	httpSrv.Close() // prove LSP never touches network

	srv := NewServer(Options{
		Machine:  "studio",
		Platform: ir.PlatformDarwin,
		Home:     dir,
		CacheDir: cacheDir,
	})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background(), inR, outW)
		_ = outW.Close()
	}()
	reader := bufio.NewReader(outR)
	send := func(msg any) {
		t.Helper()
		if err := writeMessage(inW, msg); err != nil {
			t.Fatalf("writeMessage: %v", err)
		}
	}
	readNext := func() rpcMessage {
		t.Helper()
		raw, err := readMessage(reader)
		if err != nil {
			t.Fatalf("readMessage: %v", err)
		}
		var m rpcMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return m
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	_ = readNext()

	// 1. Uncached remote import produces a helpful offline diagnostic (does not hang on network).
	uncachedDoc := "import \"https://example.com/base.ws\"\n"
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": wsURI, "languageId": "workstation", "version": 1, "text": uncachedDoc},
		},
	})
	diagMsg := readNext()
	if !strings.Contains(string(diagMsg.Params), "not cached locally") {
		t.Fatalf("expected offline cache hint diagnostic, got %s", diagMsg.Params)
	}

	// 2. Cached remote import compiles cleanly offline (even resolving aliases to remote tasks!)
	//    and Go-to-Definition jumps directly to the cached blob file.
	cachedDoc := "import \"" + cachedURL + "\"\nalias rh = \"remote_hi\"\n"
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": wsURI, "version": 2},
			"contentChanges": []map[string]any{{"text": cachedDoc}},
		},
	})
	cachedDiag := readNext()
	if !strings.Contains(string(cachedDiag.Params), `"diagnostics":[]`) {
		t.Fatalf("expected zero diagnostics for cached remote import, got %s", cachedDiag.Params)
	}
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "textDocument/definition",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": wsURI},
			"position":     map[string]any{"line": 0, "character": 12},
		},
	})
	defResp := readNext()
	rawDef, _ := json.Marshal(defResp.Result)
	if !strings.Contains(string(rawDef), "/blobs/") || !strings.Contains(string(rawDef), ".ws") {
		t.Fatalf("expected definition to jump to cached blob, got %s", rawDef)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "shutdown"})
	_ = readNext()
	send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestLSPUseDefinitionAndCachedExtensionSchemaDiagnostics(t *testing.T) {
	dir := t.TempDir()
	cacheRoot := t.TempDir()
	t.Setenv("WORKSTATION_CACHE_DIR", cacheRoot)

	// Write local parameterized module
	modPath := filepath.Join(dir, "db.ws")
	if err := os.WriteFile(modPath, []byte("param port: int = 5432\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-populate cached extension schema (proving LSP validates ext fields offline)
	extSchemaDir := extensions.DefaultSchemaCacheDir(dir)
	spec := ir.ExtensionSpec{Name: "acme", Command: "/nonexistent/acme-ext"}
	err := extensions.SaveCachedSchema(extSchemaDir, spec, extensions.Schema{
		Protocol: extensions.ProtocolVersion,
		Name:     "acme",
		Resources: map[string]extensions.ResourceSchema{
			"widget": {
				Fields: map[string]extensions.FieldSchema{
					"title": {Type: "string", Required: true},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveCachedSchema failed: %v", err)
	}

	wsPath := filepath.Join(dir, "workstation.ws")
	wsURI := pathToURI(wsPath)

	srv := NewServer(Options{
		Machine:  "studio",
		Platform: ir.PlatformDarwin,
		Home:     dir,
	})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background(), inR, outW)
		_ = outW.Close()
	}()
	reader := bufio.NewReader(outR)
	send := func(msg any) {
		t.Helper()
		if err := writeMessage(inW, msg); err != nil {
			t.Fatalf("writeMessage: %v", err)
		}
	}
	readNext := func() rpcMessage {
		t.Helper()
		raw, err := readMessage(reader)
		if err != nil {
			t.Fatalf("readMessage: %v", err)
		}
		var m rpcMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return m
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	_ = readNext()

	doc := `use "./db.ws" { port = 5432 }
extension "acme" {
  command = "/nonexistent/acme-ext"
}
ext acme.widget "bad" {
  unknown_field = 1
}
`
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": wsURI, "languageId": "workstation", "version": 1, "text": doc},
		},
	})
	// publishDiagnostics emits one notification per compiled local file (workstation.ws + db.ws).
	var foundE2081 bool
	for i := 0; i < 2; i++ {
		notif := readNext()
		if strings.Contains(string(notif.Params), `"E2081"`) {
			foundE2081 = true
		}
	}
	if !foundE2081 {
		t.Fatal("expected offline cached extension schema diagnostic E2081")
	}

	// Go-to-definition on `use "./db.ws"`
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "textDocument/definition",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": wsURI},
			"position":     map[string]any{"line": 0, "character": 7},
		},
	})
	defResp := readNext()
	rawDef, _ := json.Marshal(defResp.Result)
	if !strings.Contains(string(rawDef), "db.ws") {
		t.Fatalf("expected use Go-to-Definition to jump to db.ws, got %s", rawDef)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "shutdown"})
	_ = readNext()
	send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestLSPSubfileCompilesFromRootWorkstationWS(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "workstation"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dotfiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dotfiles", "auth.json"), []byte(`{"token":"abc"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	rootWS := `workstation "demo" {
  managers {
    darwin = brew
    linux  = apt
  }
}
import "./workstation/packages.ws"
import "./workstation/ai.ws"
import "./workstation/linux.ws" on linux
`
	packagesWS := `tools mise {
  go = "latest"
}
`
	aiWS := `let auth = read_json("dotfiles/auth.json")
file json "~/.config/demo/auth.json" {
  depends_on = ["package:mise:go"]
  value      = { token = auth.token }
}
`
	linuxWS := `systemd_service "demo" {
  program = "/usr/bin/true"
}
`
	standaloneWS := `file dotenv "~/.standalone.env" {
  mode   = 600
  values = { A = "1" }
}
`

	rootPath := filepath.Join(dir, "workstation.ws")
	packagesPath := filepath.Join(dir, "workstation", "packages.ws")
	aiPath := filepath.Join(dir, "workstation", "ai.ws")
	linuxPath := filepath.Join(dir, "workstation", "linux.ws")
	standalonePath := filepath.Join(dir, "workstation", "standalone.ws")
	for p, body := range map[string]string{
		rootPath:       rootWS,
		packagesPath:   packagesWS,
		aiPath:         aiWS,
		linuxPath:      linuxWS,
		standalonePath: standaloneWS,
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	srv := NewServer(Options{
		Machine:  "studio",
		Platform: ir.PlatformDarwin,
		Home:     dir,
		Version:  "0.8.8",
	})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background(), inR, outW)
		_ = outW.Close()
	}()
	reader := bufio.NewReader(outR)
	send := func(msg any) {
		t.Helper()
		if err := writeMessage(inW, msg); err != nil {
			t.Fatalf("writeMessage: %v", err)
		}
	}
	readNext := func() rpcMessage {
		t.Helper()
		raw, err := readMessage(reader)
		if err != nil {
			t.Fatalf("readMessage: %v", err)
		}
		var m rpcMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return m
	}

	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"rootUri": pathToURI(dir)},
	})
	initResp := readNext()
	rawInit, _ := json.Marshal(initResp.Result)
	if !strings.Contains(string(rawInit), `"0.8.8"`) {
		t.Fatalf("expected serverInfo.version 0.8.8, got %s", rawInit)
	}

	collectDiags := func(count int) map[string][]Diagnostic {
		out := make(map[string][]Diagnostic, count)
		for i := 0; i < count; i++ {
			notif := readNext()
			if notif.Method != "textDocument/publishDiagnostics" {
				t.Fatalf("expected publishDiagnostics, got %q", notif.Method)
			}
			var p struct {
				URI         string       `json:"uri"`
				Diagnostics []Diagnostic `json:"diagnostics"`
			}
			_ = json.Unmarshal(notif.Params, &p)
			out[uriToPath(p.URI)] = p.Diagnostics
		}
		return out
	}

	// 1. Opening workstation/ai.ws compiles via root workstation.ws -> 0 diagnostics across all 4 project files.
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": pathToURI(aiPath), "languageId": "workstation", "version": 1, "text": aiWS},
		},
	})
	for file, diags := range collectDiags(4) {
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics for %s when opening ai.ws, got %+v", file, diags)
		}
	}

	// 2. Opening platform-guarded workstation/linux.ws on darwin compiles via root workstation.ws -> 0 diagnostics.
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": pathToURI(linuxPath), "languageId": "workstation", "version": 1, "text": linuxWS},
		},
	})
	for file, diags := range collectDiags(4) {
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics for %s when opening linux.ws on darwin, got %+v", file, diags)
		}
	}

	// 3. Introducing a real error in workstation/ai.ws reports it on ai.ws via live in-memory buffer.
	brokenAI := aiWS + "file dotenv \"~/.bad.env\" {\n  mode = 600\n  values = { A = \"1\" }\n}\n"
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": pathToURI(aiPath), "version": 2},
			"contentChanges": []map[string]any{{"text": brokenAI}},
		},
	})
	diagsAfterEdit := collectDiags(4)
	if len(diagsAfterEdit[aiPath]) == 0 || diagsAfterEdit[aiPath][0].Code != "E2093" {
		t.Fatalf("expected E2093 on ai.ws after live edit, got %+v", diagsAfterEdit)
	}

	// 4. Standalone .ws file not imported by workstation.ws still compiles on its own and reports its error.
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": pathToURI(standalonePath), "languageId": "workstation", "version": 1, "text": standaloneWS},
		},
	})
	standaloneDiags := collectDiags(3) // standalone.ws + cleared non-open root/packages files
	if len(standaloneDiags[standalonePath]) == 0 || standaloneDiags[standalonePath][0].Code != "E2093" {
		t.Fatalf("expected E2093 on standalone.ws, got %+v", standaloneDiags)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "shutdown"})
	_ = readNext()
	send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}
