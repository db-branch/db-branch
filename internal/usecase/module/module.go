// Package module keeps every node's modules in line with the cluster: a
// module is installed (its APT package at a recorded version) on all nodes
// or on none, and a node missing a wanted module refuses the API until it
// has it (an authorization module on some nodes only would be a hole).
package module

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"sync"

	"github.com/db-branch/db-branch/internal/domain"
)

// Packages manages APT packages on this node.
type Packages interface {
	// Installed returns the installed versions of packages named prefix*.
	Installed(ctx context.Context, prefix string) (map[string]string, error)
	// Candidate is the version APT would install ("" if none is available).
	Candidate(ctx context.Context, pkg string) (string, error)
	// Search lists available packages named prefix* with their one-line descriptions.
	Search(ctx context.Context, prefix string) (map[string]string, error)
	Install(ctx context.Context, pkg, version string) error
	Remove(ctx context.Context, pkg string) error
}

// ErrUnavailable is returned when no package exists for a module.
var ErrUnavailable = errors.New("no package for this module in the configured APT repositories")

// RuntimeSync installs, inspects, and removes GitHub-synced external runtime
// modules on the local node.
type RuntimeSync interface {
	InstalledVersion(engine string) (version string, ok bool, err error)
	InstallFromArchive(ctx context.Context, m domain.ModuleSpec, archivePath string, upgrade bool) error
	Remove(ctx context.Context, engine string) error
}

// UsageChecker reports bases and branches using an engine across the cluster.
type UsageChecker interface {
	InUse(ctx context.Context, engine domain.Engine) (bases []string, branches []string, err error)
}

// ErrNotCaughtUp: this node has not caught up with the cluster's log yet, so its
// copy of the module record cannot be trusted.
var ErrNotCaughtUp = errors.New("this node has not caught up with the cluster yet")

// Service records wanted modules and applies them to this node.
type Service struct {
	Store       domain.ModuleStore
	Packages    Packages
	RuntimeSync RuntimeSync
	Artifacts   domain.ArtifactCache
	Usage       UsageChecker
	// Arch selects this node's CPU architecture (defaults to runtime.GOARCH).
	Arch string
	// Rolled returns the versions an update rollout installed, by package.
	// A node that runs one is not put back to the older recorded version
	// while the rollout is under way (or was stopped). Optional.
	Rolled func(ctx context.Context) map[string]string
	// Busy reports that an update rollout is running: Sync then leaves the
	// packages to it, so apt and dpkg are not used by both. Optional.
	Busy func(ctx context.Context) bool
	// Ready reports that this node's copy of the cluster record has caught up
	// with the log. Until then the record may be older than the cluster's
	// decision (a node that has just started), and acting on it would install
	// or remove a package, which restarts the agent before it can catch up.
	// Sync waits and Adopt writes nothing. Optional: nil means always ready.
	Ready func(ctx context.Context) bool
	// Nodes lists the cluster's nodes, for features that wait until every node
	// speaks a protocol (runtime modules). Nil: a single node.
	Nodes func(ctx context.Context) ([]domain.Node, error)
	// Listed returns the comma-separated list (or "*") of modules to show in
	// console / API availability lists. Nil or empty uses domain.DefaultListedModulesSetting.
	Listed func(ctx context.Context) string

	mu sync.Mutex
}

func (s *Service) arch() string {
	if s.Arch != "" {
		return s.Arch
	}
	return runtime.GOARCH
}

func (s *Service) requireProtocol(ctx context.Context, need int, reason string) error {
	if s.Nodes == nil {
		return nil
	}
	nodes, err := s.Nodes(ctx)
	if err != nil {
		return err
	}
	if have := domain.ClusterProtocol(nodes, need); have < need {
		return fmt.Errorf("%w: %s (cluster protocol %d, need %d; upgrade all nodes first)", domain.ErrClusterUpgrading, reason, have, need)
	}
	return nil
}

const prefix = "db-branch-"

