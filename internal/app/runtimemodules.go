package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/artifact"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/infrastructure/modcatalog"
	"github.com/db-branch/db-branch/internal/infrastructure/rtserver"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimegrpc"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimemodule"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimestore"
	"github.com/db-branch/db-branch/internal/usecase/rtmodule"
)

// attachRuntimeModules verifies the runtime modules installed on this node
// (owner, permissions, digests, signature), starts each one that passes as its
// own OS user, accepts it only if its Describe() equals its signed manifest,
// and makes it an engine of this node: registered, with its provider and its
// DBServer. It returns engine -> version for loaded modules, load problems keyed
// by "rt-<engine>", warnings (shown by GET /v1/capabilities), offer, and stop.
//
// A module that fails is logged and not counted as loaded: with the cluster
// recording it as wanted, this node then refuses the API until it is fixed.
func attachRuntimeModules(a *App, cfg config.Config, log *slog.Logger) (loaded map[string]string, loadProblems map[string]string, warnings []string, offer, stop func()) {
	loaded = map[string]string{}
	loadProblems = map[string]string{}
	var stops []func()
	stop = func() {
		for _, s := range stops {
			s()
		}
	}
	catalogs := map[domain.Engine]modcatalog.Source{}
	offer = func() { offerModuleRuntimes(a, catalogs) }
	loader := runtimemodule.Loader{AllowUnsigned: cfg.AllowUnsignedRuntimes}
	for _, r := range loader.LoadAll() {
		modName := domain.RuntimeModuleName(r.Engine)
		if r.Err != nil {
			log.Error("runtime module not loaded", "engine", r.Engine, "err", r.Err)
			loadProblems[modName] = r.Err.Error()
			continue
		}
		m := r.Loaded.Manifest
		cmd, err := runtimegrpc.Command(m, runtimegrpc.SystemUser)
		if err != nil {
			log.Error("runtime module not loaded", "engine", r.Engine, "err", err)
			loadProblems[modName] = err.Error()
			continue
		}
		p, stopModule, err := runtimegrpc.Start(cmd, m)
		if err != nil {
			log.Error("runtime module not loaded", "engine", r.Engine, "err", err)
			loadProblems[modName] = err.Error()
			continue
		}
		if err := attachEngine(a, cfg, m, p, log); err != nil {
			stopModule()
			log.Error("runtime module not loaded", "engine", r.Engine, "err", err)
			loadProblems[modName] = err.Error()
			continue
		}
		stops = append(stops, stopModule)
		catalogs[domain.Engine(m.Engine)] = p
		if r.Loaded.Warning != "" {
			log.Warn(r.Loaded.Warning, "engine", r.Engine)
			warnings = append(warnings, r.Loaded.Warning)
		}
		loaded[r.Engine] = m.ModuleVersion
	}
	return loaded, loadProblems, warnings, offer, stop
}

func runtimeModuleEntries(loaded map[string]string) []string {
	if len(loaded) == 0 {
		return nil
	}
	engines := make([]string, 0, len(loaded))
	for e := range loaded {
		engines = append(engines, e)
	}
	sort.Strings(engines)
	out := make([]string, 0, len(engines))
	for _, e := range engines {
		entry := domain.RuntimeModuleName(e)
		if v := loaded[e]; v != "" {
			entry += " " + v
		}
		out = append(out, entry)
	}
	return out
}

// clusterRuntimeModuleSync adapts *rtmodule.Service to module.RuntimeSync so
// cluster sync installs, upgrades, and removes external runtime modules without
// restarting mid-batch (moduleSyncer triggers the async restart afterwards).
type clusterRuntimeModuleSync struct {
	svc *rtmodule.Service
}

func newClusterRuntimeModuleSync(cfg config.Config, usage rtmodule.UsageChecker) clusterRuntimeModuleSync {
	return clusterRuntimeModuleSync{
		svc: newRuntimeModuleService(runtimeModuleWiring{
			allowUnsigned: cfg.AllowUnsignedRuntimes,
			usage:         usage,
		}),
	}
}

func (c clusterRuntimeModuleSync) InstalledVersion(engine string) (string, bool, error) {
	for _, info := range c.svc.List() {
		if info.Engine == engine {
			return info.Version, true, info.Err
		}
	}
	return "", false, nil
}

func (c clusterRuntimeModuleSync) InstallFromArchive(ctx context.Context, spec domain.ModuleSpec, archivePath string, upgrade bool) error {
	return c.svc.InstallFromArchive(ctx, spec, archivePath, upgrade)
}

func (c clusterRuntimeModuleSync) Remove(ctx context.Context, engine string) error {
	_, err := c.svc.Remove(ctx, engine, true)
	return err
}

type usageStore interface {
	ListBases(ctx context.Context) ([]domain.Base, error)
	ListBranches(ctx context.Context) ([]domain.Branch, error)
}

// storeUsageChecker queries the cluster/file store directly inside the agent
// to see if any base or branch references an external engine.
type storeUsageChecker struct {
	store usageStore
}

