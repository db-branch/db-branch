// Package elfcheck inspects unpacked runtime ELF binaries and shared libraries
// against the host's glibc, libstdc++, and dynamic linker libraries before a
// runtime is marked installed.
package elfcheck

import (
	"bytes"
	"debug/elf"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
)

// Options controls runtime directory inspection.
type Options struct {
	// Node is included in returned RuntimeIncompatibleError when non-empty.
	Node string
	// ExtraLibDirs are additional library directories (absolute, or relative to
	// runtimeDir) that the runtime's launcher puts on LD_LIBRARY_PATH.
	ExtraLibDirs []string
	// SkipNames lists base file names (such as disabled plugins) to ignore.
	SkipNames []string
	// ServerBinary, when set (for PostgreSQL extensions), verifies that non-weak
	// undefined dynamic symbols in checked shared libraries are provided by
	// either ServerBinary or resolved DT_NEEDED libraries.
	ServerBinary string
}

const launcherMark = "# db-branch: launcher for a binary without an RPATH"

type maxReq struct {
	parts  []int
	ver    string
	binary string
	lib    string
}

type dirChecker struct {
	ref            domain.RuntimeRef
	runtimeDir     string
	realRoot       string
	host           Host
	opts           Options
	wantMachine    elf.Machine
	extraDirs      []string
	symCtx         *extSymChecker
	hostParts      map[string][]int
	seenFiles      map[string]bool
	maxExceeded    map[string]maxReq
	nonNumSeen     map[string]domain.CompatIssue
	missingSeen    map[string]domain.CompatIssue
	missingSymSeen map[string]domain.CompatIssue
	archIssues     []domain.CompatIssue
}

// CheckDir inspects ELF executables and shared objects under runtimeDir for
// compatibility with host. It returns *domain.RuntimeIncompatibleError when
// any required GLIBC/GLIBCXX/CXXABI version or DT_NEEDED library is missing.
func CheckDir(ref domain.RuntimeRef, runtimeDir string, host Host, opts Options) error {
	realRoot, err := filepath.EvalSymlinks(runtimeDir)
	if err != nil {
		return fmt.Errorf("resolve runtime dir %s: %w", runtimeDir, err)
	}
	wantMachine := hostMachine(host.Arch)
	var symCtx *extSymChecker
	if opts.ServerBinary != "" {
		var serr error
		symCtx, serr = newExtSymChecker(opts.ServerBinary, resolveExtraDirs(runtimeDir, filepath.Dir(opts.ServerBinary), opts.ExtraLibDirs), host, wantMachine)
		if serr != nil {
			return fmt.Errorf("inspect %s server binary %s: %w", ref, opts.ServerBinary, serr)
		}
	}
	c := &dirChecker{
		ref:            ref,
		runtimeDir:     runtimeDir,
		realRoot:       realRoot,
		host:           host,
		opts:           opts,
		wantMachine:    wantMachine,
		extraDirs:      resolveExtraDirs(runtimeDir, realRoot, opts.ExtraLibDirs),
		symCtx:         symCtx,
		hostParts:      parseHostVersionParts(host),
		seenFiles:      map[string]bool{},
		maxExceeded:    map[string]maxReq{},
		nonNumSeen:     map[string]domain.CompatIssue{},
		missingSeen:    map[string]domain.CompatIssue{},
		missingSymSeen: map[string]domain.CompatIssue{},
	}
	if walkErr := filepath.WalkDir(realRoot, c.walkEntry); walkErr != nil {
		return fmt.Errorf("inspect %s: %w", ref, walkErr)
	}
	issues := c.collectIssues()
	if len(issues) > 0 {
		return &domain.RuntimeIncompatibleError{
			Runtime:    ref,
			Node:       opts.Node,
			Distro:     host.Distro,
			Issues:     issues,
			Suggestion: domain.DefaultCompatSuggestion,
		}
	}
	return nil
}

func parseHostVersionParts(host Host) map[string][]int {
	hostParts := map[string][]int{}
	for _, fam := range []string{"GLIBC", "GLIBCXX", "CXXABI"} {
		if hv := host.MaxVersions[fam]; hv != "" {
			if p, ok := parseVersionNumbers(hv); ok {
				hostParts[fam] = p
			}
		}
	}
	return hostParts
}

func (c *dirChecker) isSkippedName(base string) bool {
	return strings.HasSuffix(base, "-debug") || slices.Contains(c.opts.SkipNames, base)
}

