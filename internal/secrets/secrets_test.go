package secrets

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
)

func TestEncodeDecodeMaskAndResolve(t *testing.T) {
	opRef := Ref{Provider: ProviderOp, Key: "op://Dev/OpenAI/credential"}
	kcRef := Ref{Provider: ProviderKeychain, Key: "npm", Account: "dominic"}
	passRef := Ref{Provider: ProviderPass, Key: "dev/hf"}
	envRef := Ref{Provider: ProviderEnv, Key: "WS_TEST_SECRET"}

	for _, ref := range []Ref{opRef, kcRef, passRef, envRef} {
		tok := Encode(ref)
		if !Contains(tok) {
			t.Fatalf("Contains(%q) = false", tok)
		}
		got, ok := Decode(tok)
		if !ok || got != ref {
			t.Fatalf("Decode(%q) = (%+v, %v), want (%+v, true)", tok, got, ok, ref)
		}
	}

	header := "Bearer " + Encode(opRef)
	if masked := Mask(header); masked != "Bearer <secret:op://Dev/OpenAI/credential>" {
		t.Fatalf("Mask = %q", masked)
	}

	var calls atomic.Int32
	ctx := WithResolver(context.Background(), ResolverFunc(func(_ context.Context, ref Ref) (string, error) {
		calls.Add(1)
		switch ref.Provider {
		case ProviderOp:
			return "sk-secret-123", nil
		case ProviderKeychain:
			return "npm-token-456", nil
		default:
			return "", errors.New("unexpected")
		}
	}))

	resolved, err := ResolveValue(ctx, map[string]any{
		"auth":  header,
		"again": Encode(opRef),
		"nested": []any{
			Encode(kcRef),
		},
	})
	if err != nil {
		t.Fatalf("ResolveValue: %v", err)
	}
	m := resolved.(map[string]any)
	if m["auth"] != "Bearer sk-secret-123" || m["again"] != "sk-secret-123" {
		t.Fatalf("unexpected resolved map: %+v", m)
	}
	if m["nested"].([]any)[0] != "npm-token-456" {
		t.Fatalf("unexpected nested value: %+v", m["nested"])
	}
	if calls.Load() != 2 {
		t.Fatalf("expected cached resolver to call backend twice, got %d", calls.Load())
	}

	noSecCtx := WithNoSecrets(ctx, true)
	if _, err := ResolveString(noSecCtx, header); !errors.Is(err, ErrNoSecretsMode) {
		t.Fatalf("expected ErrNoSecretsMode, got %v", err)
	}
}

func TestEnvSecretAndEphemeralFile(t *testing.T) {
	t.Setenv("WS_TEST_ENV_SECRET", "top-secret-val")
	got, err := ResolveString(context.Background(), Encode(Ref{Provider: ProviderEnv, Key: "WS_TEST_ENV_SECRET"}))
	if err != nil || got != "top-secret-val" {
		t.Fatalf("ResolveString env = (%q, %v)", got, err)
	}

	path, cleanup, err := WriteEphemeralSecretFile("nb-setup-key-xyz")
	if err != nil {
		t.Fatalf("WriteEphemeralSecretFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat temp file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected mode 0600, got %o", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "nb-setup-key-xyz" {
		t.Fatalf("read temp file = (%q, %v)", string(raw), err)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected temp file removed after cleanup, err=%v", err)
	}
}