func (u storeUsageChecker) InUse(ctx context.Context, engine domain.Engine) ([]string, []string, error) {
	bases, err := u.store.ListBases(ctx)
	if err != nil {
		return nil, nil, err
	}
	branches, err := u.store.ListBranches(ctx)
	if err != nil {
		return nil, nil, err
	}
	var baseNames, branchNames []string
	for _, b := range bases {
		if b.Runtime.Engine == engine {
			baseNames = append(baseNames, b.Name.String())
		}
	}
	for _, b := range branches {
		if b.Runtime.Engine == engine {
			branchNames = append(branchNames, b.Name.String())
		}
	}
	return baseNames, branchNames, nil
}

// openClusterModuleArtifact resolves a wanted GitHub-synced runtime module asset
// from the store, caches its SHA-256-verified archive under cacheDir, and opens
// it for streaming to another cluster node.
func openClusterModuleArtifact(ctx context.Context, store domain.ModuleStore, cacheDir string, client *http.Client, name, version, arch string) (io.ReadCloser, error) {
	specs, err := store.ListModules(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range specs {
		if m.Name != name || m.Version != version || !m.IsClusterSyncedRuntime() || !m.Wanted {
			continue
		}
		art, ok := domain.RuntimeModuleArtifact(m, arch)
		if !ok {
			return nil, fmt.Errorf("%w: no release asset %s/%s for %s", domain.ErrNotFound, name, version, arch)
		}
		cache := artifact.Cache{Dir: cacheDir, Client: client}
		path, err := cache.Get(ctx, art)
		if err != nil {
			return nil, err
		}
		return os.Open(path)
	}
	return nil, fmt.Errorf("%w: module artifact %s %s (%s)", domain.ErrNotFound, name, version, arch)
}

// attachEngine registers the engine m declares and gives it a provider and a
// DBServer. Without a storage (a node not initialised) there is nothing to
// run on: the engine is then only declared.
func attachEngine(a *App, cfg config.Config, m domain.RuntimeManifest, p *runtimegrpc.Provider, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	spec := m.Spec()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if described, err := p.Describe(ctx); err == nil {
		spec.VersionPattern = described.VersionPattern // the pattern is not in the manifest
	}
	if spec.Capabilities.Upgrade {
		spec.CheckUpgradePath = func(from, to domain.RuntimeRef) error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return p.CheckUpgradePath(ctx, from.Version, to.Version)
		}
	}
	primaryPort := primaryProtocolName(spec.Protocols)
	spec.FormatDSN = func(host string, port int, user, password string) string {
		ports := map[string]int{}
		if primaryPort != "" {
			ports[primaryPort] = port
		}
		inst := domain.InstanceSpec{
			Runtime: domain.RuntimeRef{Engine: spec.Engine},
			Ports:   ports,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dsn, err := p.FormatDSN(ctx, inst, host, user, password)
		if err != nil {
			log.Warn("runtime FormatDSN failed; falling back to default DSN", "engine", spec.Engine, "err", err)
		} else if dsn != "" {
			return dsn
		}
		return (domain.EngineSpec{Engine: spec.Engine}).DSN(host, port, user, password)
	}
	if err := domain.DefaultRuntimes.Register(spec); err != nil {
		return err
	}
	if st, ok := a.Runtimes.Store.(runtimestore.Store); ok && st.RefFixups != nil {
		// The module checks an unpacked runtime before it counts as installed.
		st.RefFixups[domain.Engine(m.Engine)] = func(ctx context.Context, ref domain.RuntimeRef, dir string) error {
			return p.PrepareRuntime(ctx, ref.Version, dir)
		}
	}
	svc, err := a.Branches()
	if err != nil {
		return nil
	}
	user := m.RunAsUser
	if user == "" {
		user = domain.RuntimeUserPrefix + m.Engine
	}
	engine := domain.Engine(m.Engine)
	svc.Servers[engine] = rtserver.NewSystem(spec, p, user, cfg.DataDir, cfg.Bind)
	a.providers[engine] = p
	return nil
}

func primaryProtocolName(protocols []domain.ProtocolPort) string {
	for _, proto := range protocols {
		if proto.Primary {
			return proto.Name
		}
	}
	if len(protocols) > 0 {
		return protocols[0].Name
	}
	return ""
}

// offerModuleRuntimes makes the builds the modules list installable: their
// catalogs join the core's, and their downloads go through a client that
// connects to public addresses only.
func offerModuleRuntimes(a *App, catalogs map[domain.Engine]modcatalog.Source) {
	if len(catalogs) == 0 {
		return
	}
	a.Runtimes.Catalog = &modcatalog.Catalog{
		Base: a.Runtimes.Catalog, Modules: catalogs, Resolve: artifact.SystemResolver, TTL: 10 * time.Minute, Now: time.Now,
	}
	if core, ok := a.Runtimes.Cache.(artifact.Cache); ok {
		external := core
		external.Client = artifact.NewPublicOnlyClient()
		a.Runtimes.Cache = modcatalog.Cache{
			Core: core, External: external,
			Engines: func(e domain.Engine) bool { _, ok := catalogs[e]; return ok },
		}
	}
}