// Install records name as wanted at version (default: what APT offers now);
// every node then installs exactly that version.
func (s *Service) Install(ctx context.Context, name, version string) (domain.ModuleSpec, error) {
	if err := domain.ValidModuleName(name); err != nil {
		return domain.ModuleSpec{}, err
	}
	if err := domain.CheckModuleOffered(name); err != nil {
		return domain.ModuleSpec{}, err
	}
	if version == "" {
		v, err := s.Packages.Candidate(ctx, domain.ModulePackage(name))
		if err != nil {
			return domain.ModuleSpec{}, err
		}
		if v == "" {
			return domain.ModuleSpec{}, fmt.Errorf("%w: %s", ErrUnavailable, domain.ModulePackage(name))
		}
		version = v
	}
	m := domain.ModuleSpec{Name: name, Version: version, Wanted: true}
	return m, s.Store.PutModule(ctx, m)
}

// InstallRuntime records the runtime module of engine as wanted at version
// (default: what APT offers now). source is domain.SourceAPT (default: every
// node installs the package) or domain.SourceLocal (the operator puts it on
// each node; a version is then required). It waits until every node knows
// runtime modules (domain.ProtocolRuntimeModules): an older node would refuse
// the API for a module it can never load.
func (s *Service) InstallRuntime(ctx context.Context, engine, version, source string) (domain.ModuleSpec, error) {
	if err := domain.ValidRuntimeModuleEngine(engine); err != nil {
		return domain.ModuleSpec{}, err
	}
	switch source {
	case "":
		source = domain.SourceAPT
	case domain.SourceAPT, domain.SourceLocal:
	default:
		return domain.ModuleSpec{}, fmt.Errorf("%w: unknown source %q (apt or local)", domain.ErrInvalidModule, source)
	}
	if err := s.requireProtocol(ctx, domain.ProtocolRuntimeModules, "runtime modules require every cluster node to support protocol 21"); err != nil {
		return domain.ModuleSpec{}, err
	}
	m := domain.ModuleSpec{Name: domain.RuntimeModuleName(engine), Wanted: true, Kind: domain.ModuleKindRuntime, Source: source}
	switch {
	case version != "":
		m.Version = version
	case source == domain.SourceLocal:
		return domain.ModuleSpec{}, fmt.Errorf("%w: a local runtime module needs its version", domain.ErrInvalidModule)
	default:
		v, err := s.Packages.Candidate(ctx, m.Package())
		if err != nil {
			return domain.ModuleSpec{}, err
		}
		if v == "" {
			return domain.ModuleSpec{}, fmt.Errorf("%w: %s", ErrUnavailable, m.Package())
		}
		m.Version = v
	}
	return m, s.Store.PutModule(ctx, m)
}

func validateRuntimeGitHubSpec(m domain.ModuleSpec) error {
	if !strings.HasPrefix(m.Name, "rt-") || m.Name != domain.RuntimeModuleName(m.Engine()) {
		return fmt.Errorf("%w: runtime module name %q must start with rt-", domain.ErrInvalidModule, m.Name)
	}
	if err := domain.ValidRuntimeModuleEngine(m.Engine()); err != nil {
		return err
	}
	if m.Repo == "" || m.Version == "" || m.Tag == "" || len(m.Assets) == 0 {
		return fmt.Errorf("%w: missing repository, version, tag, or assets", domain.ErrInvalidModule)
	}
	if m.KeyID == "" || strings.ContainsAny(m.KeyID, "/\\ \t\r\n") || m.KeyID == "." || m.KeyID == ".." {
		return fmt.Errorf("%w: invalid signing key_id %q", domain.ErrInvalidModule, m.KeyID)
	}
	wantFP, err := domain.ParseFingerprint(m.KeyFingerprint)
	if err != nil {
		return fmt.Errorf("%w: invalid key fingerprint: %v", domain.ErrKeyMismatch, err)
	}
	rawPub, err := base64.StdEncoding.DecodeString(m.PublicKey)
	if err != nil || len(rawPub) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: invalid cluster signing public key", domain.ErrInvalidModule)
	}
	gotFP, err := domain.NewFingerprint(rawPub)
	if err != nil || !gotFP.Equal(wantFP) {
		return fmt.Errorf("%w: public key fingerprint %s does not match %s", domain.ErrKeyMismatch, gotFP, wantFP)
	}
	for arch, asset := range m.Assets {
		if arch == "" || asset.Name == "" || strings.ContainsAny(asset.Name, "/\\") {
			return fmt.Errorf("%w: invalid asset entry for %q", domain.ErrInvalidModule, arch)
		}
		u, err := url.Parse(asset.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("%w: asset URL for %q must be https", domain.ErrInvalidModule, arch)
		}
		if !domain.IsHexSHA256(asset.SHA256) {
			return fmt.Errorf("%w: asset sha256 for %q must be 64 lowercase hex digits", domain.ErrInvalidModule, arch)
		}
		if asset.Size <= 0 {
			return fmt.Errorf("%w: asset size for %q must be positive", domain.ErrInvalidModule, arch)
		}
	}
	return nil
}

