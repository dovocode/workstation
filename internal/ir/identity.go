package ir

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// ResourceID returns the canonical ownership identity for a resolved resource.
// Matches src/config/identity.ts so state ownership stays compatible across migrations.
func ResourceID(r Resource) string {
	switch r.Kind {
	case KindProvision:
		if r.Operation != nil && r.Operation.Type == "copy-file" {
			return "file:" + r.Operation.Target
		}
		return "provision:" + r.Name
	case KindPackage:
		if r.Manager == ManagerFlatpak {
			scope := "user"
			branch := "stable"
			if r.Flatpak != nil {
				if r.Flatpak.Scope != "" {
					scope = r.Flatpak.Scope
				}
				if r.Flatpak.Branch != "" {
					branch = r.Flatpak.Branch
				}
			}
			return fmt.Sprintf("package:flatpak:%s:%s:%s", scope, r.Name, branch)
		}
		return fmt.Sprintf("package:%s:%s", r.Manager, r.Name)
	case KindSymlink:
		return "file:" + r.Target
	case KindLaunchAgent:
		return "launch-agent:" + r.Label
	case KindGeneratedFile:
		if len(r.MergePath) > 0 {
			return "file-merge:" + r.Target + "#" + strings.Join(r.MergePath, ".")
		}
		return "file:" + r.Target
	case KindSystemdService:
		return fmt.Sprintf("systemd-service:%s:%s", r.Scope, r.Name)
	case KindCustomTool:
		return "file:" + r.Target
	case KindExtension:
		return fmt.Sprintf("ext:%s:%s:%s", r.Extension, r.ExtensionType, r.Name)
	case KindDownload:
		return "download:" + r.Name
	case KindGitRepo:
		return "git-repo:" + r.Name
	case KindEditorExtension:
		return fmt.Sprintf("editor-extension:%s:%s", r.Editor, strings.ToLower(r.Name))
	default:
		return string(r.Kind) + ":" + r.Name
	}
}

// Fingerprint computes a deterministic v2 SHA-256 hash of a resolved resource's
// installed-content declaration using strict UTF-8 byte-order key sorting.
// Package ownership is excluded because changing ownership does not represent content drift.
func Fingerprint(r Resource) (string, error) {
	clone := r
	if clone.Kind == KindPackage || clone.Kind == KindEditorExtension {
		clone.Ownership = ""
	}
	if clone.Kind == KindDownload || clone.Kind == KindGitRepo {
		clone.LockedVersion = ""
	}
	if clone.Kind == KindExtension {
		// Runtime dispatch metadata is not part of the resource's desired properties fingerprint.
		clone.ExtensionSpec = nil
		clone.ExtensionCtx = nil
	}
	raw, err := json.Marshal(clone)
	if err != nil {
		return "", err
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return "", err
	}
	canonical, err := stableJSON(generic)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:]), nil
}

// DefaultStateFile computes the namespaced default state file path for a configuration and machine.
func DefaultStateFile(configID, configPath, machine, home string) string {
	identity := configID
	if identity == "" {
		if strings.HasPrefix(configPath, "https://") || strings.HasPrefix(configPath, "http://") || strings.HasPrefix(configPath, "github:") {
			identity = configPath
		} else if abs, err := filepath.Abs(configPath); err == nil {
			identity = abs
		} else {
			identity = configPath
		}
	}
	h := sha256.New()
	h.Write([]byte(identity))
	h.Write([]byte{0})
	h.Write([]byte(machine))
	digest := hex.EncodeToString(h.Sum(nil))[:24]
	return filepath.Join(home, ".local", "state", "workstation", "configs", digest, "state.json")
}

// ExpandPath expands leading ~ and resolves relative paths against configDir (when relativeToConfig)
// or home otherwise.
func ExpandPath(p string, ctx Context, relativeToConfig bool) string {
	expanded := p
	if p == "~" {
		expanded = ctx.Home
	} else if strings.HasPrefix(p, "~/") {
		expanded = filepath.Join(ctx.Home, p[2:])
	}
	if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded)
	}
	base := ctx.Home
	if relativeToConfig {
		base = ctx.ConfigDir
	}
	return filepath.Clean(filepath.Join(base, expanded))
}

func stableJSON(v any) (string, error) {
	switch val := v.(type) {
	case nil:
		return "null", nil
	case bool:
		if val {
			return "true", nil
		}
		return "false", nil
	case json.Number:
		return val.String(), nil
	case string:
		b, err := json.Marshal(val)
		return string(b), err
	case []any:
		var buf strings.Builder
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			encoded, err := stableJSON(item)
			if err != nil {
				return "", err
			}
			buf.WriteString(encoded)
		}
		buf.WriteByte(']')
		return buf.String(), nil
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var buf strings.Builder
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return "", err
			}
			vb, err := stableJSON(val[k])
			if err != nil {
				return "", err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			buf.WriteString(vb)
		}
		buf.WriteByte('}')
		return buf.String(), nil
	default:
		b, err := json.Marshal(val)
		return string(b), err
	}
}
