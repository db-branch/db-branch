package domain

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ModuleAssetSpec is one architecture-specific archive of a GitHub-synced
// runtime module, pinned by SHA-256 and byte size.
type ModuleAssetSpec struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// ModuleSpec is a module the cluster should have: the package
// db-branch-<name> at Version on every node (Wanted), or on none (removed).
type ModuleSpec struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Wanted  bool   `json:"wanted"`
	// Kind is "" for a plugin of the agent (/usr/lib/db-branch/modules) or
	// ModuleKindRuntime for a database engine (/usr/lib/db-branch/runtimes),
	// named "rt-<engine>". Source is "" or SourceAPT for a package every node
	// installs, SourceLocal for one the operator puts on each node, or
	// SourceGitHub for a signed release archive synced across every node.
	Kind   string `json:"kind,omitempty"`
	Source string `json:"source,omitempty"`

	// Cluster-synced GitHub runtime module fields (Kind == ModuleKindRuntime, Source == SourceGitHub).
	Repo           string                     `json:"repo,omitempty"`
	Tag            string                     `json:"tag,omitempty"`
	KeyID          string                     `json:"key_id,omitempty"`
	KeyFingerprint string                     `json:"key_fingerprint,omitempty"`
	PublicKey      string                     `json:"public_key,omitempty"`
	Assets         map[string]ModuleAssetSpec `json:"assets,omitempty"`
}

const (
	// ModuleKindRuntime marks a runtime module (an external database engine).
	ModuleKindRuntime = "runtime"
	// SourceAPT: the package comes from the APT repositories and the cluster installs it everywhere.
	SourceAPT = "apt"
	// SourceLocal: the operator installs the module on each node; the cluster only checks it is there.
	SourceLocal = "local"
	// SourceGitHub: signed release archive downloaded by the leader and synced across every node.
	SourceGitHub = "github"
	// ProtocolRuntimeModules is the cluster protocol from which runtime modules
	// may be recorded. They travel inside put_module (no new command), but a
	// node that does not know them would wait for a "plugin" that never comes
	// and refuse the API. 19 and 20 are reserved for branch fork and merge.
	ProtocolRuntimeModules = 21
	// ProtocolModuleForget is the cluster protocol from which removed module
	// records may be deleted (delete_module). Older nodes do not know the
	// command, so it waits until every node speaks 22.
	ProtocolModuleForget = 22
	// ProtocolRuntimeModuleCluster is the cluster protocol from which external
	// runtime modules are synchronized cluster-wide (including SourceGitHub,
	// Node.RuntimeModules, and mixed-cluster gating). It builds on ProtocolRuntimeExtensions (34).
	ProtocolRuntimeModuleCluster = 35
	runtimeModulePrefix          = "rt-"
	// maxRuntimeEngine keeps "db-branch-rt-<engine>" a valid login name (32 characters).
	maxRuntimeEngine = 19

	// ModulesListedSetting is the core setting key controlling which APT
	// modules appear in the console and GET /v1/modules available list.
	ModulesListedSetting = "modules.listed"
	// DefaultListedModulesSetting is the default value of ModulesListedSetting.
	DefaultListedModulesSetting = "audit,auth,history,proxysql"
)

var (
	defaultListedModules = strings.Split(DefaultListedModulesSetting, ",")
	defaultListedSet     = func() map[string]bool {
		m := make(map[string]bool, len(defaultListedModules))
		for _, name := range defaultListedModules {
			m[name] = true
		}
		return m
	}()
)

// DefaultListedModules returns the module names listed by default in the
// console and module availability list.
func DefaultListedModules() []string {
	return slices.Clone(defaultListedModules)
}

// IsBetaModule reports whether name is outside the default listed modules.
func IsBetaModule(name string) bool {
	return !defaultListedSet[name]
}

func parseListedModules(raw string) (all bool, names map[string]bool, err error) {
	if strings.TrimSpace(raw) == "" {
		return false, nil, errors.New("must be '*' or a comma-separated list of module names")
	}
	names = map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			return false, nil, errors.New("must not contain empty module names")
		}
		if tok == "*" {
			all = true
			continue
		}
		if ValidModuleName(tok) != nil {
			return false, nil, fmt.Errorf("invalid module name %q", tok)
		}
		names[tok] = true
	}
	return all, names, nil
}

// ValidateListedModules validates the modules.listed setting value: "*" or a
// comma-separated list of valid module names.
func ValidateListedModules(raw string) error {
	_, _, err := parseListedModules(raw)
	return err
}

// FilterListedModules returns a copy of available restricted to the modules
// permitted by listed (falling back to DefaultListedModulesSetting when listed
// is empty).
func FilterListedModules(available map[string]string, listed string) map[string]string {
	if strings.TrimSpace(listed) == "" {
		listed = DefaultListedModulesSetting
	}
	out := make(map[string]string)
	all, names, err := parseListedModules(listed)
	if err != nil {
		return out
	}
	for name, desc := range available {
		if IsDiscontinuedModule(name) {
			continue
		}
		if all || names[name] {
			out[name] = desc
		}
	}
	return out
}

// IsRuntime reports whether the module is a database engine.
func (m ModuleSpec) IsRuntime() bool { return m.Kind == ModuleKindRuntime }

// IsClusterSyncedRuntime reports whether m is a GitHub-synced cluster runtime module.
func (m ModuleSpec) IsClusterSyncedRuntime() bool {
	return m.IsRuntime() && (m.Source == SourceGitHub || m.Repo != "" || len(m.Assets) > 0)
}

// Clone returns a copy of m with an independent Assets map.
func (m ModuleSpec) Clone() ModuleSpec {
	if m.Assets != nil {
		assets := make(map[string]ModuleAssetSpec, len(m.Assets))
		for k, v := range m.Assets {
			assets[k] = v
		}
		m.Assets = assets
	}
	return m
}

