package compiler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/remote"
	"github.com/dovocode/workstation/internal/render"
	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/internal/runtime/llamaswap"
	"github.com/dovocode/workstation/internal/secrets"
)

func (c *compiler) evalLlamaSwap(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2140", fmt.Sprintf("invalid llama_swap name %q", name), "")
	}

	var (
		binary             = filepath.Join(c.ctx.Home, ".local", "bin", "llama-swap")
		explicitBinary     = false
		version            = ""
		binarySHA256       = ""
		listen             = "127.0.0.1:8080"
		configPath         = filepath.Join(c.ctx.Home, ".config", "workstation", "llama-swap", name+".yaml")
		modelsDir          = filepath.Join(c.ctx.Home, ".local", "share", "models")
		watchConfig        = true
		healthCheckTimeout = int64(120)
		logLevel           = ""
		tlsCertFile        = ""
		tlsKeyFile         = ""
		macros             map[string]string
		serviceEnv         map[string]string
		enableService      = true
		dependsOn          []string
	)

	for _, f := range s.Fields {
		switch f.Key {
		case "binary":
			if v, ok := c.evalString(f.Value, sc, "binary"); ok {
				binary = ir.ExpandPath(v, c.ctx, false)
				explicitBinary = true
			}
		case "version":
			version, _ = c.evalString(f.Value, sc, "version")
		case "sha256":
			if v, ok := c.evalString(f.Value, sc, "sha256"); ok {
				if !ir.ValidSHA256(v) {
					c.bag.Add(f.Value.GetSpan(), "E2140", fmt.Sprintf("invalid sha256 %q", v), "")
				}
				binarySHA256 = strings.ToLower(v)
			}
		case "listen":
			listen, _ = c.evalString(f.Value, sc, "listen")
		case "config_path":
			if v, ok := c.evalString(f.Value, sc, "config_path"); ok {
				configPath = ir.ExpandPath(v, c.ctx, false)
			}
		case "models_dir":
			if v, ok := c.evalString(f.Value, sc, "models_dir"); ok {
				modelsDir = ir.ExpandPath(v, c.ctx, false)
			}
		case "watch_config":
			watchConfig, _ = c.evalBool(f.Value, sc, "watch_config")
		case "health_check_timeout":
			if v, ok := c.evalInt(f.Value, sc, "health_check_timeout"); ok {
				if v < 1 || v > 3600 {
					c.bag.Add(f.Value.GetSpan(), "E2140", "health_check_timeout must be between 1 and 3600 seconds", "")
				}
				healthCheckTimeout = v
			}
		case "log_level":
			logLevel, _ = c.evalEnum(f.Value, sc, []string{"debug", "info", "warn", "error"})
		case "tls_cert_file":
			if v, ok := c.evalString(f.Value, sc, "tls_cert_file"); ok {
				tlsCertFile = ir.ExpandPath(v, c.ctx, false)
			}
		case "tls_key_file":
			if v, ok := c.evalString(f.Value, sc, "tls_key_file"); ok {
				tlsKeyFile = ir.ExpandPath(v, c.ctx, false)
			}
		case "macros":
			macros, _ = c.evalStringMap(f.Value, sc, "macros")
		case "env", "environment":
			serviceEnv, _ = c.evalStringMap(f.Value, sc, f.Key)
		case "service":
			enableService, _ = c.evalBool(f.Value, sc, "service")
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2140", fmt.Sprintf("unknown field %q in llama_swap", f.Key), "")
		}
	}

	if (tlsCertFile == "") != (tlsKeyFile == "") {
		c.bag.Add(s.Span, "E2140", "llama_swap requires both tls_cert_file and tls_key_file when TLS is enabled", "")
	}

	modelDeps := make([]string, 0)
	modelsMap := map[string]any{}
	knownModelNames := map[string]bool{}
	groupsMap := map[string]any{}

	// Optional auto-download of llama-swap release binary when version is pinned.
	if version != "" && !explicitBinary {
		assetTag := version
		numVer := strings.TrimPrefix(version, "v")
		plat := string(c.effectivePlatform(sc))
		arch := c.ctx.Arch
		if arch == "" {
			arch = runtime.GOARCH
		}
		if arch != "arm64" && arch != "amd64" {
			arch = "amd64"
		}
		assetName := fmt.Sprintf("llama-swap_%s_%s_%s.tar.gz", numVer, plat, arch)
		mode755 := 0o755
		dlRes := ir.Resource{
			Kind:      ir.KindDownload,
			Name:      "llama-swap-" + name + "-bin",
			Source:    fmt.Sprintf("github:mostlygeek/llama-swap/%s@%s", assetName, assetTag),
			Target:    filepath.Dir(binary),
			SHA256:    binarySHA256,
			Extract:   "tar-gz",
			Include:   []string{"llama-swap"},
			Mode:      &mode755,
			DependsOn: dependsOn,
		}
		dlID := c.addResource(dlRes, s.Override, s.Span, sc)
		modelDeps = append(modelDeps, dlID)
	}

	for _, blk := range s.Blocks {
		switch blk.Name {
		case "model":
			modelID := strings.TrimSpace(blk.Label)
			if modelID == "" {
				c.bag.Add(blk.Span, "E2141", `llama_swap model block requires a name, e.g. model "qwen3-coder" { ... }`, "")
				continue
			}
			if _, dup := modelsMap[modelID]; dup {
				c.bag.Add(blk.Span, "E2141", fmt.Sprintf("duplicate model %q in llama_swap %q", modelID, name), "")
				continue
			}
			var (
				cmd           string
				cmdField      *ast.Field
				proxy         string
				proxyField    *ast.Field
				modelFilePath string
				inlineSource  string
				inlineSHA256  string
				inlineToken   string
				aliases       []string
				ttl           *int64
				checkEndpoint string
				envMap        map[string]string
				unlisted      *bool
				useModelName  string
			)
			for i := range blk.Fields {
				f := blk.Fields[i]
				switch f.Key {
				case "file":
					v := c.evalExpr(f.Value, sc)
					switch v.Kind {
					case ValString:
						modelFilePath = ir.ExpandPath(v.Str, c.ctx, false)
					case ValResource:
						if v.ResourceTarget == "" {
							c.bag.Add(f.Value.GetSpan(), "E2141", "model 'file' handle must be a download resource with a target path", "")
						} else {
							modelFilePath = v.ResourceTarget
							modelDeps = append(modelDeps, v.ResourceID)
						}
					case ValInvalid:
					default:
						c.bag.Add(f.Value.GetSpan(), "E2141", fmt.Sprintf("model 'file' expects a path string or download handle, got %s", v.Kind), "")
					}
				case "source":
					if v, ok := c.evalString(f.Value, sc, "source"); ok {
						if _, _, _, err := resources.ParseDownloadSource(v); err != nil {
							c.bag.Add(f.Value.GetSpan(), "E2141", err.Error(), "")
						}
						inlineSource = v
					}
				case "sha256":
					if v, ok := c.evalString(f.Value, sc, "sha256"); ok {
						if !ir.ValidSHA256(v) {
							c.bag.Add(f.Value.GetSpan(), "E2141", fmt.Sprintf("invalid sha256 %q", v), "")
						}
						inlineSHA256 = strings.ToLower(v)
					}
				case "token":
					inlineToken, _ = c.evalString(f.Value, sc, "token")
				case "cmd":
					fCopy := f
					cmdField = &fCopy
				case "proxy":
					fCopy := f
					proxyField = &fCopy
				case "aliases":
					aliases, _ = c.evalStringList(f.Value, sc, "aliases")
				case "ttl":
					if v, ok := c.evalInt(f.Value, sc, "ttl"); ok {
						if v < 0 {
							c.bag.Add(f.Value.GetSpan(), "E2141", "model ttl must be >= 0", "")
						}
						ttl = &v
					}
				case "check_endpoint":
					checkEndpoint, _ = c.evalString(f.Value, sc, "check_endpoint")
				case "env", "environment":
					envMap, _ = c.evalStringMap(f.Value, sc, f.Key)
				case "unlisted":
					if b, ok := c.evalBool(f.Value, sc, "unlisted"); ok {
						unlisted = &b
					}
				case "use_model_name":
					useModelName, _ = c.evalString(f.Value, sc, "use_model_name")
				default:
					c.bag.Add(f.KeySpan, "E2141", fmt.Sprintf("unknown field %q in llama_swap model %q", f.Key, modelID), "")
				}
			}
			if inlineSource != "" && modelFilePath != "" {
				c.bag.Add(blk.Span, "E2141", fmt.Sprintf("model %q cannot specify both 'file' and 'source'", modelID), "")
			}
			if inlineSource != "" {
				fileName := filepath.Base(strings.Split(inlineSource, "@")[0])
				if fileName == "" || fileName == "." || fileName == "/" {
					fileName = modelID + ".gguf"
				}
				modelFilePath = filepath.Join(modelsDir, fileName)
				dlRes := ir.Resource{
					Kind:      ir.KindDownload,
					Name:      fmt.Sprintf("llama-swap-%s-model-%s", name, sanitizeIDSegment(modelID)),
					Source:    inlineSource,
					Target:    modelFilePath,
					SHA256:    inlineSHA256,
					Token:     inlineToken,
					DependsOn: dependsOn,
				}
				dlID := c.addResource(dlRes, s.Override, blk.Span, sc)
				modelDeps = append(modelDeps, dlID)
			}
			// Bind llama-swap template placeholders in a model-local scope so ${PORT}, ${MODEL},
			// and declared macros work directly in `cmd` and `proxy` without manual escaping.
			modelScope := *sc
			modelEnv := newEnv(sc.env)
			modelEnv.vars["PORT"] = strVal("${PORT}")
			if modelFilePath != "" {
				modelEnv.vars["MODEL"] = strVal(modelFilePath)
			}
			for mKey := range macros {
				modelEnv.vars[mKey] = strVal("${" + mKey + "}")
			}
			modelScope.env = modelEnv
			if cmdField != nil {
				cmd, _ = c.evalString(cmdField.Value, &modelScope, "cmd")
			}
			if proxyField != nil {
				proxy, _ = c.evalString(proxyField.Value, &modelScope, "proxy")
			}
			if strings.TrimSpace(cmd) == "" {
				c.bag.Add(blk.Span, "E2141", fmt.Sprintf("llama_swap model %q requires 'cmd'", modelID), "")
				continue
			}

			entry := map[string]any{"cmd": cmd}
			if proxy != "" {
				entry["proxy"] = proxy
			}
			if len(aliases) > 0 {
				aliasAny := make([]any, len(aliases))
				for i, a := range aliases {
					aliasAny[i] = a
					knownModelNames[a] = true
				}
				entry["aliases"] = aliasAny
			}
			if ttl != nil {
				entry["ttl"] = *ttl
			}
			if checkEndpoint != "" {
				entry["checkEndpoint"] = checkEndpoint
			}
			if len(envMap) > 0 {
				envKeys := make([]string, 0, len(envMap))
				for k := range envMap {
					envKeys = append(envKeys, k)
				}
				slices.Sort(envKeys)
				envList := make([]any, 0, len(envKeys))
				for _, k := range envKeys {
					envList = append(envList, k+"="+envMap[k])
				}
				entry["env"] = envList
			}
			if unlisted != nil {
				entry["unlisted"] = *unlisted
			}
			if useModelName != "" {
				entry["useModelName"] = useModelName
			}
			modelsMap[modelID] = entry
			knownModelNames[modelID] = true

		case "group":
			groupID := strings.TrimSpace(blk.Label)
			if groupID == "" {
				c.bag.Add(blk.Span, "E2142", `llama_swap group block requires a name, e.g. group "coding" { ... }`, "")
				continue
			}
			if _, dup := groupsMap[groupID]; dup {
				c.bag.Add(blk.Span, "E2142", fmt.Sprintf("duplicate group %q in llama_swap %q", groupID, name), "")
				continue
			}
			var (
				swap       = true
				exclusive  = true
				persistent = false
				members    []string
			)
			for _, f := range blk.Fields {
				switch f.Key {
				case "swap":
					swap, _ = c.evalBool(f.Value, sc, "swap")
				case "exclusive":
					exclusive, _ = c.evalBool(f.Value, sc, "exclusive")
				case "persistent":
					persistent, _ = c.evalBool(f.Value, sc, "persistent")
				case "members":
					members, _ = c.evalStringList(f.Value, sc, "members")
				default:
					c.bag.Add(f.KeySpan, "E2142", fmt.Sprintf("unknown field %q in llama_swap group %q", f.Key, groupID), "")
				}
			}
			if len(members) == 0 {
				c.bag.Add(blk.Span, "E2142", fmt.Sprintf("llama_swap group %q requires non-empty 'members'", groupID), "")
				continue
			}
			membersAny := make([]any, len(members))
			for i, m := range members {
				membersAny[i] = m
			}
			groupsMap[groupID] = map[string]any{
				"swap":       swap,
				"exclusive":  exclusive,
				"persistent": persistent,
				"members":    membersAny,
			}

		default:
			c.bag.Add(blk.Span, "E2140", fmt.Sprintf("unknown nested block %q in llama_swap", blk.Name), "expected 'model \"name\" { ... }' or 'group \"name\" { ... }'")
		}
	}

	if len(modelsMap) == 0 {
		c.bag.Add(s.Span, "E2140", fmt.Sprintf("llama_swap %q requires at least one model block", name), "")
	}
	// Validate group member references against declared models/aliases.
	for gName, raw := range groupsMap {
		gm := raw.(map[string]any)
		for _, m := range gm["members"].([]any) {
			ms := m.(string)
			if !knownModelNames[ms] {
				c.bag.Add(s.Span, "E2142", fmt.Sprintf("llama_swap group %q references unknown model %q", gName, ms), "")
			}
		}
	}

	doc := map[string]any{
		"healthCheckTimeout": healthCheckTimeout,
		"models":             modelsMap,
	}
	if logLevel != "" {
		doc["logLevel"] = logLevel
	}
	if len(macros) > 0 {
		mAny := make(map[string]any, len(macros))
		for k, v := range macros {
			mAny[k] = v
		}
		doc["macros"] = mAny
	}
	if len(groupsMap) > 0 {
		doc["groups"] = groupsMap
	}

	cfgDeps := append(append([]string{}, dependsOn...), modelDeps...)
	cfgRes := ir.Resource{
		Kind:      ir.KindGeneratedFile,
		Target:    configPath,
		Format:    ir.FormatYAML,
		IfExists:  ir.IfExistsOverwrite,
		Value:     doc,
		DependsOn: dedupeStrings(cfgDeps),
	}
	cfgID := c.addResource(cfgRes, s.Override, s.Span, sc)

	// Hash config doc so LaunchAgent / systemd unit reloads cleanly on config updates.
	docRaw, _ := json.Marshal(doc)
	docSum := sha256.Sum256(docRaw)
	docHash := hex.EncodeToString(docSum[:8])

	logPath := filepath.Join(c.ctx.Home, ".local", "state", "workstation", "llama-swap", name+".log")
	svcLabel := "dev.workstation.llama-swap." + name
	svcName := "workstation-llama-swap-" + name

	args := []string{"-config", configPath, "-listen", listen}
	if watchConfig {
		args = append(args, "-watch-config")
	}
	if tlsCertFile != "" {
		args = append(args, "-tls-cert-file", tlsCertFile, "-tls-key-file", tlsKeyFile)
	}

	envCopy := map[string]string{"WORKSTATION_LLAMA_SWAP_CONFIG_HASH": docHash}
	for k, v := range serviceEnv {
		envCopy[k] = v
	}

	primaryID := cfgID
	if enableService {
		svcDeps := dedupeStrings(append(append([]string{}, cfgDeps...), cfgID))
		if c.effectivePlatform(sc) == ir.PlatformDarwin {
			runAtLoad := true
			keepAlive := true
			svcRes := ir.Resource{
				Kind:        ir.KindLaunchAgent,
				Label:       svcLabel,
				Program:     binary,
				Args:        args,
				Environment: envCopy,
				RunAtLoad:   &runAtLoad,
				KeepAlive:   &keepAlive,
				StdoutPath:  logPath,
				StderrPath:  logPath,
				DependsOn:   svcDeps,
			}
			primaryID = c.addResource(svcRes, s.Override, s.Span, sc)
		} else {
			svcRes := ir.Resource{
				Kind:        ir.KindSystemdService,
				Name:        svcName,
				Scope:       ir.SystemdUser,
				Description: fmt.Sprintf("Workstation llama-swap (%s)", name),
				Program:     binary,
				Args:        args,
				Environment: envCopy,
				Restart:     "on-failure",
				WantedBy:    "default.target",
				DependsOn:   svcDeps,
			}
			primaryID = c.addResource(svcRes, s.Override, s.Span, sc)
		}
	}

	payloadJSON, _ := json.Marshal(llamaswap.Payload{
		Name:         name,
		Binary:       binary,
		ConfigPath:   configPath,
		Listen:       listen,
		ServiceLabel: svcLabel,
		ServiceName:  svcName,
		LogPath:      logPath,
		TLS:          tlsCertFile != "",
	})
	for _, action := range []string{"validate", "status", "models", "logs", "restart"} {
		c.addTask(name+":"+action, ir.TaskDefinition{
			Command:     "workstation",
			Args:        []string{"_runtime", "llama-swap", string(payloadJSON), action},
			Description: fmt.Sprintf("llama-swap %s: %s", name, action),
		}, s.Override, s.Span, sc)
	}

	return Value{Kind: ValResource, ResourceID: primaryID, ResourceTarget: configPath}
}

