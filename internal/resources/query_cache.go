package resources

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/dovocode/workstation/internal/ir"
)

// PrefetchMode selects which batch metadata queries to warm up for a read-only phase.
type PrefetchMode int

const (
	PrefetchInspect PrefetchMode = iota
	PrefetchLock
)

type queryCacheKey struct{}

// QueryCache holds read-only batched package-manager metadata scoped to a single
// plan, status, lock, or verification phase. It is never reused across mutations.
type QueryCache struct {
	mu sync.RWMutex

	// Homebrew: fast local Cellar/Caskroom verified exact-pin matches (ProcessRunner only).
	brewFastInspect map[string]Inspection

	// Homebrew: brew info --json=v2 items indexed by manager + name/full_name/alias/token.
	brewFormulaInfo map[string]map[string]any
	brewCaskInfo    map[string]map[string]any

	// Homebrew: installed sets from `brew list --formula` / `brew list --cask`.
	hasBrewFormulaList bool
	brewFormulaList    map[string]bool
	hasBrewCaskList    bool
	brewCaskList       map[string]bool

	// Homebrew: `brew outdated --quiet --cask [--greedy]` lazy singleflight cache.
	brewOutdatedMu    sync.Mutex
	brewOutdatedCache map[bool]*cachedStringSet

	// Mise: `mise ls --json` installed snapshot.
	hasMiseList bool
	miseList    map[string][]miseListEntry

	// MAS: `mas list` & `mas outdated` lazy singleflight cache.
	masListOnce    sync.Once
	masListRows    []masAppRow
	masListErr     error
	masOutOnce     sync.Once
	masOutRows     []masAppRow
	masOutErr      error

	// Flatpak: `flatpak list <flag> --app --columns=application,branch,origin` per scope.
	flatpakMu    sync.Mutex
	flatpakLists map[string]*cachedFlatpakList

	// APT: `dpkg-query` installed map & `apt-cache policy` candidate map.
	hasAptInstalled bool
	aptInstalled    map[string]aptInstalledEntry
	aptCandidates   map[string]string

	// Pacman: `pacman -Q` installed map & `pacman -Sp` candidate map.
	hasPacmanInstalled bool
	pacmanInstalled    map[string]string
	pacmanCandidates   map[string]string

	// RPM: `rpm --eval %{_arch}` singleflight cache.
	rpmArchOnce sync.Once
	rpmArch     string
	rpmArchErr  error

	// Editor extensions: `<editor-cli> --list-extensions` singleflight cache per binary.
	editorExtMu sync.Mutex
	editorExts  map[string]*cachedStringSet
}

type cachedStringSet struct {
	once sync.Once
	set  map[string]bool
	err  error
}

type cachedFlatpakList struct {
	once    sync.Once
	origins map[string]string // key: app + "\x00" + branch -> origin
	err     error
}

type miseListEntry struct {
	Version     string `json:"version"`
	InstallPath string `json:"install_path"`
	Installed   bool   `json:"installed"`
}

type aptInstalledEntry struct {
	status  string
	version string
}

// WithQueryCache attaches a fresh, phase-scoped QueryCache to ctx.
func WithQueryCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, queryCacheKey{}, &QueryCache{
		brewFastInspect:   map[string]Inspection{},
		brewFormulaInfo:   map[string]map[string]any{},
		brewCaskInfo:      map[string]map[string]any{},
		brewOutdatedCache: map[bool]*cachedStringSet{},
		flatpakLists:      map[string]*cachedFlatpakList{},
		aptInstalled:      map[string]aptInstalledEntry{},
		aptCandidates:     map[string]string{},
		pacmanInstalled:   map[string]string{},
		pacmanCandidates:  map[string]string{},
		editorExts:        map[string]*cachedStringSet{},
	})
}