// IsBuiltinEngine reports whether e is built into the core binary.
func IsBuiltinEngine(e Engine) bool {
	return e == MySQL || e == MariaDB || e == Postgres
}

// Engine is the engine of a runtime module ("" for a plugin).
func (m ModuleSpec) Engine() string {
	if !m.IsRuntime() {
		return ""
	}
	return strings.TrimPrefix(m.Name, runtimeModulePrefix)
}

// RuntimeModuleName is the module name of an engine's runtime module.
func RuntimeModuleName(engine string) string { return runtimeModulePrefix + engine }

// ValidRuntimeModuleEngine reports whether engine can have a runtime module:
// a valid engine name that is not built into the core and fits its service user.
func ValidRuntimeModuleEngine(engine string) error {
	if !enginePattern.MatchString(engine) || len(engine) > maxRuntimeEngine || IsBuiltinEngine(Engine(engine)) {
		return ErrInvalidModule
	}
	return nil
}

// Package is the APT package that ships the module.
func (m ModuleSpec) Package() string { return ModulePackage(m.Name) }

// ModulePackage names the package of module name.
func ModulePackage(name string) string { return "db-branch-" + name }

// ErrModuleDiscontinued is returned when a module that is no longer offered
// is asked for. Modules already installed keep working; only a new install is
// refused.
var ErrModuleDiscontinued = errors.New("module discontinued")

// DiscontinuedSince is the date the modules in discontinuedModules stopped
// being offered.
const DiscontinuedSince = "2026-12-04"

// discontinuedModules are the modules that are no longer offered. Existing
// installs keep working; no new package is published.
var discontinuedModules = map[string]bool{
	"anon": true, "greenmask": true, "greenmask-mysql": true,
	"masking": true, "diff": true, "fsx": true,
}

// IsDiscontinuedModule reports whether name is a module that is no longer offered.
func IsDiscontinuedModule(name string) bool { return discontinuedModules[name] }

// DiscontinuedModules returns the names of the discontinued modules, sorted.
func DiscontinuedModules() []string {
	out := make([]string, 0, len(discontinuedModules))
	for n := range discontinuedModules {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// CheckModuleOffered returns ErrModuleDiscontinued, with the reason, for a
// module that is no longer offered.
func CheckModuleOffered(name string) error {
	if !IsDiscontinuedModule(name) {
		return nil
	}
	return fmt.Errorf("%w: the %s module was discontinued on %s and is no longer offered; installs that already exist keep working, and `db-branch module remove %s` removes it", ErrModuleDiscontinued, name, DiscontinuedSince, name)
}

// ErrInvalidModule is returned for a module name no package could have.
var ErrInvalidModule = errors.New("invalid module name")

var moduleName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// ValidModuleName reports whether name can be a module (lowercase, digits, hyphens).
func ValidModuleName(name string) error {
	if !moduleName.MatchString(name) || strings.HasPrefix(name, runtimeModulePrefix) { // rt- is for runtime modules

		return ErrInvalidModule
	}
	return nil
}

// ModuleStore records which modules the cluster should have.
type ModuleStore interface {
	ListModules(ctx context.Context) ([]ModuleSpec, error)
	PutModule(ctx context.Context, m ModuleSpec) error
	DeleteModule(ctx context.Context, name string) error
}

// PendingModules returns the wanted modules that loaded (module names that
// this node's agent runs) lacks.
func PendingModules(specs []ModuleSpec, loaded []string) []string {
	have := map[string]bool{}
	for _, l := range loaded {
		have[l] = true
	}
	var out []string
	for _, m := range specs {
		if m.Wanted && !m.IsRuntime() && !have[m.Name] {
			out = append(out, m.Name)
		}
	}
	return out
}

// PendingRuntimeModules returns the engines of wanted runtime modules that
// loaded (the engines this node's agent runs) lacks, whatever their source.
func PendingRuntimeModules(specs []ModuleSpec, loaded []string) []string {
	have := map[string]bool{}
	for _, l := range loaded {
		have[l] = true
	}
	var out []string
	for _, m := range specs {
		if m.Wanted && m.IsRuntime() && !have[m.Engine()] {
			out = append(out, m.Engine())
		}
	}
	return out
}

// PendingRuntimeModulesVersioned returns the engines of wanted runtime modules
// that are either missing on this node or, for cluster-synced runtime modules,
// running an older version than recorded in specs.
func PendingRuntimeModulesVersioned(specs []ModuleSpec, loaded map[string]string) []string {
	var out []string
	for _, m := range specs {
		if !m.Wanted || !m.IsRuntime() {
			continue
		}
		ver, ok := loaded[m.Engine()]
		if !ok {
			out = append(out, m.Engine())
			continue
		}
		if m.IsClusterSyncedRuntime() && m.Version != "" && CompareVersions(ver, m.Version) < 0 {
			out = append(out, m.Engine())
		}
	}
	return out
}

// RuntimeModuleArtifact builds the pinned Artifact descriptor for m and arch.
func RuntimeModuleArtifact(m ModuleSpec, arch string) (Artifact, bool) {
	asset, ok := m.Assets[arch]
	if !ok {
		return Artifact{}, false
	}
	return Artifact{
		URL:    asset.URL,
		SHA256: asset.SHA256,
		Size:   asset.Size,
		Ref:    RuntimeRef{Engine: Engine(m.Engine()), Version: m.Version},
		Arch:   arch,
	}, true
}

// IsHexSHA256 reports whether s is a valid 64-character lowercase SHA-256 hex digest.
func IsHexSHA256(s string) bool {
	return sha256Hex.MatchString(s)
}
