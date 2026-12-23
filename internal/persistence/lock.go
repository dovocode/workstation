package persistence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/remote"
)

// LockOptions controls lock resolution independently from installation.
type LockOptions struct {
	Frozen     bool
	Write      *bool // nil defaults to true
	RefreshAll bool
	RefreshIDs []string
	// Prefetch optionally warms a read-only batch query cache for packages that need live resolution.
	Prefetch func(ctx context.Context, pkgs []ir.Resource) context.Context
}

// LockedConfigResult holds the locked configuration and whether workstation.lock changed.
type LockedConfigResult struct {
	Config  ir.ResolvedConfig
	Path    string
	Changed bool
}

type lockDocument struct {
	Version     int               `toml:"version"`
	RemoteFiles []lockRemoteEntry `toml:"remote_files,omitempty"`
	Targets     []lockTarget      `toml:"targets"`
}

type lockRemoteEntry struct {
	URI    string `toml:"uri"`
	SHA256 string `toml:"sha256"`
}

type lockTarget struct {
	Machine   string      `toml:"machine"`
	Platform  ir.Platform `toml:"platform"`
	Resources []lockEntry `toml:"resources"`
}

type lockEntry struct {
	ID            string `toml:"id"`
	Fingerprint   string `toml:"fingerprint"`
	LockedVersion string `toml:"locked_version,omitempty"`
}

// LockPath returns workstation.lock beside a local configuration entry point.
func LockPath(configPath string) string {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		abs = configPath
	}
	return filepath.Join(filepath.Dir(abs), "workstation.lock")
}

// LockPathForConfig returns workstation.lock beside a local config file, or under the
// namespaced remote-locks directory when configPath is a remote .ws URI.
func LockPathForConfig(configPath, machine, home string) string {
	if remote.IsRemote(configPath) {
		canonical := configPath
		if ref, err := remote.ParseRef(configPath); err == nil {
			canonical = ref.Canonical
		}
		statePath := ir.DefaultStateFile("", canonical, machine, home)
		return filepath.Join(filepath.Dir(statePath), "workstation.lock")
	}
	return LockPath(configPath)
}

// ReadLockedRemotes loads previously pinned remote .ws SHA-256 digests from workstation.lock.
// Returns an empty map when the lockfile does not exist yet.
func ReadLockedRemotes(lockPath string) (map[string]string, error) {
	pins := map[string]string{}
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return pins, nil
		}
		return nil, err
	}
	doc, err := parseLock(string(raw), lockPath)
	if err != nil {
		return nil, err
	}
	for _, rf := range doc.RemoteFiles {
		pins[rf.URI] = rf.SHA256
	}
	return pins, nil
}

// LockConfig serializes read/resolve/write of workstation.lock and attaches resolved pins.
func LockConfig(
	ctx context.Context,
	configPath string,
	cfg ir.ResolvedConfig,
	resolveVersion ResolveVersionFunc,
	opts LockOptions,
) (LockedConfigResult, error) {
	writeLock := (opts.Write == nil || *opts.Write) && !opts.Frozen
	if !writeLock {
		return resolveLockConfig(ctx, configPath, cfg, resolveVersion, opts)
	}
	lockPath := LockPathForConfig(configPath, cfg.Context.Machine, cfg.Context.Home)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return LockedConfigResult{}, err
	}
	var res LockedConfigResult
	err := WithDirectoryLock(ctx, lockPath+".guard", func(ctx context.Context) error {
		var innerErr error
		res, innerErr = resolveLockConfig(ctx, configPath, cfg, resolveVersion, opts)
		return innerErr
	})
	return res, err
}