// EditorExtensions returns the lowercased set of installed extensions for bin, cached per read phase.
func (q *QueryCache) EditorExtensions(ctx context.Context, bin string, runner Runner) (map[string]bool, error) {
	q.editorExtMu.Lock()
	entry, ok := q.editorExts[bin]
	if !ok {
		entry = &cachedStringSet{}
		q.editorExts[bin] = entry
	}
	q.editorExtMu.Unlock()

	entry.once.Do(func() {
		entry.set, entry.err = listEditorExtensions(ctx, bin, runner)
	})
	return entry.set, entry.err
}

// QueryCacheFromContext returns the active phase QueryCache, or nil if none is attached.
func QueryCacheFromContext(ctx context.Context) *QueryCache {
	if ctx == nil {
		return nil
	}
	qc, _ := ctx.Value(queryCacheKey{}).(*QueryCache)
	return qc
}

// PrefetchPackages warms the QueryCache on ctx with batched read-only package-manager queries
// running concurrently across managers. Any failed batch query is silently ignored so callers
// fall back transparently to per-package queries with identical behavior and error reporting.
func PrefetchPackages(ctx context.Context, list []ir.Resource, runner Runner, mode PrefetchMode) {
	qc := QueryCacheFromContext(ctx)
	if qc == nil || runner == nil || len(list) == 0 {
		return
	}

	var brewFormulae, brewCasks, aptPkgs, pacmanPkgs []string
	seenFormula := map[string]bool{}
	seenCask := map[string]bool{}
	seenApt := map[string]bool{}
	seenPacman := map[string]bool{}
	hasMise := false
	hasMas := false
	hasBrewCaskOutdated := false
	hasBrewCaskOutdatedGreedy := false
	flatpakScopes := map[string]bool{}

	// For real host inspections, verify exact-pinned Homebrew formulae/casks against the local
	// Cellar/Caskroom receipts first so already-converged pins skip booting Ruby Homebrew.
	var brewPaths *brewLocalPaths
	if mode == PrefetchInspect {
		if _, isReal := runner.(*ProcessRunner); isReal {
			brewPaths = detectBrewLocalPaths()
		}
	}

	for _, res := range list {
		if res.Kind != ir.KindPackage {
			continue
		}
		switch res.Manager {
		case ir.ManagerBrew:
			if brewPaths != nil {
				if insp, ok := brewPaths.verifyPinnedFormula(res); ok {
					qc.mu.Lock()
					qc.brewFastInspect[brewFastKey(res.Manager, res.Name, res.LockedVersion)] = insp
					qc.mu.Unlock()
					continue
				}
			}
			if !seenFormula[res.Name] {
				seenFormula[res.Name] = true
				brewFormulae = append(brewFormulae, res.Name)
			}
		case ir.ManagerBrewCask:
			if brewPaths != nil {
				if insp, ok := brewPaths.verifyPinnedCask(res); ok {
					qc.mu.Lock()
					qc.brewFastInspect[brewFastKey(res.Manager, res.Name, res.LockedVersion)] = insp
					qc.mu.Unlock()
					continue
				}
			}
			if !seenCask[res.Name] {
				seenCask[res.Name] = true
				brewCasks = append(brewCasks, res.Name)
			}
			if mode == PrefetchInspect && res.LockedVersion == "" && res.Upgrade != nil {
				if res.Upgrade.Greedy != nil && *res.Upgrade.Greedy {
					hasBrewCaskOutdatedGreedy = true
				} else {
					hasBrewCaskOutdated = true
				}
			}
		case ir.ManagerMise:
			hasMise = true
		case ir.ManagerMas:
			hasMas = true
		case ir.ManagerFlatpak:
			t := resolveFlatpakTarget(res)
			flatpakScopes[t.flag] = true
		case ir.ManagerApt:
			if !seenApt[res.Name] {
				seenApt[res.Name] = true
				aptPkgs = append(aptPkgs, res.Name)
			}
		case ir.ManagerPacman:
			if !seenPacman[res.Name] {
				seenPacman[res.Name] = true
				pacmanPkgs = append(pacmanPkgs, res.Name)
			}
		}
	}

	slices.Sort(brewFormulae)
	slices.Sort(brewCasks)
	slices.Sort(aptPkgs)
	slices.Sort(pacmanPkgs)

	var wg sync.WaitGroup
	goRun := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}

	if len(brewFormulae) > 0 {
		goRun(func() { qc.prefetchBrewInfo(ctx, runner, ir.ManagerBrew, brewFormulae) })
		if mode == PrefetchInspect {
			goRun(func() { qc.prefetchBrewList(ctx, runner, ir.ManagerBrew) })
		}
	}
	if len(brewCasks) > 0 {
		goRun(func() { qc.prefetchBrewInfo(ctx, runner, ir.ManagerBrewCask, brewCasks) })
		if mode == PrefetchInspect {
			goRun(func() { qc.prefetchBrewList(ctx, runner, ir.ManagerBrewCask) })
		}
	}
	if hasBrewCaskOutdated {
		goRun(func() { _, _ = qc.BrewCaskOutdated(ctx, runner, false) })
	}
	if hasBrewCaskOutdatedGreedy {
		goRun(func() { _, _ = qc.BrewCaskOutdated(ctx, runner, true) })
	}
	if hasMise && mode == PrefetchInspect {
		goRun(func() { qc.prefetchMiseList(ctx, runner) })
	}
	if hasMas && mode == PrefetchInspect {
		goRun(func() { _, _ = qc.MasList(ctx, runner) })
		goRun(func() { _, _ = qc.MasOutdated(ctx, runner) })
	}
	if mode == PrefetchInspect {
		for flag := range flatpakScopes {
			flag := flag
			goRun(func() { _, _ = qc.FlatpakList(ctx, runner, flag) })
		}
	}
	if len(aptPkgs) > 0 {
		if mode == PrefetchInspect {
			goRun(func() { qc.prefetchAptInstalled(ctx, runner, aptPkgs) })
		} else {
			goRun(func() { qc.prefetchAptCandidates(ctx, runner, aptPkgs) })
		}
	}
	if len(pacmanPkgs) > 0 {
		if mode == PrefetchInspect {
			goRun(func() { qc.prefetchPacmanInstalled(ctx, runner) })
		} else {
			goRun(func() { qc.prefetchPacmanCandidates(ctx, runner, pacmanPkgs) })
		}
	}

	wg.Wait()
}

