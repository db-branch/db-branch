package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/fsutil"
)

var postgisControlBases = []string{
	"postgis",
	"postgis_raster",
	"postgis_sfcgal",
	"postgis_topology",
}

// FixupExtension prepares unpacked PostgreSQL extension files in staging before
// ELF verification and commit: creating update-alternatives control symlinks
// for PostGIS and marking vetted non-OS-accessing extensions trusted = true
// (never PostGIS: its scripts are not audited to run as the bootstrap superuser).
func FixupExtension(_ context.Context, ref domain.RuntimeRef, ext domain.InstalledExtension, stagingDir, _ string) error {
	major := pgMajorStr(ref.Version)
	extDir := filepath.Join(stagingDir, "usr", "share", "postgresql", major, "extension")
	if _, err := os.Stat(extDir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if ext.Name == "postgis" {
		for _, base := range postgisControlBases {
			srcName := base + "-3.control"
			if _, err := os.Stat(filepath.Join(extDir, srcName)); err != nil {
				continue
			}
			dst := filepath.Join(extDir, base+".control")
			if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
				if err := os.Symlink(srcName, dst); err != nil {
					return err
				}
			}
		}
	}
	if spec, ok := domain.LookupPGExtension(ext.Name); ok && spec.TrustedByInstall {
		for _, ctrl := range spec.TrustedControlFiles {
			if err := markControlTrusted(filepath.Join(extDir, ctrl)); err != nil {
				return err
			}
		}
	}
	return nil
}

// RevokePostGISTrusted removes any trusted = true line from the PostGIS control
// files (postgis*.control) of an installed runtime. Earlier versions marked them
// trusted, which let a non-superuser branch login run the extension scripts as
// the bootstrap superuser. Creating the extension is then an admin task on the
// base; extensions already created stay usable (trusted only matters at CREATE
// time). It is idempotent and touches only regular files inside the runtime:
// symlinks (the postgis.control alias, or any link planted in its place) and
// symlinked directories are never followed.
func RevokePostGISTrusted(runtimeDir string) error {
	pgDir := filepath.Join(runtimeDir, "usr", "share", "postgresql")
	for _, d := range []string{
		filepath.Join(runtimeDir, "usr"),
		filepath.Join(runtimeDir, "usr", "share"),
		pgDir,
	} {
		if !isRealDir(d) {
			return nil
		}
	}
	majors, err := os.ReadDir(pgDir)
	if err != nil {
		return err
	}
	for _, m := range majors {
		extDir := filepath.Join(pgDir, m.Name(), "extension")
		if !isRealDir(filepath.Join(pgDir, m.Name())) || !isRealDir(extDir) {
			continue
		}
		entries, err := os.ReadDir(extDir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if ok, _ := filepath.Match("postgis*.control", e.Name()); !ok || !e.Type().IsRegular() {
				continue
			}
			if err := dropTrustedLine(filepath.Join(extDir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func isRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

func dropTrustedLine(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var kept []string
	changed := false
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if k, _, ok := strings.Cut(trimmed, "="); ok && !strings.HasPrefix(trimmed, "#") && strings.TrimSpace(k) == "trusted" {
			changed = true
			continue
		}
		kept = append(kept, line)
	}
	if !changed {
		return nil
	}
	return os.WriteFile(path, []byte(strings.Join(kept, "\n")), 0o644)
}

func markControlTrusted(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if k, _, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(k) == "trusted" {
			return nil
		}
	}
	body := strings.TrimRight(string(raw), "\n") + "\ntrusted = true\n"
	return os.WriteFile(path, []byte(body), 0o644)
}

func runtimeLibSOExists(runtimeDir, libName string) bool {
	if libName == "" || strings.ContainsAny(libName, "/\\*?[") {
		return false
	}
	for _, candidate := range []string{
		filepath.Join(runtimeDir, "lib", libName+".so"),
		filepath.Join(runtimeDir, "lib", "postgresql", libName+".so"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			return true
		}
	}
	pattern := filepath.Join(runtimeDir, "usr", "lib", "postgresql", "*", "lib", libName+".so")
	matches, _ := filepath.Glob(pattern)
	return len(matches) > 0
}

// InstalledPreloads returns the active shared_preload_libraries entries for the
// extensions installed in runtimeDir (including built-in pg_stat_statements
// when present), verified against existing .so files in runtimeDir.
func InstalledPreloads(runtimeDir string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] && runtimeLibSOExists(runtimeDir, name) {
			seen[name] = true
			out = append(out, name)
		}
	}
	add("pg_stat_statements")

	entries, err := os.ReadDir(filepath.Join(runtimeDir, ".db-branch-extensions"))
	if err == nil {
		var extra []string
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(runtimeDir, ".db-branch-extensions", e.Name()))
			if err != nil {
				continue
			}
			var ext domain.InstalledExtension
			if json.Unmarshal(raw, &ext) == nil {
				extra = append(extra, ext.PreloadLibs...)
			}
		}
		sort.Strings(extra)
		for _, lib := range extra {
			add(lib)
		}
	}
	return out
}