// InstallRuntimeGitHub records a signed GitHub-released runtime module for
// cluster-wide synchronization. Refuses while older nodes (0.4.5 or earlier)
// are still present in the cluster.
func (s *Service) InstallRuntimeGitHub(ctx context.Context, m domain.ModuleSpec, upgrade bool) (domain.ModuleSpec, error) {
	if m.Kind == "" {
		m.Kind = domain.ModuleKindRuntime
	}
	if err := validateRuntimeGitHubSpec(m); err != nil {
		return domain.ModuleSpec{}, err
	}
	if err := s.requireProtocol(ctx, domain.ProtocolRuntimeModuleCluster,
		fmt.Sprintf("cannot install or upgrade external runtime module %q cluster-wide while nodes on an older version (0.4.5 or earlier) are present", m.Engine())); err != nil {
		return domain.ModuleSpec{}, err
	}
	list, err := s.Store.ListModules(ctx)
	if err != nil {
		return domain.ModuleSpec{}, err
	}
	var existing *domain.ModuleSpec
	for i := range list {
		if list[i].Name == m.Name {
			existing = &list[i]
			break
		}
	}
	if existing != nil && !existing.IsClusterSyncedRuntime() {
		return domain.ModuleSpec{}, fmt.Errorf("%w: runtime module %q uses source %q; remove and forget it before switching to GitHub", domain.ErrConflict, m.Engine(), existing.Source)
	}
	if existing != nil && existing.IsClusterSyncedRuntime() {
		if existing.Repo != "" && !strings.EqualFold(existing.Repo, m.Repo) {
			return domain.ModuleSpec{}, fmt.Errorf("%w: installed module %q came from %s, refusing change to %s", domain.ErrConflict, m.Engine(), existing.Repo, m.Repo)
		}
		if existing.KeyID != "" && existing.KeyID != m.KeyID {
			return domain.ModuleSpec{}, fmt.Errorf("%w: installed module %q is pinned to signing key %q, refusing %q", domain.ErrKeyMismatch, m.Engine(), existing.KeyID, m.KeyID)
		}
		if existing.KeyFingerprint != "" && existing.KeyFingerprint != m.KeyFingerprint {
			return domain.ModuleSpec{}, fmt.Errorf("%w: installed module %q is pinned to key fingerprint %s, refusing %s", domain.ErrKeyMismatch, m.Engine(), existing.KeyFingerprint, m.KeyFingerprint)
		}
	}
	if existing != nil && existing.Wanted {
		if !upgrade {
			return domain.ModuleSpec{}, fmt.Errorf("%w: runtime module %q (%s) is already installed; pass --upgrade to update", domain.ErrAlreadyInstalled, m.Engine(), existing.Version)
		}
		if err := domain.CheckModuleUpgrade(existing.Version, m.Version); err != nil {
			return domain.ModuleSpec{}, err
		}
	} else if upgrade {
		return domain.ModuleSpec{}, fmt.Errorf("%w: runtime module %q is not installed in the cluster", domain.ErrNotFound, m.Engine())
	}
	m.Kind = domain.ModuleKindRuntime
	m.Source = domain.SourceGitHub
	m.Wanted = true
	return m, s.Store.PutModule(ctx, m)
}