const brewInfoChunkSize = 64

func (qc *QueryCache) prefetchBrewInfo(ctx context.Context, runner Runner, mgr ir.PackageManager, names []string) {
	flag := "--formula"
	jsonKey := "formulae"
	if mgr == ir.ManagerBrewCask {
		flag = "--cask"
		jsonKey = "casks"
	}
	for start := 0; start < len(names); start += brewInfoChunkSize {
		end := min(start+brewInfoChunkSize, len(names))
		chunk := names[start:end]
		args := make([]string, 0, 3+len(chunk))
		args = append(args, "info", "--json=v2", flag)
		args = append(args, chunk...)
		out, err := runner.Run(ctx, "brew", args, RunOptions{})
		if err != nil || out.ExitCode != 0 {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(out.Stdout), &doc); err != nil || doc == nil {
			continue
		}
		arr, ok := doc[jsonKey].([]any)
		if !ok || len(arr) == 0 {
			continue
		}
		qc.mu.Lock()
		dst := qc.brewFormulaInfo
		if mgr == ir.ManagerBrewCask {
			dst = qc.brewCaskInfo
		}
		for i, raw := range arr {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			indexBrewItem(dst, mgr, item)
			if len(arr) == len(chunk) {
				if _, exists := dst[chunk[i]]; !exists {
					dst[chunk[i]] = item
				}
			}
		}
		qc.mu.Unlock()
	}
}