// ParseSharedPreloadLibraries extracts configured library names from postgresql.conf text.
func ParseSharedPreloadLibraries(confText string) []string {
	var rawVal string
	for _, line := range strings.Split(confText, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, rest, ok := strings.Cut(trimmed, "=")
		if !ok || strings.TrimSpace(k) != "shared_preload_libraries" {
			continue
		}
		// Strip trailing inline comment outside quotes.
		val := strings.TrimSpace(rest)
		if strings.HasPrefix(val, "'") {
			if end := strings.IndexByte(val[1:], '\''); end >= 0 {
				rawVal = val[1 : 1+end]
			}
		} else {
			rawVal, _, _ = strings.Cut(val, "#")
			rawVal = strings.TrimSpace(rawVal)
		}
	}
	if rawVal == "" {
		return nil
	}
	var libs []string
	for _, item := range strings.Split(rawVal, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			libs = append(libs, item)
		}
	}
	return libs
}

// ApplyRuntimeConf updates dataDir/postgresql.conf so shared_preload_libraries
// contains all active runtime preloads plus any valid existing custom entries,
// and configures safe defaults for pg_cron and timescaledb when active.
func ApplyRuntimeConf(dataDir, runtimeDir string) error {
	confPath := filepath.Join(dataDir, "postgresql.conf")
	raw, err := os.ReadFile(confPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	text := string(raw)
	existing := ParseSharedPreloadLibraries(text)
	active := InstalledPreloads(runtimeDir)

	var merged []string
	seen := map[string]bool{}
	addValid := func(lib string) {
		if lib != "" && !seen[lib] && runtimeLibSOExists(runtimeDir, lib) {
			seen[lib] = true
			merged = append(merged, lib)
		}
	}
	for _, lib := range active {
		addValid(lib)
	}
	for _, lib := range existing {
		addValid(lib)
	}

	hasCron := slices.Contains(merged, "pg_cron")
	hasTimescale := slices.Contains(merged, "timescaledb")

	lines := strings.Split(text, "\n")
	var out []string
	wrotePreload := false
	wroteCronBGW := false
	wroteTimescaleTel := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		isCommentedPreload := strings.HasPrefix(trimmed, "#shared_preload_libraries")
		k, _, hasEq := strings.Cut(trimmed, "=")
		key := ""
		if hasEq && !strings.HasPrefix(trimmed, "#") {
			key = strings.TrimSpace(k)
		}
		switch {
		case isCommentedPreload || key == "shared_preload_libraries":
			if !wrotePreload {
				out = append(out, fmt.Sprintf("shared_preload_libraries = '%s'", strings.Join(merged, ", ")))
				wrotePreload = true
			}
		case key == "cron.use_background_workers":
			if hasCron && !wroteCronBGW {
				// Preserve existing operator setting rather than overwriting it on every start.
				out = append(out, line)
				wroteCronBGW = true
			}
		case key == "timescaledb.telemetry_level":
			if hasTimescale && !wroteTimescaleTel {
				out = append(out, line)
				wroteTimescaleTel = true
			}
		default:
			out = append(out, line)
		}
	}
	if !wrotePreload && len(merged) > 0 {
		out = append(out, fmt.Sprintf("shared_preload_libraries = '%s'", strings.Join(merged, ", ")))
	}
	if hasCron && !wroteCronBGW {
		out = append(out, "cron.use_background_workers = on")
	}
	if hasTimescale && !wroteTimescaleTel {
		out = append(out, "timescaledb.telemetry_level = off")
	}

	updated := strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
	if updated == text {
		return nil
	}
	return os.WriteFile(confPath, []byte(updated), 0o600)
}

// OverrideConfName is the drop-in config file included at the end of
// postgresql.conf to apply engine-default, base, and module overrides.
const OverrideConfName = "db-branch.override.conf"

var overrideIncludeLine = "include_if_exists = '" + OverrideConfName + "'"

func buildOverrideConf(s domain.Server) (text string, entries []domain.ConfigEntry, warnings []string) {
	layered := domain.LayerConfigOverrides(domain.Postgres, s.EngineConfig, s.BaseConfig, s.Extra)
	lines := []string{"# Written by db-branch. Changes are overwritten."}
	entries = make([]domain.ConfigEntry, len(layered.Entries))
	for i, e := range layered.Entries {
		lines = append(lines, e.Line)
		e.RenderedLine = len(lines)
		entries[i] = e
	}
	return strings.Join(append(lines, ""), "\n"), entries, layered.Warnings
}