func (c *compiler) evalMCPServer(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2145", fmt.Sprintf("invalid mcp_server name %q", name), "")
	}
	for _, blk := range s.Blocks {
		c.bag.Add(blk.Span, "E2145", fmt.Sprintf("unexpected nested block %q in mcp_server", blk.Name), "")
	}

	var (
		clients   []string
		command   string
		args      []string
		envMap    map[string]string
		urlStr    string
		headers   map[string]string
		transport = "http"
		disabled  *bool
		dependsOn []string
	)
	allowedClients := []string{"claude_code", "claude_desktop", "cursor", "vscode", "codex", "antigravity"}

	for _, f := range s.Fields {
		switch f.Key {
		case "clients":
			listExpr, ok := f.Value.(*ast.ListExpr)
			if !ok {
				if sl, ok2 := c.evalStringList(f.Value, sc, "clients"); ok2 {
					for _, cl := range sl {
						if !slices.Contains(allowedClients, cl) {
							c.bag.Add(f.Value.GetSpan(), "E2145", fmt.Sprintf("unknown MCP client %q", cl), "valid clients: "+strings.Join(allowedClients, ", "))
							continue
						}
						clients = append(clients, cl)
					}
				}
				continue
			}
			for _, elem := range listExpr.Items {
				if cl, ok := c.evalEnum(elem, sc, allowedClients); ok {
					clients = append(clients, cl)
				}
			}
		case "command":
			command, _ = c.evalString(f.Value, sc, "command")
		case "args":
			args, _ = c.evalStringList(f.Value, sc, "args")
		case "env", "environment":
			envMap, _ = c.evalStringMap(f.Value, sc, f.Key)
		case "url":
			if v, ok := c.evalString(f.Value, sc, "url"); ok {
				if !strings.HasPrefix(v, "https://") && !strings.HasPrefix(v, "http://127.0.0.1") && !strings.HasPrefix(v, "http://localhost") {
					c.bag.Add(f.Value.GetSpan(), "E2145", fmt.Sprintf("mcp_server url %q must use https:// or loopback http://", v), "")
				}
				urlStr = v
			}
		case "headers":
			headers, _ = c.evalStringMap(f.Value, sc, "headers")
		case "transport":
			transport, _ = c.evalEnum(f.Value, sc, []string{"http", "sse"})
		case "disabled":
			if b, ok := c.evalBool(f.Value, sc, "disabled"); ok {
				disabled = &b
			}
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2145", fmt.Sprintf("unknown field %q in mcp_server", f.Key), "")
		}
	}

	if len(clients) == 0 {
		c.bag.Add(s.Span, "E2145", "mcp_server requires at least one client in 'clients'", "")
	}
	if (command == "" && urlStr == "") || (command != "" && urlStr != "") {
		c.bag.Add(s.Span, "E2145", "mcp_server requires either 'command' (stdio) or 'url' (remote), not both", "")
	}
	if urlStr != "" && (len(args) > 0 || len(envMap) > 0) {
		c.bag.Add(s.Span, "E2145", "'args' and 'env' are only valid for stdio mcp_server ('command')", "")
	}
	if command != "" && len(headers) > 0 {
		c.bag.Add(s.Span, "E2145", "'headers' is only valid for remote mcp_server ('url')", "")
	}

	plat := c.effectivePlatform(sc)
	ids := make([]string, 0, len(clients))
	byClient := make(map[string]string, len(clients))

	for _, client := range dedupeStrings(clients) {
		target, format, mergePath, entry := buildMCPClientEntry(client, name, plat, c.ctx.Home, command, args, envMap, urlStr, headers, transport, disabled)
		hasSec := secrets.ContainsAny(entry)
		var mode *int
		if hasSec {
			m := 0o600
			mode = &m
		}
		res := ir.Resource{
			Kind:       ir.KindGeneratedFile,
			Target:     target,
			Format:     format,
			IfExists:   ir.IfExistsMerge,
			MergePath:  mergePath,
			Value:      entry,
			Mode:       mode,
			HasSecrets: hasSec,
			DependsOn:  dependsOn,
		}
		id := c.addResource(res, s.Override, s.Span, sc)
		ids = append(ids, id)
		byClient[client] = id
	}

	if len(ids) == 1 {
		return Value{Kind: ValResource, ResourceID: ids[0]}
	}
	return Value{Kind: ValResourceGroup, ResourceIDs: ids, ResourceBy: byClient}
}