func indexBrewItem(dst map[string]map[string]any, mgr ir.PackageManager, item map[string]any) {
	if mgr == ir.ManagerBrewCask {
		for _, field := range []string{"token", "full_token"} {
			if s, ok := item[field].(string); ok && s != "" {
				dst[s] = item
			}
		}
		if olds, ok := item["old_tokens"].([]any); ok {
			for _, v := range olds {
				if s, ok := v.(string); ok && s != "" {
					dst[s] = item
				}
			}
		}
		return
	}
	for _, field := range []string{"name", "full_name"} {
		if s, ok := item[field].(string); ok && s != "" {
			dst[s] = item
		}
	}
	for _, listField := range []string{"aliases", "oldnames"} {
		if vals, ok := item[listField].([]any); ok {
			for _, v := range vals {
				if s, ok := v.(string); ok && s != "" {
					dst[s] = item
				}
			}
		}
	}
}

func (qc *QueryCache) prefetchBrewList(ctx context.Context, runner Runner, mgr ir.PackageManager) {
	flag := "--formula"
	if mgr == ir.ManagerBrewCask {
		flag = "--cask"
	}
	out, err := runner.Run(ctx, "brew", []string{"list", flag}, RunOptions{})
	if err != nil || out.ExitCode != 0 {
		return
	}
	set := map[string]bool{}
	for _, line := range strings.Split(out.Stdout, "\n") {
		name := strings.TrimSpace(line)
		if name != "" {
			set[name] = true
		}
	}
	qc.mu.Lock()
	defer qc.mu.Unlock()
	if mgr == ir.ManagerBrewCask {
		qc.brewCaskList = set
		qc.hasBrewCaskList = true
	} else {
		qc.brewFormulaList = set
		qc.hasBrewFormulaList = true
	}
}

// BrewFastInspection returns a locally verified exact-pin Homebrew inspection if cached.
func (qc *QueryCache) BrewFastInspection(res ir.Resource) (Inspection, bool) {
	if qc == nil || res.LockedVersion == "" {
		return Inspection{}, false
	}
	qc.mu.RLock()
	defer qc.mu.RUnlock()
	insp, ok := qc.brewFastInspect[brewFastKey(res.Manager, res.Name, res.LockedVersion)]
	return insp, ok
}

func brewFastKey(mgr ir.PackageManager, name, lockedVersion string) string {
	return string(mgr) + "\x00" + name + "\x00" + lockedVersion
}

type brewLocalPaths struct {
	prefix   string
	cellar   string
	caskroom string
}

func detectBrewLocalPaths() *brewLocalPaths {
	prefix := strings.TrimSpace(os.Getenv("HOMEBREW_PREFIX"))
	if prefix == "" {
		brewBin, err := exec.LookPath("brew")
		if err != nil {
			return nil
		}
		if resolved, err := filepath.EvalSymlinks(brewBin); err == nil {
			brewBin = resolved
		}
		// Standard layout: <prefix>/bin/brew
		binDir := filepath.Dir(brewBin)
		if filepath.Base(binDir) == "bin" {
			prefix = filepath.Dir(binDir)
		}
	}
	if prefix == "" {
		return nil
	}
	cellar := strings.TrimSpace(os.Getenv("HOMEBREW_CELLAR"))
	if cellar == "" {
		cellar = filepath.Join(prefix, "Cellar")
	}
	caskroom := strings.TrimSpace(os.Getenv("HOMEBREW_CASKROOM"))
	if caskroom == "" {
		caskroom = filepath.Join(prefix, "Caskroom")
	}
	info, err := os.Stat(cellar)
	if err != nil || !info.IsDir() {
		return nil
	}
	return &brewLocalPaths{
		prefix:   filepath.Clean(prefix),
		cellar:   filepath.Clean(cellar),
		caskroom: filepath.Clean(caskroom),
	}
}