func resolveLockConfig(
	ctx context.Context,
	configPath string,
	cfg ir.ResolvedConfig,
	resolveVersion ResolveVersionFunc,
	opts LockOptions,
) (LockedConfigResult, error) {
	if opts.Frozen && (opts.RefreshAll || len(opts.RefreshIDs) > 0) {
		return LockedConfigResult{}, fmt.Errorf("cannot refresh a frozen lock")
	}
	refreshSet := map[string]bool{}
	if len(opts.RefreshIDs) > 0 {
		pkgIDs := map[string]bool{}
		for _, res := range cfg.Resources {
			if needsLockPin(res) {
				pkgIDs[ir.ResourceID(res)] = true
			}
		}
		for _, id := range opts.RefreshIDs {
			if !pkgIDs[id] {
				return LockedConfigResult{}, fmt.Errorf("unknown package resource selected for lock refresh: %s", id)
			}
			refreshSet[id] = true
		}
	}

	path := LockPathForConfig(configPath, cfg.Context.Machine, cfg.Context.Home)
	var prevText string
	var hasPrev bool
	rawPrev, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return LockedConfigResult{}, err
		}
	} else {
		prevText = string(rawPrev)
		hasPrev = true
	}

	var prevDoc lockDocument
	if hasPrev {
		prevDoc, err = parseLock(prevText, path)
		if err != nil {
			return LockedConfigResult{}, err
		}
	} else {
		prevDoc = lockDocument{Version: LockVersion}
	}

	existing := map[string]lockEntry{}
	for _, t := range prevDoc.Targets {
		if t.Machine == cfg.Context.Machine {
			for _, e := range t.Resources {
				existing[e.ID] = e
			}
			break
		}
	}

	type resolvedItem struct {
		resource ir.Resource
		entry    lockEntry
	}
	resolved := make([]resolvedItem, len(cfg.Resources))
	type pendingResolve struct {
		idx int
		id  string
		fp  string
		res ir.Resource
	}
	var toResolve []pendingResolve

	for i, res := range cfg.Resources {
		id := ir.ResourceID(res)
		fp, fpErr := ir.Fingerprint(res)
		if fpErr != nil {
			return LockedConfigResult{}, fpErr
		}
		prior, hasPrior := existing[id]
		if canReusePin(res, prior, hasPrior, fp, opts, refreshSet) {
			updatedRes := res
			if needsLockPin(updatedRes) && prior.LockedVersion != "" {
				updatedRes.LockedVersion = prior.LockedVersion
			}
			resolved[i] = resolvedItem{
				resource: updatedRes,
				entry: lockEntry{
					ID:            id,
					Fingerprint:   fp,
					LockedVersion: prior.LockedVersion,
				},
			}
			continue
		}
		if opts.Frozen {
			return LockedConfigResult{}, fmt.Errorf("frozen lock cannot resolve %s; refresh the lock first", id)
		}
		if needsLockPin(res) {
			toResolve = append(toResolve, pendingResolve{idx: i, id: id, fp: fp, res: res})
			continue
		}
		resolved[i] = resolvedItem{
			resource: res,
			entry: lockEntry{
				ID:          id,
				Fingerprint: fp,
			},
		}
	}

	if len(toResolve) > 0 {
		var firstErr error
		var errMu sync.Mutex
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup

		resolveOne := func(rctx context.Context, item pendingResolve) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			errMu.Lock()
			if firstErr != nil {
				errMu.Unlock()
				return
			}
			errMu.Unlock()

			v, vErr := resolveVersion(rctx, item.res)
			if vErr != nil {
				setFirstErr(&errMu, &firstErr, vErr)
				return
			}
			updatedRes := item.res
			if v != "" {
				updatedRes.LockedVersion = v
			}
			resolved[item.idx] = resolvedItem{
				resource: updatedRes,
				entry: lockEntry{
					ID:            item.id,
					Fingerprint:   item.fp,
					LockedVersion: v,
				},
			}
		}

		// Overlap independent managers (e.g. mise, flatpak, mas) with batch-prefetched managers (brew, apt, pacman).
		var batched, immediate []pendingResolve
		var batchResources []ir.Resource
		if opts.Prefetch != nil {
			for _, item := range toResolve {
				switch item.res.Manager {
				case ir.ManagerBrew, ir.ManagerBrewCask, ir.ManagerApt, ir.ManagerPacman:
					batched = append(batched, item)
					batchResources = append(batchResources, item.res)
				default:
					immediate = append(immediate, item)
				}
			}
		} else {
			immediate = toResolve
		}

		for _, item := range immediate {
			item := item
			wg.Add(1)
			go resolveOne(ctx, item)
		}

		if len(batched) > 0 {
			resolveCtx := opts.Prefetch(ctx, batchResources)
			for _, item := range batched {
				item := item
				wg.Add(1)
				go resolveOne(resolveCtx, item)
			}
		}

		wg.Wait()
		if firstErr != nil {
			return LockedConfigResult{}, firstErr
		}
	}

	misePins := map[string]string{}
	for _, item := range resolved {
		if item.resource.Kind == ir.KindPackage && item.resource.Manager == ir.ManagerMise && item.resource.LockedVersion != "" {
			misePins[item.resource.Name] = item.resource.LockedVersion
		}
	}

	outResources := make([]ir.Resource, len(resolved))
	entries := make([]lockEntry, len(resolved))
	for i, item := range resolved {
		res := item.resource
		if res.Kind == ir.KindGeneratedFile && len(res.MiseSelectors) > 0 {
			valMap, ok := res.Value.(map[string]any)
			if !ok {
				return LockedConfigResult{}, fmt.Errorf("mise configuration must be an object")
			}
			tools := make(map[string]any, len(res.MiseSelectors))
			for name := range res.MiseSelectors {
				pin, ok := misePins[name]
				if !ok {
					return LockedConfigResult{}, fmt.Errorf("mise activation requires a declared pinned package: %s", name)
				}
				tools[name] = pin
			}
			copied := make(map[string]any, len(valMap)+1)
			for k, v := range valMap {
				copied[k] = v
			}
			copied["tools"] = tools
			res.Value = copied
		}
		outResources[i] = res
		entries[i] = item.entry
	}

	slices.SortFunc(entries, func(a, b lockEntry) int {
		return strings.Compare(a.ID, b.ID)
	})

	nextTargets := make([]lockTarget, 0, len(prevDoc.Targets)+1)
	for _, t := range prevDoc.Targets {
		if t.Machine != cfg.Context.Machine {
			nextTargets = append(nextTargets, t)
		}
	}
	nextTargets = append(nextTargets, lockTarget{
		Machine:   cfg.Context.Machine,
		Platform:  cfg.Context.Platform,
		Resources: entries,
	})
	slices.SortFunc(nextTargets, func(a, b lockTarget) int {
		return strings.Compare(a.Machine, b.Machine)
	})

	var nextRemotes []lockRemoteEntry
	if len(cfg.RemoteFiles) > 0 {
		nextRemotes = make([]lockRemoteEntry, 0, len(cfg.RemoteFiles))
		for _, rf := range cfg.RemoteFiles {
			nextRemotes = append(nextRemotes, lockRemoteEntry{
				URI:    rf.URI,
				SHA256: rf.SHA256,
			})
		}
		slices.SortFunc(nextRemotes, func(a, b lockRemoteEntry) int {
			return strings.Compare(a.URI, b.URI)
		})
	}

	nextDoc := lockDocument{
		Version:     LockVersion,
		RemoteFiles: nextRemotes,
		Targets:     nextTargets,
	}
	nextText, err := encodeLock(nextDoc)
	if err != nil {
		return LockedConfigResult{}, err
	}

	changed := !hasPrev || prevText != nextText
	if changed && opts.Frozen {
		return LockedConfigResult{}, fmt.Errorf("frozen lock differs from the configuration")
	}
	writeLock := opts.Write == nil || *opts.Write
	if changed && writeLock {
		if err := atomicWriteFile(path, []byte(nextText), 0o644); err != nil {
			return LockedConfigResult{}, err
		}
	}

	nextCfg := cfg
	nextCfg.Resources = outResources
	return LockedConfigResult{
		Config:  nextCfg,
		Path:    path,
		Changed: changed,
	}, nil
}

