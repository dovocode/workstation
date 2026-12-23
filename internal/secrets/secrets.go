package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// Provider identifies a supported read-only secret backend.
type Provider string

const (
	ProviderOp       Provider = "op"
	ProviderKeychain Provider = "keychain"
	ProviderPass     Provider = "pass"
	ProviderEnv      Provider = "env"
)

// ErrNoSecretsMode is returned when secret resolution is attempted while --no-secrets is active.
var ErrNoSecretsMode = errors.New("secret resolution skipped (--no-secrets)")

// Ref identifies a single secret reference without storing its plaintext value.
type Ref struct {
	Provider Provider
	Key      string
	Account  string // optional; used by keychain
}

// Display returns a safe, non-sensitive human representation of the reference.
func (r Ref) Display() string {
	switch r.Provider {
	case ProviderOp:
		return r.Key
	case ProviderKeychain:
		if r.Account != "" {
			return fmt.Sprintf("keychain:%s/%s", r.Key, r.Account)
		}
		return fmt.Sprintf("keychain:%s", r.Key)
	case ProviderPass:
		return fmt.Sprintf("pass:%s", r.Key)
	case ProviderEnv:
		return fmt.Sprintf("env:%s", r.Key)
	default:
		return fmt.Sprintf("%s:%s", r.Provider, r.Key)
	}
}

const (
	markerPrefix = "«ws:secret:v1:"
	markerSuffix = "»"
)