// verifyPinnedFormula returns a converged Inspection only when the exact locked version is
// both the active linked keg under var/homebrew/linked/<name> and has a valid Cellar receipt.
func (p *brewLocalPaths) verifyPinnedFormula(res ir.Resource) (Inspection, bool) {
	if res.LockedVersion == "" || strings.Contains(res.Name, "/") {
		return Inspection{}, false
	}
	linkedPath := filepath.Join(p.prefix, "var", "homebrew", "linked", res.Name)
	target, err := os.Readlink(linkedPath)
	if err != nil {
		return Inspection{}, false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Clean(filepath.Join(filepath.Dir(linkedPath), target))
	} else {
		target = filepath.Clean(target)
	}
	wantKeg := filepath.Join(p.cellar, res.Name, res.LockedVersion)
	if target != wantKeg {
		return Inspection{}, false
	}
	if st, err := os.Stat(filepath.Join(wantKeg, "INSTALL_RECEIPT.json")); err != nil || st.IsDir() {
		return Inspection{}, false
	}
	return Inspection{
		Present:          true,
		Matches:          true,
		InstalledVersion: res.LockedVersion,
	}, true
}

// verifyPinnedCask returns a converged Inspection only when Caskroom/<token> holds the exact
// locked version as its sole installed version and has matching Homebrew .metadata/<version>.
func (p *brewLocalPaths) verifyPinnedCask(res ir.Resource) (Inspection, bool) {
	if res.LockedVersion == "" || strings.Contains(res.Name, "/") {
		return Inspection{}, false
	}
	caskDir := filepath.Join(p.caskroom, res.Name)
	entries, err := os.ReadDir(caskDir)
	if err != nil {
		return Inspection{}, false
	}
	var versions []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		versions = append(versions, e.Name())
	}
	if len(versions) != 1 || versions[0] != res.LockedVersion {
		return Inspection{}, false
	}
	metaVerDir := filepath.Join(caskDir, ".metadata", res.LockedVersion)
	if st, err := os.Stat(metaVerDir); err != nil || !st.IsDir() {
		return Inspection{}, false
	}
	return Inspection{
		Present:          true,
		Matches:          true,
		InstalledVersion: res.LockedVersion,
	}, true
}

// BrewInfoItem returns a prefetched Homebrew formula/cask JSON object if cached.
func (qc *QueryCache) BrewInfoItem(mgr ir.PackageManager, name string) (map[string]any, bool) {
	if qc == nil {
		return nil, false
	}
	qc.mu.RLock()
	defer qc.mu.RUnlock()
	if mgr == ir.ManagerBrewCask {
		item, ok := qc.brewCaskInfo[name]
		return item, ok
	}
	item, ok := qc.brewFormulaInfo[name]
	return item, ok
}

// BrewIsInstalled reports whether a formula/cask is listed as installed using cached
// `brew list` + `brew info` data. Returns (_, false) when the cache cannot conclusively answer.
func (qc *QueryCache) BrewIsInstalled(mgr ir.PackageManager, name string) (bool, bool) {
	if qc == nil {
		return false, false
	}
	qc.mu.RLock()
	defer qc.mu.RUnlock()
	var hasList bool
	var listSet map[string]bool
	var infoMap map[string]map[string]any
	if mgr == ir.ManagerBrewCask {
		hasList = qc.hasBrewCaskList
		listSet = qc.brewCaskList
		infoMap = qc.brewCaskInfo
	} else {
		hasList = qc.hasBrewFormulaList
		listSet = qc.brewFormulaList
		infoMap = qc.brewFormulaInfo
	}
	// Guard against stub FakeRunners that return ExitCode=0 with empty stdout for everything:
	// only trust an empty `brew list` when `brew info` also parsed valid Homebrew JSON.
	if !hasList || (len(listSet) == 0 && len(infoMap) == 0) {
		return false, false
	}
	if listSet[name] {
		return true, true
	}
	// Tapped names like `oven-sh/bun/bun` appear in `brew list` as short name `bun`.
	if item, ok := infoMap[name]; ok {
		shortKey := "name"
		if mgr == ir.ManagerBrewCask {
			shortKey = "token"
		}
		if short, ok := item[shortKey].(string); ok && short != "" && listSet[short] {
			return true, true
		}
		if installed := item["installed"]; installed != nil {
			switch v := installed.(type) {
			case string:
				if v != "" {
					return true, true
				}
			case []any:
				if len(v) > 0 {
					return true, true
				}
			}
		}
	}
	return false, true
}