func (c *dirChecker) walkEntry(path string, d os.DirEntry, err error) error {
	if err != nil {
		return err
	}
	if d.IsDir() {
		if d.Name() == "debug" {
			return filepath.SkipDir
		}
		return nil
	}
	if c.isSkippedName(d.Name()) {
		return nil
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil || c.isSkippedName(filepath.Base(realPath)) {
		return nil
	}
	relToRoot, err := filepath.Rel(c.realRoot, realPath)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		// Skip symlinks pointing outside the runtime (e.g. FixLibaio links into /usr/lib).
		return nil
	}
	if c.seenFiles[realPath] {
		return nil
	}
	c.seenFiles[realPath] = true
	c.inspectELFFile(path, realPath, filepath.ToSlash(relToRoot))
	return nil
}

func (c *dirChecker) inspectELFFile(path, realPath, relDisplay string) {
	f, err := elf.Open(realPath)
	if err != nil {
		return // non-ELF file (launcher script, SQL, archive, etc.)
	}
	defer f.Close()

	if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return
	}
	if c.wantMachine != 0 && f.Machine != c.wantMachine {
		c.archIssues = append(c.archIssues, domain.CompatIssue{
			Kind:     domain.CompatWrongArch,
			Binary:   relDisplay,
			Required: f.Machine.String(),
			Host:     c.host.Arch,
		})
		return
	}
	c.checkVersionNeeds(f, relDisplay)

	needed, err := f.ImportedLibraries()
	if err != nil {
		return
	}
	searchDirs := objectSearchDirs(f, path, realPath, c.runtimeDir, c.extraDirs)
	allNeededFound := c.checkNeededLibraries(needed, searchDirs, relDisplay)
	if c.symCtx != nil && allNeededFound && f.Type == elf.ET_DYN {
		c.checkMissingSymbols(f, needed, searchDirs, relDisplay)
	}
}

func (c *dirChecker) checkVersionNeeds(f *elf.File, relDisplay string) {
	if f.SectionByType(elf.SHT_DYNSYM) == nil || f.SectionByType(elf.SHT_GNU_VERSYM) == nil {
		return
	}
	needs, err := f.DynamicVersionNeeds()
	if err != nil {
		return
	}
	for _, need := range needs {
		c.recordVersionNeed(need, relDisplay)
	}
}

func (c *dirChecker) recordVersionNeed(need elf.DynamicVersionNeed, relDisplay string) {
	for _, dep := range need.Needs {
		fam, ver, parts, isNum := parseSymbolVersion(dep.Dep)
		if fam == "" {
			continue
		}
		if isNum {
			c.recordNumericVersion(fam, ver, parts, relDisplay, need.Name)
			continue
		}
		if len(c.host.DefinedVers) > 0 && !c.host.DefinedVers[dep.Dep] {
			if _, ok := c.nonNumSeen[dep.Dep]; !ok {
				c.nonNumSeen[dep.Dep] = domain.CompatIssue{
					Kind:     familyKind(fam),
					Binary:   relDisplay,
					Library:  need.Name,
					Required: dep.Dep,
					Host:     c.host.MaxVersions[fam],
				}
			}
		}
	}
}

func (c *dirChecker) recordNumericVersion(fam, ver string, parts []int, relDisplay, libName string) {
	hp, haveHost := c.hostParts[fam]
	if haveHost && compareVersionParts(parts, hp) <= 0 {
		return
	}
	cur, ok := c.maxExceeded[fam]
	if !ok || compareVersionParts(parts, cur.parts) > 0 {
		c.maxExceeded[fam] = maxReq{parts: parts, ver: ver, binary: relDisplay, lib: libName}
	}
}

func (c *dirChecker) checkNeededLibraries(needed, searchDirs []string, relDisplay string) bool {
	allNeededFound := true
	for _, lib := range needed {
		if _, already := c.missingSeen[lib]; already {
			allNeededFound = false
			continue
		}
		if !resolveLibrary(lib, searchDirs, c.host, c.wantMachine) {
			allNeededFound = false
			c.missingSeen[lib] = domain.CompatIssue{
				Kind:    domain.CompatMissingLib,
				Binary:  relDisplay,
				Library: lib,
				Hint:    missingLibraryHint(lib),
			}
		}
	}
	return allNeededFound
}

func (c *dirChecker) checkMissingSymbols(f *elf.File, needed, searchDirs []string, relDisplay string) {
	for _, symName := range c.symCtx.missingSymbols(f, needed, searchDirs) {
		if _, ok := c.missingSymSeen[symName]; !ok {
			c.missingSymSeen[symName] = domain.CompatIssue{
				Kind:     domain.CompatMissingSymbol,
				Binary:   relDisplay,
				Library:  filepath.Base(c.opts.ServerBinary),
				Required: symName,
				Hint:     fmt.Sprintf("This extension build links a symbol not present in %s; upgrade to a newer minor release.", c.ref),
			}
		}
	}
}