// ApplyOverrideConf writes dataDir/db-branch.override.conf and ensures
// postgresql.conf includes it as its final directive.
func ApplyOverrideConf(dataDir string, s domain.Server) (entries []domain.ConfigEntry, warnings []string, err error) {
	confPath := filepath.Join(dataDir, "postgresql.conf")
	raw, rerr := os.ReadFile(confPath)
	if errors.Is(rerr, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if rerr != nil {
		return nil, nil, rerr
	}
	text, entries, warnings := buildOverrideConf(s)
	ovPath := filepath.Join(dataDir, OverrideConfName)
	if err := fsutil.WriteFresh(ovPath, []byte(text), 0o600); err != nil {
		return nil, nil, err
	}
	updated := ensureIncludeAtEnd(string(raw), overrideIncludeLine)
	if updated != string(raw) {
		if err := os.WriteFile(confPath, []byte(updated), 0o600); err != nil {
			return nil, nil, err
		}
	}
	return entries, warnings, nil
}

func ensureIncludeAtEnd(confText, includeLine string) string {
	var kept []string
	for _, line := range strings.Split(confText, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "#") && strings.Contains(trimmed, OverrideConfName) {
			continue
		}
		kept = append(kept, line)
	}
	body := strings.TrimRight(strings.Join(kept, "\n"), "\n")
	if body == "" {
		return includeLine + "\n"
	}
	return body + "\n" + includeLine + "\n"
}