// BrewCaskOutdated returns the cached set of outdated casks from `brew outdated --quiet --cask [--greedy]`.
func (qc *QueryCache) BrewCaskOutdated(ctx context.Context, runner Runner, greedy bool) (map[string]bool, error) {
	qc.brewOutdatedMu.Lock()
	entry, ok := qc.brewOutdatedCache[greedy]
	if !ok {
		entry = &cachedStringSet{}
		qc.brewOutdatedCache[greedy] = entry
	}
	qc.brewOutdatedMu.Unlock()

	entry.once.Do(func() {
		args := []string{"outdated", "--quiet", "--cask"}
		if greedy {
			args = append(args, "--greedy")
		}
		out, err := RequireSuccess(ctx, runner, "brew", args, RunOptions{})
		if err != nil {
			entry.err = err
			return
		}
		set := map[string]bool{}
		for _, line := range strings.Split(out.Stdout, "\n") {
			name := strings.TrimSpace(line)
			if name != "" {
				set[name] = true
			}
		}
		entry.set = set
	})
	return entry.set, entry.err
}

func (qc *QueryCache) prefetchMiseList(ctx context.Context, runner Runner) {
	out, err := runner.Run(ctx, "mise", []string{"ls", "--json"}, RunOptions{})
	if err != nil || out.ExitCode != 0 {
		return
	}
	trimmed := strings.TrimSpace(out.Stdout)
	if !strings.HasPrefix(trimmed, "{") {
		return
	}
	var parsed map[string][]miseListEntry
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || parsed == nil {
		return
	}
	qc.mu.Lock()
	qc.miseList = parsed
	qc.hasMiseList = true
	qc.mu.Unlock()
}

// MiseLookup checks whether a mise tool+version is installed from the cached `mise ls --json` snapshot.
// Returns (insp, true) only when the cached snapshot conclusively answers the query.
func (qc *QueryCache) MiseLookup(name, version string, isExactPin bool) (Inspection, bool) {
	if qc == nil {
		return Inspection{}, false
	}
	qc.mu.RLock()
	defer qc.mu.RUnlock()
	if !qc.hasMiseList {
		return Inspection{}, false
	}
	entries := qc.miseList[name]
	if len(entries) == 0 {
		if stripped := stripMiseToolOptions(name); stripped != name {
			entries = qc.miseList[stripped]
		}
	}
	for _, e := range entries {
		if e.Installed && e.Version == version {
			return Inspection{Present: true, Matches: true, InstalledVersion: e.Version}, true
		}
	}
	// If we have an exact locked version and it's not among installed entries, it is definitely absent.
	if isExactPin {
		return Inspection{Present: false, Matches: false}, true
	}
	return Inspection{}, false
}

// stripMiseToolOptions removes backend option brackets such as
// `github:duckdb/duckdb[matching=duckdb-cli-]` -> `github:duckdb/duckdb`,
// matching the normalized tool keys emitted by `mise ls --json`.
func stripMiseToolOptions(name string) string {
	idx := strings.IndexByte(name, '[')
	if idx <= 0 || !strings.HasSuffix(name, "]") {
		return name
	}
	return name[:idx]
}