func buildMCPClientEntry(
	client, name string,
	plat ir.Platform,
	home string,
	command string,
	args []string,
	envMap map[string]string,
	urlStr string,
	headers map[string]string,
	transport string,
	disabled *bool,
) (target string, format ir.StructuredFormat, mergePath []string, entry map[string]any) {
	entry = map[string]any{}
	if command != "" {
		entry["command"] = command
		if len(args) > 0 {
			a := make([]any, len(args))
			for i, v := range args {
				a[i] = v
			}
			entry["args"] = a
		}
		if len(envMap) > 0 {
			e := make(map[string]any, len(envMap))
			for k, v := range envMap {
				e[k] = v
			}
			entry["env"] = e
		}
	} else {
		entry["url"] = urlStr
		if client == "codex" {
			if len(headers) > 0 {
				h := make(map[string]any, len(headers))
				for k, v := range headers {
					h[k] = v
				}
				entry["http_headers"] = h
			}
		} else {
			entry["type"] = transport
			if len(headers) > 0 {
				h := make(map[string]any, len(headers))
				for k, v := range headers {
					h[k] = v
				}
				entry["headers"] = h
			}
		}
	}
	if disabled != nil {
		if client == "codex" {
			entry["enabled"] = !*disabled
		} else {
			entry["disabled"] = *disabled
		}
	}

	switch client {
	case "claude_code":
		return filepath.Join(home, ".claude.json"), ir.FormatJSON, []string{"mcpServers", name}, entry
	case "claude_desktop":
		if plat == ir.PlatformDarwin {
			return filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json"), ir.FormatJSON, []string{"mcpServers", name}, entry
		}
		return filepath.Join(home, ".config", "Claude", "claude_desktop_config.json"), ir.FormatJSON, []string{"mcpServers", name}, entry
	case "cursor":
		return filepath.Join(home, ".cursor", "mcp.json"), ir.FormatJSON, []string{"mcpServers", name}, entry
	case "vscode":
		if command != "" {
			entry["type"] = "stdio"
		}
		if plat == ir.PlatformDarwin {
			return filepath.Join(home, "Library", "Application Support", "Code", "User", "mcp.json"), ir.FormatJSON, []string{"servers", name}, entry
		}
		return filepath.Join(home, ".config", "Code", "User", "mcp.json"), ir.FormatJSON, []string{"servers", name}, entry
	case "codex":
		return filepath.Join(home, ".codex", "config.toml"), ir.FormatTOML, []string{"mcp_servers", name}, entry
	case "antigravity":
		return filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"), ir.FormatJSON, []string{"mcpServers", name}, entry
	default:
		return filepath.Join(home, ".config", client, "mcp.json"), ir.FormatJSON, []string{"mcpServers", name}, entry
	}
}