func (c *dirChecker) collectIssues() []domain.CompatIssue {
	var issues []domain.CompatIssue
	issues = append(issues, c.archIssues...)
	for _, fam := range []string{"GLIBC", "GLIBCXX", "CXXABI"} {
		if req, ok := c.maxExceeded[fam]; ok {
			issues = append(issues, domain.CompatIssue{
				Kind:     familyKind(fam),
				Binary:   req.binary,
				Library:  req.lib,
				Required: req.ver,
				Host:     c.host.MaxVersions[fam],
			})
		}
	}
	for _, k := range sortedKeys(c.nonNumSeen) {
		issues = append(issues, c.nonNumSeen[k])
	}
	for _, k := range sortedKeys(c.missingSeen) {
		issues = append(issues, c.missingSeen[k])
	}
	for _, k := range sortedKeys(c.missingSymSeen) {
		issues = append(issues, c.missingSymSeen[k])
	}
	return issues
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func resolveExtraDirs(runtimeDir, realRoot string, dirs []string) []string {
	var out []string
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if filepath.IsAbs(d) {
			out = append(out, filepath.Clean(d))
			continue
		}
		out = append(out, filepath.Clean(filepath.Join(runtimeDir, d)))
		if realRoot != runtimeDir {
			out = append(out, filepath.Clean(filepath.Join(realRoot, d)))
		}
	}
	return out
}

func objectSearchDirs(f *elf.File, path, realPath, runtimeDir string, extraDirs []string) []string {
	var dirs []string
	origins := []string{filepath.Dir(path)}
	if rp := filepath.Dir(realPath); rp != origins[0] {
		origins = append(origins, rp)
	}
	for _, tag := range []elf.DynTag{elf.DT_RUNPATH, elf.DT_RPATH} {
		vals, err := f.DynString(tag)
		if err != nil {
			continue
		}
		for _, raw := range vals {
			for _, entry := range strings.Split(raw, ":") {
				entry = strings.TrimSpace(entry)
				if entry == "" {
					continue
				}
				for _, orig := range origins {
					expanded := expandOrigin(entry, orig)
					dirs = append(dirs, filepath.Clean(expanded))
				}
			}
		}
	}
	if isWrappedRealBinary(path) || isWrappedRealBinary(realPath) {
		dirs = append(dirs, filepath.Join(runtimeDir, "lib", "private"))
	}
	dirs = append(dirs, extraDirs...)
	return dirs
}

func expandOrigin(entry, origin string) string {
	s := strings.ReplaceAll(entry, "${ORIGIN}", origin)
	return strings.ReplaceAll(s, "$ORIGIN", origin)
}

func isWrappedRealBinary(path string) bool {
	if !strings.HasSuffix(path, ".real") {
		return false
	}
	launcher := strings.TrimSuffix(path, ".real")
	f, err := os.Open(launcher)
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return false
	}
	return bytes.Contains(b, []byte(launcherMark))
}

func resolveLibrary(lib string, searchDirs []string, host Host, wantMachine elf.Machine) bool {
	return resolveLibraryPath(lib, searchDirs, host, wantMachine) != ""
}

func matchesELFFile(path string, wantMachine elf.Machine) bool {
	f, err := elf.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if wantMachine == 0 {
		return true
	}
	return f.Machine == wantMachine
}

func hostMachine(arch string) elf.Machine {
	switch arch {
	case "amd64":
		return elf.EM_X86_64
	case "arm64":
		return elf.EM_AARCH64
	default:
		return 0
	}
}

func familyKind(fam string) domain.CompatIssueKind {
	switch fam {
	case "GLIBC":
		return domain.CompatGLIBC
	case "GLIBCXX":
		return domain.CompatGLIBCXX
	case "CXXABI":
		return domain.CompatCXXABI
	default:
		return domain.CompatIssueKind(strings.ToLower(fam))
	}
}

func parseSymbolVersion(dep string) (family, ver string, parts []int, isNumeric bool) {
	for _, fam := range []string{"GLIBC_", "GLIBCXX_", "CXXABI_"} {
		if rest, ok := strings.CutPrefix(dep, fam); ok {
			family = strings.TrimSuffix(fam, "_")
			p, okNum := parseVersionNumbers(rest)
			return family, rest, p, okNum
		}
	}
	return "", "", nil, false
}