// MasList runs `mas list` at most once per phase.
func (qc *QueryCache) MasList(ctx context.Context, runner Runner) ([]masAppRow, error) {
	qc.masListOnce.Do(func() {
		out, err := RequireSuccess(ctx, runner, "mas", []string{"list"}, RunOptions{})
		if err != nil {
			qc.masListErr = err
			return
		}
		qc.masListRows, qc.masListErr = parseMasRows(out.Stdout)
	})
	return qc.masListRows, qc.masListErr
}

// MasOutdated runs `mas outdated` at most once per phase.
func (qc *QueryCache) MasOutdated(ctx context.Context, runner Runner) ([]masAppRow, error) {
	qc.masOutOnce.Do(func() {
		out, err := RequireSuccess(ctx, runner, "mas", []string{"outdated"}, RunOptions{})
		if err != nil {
			qc.masOutErr = err
			return
		}
		qc.masOutRows, qc.masOutErr = parseMasRows(out.Stdout)
	})
	return qc.masOutRows, qc.masOutErr
}

// FlatpakList caches `flatpak list <flag> --app --columns=application,branch,origin` once per scope.
func (qc *QueryCache) FlatpakList(ctx context.Context, runner Runner, scopeFlag string) (map[string]string, error) {
	qc.flatpakMu.Lock()
	entry, ok := qc.flatpakLists[scopeFlag]
	if !ok {
		entry = &cachedFlatpakList{}
		qc.flatpakLists[scopeFlag] = entry
	}
	qc.flatpakMu.Unlock()

	entry.once.Do(func() {
		out, err := RequireSuccess(ctx, runner, "flatpak", []string{"list", scopeFlag, "--app", "--columns=application,branch,origin"}, RunOptions{})
		if err != nil {
			entry.err = err
			return
		}
		origins := map[string]string{}
		trimmed := strings.TrimSpace(out.Stdout)
		if trimmed != "" {
			for _, line := range strings.Split(trimmed, "\n") {
				cols := strings.Split(line, "\t")
				if len(cols) != 3 || cols[0] == "" || cols[1] == "" || cols[2] == "" {
					entry.err = errInvalidFlatpakList
					return
				}
				origins[cols[0]+"\x00"+cols[1]] = cols[2]
			}
		}
		entry.origins = origins
	})
	return entry.origins, entry.err
}

func (qc *QueryCache) prefetchAptInstalled(ctx context.Context, runner Runner, pkgs []string) {
	args := make([]string, 0, 2+len(pkgs))
	args = append(args, "-W", `-f=${Package}\t${Status}\t${Version}\n`)
	args = append(args, pkgs...)
	out, err := runner.Run(ctx, "dpkg-query", args, RunOptions{})
	if err != nil {
		return
	}
	parsed := map[string]aptInstalledEntry{}
	for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			return
		}
		ver := ""
		if len(parts) >= 3 {
			ver = parts[2]
		}
		parsed[parts[0]] = aptInstalledEntry{status: parts[1], version: ver}
	}
	// Trust batch result when exit 0 or when real dpkg-query lines / "no packages found" stderr were observed.
	if out.ExitCode != 0 && len(parsed) == 0 && !strings.Contains(out.Stderr, "no packages found") {
		return
	}
	qc.mu.Lock()
	qc.aptInstalled = parsed
	qc.hasAptInstalled = true
	qc.mu.Unlock()
}

// AptInstalled looks up a prefetched dpkg-query status+version.
func (qc *QueryCache) AptInstalled(name string) (aptInstalledEntry, bool) {
	if qc == nil {
		return aptInstalledEntry{}, false
	}
	qc.mu.RLock()
	defer qc.mu.RUnlock()
	if !qc.hasAptInstalled {
		return aptInstalledEntry{}, false
	}
	return qc.aptInstalled[name], true
}