func (c *compiler) evalAgentTools(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2146", fmt.Sprintf("invalid agent_tools name %q", name), "")
	}
	for _, blk := range s.Blocks {
		c.bag.Add(blk.Span, "E2146", fmt.Sprintf("unexpected nested block %q in agent_tools", blk.Name), "")
	}

	var (
		clients       []string
		targets       []string
		title         string
		intro         string
		notes         map[string]string
		extraMarkdown string
		extraFile     string
		ifExists      = ir.IfExistsOverwrite
		dependsOn     []string
	)
	allowedClients := []string{"agents", "codex", "claude_code", "gemini", "antigravity", "opencode", "grok"}

	for _, f := range s.Fields {
		switch f.Key {
		case "clients":
			listExpr, ok := f.Value.(*ast.ListExpr)
			if !ok {
				if sl, ok2 := c.evalStringList(f.Value, sc, "clients"); ok2 {
					for _, cl := range sl {
						if !slices.Contains(allowedClients, cl) {
							c.bag.Add(f.Value.GetSpan(), "E2146", fmt.Sprintf("unknown agent_tools client %q", cl), "valid clients: "+strings.Join(allowedClients, ", "))
							continue
						}
						clients = append(clients, cl)
					}
				}
				continue
			}
			for _, elem := range listExpr.Items {
				if cl, ok := c.evalEnum(elem, sc, allowedClients); ok {
					clients = append(clients, cl)
				}
			}
		case "targets":
			targets, _ = c.evalStringList(f.Value, sc, "targets")
		case "title":
			title, _ = c.evalString(f.Value, sc, "title")
		case "intro":
			intro, _ = c.evalString(f.Value, sc, "intro")
		case "notes":
			notes, _ = c.evalStringMap(f.Value, sc, "notes")
		case "extra_markdown":
			extraMarkdown, _ = c.evalString(f.Value, sc, "extra_markdown")
		case "extra_file":
			if v, ok := c.evalString(f.Value, sc, "extra_file"); ok {
				if remote.IsRemote(sc.filePath) {
					c.bag.Add(f.Value.GetSpan(), "E2146", "extra_file is not allowed in remote .ws files", "inline extra_markdown instead")
					continue
				}
				resolved := ir.ExpandPath(v, c.ctx, true)
				rel, relErr := filepath.Rel(c.ctx.ConfigDir, resolved)
				if relErr != nil || strings.HasPrefix(rel, "..") {
					c.bag.Add(f.Value.GetSpan(), "E2146", fmt.Sprintf("extra_file %q must stay within config_dir", v), "")
					continue
				}
				if raw, readErr := c.opts.ReadFile(resolved); readErr != nil {
					c.bag.Add(f.Value.GetSpan(), "E2146", fmt.Sprintf("cannot read extra_file %q: %v", v, readErr), "")
				} else {
					extraFile = string(raw)
				}
			}
		case "if_exists":
			if pol, ok := c.evalEnum(f.Value, sc, []string{"overwrite", "update", "ignore"}); ok {
				ifExists = ir.IfExistsPolicy(pol)
			}
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2146", fmt.Sprintf("unknown field %q in agent_tools", f.Key), "")
		}
	}

	if len(clients) == 0 && len(targets) == 0 {
		c.bag.Add(s.Span, "E2146", "agent_tools requires at least one client in 'clients' or path in 'targets'", "")
	}

	combinedExtra := strings.TrimSpace(extraMarkdown)
	if trimmedFile := strings.TrimSpace(extraFile); trimmedFile != "" {
		if combinedExtra != "" {
			combinedExtra += "\n\n" + trimmedFile
		} else {
			combinedExtra = trimmedFile
		}
	}

	resolvedTargets := make([]string, 0, len(clients)+len(targets))
	byClient := make(map[string]string, len(clients))
	for _, cl := range dedupeStrings(clients) {
		resolvedTargets = append(resolvedTargets, agentToolsClientTarget(cl, c.ctx.Home))
	}
	for _, t := range targets {
		resolvedTargets = append(resolvedTargets, ir.ExpandPath(t, c.ctx, false))
	}
	resolvedTargets = dedupeStrings(resolvedTargets)

	ids := make([]string, 0, len(resolvedTargets))
	for _, target := range resolvedTargets {
		res := ir.Resource{
			Kind:      ir.KindGeneratedFile,
			Target:    target,
			Format:    ir.FormatText,
			IfExists:  ifExists,
			Value:     "",
			DependsOn: dependsOn,
		}
		id := c.addResource(res, s.Override, s.Span, sc)
		ids = append(ids, id)
	}
	for _, cl := range dedupeStrings(clients) {
		byClient[cl] = "file:" + agentToolsClientTarget(cl, c.ctx.Home)
	}

	if sc.active && len(ids) > 0 {
		c.agentTools = append(c.agentTools, agentToolsSpec{
			resourceIDs: ids,
			options: render.AgentToolsOptions{
				Title:         title,
				Intro:         intro,
				Notes:         notes,
				ExtraMarkdown: combinedExtra,
			},
		})
	}

	if len(ids) == 1 {
		return Value{Kind: ValResource, ResourceID: ids[0], ResourceTarget: resolvedTargets[0]}
	}
	return Value{Kind: ValResourceGroup, ResourceIDs: ids, ResourceBy: byClient}
}

func agentToolsClientTarget(client, home string) string {
	switch client {
	case "agents":
		return filepath.Join(home, ".agents", "TOOLS.md")
	case "codex":
		return filepath.Join(home, ".codex", "TOOLS.md")
	case "claude_code":
		return filepath.Join(home, ".claude", "TOOLS.md")
	case "gemini":
		return filepath.Join(home, ".gemini", "TOOLS.md")
	case "antigravity":
		return filepath.Join(home, ".gemini", "antigravity-cli", "TOOLS.md")
	case "opencode":
		return filepath.Join(home, ".config", "opencode", "TOOLS.md")
	case "grok":
		return filepath.Join(home, ".grok", "TOOLS.md")
	default:
		return filepath.Join(home, ".config", client, "TOOLS.md")
	}
}

func sanitizeIDSegment(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "item"
	}
	return out
}

func dedupeStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