// Remove records that no node should have name.
func (s *Service) Remove(ctx context.Context, name string) error {
	list, err := s.Store.ListModules(ctx)
	if err != nil {
		return err
	}
	for _, m := range list {
		if m.Name == name && m.Wanted {
			if m.IsClusterSyncedRuntime() {
				if err := s.requireProtocol(ctx, domain.ProtocolRuntimeModuleCluster,
					fmt.Sprintf("cannot remove external runtime module %q cluster-wide while nodes on an older version (0.4.5 or earlier) are present", m.Engine())); err != nil {
					return err
				}
			}
			if m.IsRuntime() && s.Usage != nil {
				bases, branches, err := s.Usage.InUse(ctx, domain.Engine(m.Engine()))
				if err != nil {
					return err
				}
				if len(bases) > 0 || len(branches) > 0 {
					return formatInUseError(m.Engine(), bases, branches)
				}
			}
			m.Wanted = false
			return s.Store.PutModule(ctx, m)
		}
	}
	return fmt.Errorf("module %s: %w", name, domain.ErrNotFound)
}

func formatInUseError(engine string, bases, branches []string) error {
	var parts []string
	if len(bases) > 0 {
		parts = append(parts, fmt.Sprintf("%d base(s) (%s)", len(bases), strings.Join(bases, ", ")))
	}
	if len(branches) > 0 {
		parts = append(parts, fmt.Sprintf("%d branch(es) (%s)", len(branches), strings.Join(branches, ", ")))
	}
	return fmt.Errorf("%w: cannot remove runtime module %q: engine is in use by %s; delete them first",
		domain.ErrInUse, engine, strings.Join(parts, " and "))
}

// Forget deletes the cluster's record of a removed module (Wanted == false)
// so it no longer appears in lists or the console. It refuses while the
// module is still wanted (remove it first), when no record exists, when the
// cluster has not yet reached domain.ProtocolModuleForget, or when the package
// (db-branch-<name>) is still installed on this node.
//
// Only this node's installed packages can be inspected; if the package remains
// installed on another node, that node will adopt it again as a manually
// installed module.
func (s *Service) Forget(ctx context.Context, name string) error {
	var nodes []domain.Node
	if s.Nodes != nil {
		var err error
		nodes, err = s.Nodes(ctx)
		if err != nil {
			return err
		}
		if have := domain.ClusterProtocol(nodes, domain.ProtocolModuleForget); have < domain.ProtocolModuleForget {
			return fmt.Errorf("%w: the cluster is upgrading (protocol %d, need %d)", domain.ErrClusterUpgrading, have, domain.ProtocolModuleForget)
		}
	}
	list, err := s.Store.ListModules(ctx)
	if err != nil {
		return err
	}
	var (
		found bool
		spec  domain.ModuleSpec
	)
	for _, m := range list {
		if m.Name == name {
			found = true
			spec = m
			break
		}
	}
	if !found {
		return fmt.Errorf("module %s: %w", name, domain.ErrNotFound)
	}
	if spec.Wanted {
		return fmt.Errorf("%w: module %s is still enabled; remove it first", domain.ErrConflict, name)
	}
	if spec.IsRuntime() && spec.Source == domain.SourceGitHub {
		if s.RuntimeSync != nil {
			_, ok, err := s.RuntimeSync.InstalledVersion(spec.Engine())
			if err != nil {
				return err
			}
			if ok {
				return fmt.Errorf("%w: runtime module %s is still installed on this node; wait for removal to finish before forgetting", domain.ErrConflict, spec.Engine())
			}
		}
		for _, n := range nodes {
			if v := n.RuntimeModuleVersion(domain.Engine(spec.Engine())); v != "" {
				return fmt.Errorf("%w: runtime module %s (%s) is still loaded on node %s; wait for removal to finish before forgetting", domain.ErrConflict, spec.Engine(), v, n.Name)
			}
		}
		return s.Store.DeleteModule(ctx, name)
	}
	installed, err := s.Packages.Installed(ctx, prefix)
	if err != nil {
		return err
	}
	if _, ok := installed[spec.Package()]; ok {
		return fmt.Errorf("%w: package %s is still installed on this node; wait for removal to finish before forgetting (note: if the package remains on another node, that node will adopt it again as manually installed)", domain.ErrConflict, spec.Package())
	}
	return s.Store.DeleteModule(ctx, name)
}