func (p *Server) syncConf(s domain.Server) error {
	if s.DataDir == "" || p.RuntimeDir == nil {
		return nil
	}
	rtDir := p.RuntimeDir(s.Runtime)
	// Runtimes prepared by older versions have PostGIS marked trusted; withdraw
	// it on every start (idempotent) so branch logins cannot CREATE EXTENSION it.
	if err := RevokePostGISTrusted(rtDir); err != nil {
		return err
	}
	if err := ApplyRuntimeConf(s.DataDir, rtDir); err != nil {
		return err
	}
	_, warnings, err := ApplyOverrideConf(s.DataDir, s)
	if err != nil {
		return err
	}
	if len(warnings) > 0 && s.OnConfigWarnings != nil {
		s.OnConfigWarnings(warnings)
	}
	for _, pth := range []string{filepath.Join(s.DataDir, OverrideConfName), filepath.Join(s.DataDir, "postgresql.conf")} {
		if _, err := os.Stat(pth); err == nil {
			if err := p.chown(pth); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateConfig checks s's layered overrides using `postgres -C`.
func (p *Server) ValidateConfig(ctx context.Context, s domain.Server) error {
	tmpDir, err := os.MkdirTemp("", "dbb-pg-validate-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	_ = os.Chmod(tmpDir, 0o755)
	text, entries, _ := buildOverrideConf(s)
	ovPath := filepath.Join(tmpDir, OverrideConfName)
	if err := os.WriteFile(ovPath, []byte(text), 0o644); err != nil {
		return err
	}
	confPath := filepath.Join(tmpDir, "postgresql.conf")
	if err := os.WriteFile(confPath, []byte(overrideIncludeLine+"\n"), 0o644); err != nil {
		return err
	}
	name, args := p.envTool(s, "", "postgres", "-D", tmpDir, "--config-file="+confPath, "-C", "work_mem")
	if p.User != "" && os.Geteuid() == 0 {
		args = append([]string{"-u", p.User, "--", name}, args...)
		name = "runuser"
	}
	if out, err := p.Run.Run(ctx, name, args...); err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		baseErr := fmt.Errorf("%w: %s", domain.ErrInvalidConfigOverride, detail)
		return domain.FormatConfigFailureError(entries, baseErr)
	}
	return nil
}

// InspectConfig renders the effective PostgreSQL configuration and warnings for s.
func (p *Server) InspectConfig(_ context.Context, s domain.Server) domain.EffectiveConfig {
	fixed := []domain.ConfigEntry{
		{Key: "data_directory", Value: fmt.Sprintf("'%s'", s.DataDir), Line: fmt.Sprintf("data_directory = '%s'", s.DataDir), Layer: domain.ConfigLayerFixed},
		{Key: "port", Value: fmt.Sprint(s.Port), Line: fmt.Sprintf("port = %d", s.Port), Layer: domain.ConfigLayerFixed},
		{Key: "listen_addresses", Value: fmt.Sprintf("'%s'", p.listen(s)), Line: fmt.Sprintf("listen_addresses = '%s'", p.listen(s)), Layer: domain.ConfigLayerFixed},
		{Key: "unix_socket_directories", Value: fmt.Sprintf("'%s'", p.sockDir(s)), Line: fmt.Sprintf("unix_socket_directories = '%s'", p.sockDir(s)), Layer: domain.ConfigLayerFixed},
		{Key: "shared_buffers", Value: fmt.Sprintf("'%dMB'", s.MemoryMB), Line: fmt.Sprintf("shared_buffers = '%dMB'", s.MemoryMB), Layer: domain.ConfigLayerFixed},
		{Key: "jit", Value: "off", Line: "jit = off", Layer: domain.ConfigLayerFixed},
	}
	if preloads := p.effectivePreloads(s); len(preloads) > 0 {
		joined := strings.Join(preloads, ", ")
		fixed = append(fixed, domain.ConfigEntry{
			Key:   "shared_preload_libraries",
			Value: fmt.Sprintf("'%s'", joined),
			Line:  fmt.Sprintf("shared_preload_libraries = '%s'", joined),
			Layer: domain.ConfigLayerFixed,
		})
	}
	_, layered, warnings := buildOverrideConf(s)
	all := append(fixed, layered...)
	return domain.EffectiveConfig{
		Entries:  domain.MergeEffectiveEntries(domain.Postgres, all),
		Warnings: warnings,
	}
}

func (p *Server) effectivePreloads(s domain.Server) []string {
	if libs := p.InstancePreloads(s); len(libs) > 0 {
		return libs
	}
	if p.RuntimeDir != nil {
		return InstalledPreloads(p.RuntimeDir(s.Runtime))
	}
	return nil
}

func (p *Server) projEnv(s domain.Server) string {
	if p.RuntimeDir == nil {
		return ""
	}
	projDir := filepath.Join(p.RuntimeDir(s.Runtime), "usr", "share", "proj")
	if info, err := os.Stat(projDir); err == nil && info.IsDir() {
		return projDir
	}
	return ""
}

func (p *Server) extCacheFile(s domain.Server) string {
	return filepath.Join(p.dir(s), "extensions.txt")
}

// installedExtensionsSQL lists the extension names of the current database.
const installedExtensionsSQL = "SELECT extname FROM pg_catalog.pg_extension WHERE extname <> 'plpgsql' ORDER BY extname"

func (p *Server) queryInstalledSQLNames(ctx context.Context, s domain.Server) ([]string, error) {
	dbs, err := p.databases(ctx, s)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, db := range dbs {
		raw, err := p.psqlQuery(ctx, s, db, installedExtensionsSQL)
		if err != nil {
			return nil, err
		}
		if raw == "" {
			continue
		}
		for _, line := range strings.Split(raw, "\n") {
			name := strings.TrimSpace(line)
			if name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func (p *Server) writeExtensionsCache(s domain.Server, exts []string) {
	if p.StateRoot == "" {
		return
	}
	if err := os.MkdirAll(p.dir(s), 0o750); err != nil {
		return
	}
	_ = p.chownConfig(p.dir(s))
	body := strings.Join(exts, "\n")
	if body != "" {
		body += "\n"
	}
	_ = fsutil.WriteFresh(p.extCacheFile(s), []byte(body), 0o640)
	_ = p.chownConfig(p.extCacheFile(s))
}

// RecordExtensions snapshots the SQL extension names currently installed in s
// into StateRoot/<id>/extensions.txt so stopped bases/branches still know what
// extensions they rely on.
func (p *Server) RecordExtensions(ctx context.Context, s domain.Server) {
	if p.StateRoot == "" {
		return
	}
	exts, err := p.queryInstalledSQLNames(ctx, s)
	if err != nil {
		return
	}
	p.writeExtensionsCache(s, exts)
}

var _ domain.ExtensionInspector = (*Server)(nil)

// InstancePreloads returns the active shared_preload_libraries configured for
// instance s without exposing postgresql.conf parsing above the infrastructure layer.
func (p *Server) InstancePreloads(s domain.Server) []string {
	if s.DataDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(s.DataDir, "postgresql.conf"))
	if err != nil {
		return nil
	}
	return ParseSharedPreloadLibraries(string(raw))
}

// InstanceExtensions returns the SQL extension names in use by instance s
// (live pg_extension query when running, cached extensions.txt when stopped).
// Auto-injected shared_preload_libraries entries are intentionally excluded so
// unused preload extensions remain removable while existing instances run.
func (p *Server) InstanceExtensions(ctx context.Context, s domain.Server) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	state, err := p.sysUnit(s).ActiveState(ctx)
	if err != nil {
		return nil, err
	}
	if state != "inactive" && state != "failed" {
		exts, qerr := p.queryInstalledSQLNames(ctx, s)
		if qerr != nil {
			return nil, qerr
		}
		for _, e := range exts {
			add(e)
		}
		p.writeExtensionsCache(s, exts)
	} else if raw, err := os.ReadFile(p.extCacheFile(s)); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			add(strings.TrimSpace(line))
		}
	}
	sort.Strings(out)
	return out, nil
}
