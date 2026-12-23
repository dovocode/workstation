package persistence

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dovocode/workstation/internal/ir"
)

type heldLocksKey struct{}

type lockOwner struct {
	PID     int    `json:"pid"`
	Token   string `json:"token"`
	Started string `json:"started"`
}

// WithRunLock serializes local machine mutations, including separate configurations sharing package managers.
func WithRunLock(ctx context.Context, cfg ir.ResolvedConfig, fn func(context.Context) error) error {
	globalLock := filepath.Join(cfg.Context.Home, ".local", "state", "workstation", "mutation.lock")
	return WithDirectoryLock(ctx, globalLock, func(ctx context.Context) error {
		return WithDirectoryLock(ctx, cfg.StateFile+".lock", fn)
	})
}

// WithDirectoryLock acquires an exclusive directory lock, reentrant only within the owning context chain.
func WithDirectoryLock(ctx context.Context, path string, fn func(context.Context) error) error {
	held, _ := ctx.Value(heldLocksKey{}).(map[string]bool)
	if held[path] {
		return fn(ctx)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("another Workstation run holds %s. Inspect owner.json; after confirming that process stopped, remove the stale directory and rerun. Pending actions will be re-inspected: %w", path, err)
		}
		return err
	}

	token := randomToken()
	ownerPath := filepath.Join(path, "owner.json")
	ownerBytes, err := json.Marshal(lockOwner{
		PID:     os.Getpid(),
		Token:   token,
		Started: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	if err := os.WriteFile(ownerPath, ownerBytes, 0o600); err != nil {
		_ = os.Remove(path)
		return err
	}

	defer func() {
		raw, readErr := os.ReadFile(ownerPath)
		if readErr == nil && strings.Contains(string(raw), token) {
			_ = os.Remove(ownerPath)
			_ = os.Remove(path)
		}
	}()

	nextHeld := make(map[string]bool, len(held)+1)
	for k, v := range held {
		nextHeld[k] = v
	}
	nextHeld[path] = true
	return fn(context.WithValue(ctx, heldLocksKey{}, nextHeld))
}

func randomToken() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}
