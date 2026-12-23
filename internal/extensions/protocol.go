package extensions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/dovocode/workstation/internal/ir"
)

// ProtocolVersion is the version of the JSON stdio extension protocol.
const ProtocolVersion = 1

const maxResponseBytes = 4 << 20 // 4 MiB

// FieldSchema describes a single typed field accepted by an extension resource.
type FieldSchema struct {
	Type        string `json:"type"` // string | int | bool | list | map | any
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

// ResourceSchema describes one custom resource type exposed by an extension.
type ResourceSchema struct {
	Description string                 `json:"description,omitempty"`
	Fields      map[string]FieldSchema `json:"fields,omitempty"`
}

// Schema is returned by an extension's `describe` action for validation and LSP tooling.
type Schema struct {
	Protocol  int                       `json:"protocol"`
	Name      string                    `json:"name"`
	Version   string                    `json:"version,omitempty"`
	Resources map[string]ResourceSchema `json:"resources,omitempty"`
	Error     string                    `json:"error,omitempty"`
}

// PreviousState provides prior ownership state to inspect/apply/remove calls.
type PreviousState struct {
	Properties    map[string]any `json:"properties,omitempty"`
	InstalledHash string         `json:"installedHash,omitempty"`
}

// Request is the JSON payload written to an extension's stdin (or passed to an in-process Provider).
type Request struct {
	Protocol   int            `json:"protocol"`
	Action     string         `json:"action"` // describe | inspect | apply | remove
	Extension  string         `json:"extension"`
	Type       string         `json:"type,omitempty"`
	Name       string         `json:"name,omitempty"`
	ID         string         `json:"id,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
	Context    ir.Context     `json:"context"`
	Previous   *PreviousState `json:"previous,omitempty"`
}

// InspectResponse reports live resource state without mutating the host.
type InspectResponse struct {
	Protocol      int    `json:"protocol"`
	Present       bool   `json:"present"`
	Matches       bool   `json:"matches"`
	InstalledHash string `json:"installedHash,omitempty"`
	Detail        string `json:"detail,omitempty"`
	Conflict      string `json:"conflict,omitempty"`
	Error         string `json:"error,omitempty"`
}

// ApplyResponse reports the outcome of reconciling an extension resource.
type ApplyResponse struct {
	Protocol      int    `json:"protocol"`
	Changed       bool   `json:"changed"`
	InstalledHash string `json:"installedHash,omitempty"`
	Detail        string `json:"detail,omitempty"`
	Error         string `json:"error,omitempty"`
}

// RemoveResponse reports the outcome of removing a previously owned extension resource.
type RemoveResponse struct {
	Protocol int    `json:"protocol"`
	Removed  bool   `json:"removed"`
	Error    string `json:"error,omitempty"`
}

// Provider is implemented by in-process Go extensions registered via pkg/workstation.
type Provider interface {
	Describe(ctx context.Context) (Schema, error)
	Inspect(ctx context.Context, req Request) (InspectResponse, error)
	Apply(ctx context.Context, req Request) (ApplyResponse, error)
	Remove(ctx context.Context, req Request) (RemoveResponse, error)
}

// Registry holds in-process Go extension providers keyed by extension name.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewRegistry creates an empty in-process provider registry.
func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]Provider)}
}

// Register binds a Go Provider to an extension name.
func (r *Registry) Register(name string, provider Provider) {
	if r == nil || name == "" || provider == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[name] = provider
}

// Get looks up a registered in-process Provider by name.
func (r *Registry) Get(name string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

// Snapshot returns a shallow copy of all registered in-process providers.
func (r *Registry) Snapshot() map[string]Provider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]Provider, len(r.providers))
	for k, v := range r.providers {
		out[k] = v
	}
	return out
}

type registryCtxKey struct{}

// WithRegistry attaches an in-process extension registry to ctx.
func WithRegistry(ctx context.Context, reg *Registry) context.Context {
	if reg == nil {
		return ctx
	}
	return context.WithValue(ctx, registryCtxKey{}, reg)
}

// RegistryFromContext extracts the attached extension registry, if any.
func RegistryFromContext(ctx context.Context) *Registry {
	if ctx == nil {
		return nil
	}
	reg, _ := ctx.Value(registryCtxKey{}).(*Registry)
	return reg
}

// ValidationIssue describes a schema violation found while checking an ext resource.
type ValidationIssue struct {
	Field   string
	Message string
	Hint    string
}

// ValidateProperties validates resource properties against an extension's described Schema.
func ValidateProperties(schema Schema, resType string, props map[string]any) []ValidationIssue {
	var issues []ValidationIssue
	if len(schema.Resources) == 0 {
		return nil
	}
	rs, ok := schema.Resources[resType]
	if !ok {
		valid := make([]string, 0, len(schema.Resources))
		for k := range schema.Resources {
			valid = append(valid, k)
		}
		sort.Strings(valid)
		return []ValidationIssue{{
			Message: fmt.Sprintf("extension %q does not define resource type %q", schema.Name, resType),
			Hint:    "valid resource types: " + strings.Join(valid, ", "),
		}}
	}
	// Check required fields.
	reqKeys := make([]string, 0, len(rs.Fields))
	for k, fs := range rs.Fields {
		if fs.Required {
			reqKeys = append(reqKeys, k)
		}
	}
	sort.Strings(reqKeys)
	for _, k := range reqKeys {
		if _, present := props[k]; !present {
			issues = append(issues, ValidationIssue{
				Field:   k,
				Message: fmt.Sprintf("ext %s.%s missing required field %q", schema.Name, resType, k),
			})
		}
	}

	// Check provided fields against declared field schemas.
	if len(rs.Fields) > 0 {
		providedKeys := make([]string, 0, len(props))
		for k := range props {
			providedKeys = append(providedKeys, k)
		}
		sort.Strings(providedKeys)
		validFields := make([]string, 0, len(rs.Fields))
		for k := range rs.Fields {
			validFields = append(validFields, k)
		}
		sort.Strings(validFields)
		for _, k := range providedKeys {
			fs, known := rs.Fields[k]
			if !known {
				issues = append(issues, ValidationIssue{
					Field:   k,
					Message: fmt.Sprintf("unknown field %q for ext %s.%s", k, schema.Name, resType),
					Hint:    "valid fields: " + strings.Join(validFields, ", "),
				})
				continue
			}
			if !matchesFieldType(fs.Type, props[k]) {
				issues = append(issues, ValidationIssue{
					Field:   k,
					Message: fmt.Sprintf("field %q on ext %s.%s expects %s", k, schema.Name, resType, fs.Type),
				})
			}
		}
	}
	return issues
}

func matchesFieldType(expected string, v any) bool {
	switch strings.ToLower(strings.TrimSpace(expected)) {
	case "", "any":
		return true
	case "string":
		_, ok := v.(string)
		return ok
	case "bool", "boolean":
		_, ok := v.(bool)
		return ok
	case "int", "integer":
		switch n := v.(type) {
		case int, int64, int32:
			return true
		case float64:
			return n == float64(int64(n))
		case json.Number:
			_, err := n.Int64()
			return err == nil
		default:
			return false
		}
	case "list", "array":
		switch v.(type) {
		case []any, []string:
			return true
		default:
			return false
		}
	case "map", "object":
		switch v.(type) {
		case map[string]any, map[string]string:
			return true
		default:
			return false
		}
	default:
		return true
	}
}

// ResolveExecutable resolves an extension's command path and optionally verifies its SHA-256 digest.
func ResolveExecutable(spec ir.ExtensionSpec, searchPath string) (string, error) {
	if spec.Command == "" {
		return "", fmt.Errorf("extension %q has no command configured", spec.Name)
	}
	var resolved string
	if strings.ContainsRune(spec.Command, os.PathSeparator) || strings.HasPrefix(spec.Command, ".") {
		abs, err := filepath.Abs(spec.Command)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", fmt.Errorf("extension %q executable not found at %s: %w", spec.Name, abs, err)
		}
		if info.IsDir() || info.Mode()&0o111 == 0 {
			return "", fmt.Errorf("extension %q path %s is not an executable file", spec.Name, abs)
		}
		resolved = abs
	} else {
		p, err := lookPathIn(spec.Command, searchPath)
		if err != nil {
			return "", fmt.Errorf("extension %q command %q not found on PATH", spec.Name, spec.Command)
		}
		resolved = p
	}
	if spec.SHA256 != "" {
		actual, err := hashFile(resolved)
		if err != nil {
			return "", fmt.Errorf("hashing extension %q executable %s: %w", spec.Name, resolved, err)
		}
		want := strings.ToLower(strings.TrimSpace(spec.SHA256))
		if actual != want {
			return "", fmt.Errorf("extension %q sha256 mismatch for %s: expected %s, got %s", spec.Name, resolved, want, actual)
		}
	}
	return resolved, nil
}

func lookPathIn(cmd, searchPath string) (string, error) {
	if searchPath == "" {
		return exec.LookPath(cmd)
	}
	for _, dir := range filepath.SplitList(searchPath) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, cmd)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("not found: %s", cmd)
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Describe queries an extension (in-process or subprocess) for its resource schema.
func Describe(ctx context.Context, spec ir.ExtensionSpec, irCtx ir.Context) (Schema, error) {
	if reg := RegistryFromContext(ctx); reg != nil {
		if prov, ok := reg.Get(spec.Name); ok {
			schema, err := prov.Describe(ctx)
			if err != nil {
				return Schema{}, err
			}
			if schema.Name == "" {
				schema.Name = spec.Name
			}
			return schema, nil
		}
	}
	var resp Schema
	req := Request{
		Protocol:  ProtocolVersion,
		Action:    "describe",
		Extension: spec.Name,
		Context:   irCtx,
	}
	if err := invokeSubprocess(ctx, spec, req, &resp); err != nil {
		return Schema{}, err
	}
	if resp.Protocol != ProtocolVersion {
		return Schema{}, fmt.Errorf("extension %q returned unsupported protocol version %d (expected %d)", spec.Name, resp.Protocol, ProtocolVersion)
	}
	if resp.Error != "" {
		return Schema{}, fmt.Errorf("extension %q describe failed: %s", spec.Name, resp.Error)
	}
	if resp.Name == "" {
		resp.Name = spec.Name
	}
	return resp, nil
}

// Inspect queries live state for an extension resource without mutating the host.
func Inspect(ctx context.Context, res ir.Resource) (InspectResponse, error) {
	spec, irCtx, err := extractExtensionRuntime(res)
	if err != nil {
		return InspectResponse{}, err
	}
	req := Request{
		Protocol:   ProtocolVersion,
		Action:     "inspect",
		Extension:  res.Extension,
		Type:       res.ExtensionType,
		Name:       res.Name,
		ID:         ir.ResourceID(res),
		Properties: res.Properties,
		Context:    irCtx,
	}
	if reg := RegistryFromContext(ctx); reg != nil {
		if prov, ok := reg.Get(res.Extension); ok {
			return prov.Inspect(ctx, req)
		}
	}
	var resp InspectResponse
	if err := invokeSubprocess(ctx, spec, req, &resp); err != nil {
		return InspectResponse{}, err
	}
	if resp.Protocol != ProtocolVersion {
		return InspectResponse{}, fmt.Errorf("extension %q returned unsupported protocol version %d", res.Extension, resp.Protocol)
	}
	if resp.Error != "" {
		return InspectResponse{}, fmt.Errorf("extension %q inspect failed for %s: %s", res.Extension, req.ID, resp.Error)
	}
	return resp, nil
}

// Apply reconciles an extension resource idempotently.
func Apply(ctx context.Context, res ir.Resource) (ApplyResponse, error) {
	spec, irCtx, err := extractExtensionRuntime(res)
	if err != nil {
		return ApplyResponse{}, err
	}
	req := Request{
		Protocol:   ProtocolVersion,
		Action:     "apply",
		Extension:  res.Extension,
		Type:       res.ExtensionType,
		Name:       res.Name,
		ID:         ir.ResourceID(res),
		Properties: res.Properties,
		Context:    irCtx,
	}
	if reg := RegistryFromContext(ctx); reg != nil {
		if prov, ok := reg.Get(res.Extension); ok {
			return prov.Apply(ctx, req)
		}
	}
	var resp ApplyResponse
	if err := invokeSubprocess(ctx, spec, req, &resp); err != nil {
		return ApplyResponse{}, err
	}
	if resp.Protocol != ProtocolVersion {
		return ApplyResponse{}, fmt.Errorf("extension %q returned unsupported protocol version %d", res.Extension, resp.Protocol)
	}
	if resp.Error != "" {
		return ApplyResponse{}, fmt.Errorf("extension %q apply failed for %s: %s", res.Extension, req.ID, resp.Error)
	}
	return resp, nil
}

// Remove removes a previously owned extension resource.
func Remove(ctx context.Context, res ir.Resource, installedHash string) (RemoveResponse, error) {
	spec, irCtx, err := extractExtensionRuntime(res)
	if err != nil {
		return RemoveResponse{}, err
	}
	req := Request{
		Protocol:   ProtocolVersion,
		Action:     "remove",
		Extension:  res.Extension,
		Type:       res.ExtensionType,
		Name:       res.Name,
		ID:         ir.ResourceID(res),
		Properties: res.Properties,
		Context:    irCtx,
		Previous: &PreviousState{
			Properties:    res.Properties,
			InstalledHash: installedHash,
		},
	}
	if reg := RegistryFromContext(ctx); reg != nil {
		if prov, ok := reg.Get(res.Extension); ok {
			return prov.Remove(ctx, req)
		}
	}
	var resp RemoveResponse
	if err := invokeSubprocess(ctx, spec, req, &resp); err != nil {
		return RemoveResponse{}, err
	}
	if resp.Protocol != ProtocolVersion {
		return RemoveResponse{}, fmt.Errorf("extension %q returned unsupported protocol version %d", res.Extension, resp.Protocol)
	}
	if resp.Error != "" {
		return RemoveResponse{}, fmt.Errorf("extension %q remove failed for %s: %s", res.Extension, req.ID, resp.Error)
	}
	return resp, nil
}

func extractExtensionRuntime(res ir.Resource) (ir.ExtensionSpec, ir.Context, error) {
	var spec ir.ExtensionSpec
	if res.ExtensionSpec != nil {
		spec = *res.ExtensionSpec
	} else {
		spec.Name = res.Extension
	}
	var irCtx ir.Context
	if res.ExtensionCtx != nil {
		irCtx = *res.ExtensionCtx
	}
	if res.Extension == "" || res.ExtensionType == "" || res.Name == "" {
		return ir.ExtensionSpec{}, ir.Context{}, fmt.Errorf("incomplete extension resource metadata")
	}
	return spec, irCtx, nil
}

func invokeSubprocess(ctx context.Context, spec ir.ExtensionSpec, req Request, out any) error {
	exe, err := ResolveExecutable(spec, "")
	if err != nil {
		return err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	cmd := exec.CommandContext(ctx, exe, spec.Args...)
	if len(spec.Environment) > 0 {
		env := os.Environ()
		for k, v := range spec.Environment {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, max: maxResponseBytes}
	cmd.Stderr = &limitedWriter{w: &stderr, max: 64 << 10}

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return fmt.Errorf("extension %q (%s) failed: %v: %s", spec.Name, req.Action, err, detail)
		}
		return fmt.Errorf("extension %q (%s) failed: %v", spec.Name, req.Action, err)
	}
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("extension %q (%s) returned invalid JSON: %w", spec.Name, req.Action, err)
	}
	return nil
}

type limitedWriter struct {
	w   io.Writer
	n   int
	max int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n >= l.max {
		return 0, fmt.Errorf("extension output exceeded %d bytes", l.max)
	}
	rem := l.max - l.n
	if len(p) > rem {
		_, _ = l.w.Write(p[:rem])
		l.n = l.max
		return 0, fmt.Errorf("extension output exceeded %d bytes", l.max)
	}
	n, err := l.w.Write(p)
	l.n += n
	return n, err
}

// DefaultSchemaCacheDir returns the local directory where extension schemas are cached for offline LSP/check.
func DefaultSchemaCacheDir(home string) string {
	if override := strings.TrimSpace(os.Getenv("WORKSTATION_CACHE_DIR")); override != "" {
		return filepath.Join(override, "extensions")
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "workstation", "extensions")
	}
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	return filepath.Join(home, ".cache", "workstation", "extensions")
}

// SaveCachedSchema stores a described Schema on disk for offline validation and LSP completions.
func SaveCachedSchema(cacheDir string, spec ir.ExtensionSpec, schema Schema) error {
	if cacheDir == "" {
		return nil
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(filepath.Join(cacheDir, schemaCacheKey(spec)+".json"), raw, 0o644)
}

// LoadCachedSchema reads a previously cached extension schema without spawning any subprocess.
func LoadCachedSchema(cacheDir string, spec ir.ExtensionSpec) (Schema, bool) {
	if cacheDir == "" {
		return Schema{}, false
	}
	raw, err := os.ReadFile(filepath.Join(cacheDir, schemaCacheKey(spec)+".json"))
	if err != nil {
		return Schema{}, false
	}
	var s Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return Schema{}, false
	}
	return s, true
}

func schemaCacheKey(spec ir.ExtensionSpec) string {
	h := sha256.New()
	h.Write([]byte(spec.Name))
	h.Write([]byte{0})
	h.Write([]byte(spec.Command))
	h.Write([]byte{0})
	h.Write([]byte(spec.SHA256))
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// ValidateConfig describes all active extensions in cfg, caches their schemas when cacheDir is set,
// and validates every KindExtension resource against its extension's schema.
func ValidateConfig(ctx context.Context, cfg ir.ResolvedConfig, cacheDir string) (map[string]Schema, error) {
	if len(cfg.Extensions) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(cfg.Extensions))
	for name := range cfg.Extensions {
		names = append(names, name)
	}
	sort.Strings(names)

	schemas := make(map[string]Schema, len(names))
	var schemaMu sync.Mutex
	var firstErr error
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, name := range names {
		name := name
		spec := cfg.Extensions[name]
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			schemaMu.Lock()
			if firstErr != nil {
				schemaMu.Unlock()
				return
			}
			schemaMu.Unlock()

			schema, err := Describe(ctx, spec, cfg.Context)
			schemaMu.Lock()
			defer schemaMu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			schemas[name] = schema
			if cacheDir != "" {
				_ = SaveCachedSchema(cacheDir, spec, schema)
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	var errs []string
	for _, res := range cfg.Resources {
		if res.Kind != ir.KindExtension {
			continue
		}
		schema, ok := schemas[res.Extension]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s: extension %q is not declared", ir.ResourceID(res), res.Extension))
			continue
		}
		for _, issue := range ValidateProperties(schema, res.ExtensionType, res.Properties) {
			msg := fmt.Sprintf("%s: %s", ir.ResourceID(res), issue.Message)
			if issue.Hint != "" {
				msg += " (" + issue.Hint + ")"
			}
			errs = append(errs, msg)
		}
	}
	if len(errs) > 0 {
		return schemas, fmt.Errorf("extension validation failed:\n  %s", strings.Join(errs, "\n  "))
	}
	return schemas, nil
}

// LoadAllCachedSchemas reads every cached extension schema from cacheDir for offline validation.
func LoadAllCachedSchemas(cacheDir string) map[string]Schema {
	if cacheDir == "" {
		return nil
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil
	}
	out := make(map[string]Schema)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(cacheDir, entry.Name()))
		if err != nil {
			continue
		}
		var s Schema
		if json.Unmarshal(raw, &s) == nil && s.Name != "" {
			out[s.Name] = s
		}
	}
	return out
}
