package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dovocode/workstation/internal/ir"
)

const (
	StateVersion    = 2
	LockVersion     = 2
	ManifestVersion = 2
)

// OriginalFile stores a backup of a pre-existing regular file or symlink replaced by Workstation.
type OriginalFile struct {
	Kind    string `json:"kind"` // "file" or "symlink"
	Content string `json:"content,omitempty"`
	Mode    int    `json:"mode,omitempty"`
	Target  string `json:"target,omitempty"`
}

// StateEntry tracks one managed resource's ownership and recovery metadata.
type StateEntry struct {
	ID               string        `json:"id"`
	Fingerprint      string        `json:"fingerprint"`
	Owned            bool          `json:"owned"`
	Resource         ir.Resource   `json:"resource"`
	InstalledVersion string        `json:"installedVersion,omitempty"`
	InstalledHash    string        `json:"installedHash,omitempty"`
	OriginalFile     *OriginalFile `json:"originalFile,omitempty"`
}

// WorkstationState is the private per-configuration ownership database.
type WorkstationState struct {
	Version   int                   `json:"version"`
	Machine   string                `json:"machine"`
	Resources map[string]StateEntry `json:"resources"`
}

// InspectSummary is the minimal inspection result needed for journal recovery.
type InspectSummary struct {
	Present          bool
	Matches          bool
	InstalledVersion string
	InstalledHash    string
}

// InspectFunc inspects one live resource.
type InspectFunc func(ctx context.Context, res ir.Resource) (InspectSummary, error)

// ResolveVersionFunc resolves the concrete version pin for a package resource.
type ResolveVersionFunc func(ctx context.Context, res ir.Resource) (string, error)

func atomicWriteFile(path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, content, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func marshalJSONPretty(v any) ([]byte, error) {
	var buf []byte
	encBuf := newNoEscapeBuffer()
	enc := json.NewEncoder(encBuf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	buf = encBuf.Bytes()
	return buf, nil
}

type bytesBuffer struct {
	data []byte
}

func newNoEscapeBuffer() *bytesBuffer { return &bytesBuffer{} }

func (b *bytesBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *bytesBuffer) Bytes() []byte { return b.data }