func (qc *QueryCache) prefetchAptCandidates(ctx context.Context, runner Runner, pkgs []string) {
	args := make([]string, 0, 1+len(pkgs))
	args = append(args, "policy")
	args = append(args, pkgs...)
	out, err := runner.Run(ctx, "apt-cache", args, RunOptions{})
	if err != nil || out.ExitCode != 0 {
		return
	}
	parsed := map[string]string{}
	currentPkg := ""
	for _, line := range strings.Split(out.Stdout, "\n") {
		if line != "" && line[0] != ' ' && line[0] != '\t' && strings.HasSuffix(strings.TrimSpace(line), ":") {
			currentPkg = strings.TrimSuffix(strings.TrimSpace(line), ":")
			continue
		}
		if currentPkg != "" {
			if m := aptCandidateRe.FindStringSubmatch(line); m != nil && m[1] != "(none)" {
				parsed[currentPkg] = m[1]
				currentPkg = ""
			}
		}
	}
	if len(parsed) == 0 {
		return
	}
	qc.mu.Lock()
	for k, v := range parsed {
		qc.aptCandidates[k] = v
	}
	qc.mu.Unlock()
}

// AptCandidate returns a prefetched apt-cache candidate version if cached.
func (qc *QueryCache) AptCandidate(name string) (string, bool) {
	if qc == nil {
		return "", false
	}
	qc.mu.RLock()
	defer qc.mu.RUnlock()
	v, ok := qc.aptCandidates[name]
	return v, ok
}

func (qc *QueryCache) prefetchPacmanInstalled(ctx context.Context, runner Runner) {
	out, err := runner.Run(ctx, "pacman", []string{"-Q"}, RunOptions{Environment: pacmanEnv})
	if err != nil || out.ExitCode != 0 {
		return
	}
	parsed := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			parsed[fields[0]] = fields[1]
		}
	}
	if len(parsed) == 0 {
		return
	}
	qc.mu.Lock()
	qc.pacmanInstalled = parsed
	qc.hasPacmanInstalled = true
	qc.mu.Unlock()
}

// PacmanInstalled looks up a prefetched installed pacman package version.
func (qc *QueryCache) PacmanInstalled(name string) (version string, present bool, cached bool) {
	if qc == nil {
		return "", false, false
	}
	qc.mu.RLock()
	defer qc.mu.RUnlock()
	if !qc.hasPacmanInstalled {
		return "", false, false
	}
	v, ok := qc.pacmanInstalled[name]
	return v, ok, true
}

func (qc *QueryCache) prefetchPacmanCandidates(ctx context.Context, runner Runner, pkgs []string) {
	args := make([]string, 0, 3+len(pkgs))
	args = append(args, "-Sp", "--print-format", "%n\t%v")
	args = append(args, pkgs...)
	out, err := runner.Run(ctx, "pacman", args, RunOptions{Environment: pacmanEnv})
	if err != nil || out.ExitCode != 0 {
		return
	}
	counts := map[string]int{}
	vers := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] != "" {
			counts[fields[0]]++
			vers[fields[0]] = fields[1]
		}
	}
	qc.mu.Lock()
	for k, v := range vers {
		if counts[k] == 1 {
			qc.pacmanCandidates[k] = v
		}
	}
	qc.mu.Unlock()
}

// PacmanCandidate returns a prefetched pacman candidate version if cached.
func (qc *QueryCache) PacmanCandidate(name string) (string, bool) {
	if qc == nil {
		return "", false
	}
	qc.mu.RLock()
	defer qc.mu.RUnlock()
	v, ok := qc.pacmanCandidates[name]
	return v, ok
}

// RpmArch caches `rpm --eval %{_arch}` once per phase.
func (qc *QueryCache) RpmArch(ctx context.Context, runner Runner) (string, error) {
	qc.rpmArchOnce.Do(func() {
		out, err := RequireSuccess(ctx, runner, "rpm", []string{"--eval", "%{_arch}"}, RunOptions{Environment: rpmEnv})
		if err != nil {
			qc.rpmArchErr = err
			return
		}
		qc.rpmArch = strings.TrimSpace(out.Stdout)
	})
	return qc.rpmArch, qc.rpmArchErr
}