func canReusePin(
	res ir.Resource,
	prior lockEntry,
	hasPrior bool,
	fp string,
	opts LockOptions,
	refreshSet map[string]bool,
) bool {
	if !hasPrior || prior.Fingerprint != fp {
		return false
	}
	if !needsLockPin(res) {
		return true
	}
	if opts.RefreshAll || refreshSet[ir.ResourceID(res)] {
		return false
	}
	if res.Kind == ir.KindPackage && res.Manager != ir.ManagerMas && prior.LockedVersion == "" {
		return false
	}
	if (res.Kind == ir.KindDownload || res.Kind == ir.KindGitRepo) && prior.LockedVersion == "" {
		return false
	}
	return true
}

func needsLockPin(res ir.Resource) bool {
	switch res.Kind {
	case ir.KindPackage:
		return true
	case ir.KindDownload:
		return strings.TrimSpace(res.SHA256) == ""
	case ir.KindGitRepo:
		return !isFullHex40(res.Ref)
	default:
		return false
	}
}

func isFullHex40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func encodeLock(doc lockDocument) (string, error) {
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("encode workstation.lock: %w", err)
	}
	s := buf.String()
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s, nil
}

func parseLock(text, path string) (lockDocument, error) {
	var doc lockDocument
	if _, err := toml.Decode(text, &doc); err != nil {
		return lockDocument{}, fmt.Errorf("parse workstation lock %s: %w", path, err)
	}
	if doc.Version != 1 && doc.Version != LockVersion {
		return lockDocument{}, fmt.Errorf("unsupported workstation lock version in %s", path)
	}
	remoteURIs := map[string]bool{}
	for i, rf := range doc.RemoteFiles {
		if rf.URI == "" {
			return lockDocument{}, fmt.Errorf("remote_files[%d].uri is required in %s", i, path)
		}
		if remoteURIs[rf.URI] {
			return lockDocument{}, fmt.Errorf("duplicate remote file %s in %s", rf.URI, path)
		}
		if !remote.ValidSHA256(rf.SHA256) {
			return lockDocument{}, fmt.Errorf("invalid sha256 for remote file %s in %s", rf.URI, path)
		}
		remoteURIs[rf.URI] = true
	}
	machines := map[string]bool{}
	for ti, t := range doc.Targets {
		if t.Machine == "" {
			return lockDocument{}, fmt.Errorf("targets[%d].machine is required in %s", ti, path)
		}
		if machines[t.Machine] {
			return lockDocument{}, fmt.Errorf("duplicate machine %s in %s", t.Machine, path)
		}
		machines[t.Machine] = true
		if t.Platform != ir.PlatformDarwin && t.Platform != ir.PlatformLinux {
			return lockDocument{}, fmt.Errorf("invalid platform for %s in %s", t.Machine, path)
		}
		ids := map[string]bool{}
		for _, e := range t.Resources {
			if e.ID == "" {
				return lockDocument{}, fmt.Errorf("lock resource id is required for %s in %s", t.Machine, path)
			}
			if ids[e.ID] {
				return lockDocument{}, fmt.Errorf("duplicate resource %s for %s in %s", e.ID, t.Machine, path)
			}
			if e.Fingerprint == "" {
				return lockDocument{}, fmt.Errorf("lock fingerprint missing for %s in %s", e.ID, path)
			}
			ids[e.ID] = true
		}
	}
	return doc, nil
}

func setFirstErr(mu *sync.Mutex, dst *error, err error) {
	mu.Lock()
	defer mu.Unlock()
	if *dst == nil {
		*dst = err
	}
}