// Encode converts a Ref into an opaque marker string suitable for pure DSL evaluation and IR storage.
func Encode(ref Ref) string {
	payload := ref.Key
	if ref.Provider == ProviderKeychain && ref.Account != "" {
		payload = ref.Key + "\x00" + ref.Account
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
	return markerPrefix + string(ref.Provider) + ":" + encoded + markerSuffix
}

// Decode parses a single complete marker string into a Ref.
func Decode(marker string) (Ref, bool) {
	if !strings.HasPrefix(marker, markerPrefix) || !strings.HasSuffix(marker, markerSuffix) {
		return Ref{}, false
	}
	body := marker[len(markerPrefix) : len(marker)-len(markerSuffix)]
	colon := strings.IndexByte(body, ':')
	if colon <= 0 {
		return Ref{}, false
	}
	prov := Provider(body[:colon])
	raw, err := base64.RawURLEncoding.DecodeString(body[colon+1:])
	if err != nil {
		return Ref{}, false
	}
	ref := Ref{Provider: prov, Key: string(raw)}
	if prov == ProviderKeychain {
		if idx := strings.IndexByte(ref.Key, 0); idx >= 0 {
			ref.Account = ref.Key[idx+1:]
			ref.Key = ref.Key[:idx]
		}
	}
	return ref, true
}

// Contains reports whether s contains at least one encoded secret marker.
func Contains(s string) bool {
	return strings.Contains(s, markerPrefix)
}

// ContainsAny recursively reports whether v (string, slice, or map) contains any secret marker.
func ContainsAny(v any) bool {
	switch x := v.(type) {
	case string:
		return Contains(x)
	case []string:
		for _, item := range x {
			if Contains(item) {
				return true
			}
		}
	case []any:
		for _, item := range x {
			if ContainsAny(item) {
				return true
			}
		}
	case map[string]string:
		for _, val := range x {
			if Contains(val) {
				return true
			}
		}
	case map[string]any:
		for _, val := range x {
			if ContainsAny(val) {
				return true
			}
		}
	}
	return false
}

// ExtractRefs returns all valid secret references embedded in s in appearance order.
func ExtractRefs(s string) []Ref {
	if !Contains(s) {
		return nil
	}
	var refs []Ref
	rem := s
	for {
		start := strings.Index(rem, markerPrefix)
		if start < 0 {
			break
		}
		rem = rem[start:]
		end := strings.Index(rem, markerSuffix)
		if end < 0 {
			break
		}
		token := rem[:end+len(markerSuffix)]
		if ref, ok := Decode(token); ok {
			refs = append(refs, ref)
		}
		rem = rem[end+len(markerSuffix):]
	}
	return refs
}

// CollectProviders recursively walks v and records every secret provider referenced into dst.
func CollectProviders(v any, dst map[Provider]bool) {
	switch x := v.(type) {
	case string:
		for _, ref := range ExtractRefs(x) {
			dst[ref.Provider] = true
		}
	case []string:
		for _, item := range x {
			CollectProviders(item, dst)
		}
	case []any:
		for _, item := range x {
			CollectProviders(item, dst)
		}
	case map[string]string:
		for _, val := range x {
			CollectProviders(val, dst)
		}
	case map[string]any:
		for _, val := range x {
			CollectProviders(val, dst)
		}
	}
}

// Mask replaces all secret markers in s with safe <secret:...> placeholders for logs and diffs.
func Mask(s string) string {
	if !Contains(s) {
		return s
	}
	var out strings.Builder
	rem := s
	for {
		start := strings.Index(rem, markerPrefix)
		if start < 0 {
			out.WriteString(rem)
			break
		}
		out.WriteString(rem[:start])
		rem = rem[start:]
		end := strings.Index(rem, markerSuffix)
		if end < 0 {
			out.WriteString(rem)
			break
		}
		token := rem[:end+len(markerSuffix)]
		if ref, ok := Decode(token); ok {
			out.WriteString("<secret:")
			out.WriteString(ref.Display())
			out.WriteByte('>')
		} else {
			out.WriteString("<secret:invalid>")
		}
		rem = rem[end+len(markerSuffix):]
	}
	return out.String()
}

// Resolver fetches plaintext secret values on demand during build/inspect.
type Resolver interface {
	Resolve(ctx context.Context, ref Ref) (string, error)
}

// ResolverFunc adapts a plain function into a Resolver.
type ResolverFunc func(ctx context.Context, ref Ref) (string, error)

func (f ResolverFunc) Resolve(ctx context.Context, ref Ref) (string, error) {
	return f(ctx, ref)
}

type ctxKey struct{}
type noSecretsKey struct{}

// WithResolver binds a secret resolver (wrapped with per-context caching) to ctx.
func WithResolver(ctx context.Context, r Resolver) context.Context {
	if r == nil {
		return ctx
	}
	if _, alreadyCached := r.(*cachedResolver); !alreadyCached {
		r = newCachedResolver(r)
	}
	return context.WithValue(ctx, ctxKey{}, r)
}

// WithNoSecrets disables external secret resolution on ctx.
func WithNoSecrets(ctx context.Context, disabled bool) context.Context {
	return context.WithValue(ctx, noSecretsKey{}, disabled)
}

// NoSecrets reports whether external secret resolution is disabled on ctx.
func NoSecrets(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(noSecretsKey{}).(bool)
	return v
}

// ResolverFromContext returns the resolver attached to ctx or a default OS/CLI resolver.
func ResolverFromContext(ctx context.Context) Resolver {
	if ctx != nil {
		if r, ok := ctx.Value(ctxKey{}).(Resolver); ok && r != nil {
			return r
		}
	}
	return defaultOSResolver{}
}

type cachedResolver struct {
	inner Resolver
	mu    sync.Mutex
	vals  map[Ref]string
}

func newCachedResolver(inner Resolver) *cachedResolver {
	return &cachedResolver{
		inner: inner,
		vals:  make(map[Ref]string),
	}
}

func (c *cachedResolver) Resolve(ctx context.Context, ref Ref) (string, error) {
	c.mu.Lock()
	if v, ok := c.vals[ref]; ok {
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()

	val, err := c.inner.Resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.vals[ref] = val
	c.mu.Unlock()
	return val, nil
}

type defaultOSResolver struct{}

func (defaultOSResolver) Resolve(ctx context.Context, ref Ref) (string, error) {
	if NoSecrets(ctx) {
		return "", ErrNoSecretsMode
	}
	switch ref.Provider {
	case ProviderEnv:
		v, ok := os.LookupEnv(ref.Key)
		if !ok {
			return "", fmt.Errorf("environment variable secret %q is not set", ref.Key)
		}
		return v, nil
	case ProviderOp:
		out, err := runSecretCommand(ctx, "op", "read", "--no-newline", ref.Key)
		if err != nil {
			return "", fmt.Errorf("resolve 1Password secret %s: %w", ref.Display(), err)
		}
		return out, nil
	case ProviderKeychain:
		if runtime.GOOS == "darwin" {
			args := []string{"find-generic-password", "-w", "-s", ref.Key}
			if ref.Account != "" {
				args = append(args, "-a", ref.Account)
			}
			out, err := runSecretCommand(ctx, "security", args...)
			if err != nil {
				return "", fmt.Errorf("resolve macOS Keychain secret %s: %w", ref.Display(), err)
			}
			return strings.TrimRight(out, "\r\n"), nil
		}
		args := []string{"lookup", "service", ref.Key}
		if ref.Account != "" {
			args = append(args, "account", ref.Account)
		}
		out, err := runSecretCommand(ctx, "secret-tool", args...)
		if err != nil {
			return "", fmt.Errorf("resolve secret-tool secret %s: %w", ref.Display(), err)
		}
		return strings.TrimRight(out, "\r\n"), nil
	case ProviderPass:
		out, err := runSecretCommand(ctx, "pass", "show", ref.Key)
		if err != nil {
			return "", fmt.Errorf("resolve pass secret %s: %w", ref.Display(), err)
		}
		line, _, _ := strings.Cut(strings.TrimRight(out, "\r\n"), "\n")
		return line, nil
	default:
		return "", fmt.Errorf("unsupported secret provider %q", ref.Provider)
	}
}

func runSecretCommand(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%s: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

// ResolveString replaces all secret markers in s with resolved values using the context resolver.
func ResolveString(ctx context.Context, s string) (string, error) {
	if !Contains(s) {
		return s, nil
	}
	if NoSecrets(ctx) {
		return "", ErrNoSecretsMode
	}
	resolver := ResolverFromContext(ctx)
	var out strings.Builder
	rem := s
	for {
		start := strings.Index(rem, markerPrefix)
		if start < 0 {
			out.WriteString(rem)
			break
		}
		out.WriteString(rem[:start])
		rem = rem[start:]
		end := strings.Index(rem, markerSuffix)
		if end < 0 {
			out.WriteString(rem)
			break
		}
		token := rem[:end+len(markerSuffix)]
		ref, ok := Decode(token)
		if !ok {
			return "", fmt.Errorf("invalid secret reference token")
		}
		val, err := resolver.Resolve(ctx, ref)
		if err != nil {
			return "", err
		}
		out.WriteString(val)
		rem = rem[end+len(markerSuffix):]
	}
	return out.String(), nil
}

// ResolveValue recursively resolves secret markers in strings, slices, and maps without mutating v.
func ResolveValue(ctx context.Context, v any) (any, error) {
	switch x := v.(type) {
	case string:
		return ResolveString(ctx, x)
	case []string:
		out := make([]string, len(x))
		for i, item := range x {
			r, err := ResolveString(ctx, item)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			r, err := ResolveValue(ctx, item)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, val := range x {
			r, err := ResolveString(ctx, val)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			r, err := ResolveValue(ctx, val)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	default:
		return v, nil
	}
}

// WriteEphemeralSecretFile writes a secret to a 0o600 temporary file and returns its path and cleanup function.
// Cleanup overwrites the file with zeros before unlinking it.
func WriteEphemeralSecretFile(secret string) (string, func(), error) {
	f, err := os.CreateTemp("", "workstation-secret-*")
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	cleanup := func() {
		if len(secret) > 0 {
			_ = os.WriteFile(path, make([]byte, len(secret)), 0o600)
		}
		_ = os.Remove(path)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, err
	}
	if _, err := f.WriteString(secret); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}