// Available lists every module the configured APT repositories offer (by
// name, with a short description), e.g. for license verification.
func (s *Service) Available(ctx context.Context) (map[string]string, error) {
	pkgs, err := s.Packages.Search(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for pkg, desc := range pkgs {
		if name := pkg[len(prefix):]; domain.ValidModuleName(name) == nil {
			out[name] = desc
		}
	}
	return out, nil
}

// ListedAvailable lists the modules from Available that match the cluster's
// modules.listed setting (by default audit, auth, history, proxysql).
func (s *Service) ListedAvailable(ctx context.Context) (map[string]string, error) {
	avail, err := s.Available(ctx)
	if err != nil {
		return nil, err
	}
	listed := ""
	if s.Listed != nil {
		listed = s.Listed(ctx)
	}
	return domain.FilterListedModules(avail, listed), nil
}

// List returns the recorded modules (removed ones included).
func (s *Service) List(ctx context.Context) ([]domain.ModuleSpec, error) {
	return s.Store.ListModules(ctx)
}

// Adopt records module packages installed on this node by hand (before the
// cluster managed modules) as wanted, unless the cluster already decided.
func (s *Service) Adopt(ctx context.Context) error {
	if s.Ready != nil && !s.Ready(ctx) {
		return ErrNotCaughtUp
	}
	installed, err := s.Packages.Installed(ctx, prefix)
	if err != nil {
		return err
	}
	list, err := s.Store.ListModules(ctx)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, m := range list {
		known[m.Name] = true
	}
	var errs []error
	for pkg, version := range installed {
		name := pkg[len(prefix):]
		if known[name] || domain.ValidModuleName(name) != nil || domain.IsDiscontinuedModule(name) {
			continue // a discontinued package installed by hand is not made the cluster's
		}
		errs = append(errs, s.Store.PutModule(ctx, domain.ModuleSpec{Name: name, Version: version, Wanted: true}))
	}
	return errors.Join(errs...)
}

// AheadModule describes a wanted APT module whose installed package is newer
// than the cluster's recorded version. Sync never downgrades it.
type AheadModule struct {
	Name      string
	Package   string
	Installed string
	Recorded  string
}

// FailedModule describes a module whose APT operation failed during Sync.
type FailedModule struct {
	Name    string
	Package string
	Op      string // "install" or "remove"
	Err     error
}

// SyncResult summarizes what a Sync pass changed, skipped as newer, or failed.
type SyncResult struct {
	Changed        bool
	RuntimeChanged bool
	Skipped        bool
	Ahead          []AheadModule
	Failed         []FailedModule
}

// Sync installs, upgrades and removes module packages on this node to match
// the record, and reports whether it changed anything. Installing a package
// restarts the agent (the package's postinst), which then loads the module.
func (s *Service) Sync(ctx context.Context) (bool, error) {
	res, err := s.SyncReport(ctx)
	return res.Changed, err
}

// SyncReport performs Sync and returns structured details about modules whose
// installed version is ahead of the cluster record or whose package operation failed.
func (s *Service) SyncReport(ctx context.Context) (SyncResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Busy != nil && s.Busy(ctx) {
		return SyncResult{Skipped: true}, nil
	}
	if s.Ready != nil && !s.Ready(ctx) {
		return SyncResult{Skipped: true}, nil
	}
	list, err := s.Store.ListModules(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	installed, err := s.Packages.Installed(ctx, prefix)
	if err != nil {
		return SyncResult{}, err
	}
	var rolled map[string]string
	if s.Rolled != nil {
		rolled = s.Rolled(ctx)
	}
	var res SyncResult
	var errs []error
	for _, m := range list {
		if m.Source == domain.SourceLocal {
			continue // the operator installs these; cluster sync has nothing to do with them
		}
		if m.IsRuntime() && m.Source == domain.SourceGitHub {
			s.syncRuntimeGitHub(ctx, m, &res, &errs)
			continue
		}
		pkg := m.Package()
		have, ok := installed[pkg]
		if !m.Wanted {
			if ok {
				if err := s.Packages.Remove(ctx, pkg); err != nil {
					res.Failed = append(res.Failed, FailedModule{Name: m.Name, Package: pkg, Op: "remove", Err: err})
					errs = append(errs, err)
				} else {
					res.Changed = true
				}
			}
			continue
		}
		if domain.IsDiscontinuedModule(m.Name) && !m.IsRuntime() {
			// The package is no longer in the index: installing it would fail on
			// every pass. A node that has it keeps it; one that does not, stays without.
			continue
		}
		if ok && have != "" {
			if have == rolled[pkg] {
				// Installed by an update rollout; the record follows when it ends.
				continue
			}
			cmp := domain.CompareVersions(have, m.Version)
			if cmp == 0 {
				continue
			}
			if cmp > 0 {
				// Never downgrade an installed module that is newer than the cluster record.
				res.Ahead = append(res.Ahead, AheadModule{
					Name:      m.Name,
					Package:   pkg,
					Installed: have,
					Recorded:  m.Version,
				})
				continue
			}
		}
		if err := s.Packages.Install(ctx, pkg, m.Version); err != nil {
			res.Failed = append(res.Failed, FailedModule{Name: m.Name, Package: pkg, Op: "install", Err: err})
			errs = append(errs, err)
		} else {
			res.Changed = true
		}
	}
	return res, errors.Join(errs...)
}

func (s *Service) syncRuntimeGitHub(ctx context.Context, m domain.ModuleSpec, res *SyncResult, errs *[]error) {
	failSync := func(op string, err error) {
		res.Failed = append(res.Failed, FailedModule{Name: m.Name, Package: m.Package(), Op: op, Err: err})
		*errs = append(*errs, err)
	}
	if s.RuntimeSync == nil {
		failSync("sync", errors.New("runtime module sync is not configured"))
		return
	}
	engine := m.Engine()
	curVer, installed, getErr := s.RuntimeSync.InstalledVersion(engine)
	if !m.Wanted {
		if installed || getErr != nil {
			if err := s.RuntimeSync.Remove(ctx, engine); err != nil {
				failSync("remove", err)
				return
			}
			res.Changed, res.RuntimeChanged = true, true
		}
		return
	}
	if installed && getErr == nil {
		switch cmp := domain.CompareVersions(curVer, m.Version); {
		case cmp == 0:
			return
		case cmp > 0:
			res.Ahead = append(res.Ahead, AheadModule{
				Name: m.Name, Package: m.Package(), Installed: curVer, Recorded: m.Version,
			})
			return
		}
	}
	arch := s.arch()
	art, ok := domain.RuntimeModuleArtifact(m, arch)
	if !ok {
		failSync("install", fmt.Errorf("%w: no release asset for %s", domain.ErrUnsupportedArch, arch))
		return
	}
	if s.Artifacts == nil {
		failSync("install", errors.New("artifact cache is not configured"))
		return
	}
	archivePath, err := s.Artifacts.Get(ctx, art)
	if err != nil {
		failSync("install", err)
		return
	}
	if err := s.RuntimeSync.InstallFromArchive(ctx, m, archivePath, installed || getErr != nil); err != nil {
		failSync("install", err)
		return
	}
	res.Changed, res.RuntimeChanged = true, true
}