func parseVersionNumbers(s string) ([]int, bool) {
	if s == "" {
		return nil, false
	}
	raw := strings.Split(s, ".")
	parts := make([]int, len(raw))
	for i, seg := range raw {
		if seg == "" {
			return nil, false
		}
		n, err := strconv.Atoi(seg)
		if err != nil || n < 0 {
			return nil, false
		}
		parts[i] = n
	}
	return parts, true
}

func compareVersionParts(a, b []int) int {
	n := max(len(a), len(b))
	for i := 0; i < n; i++ {
		var av, bv int
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

var exactMissingLibHints = map[string]string{
	"libssl.so.1.1":       "This build uses OpenSSL 1.1, which is not included in Ubuntu 24.04 or newer.",
	"libcrypto.so.1.1":    "This build uses OpenSSL 1.1, which is not included in Ubuntu 24.04 or newer.",
	"libssl.so.1.0.0":     "This build uses OpenSSL 1.0, which is not included in modern distributions.",
	"libcrypto.so.1.0.0":  "This build uses OpenSSL 1.0, which is not included in modern distributions.",
	"libaio.so.1":         "Install libaio1t64 (or libaio1 on older releases).",
	"libncurses.so.5":     "Install libncurses6 (or libncurses5 on older releases).",
	"libtinfo.so.5":       "Install libncurses6 (or libncurses5 on older releases).",
	"libncurses.so.6":     "Install libncurses6.",
	"libtinfo.so.6":       "Install libncurses6.",
	"libnuma.so.1":        "Install libnuma1.",
	"libxml2.so.2":        "Install libxml2.",
	"libstdc++.so.6":      "Install libstdc++6.",
	"libprotobuf-c.so.1":  "Install libprotobuf-c1.",
	"libjson-c.so.5":      "Install libjson-c5.",
	"libgeos_c.so.1":      "Install libgeos-c1t64 (or bundle PGDG GEOS libraries).",
	"libtiff.so.6":        "Install libtiff6.",
	"libcurl-gnutls.so.4": "Install libcurl3t64-gnutls.",
	"libcurl.so.4":        "Install libcurl4t64.",
	"libsqlite3.so.0":     "Install libsqlite3-0.",
	"libgmp.so.10":        "Install libgmp10.",
}

var prefixMissingLibHints = []struct {
	prefix string
	hint   string
}{
	{"libicui18n.so.", "This build links an ICU version from another distribution release."},
	{"libicuuc.so.", "This build links an ICU version from another distribution release."},
	{"libgeos.so.", "Install libgeos-c1t64 (or bundle PGDG GEOS libraries)."},
	{"libproj.so.", "Install libproj25 (or bundle PGDG PROJ libraries)."},
	{"libgdal.so.", "GDAL is required for postgis_raster."},
	{"libSFCGAL.so.", "SFCGAL is required for postgis_sfcgal."},
}

func missingLibraryHint(lib string) string {
	if h, ok := exactMissingLibHints[lib]; ok {
		return h
	}
	for _, p := range prefixMissingLibHints {
		if strings.HasPrefix(lib, p.prefix) {
			return p.hint
		}
	}
	return ""
}

// EngineExtraLibDirs returns the runtime-relative library directories that
// db-branch puts on LD_LIBRARY_PATH when running binaries of engine.
func EngineExtraLibDirs(engine domain.Engine) []string {
	if engine == domain.Postgres {
		return []string{"lib"}
	}
	return nil
}

// EngineSkipNames returns base file names unused under db-branch's fixed
// configuration (for example llvmjit.so under Postgres jit=off, optional
// GDAL/SFCGAL PostGIS sub-extensions whose Ubuntu universe dependency trees
// are not bundled, or optional Galera/RocksDB/CONNECT/OQGRAPH/Cracklib/Snappy
// plugins/tools under MariaDB).
func EngineSkipNames(engine domain.Engine) []string {
	switch engine {
	case domain.Postgres:
		return []string{"llvmjit.so", "postgis_raster-3.so", "postgis_sfcgal-3.so"}
	case domain.MariaDB:
		return []string{
			"garbd",
			"mariadb-ldb",
			"sst_dump",
			"libgalera_smm.so",
			"cracklib_password_check.so",
			"ha_connect.so",
			"ha_oqgraph.so",
			"ha_rocksdb.so",
			"provider_snappy.so",
		}
	default:
		return nil
	}
}

// slicesContains helper kept explicit for clarity when deduplicating search dirs.
func appendUnique(dst []string, items ...string) []string {
	for _, it := range items {
		if it != "" && !slices.Contains(dst, it) {
			dst = append(dst, it)
		}
	}
	return dst
}
