package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/artifact"
	"github.com/db-branch/db-branch/internal/infrastructure/authfile"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/infrastructure/execx"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
	"github.com/db-branch/db-branch/internal/infrastructure/nodesys"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/infrastructure/sysmetrics"
	"github.com/db-branch/db-branch/internal/infrastructure/tlscert"
	"github.com/db-branch/db-branch/internal/infrastructure/zfs"
	"github.com/db-branch/db-branch/internal/infrastructure/zfsarc"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/arccap"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/backup"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/oauth"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/internal/usecase/runtime"
	"github.com/db-branch/db-branch/internal/usecase/token"
	"github.com/db-branch/db-branch/internal/usecase/usage"
	"github.com/db-branch/db-branch/pkg/ext"
	"github.com/db-branch/db-branch/pkg/ext/plugin"
	"github.com/db-branch/db-branch/web"
)

// ModulesDir is where module packages install their binaries (design.md §12).
const ModulesDir = "/usr/lib/db-branch/modules"

// AgentOptions tune RunAgent.
type AgentOptions struct {
	Version string
	Log     *slog.Logger
	// ExpireEvery is the TTL sweep interval (default 30s).
	ExpireEvery time.Duration
	// AutoPauseEvery overrides the auto-pause check interval when positive (tests).
	AutoPauseEvery time.Duration
}

func authService(cfg config.Config) *auth.Service {
	creds := authfile.Store{Path: filepath.Join(cfg.DataDir, "auth.json")}
	users := &filestore.Store{
		Path: filepath.Join(cfg.DataDir, "state.json"),
		LegacyAdminActive: func() bool {
			c, err := creds.Load()
			return err == nil && len(c.Hash) > 0
		},
	}
	return &auth.Service{
		Store: creds, Users: users, Hasher: authfile.Argon2{}, Clock: time.Now,
		// Logouts survive a restart (a cluster replaces this with its own list).
		Revocations: authfile.NewRevocations(filepath.Join(cfg.DataDir, "revoked-sessions.json")),
	}
}

// AdvertiseHost is how clients reach this node.
func AdvertiseHost(cfg config.Config) string {
	if cfg.Advertise != "" {
		return cfg.Advertise
	}
	return OutboundIP()
}

// OutboundIP is the source address of the default route (no packet is sent),
// which avoids picking bridge interfaces such as docker0. Without a default
// route it falls back to the first non-loopback IPv4 address.
func OutboundIP() string {
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil {
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).IP.String()
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && ipn.IP.To4() != nil {
			return ipn.IP.String()
		}
	}
	return "127.0.0.1"
}

// RunAgent serves the API on the UNIX socket and the console over HTTPS until
// ctx ends, recovering branches at start and expiring them periodically.
func RunAgent(ctx context.Context, cfg config.Config, opts AgentOptions) error {
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	a, err := New(cfg)
	if err != nil {
		return err
	}
	// The runtime modules come first: the cluster's state names their engines, and a
	// state that names an engine nobody registered cannot be read.
	loadedRuntimes, rtLoadProblems, runtimeWarnings, offerRuntimes, stopRuntimes := attachRuntimeModules(a, cfg, log)
	rtModuleList := runtimeModuleEntries(loadedRuntimes)
	defer stopRuntimes()
	if opts.Version != "" {
		version = opts.Version
	}
	pool := ""
	if svc, err := a.Branches(); err == nil && a.modStorage == nil {
		pool = svc.Pool // a ZFS pool: its size and use are reported
	}
	api := &lateHandler{}
	cb := wireRuntimeCallbacks(a)
	cl, err := startCluster(runCtx, cfg, pool, api, cb.send, cb.artifacts, cb.resolveArt, cb.extArtifacts, cb.resolveExt, log)
	if err != nil {
		return fmt.Errorf("cluster: %w", err)
	}
	if cl != nil {
		defer func() {
			cancelRun()
			cl.close()
		}()
		// Carry single-node state into Raft before starting module sync,
		// settings loops, HTTP APIs, or branch recovery.
		if err := bootstrapSingleNodeState(runCtx, cfg, cl, log); err != nil {
			return err
		}
	}
	bus, node, ops, srv := initAgentServer(cfg, a, opts)
	if cl != nil {
		node = wireClusterAgent(runCtx, a, cl, srv, ops, offerRuntimes, log)
	} else {
		offerRuntimes()
		srv.Runtimes = a.Runtimes
	}
	problems := initModuleProblems(rtLoadProblems, cl)
	mods := loadAgentModules(cfg, problems, log)
	for _, m := range mods {
		defer m.Close()
	}
	defer cancelRun()
	reg, loadedNames, moduleSettings := registerAgentModules(runCtx, a, cl, srv, ops, mods, problems, log)
	tokens, oauthSvc := wireBranchAndAuthServices(runCtx, a, cl, srv)
	wireRuntimeServices(runCtx, a, cfg, cl, node, srv, ops, bus, mods, moduleSettings, loadedNames, loadedRuntimes, rtModuleList, reg, problems, tokens, runtimeWarnings, log)
	backups := wireTelemetryAndStorage(runCtx, a, cfg, cl, srv, pool, node, api)

	sock, console, err := startAgentListeners(runCtx, cfg, node, srv, cl, bus, log)
	if err != nil {
		return err
	}
	errs, shutdownServers := serveAgentListeners(sock, console, srv, cfg, opts, log)
	if exitNow, err := waitClusterJoinAndPassword(ctx, runCtx, cfg, cl, cancelRun, shutdownServers, log); err != nil {
		return err
	} else if exitNow {
		return nil
	}
	recoverAndStartLoops(runCtx, cfg, a, cl, srv, ops, tokens, oauthSvc, backups, opts, log)
	return awaitAgentShutdown(ctx, errs, shutdownServers, log)
}

type clusterRuntimeCallbacks struct {
	send         func(context.Context, domain.Name, string, string, io.Writer) error
	artifacts    func(context.Context, domain.RuntimeRef, string, int) (io.ReadCloser, error)
	resolveArt   func(context.Context, domain.RuntimeRef, string) ([]domain.Artifact, error)
	extArtifacts func(context.Context, domain.RuntimeRef, string, string, int) (io.ReadCloser, error)
	resolveExt   func(context.Context, domain.RuntimeRef, string, string) ([]domain.Artifact, string, error)
}

func wireRuntimeCallbacks(a *App) clusterRuntimeCallbacks {
	a.Runtimes.InUse = func(ctx context.Context, ref domain.RuntimeRef) (bool, error) {
		svc, err := a.Branches()
		if err != nil {
			return false, err
		}
		return svc.RuntimeInUse(ctx, ref)
	}
	a.Runtimes.ExtInUse = func(ctx context.Context, ref domain.RuntimeRef, ext domain.PGExtensionSpec) (bool, error) {
		svc, err := a.Branches()
		if err != nil {
			return false, err
		}
		return svc.ExtensionInUse(ctx, ref, ext)
	}
	a.Runtimes.RunningInstances = func(ctx context.Context, ref domain.RuntimeRef, preloadLibs []string) []string {
		svc, err := a.Branches()
		if err != nil {
			return nil
		}
		return svc.RunningInstancesNeedingPreload(ctx, ref, preloadLibs)
	}
	return clusterRuntimeCallbacks{
		send: func(ctx context.Context, base domain.Name, from, to string, w io.Writer) error {
			svc, err := a.Branches()
			if err != nil {
				return err
			}
			return svc.SendBase(ctx, base, from, to, w)
		},
		artifacts: func(ctx context.Context, ref domain.RuntimeRef, arch string, part int) (io.ReadCloser, error) {
			path, err := a.Runtimes.ArtifactPath(ctx, ref, domain.PeerPlatform(arch), part)
			if err != nil {
				return nil, err
			}
			return os.Open(path)
		},
		resolveArt: func(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
			return a.Runtimes.Resolve(ctx, ref, platform)
		},
		extArtifacts: func(ctx context.Context, ref domain.RuntimeRef, extName, arch string, part int) (io.ReadCloser, error) {
			path, err := a.Runtimes.ExtensionArtifactPath(ctx, ref, extName, domain.PeerPlatform(arch), part)
			if err != nil {
				return nil, err
			}
			return os.Open(path)
		},
		resolveExt: func(ctx context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error) {
			return a.Runtimes.ResolveExtension(ctx, ref, extName, platform)
		},
	}
}

func bootstrapSingleNodeState(runCtx context.Context, cfg config.Config, cl *clusterRuntime, log *slog.Logger) error {
	if !cl.self.Bootstrap || !hasSingleNodeState(cfg) {
		return nil
	}
	if err := cl.waitLeader(runCtx); err != nil {
		return fmt.Errorf("waiting for cluster leader before state import: %w", err)
	}
	if err := cl.importSingleNodeState(runCtx, log); err != nil {
		return fmt.Errorf("importing single-node state: %w", err)
	}
	return nil
}

func initAgentServer(cfg config.Config, a *App, opts AgentOptions) (*operation.Bus, string, *operation.Manager, *httpapi.Server) {
	bus := operation.NewBus(1000)
	node := hostname()
	ops := &operation.Manager{Bus: bus, Clock: time.Now, Node: node}
	srv := &httpapi.Server{
		Branches:   func() (httpapi.Branches, error) { return a.Branches() },
		Runtimes:   a.Runtimes,
		Ops:        ops,
		Bus:        bus,
		Auth:       authService(cfg),
		Host:       AdvertiseHost(cfg),
		Node:       node,
		Version:    opts.Version,
		Console:    web.Handler(),
		LocalAddrs: httpapi.LocalInterfaceAddrs(),
		Bind:       cfg.Bind,
	}
	if proxies, err := config.ParseTrustedProxies(cfg.Console.TrustedProxies); err == nil {
		srv.TrustedProxies = proxies
	}
	srv.Tunnels = tunnel.NewManager(tunnel.Config{
		Enabled:     true,
		LocalHost:   cfg.Bind,
		Provisioner: dbTunnelProvisioner{getSvc: a.Branches},
		OnAudit:     func(ctx context.Context, ev tunnel.AuditEvent) { emitTunnelAudit(ctx, srv, srv.Log, ev) },
		Log:         srv.Log,
	})
	system := nodesys.Default(execx.Runner{}.Run)
	srv.System = system.Get
	return bus, node, ops, srv
}

func wireClusterAgent(runCtx context.Context, a *App, cl *clusterRuntime, srv *httpapi.Server, ops *operation.Manager, offerRuntimes func(), log *slog.Logger) string {
	cl.system = srv.System
	node := cl.self.Node
	a.nodeName = node
	srv.Node, ops.Node = node, node
	// Every change, wherever it was made, reaches this node's subscribers
	// through the replicated store.
	ops.Store, ops.Bus = cl.store, nil
	// Shared console users and sessions across the cluster.
	srv.Auth = &auth.Service{
		Store:       raftstore.AdminStore{Store: cl.store},
		Users:       cl.store,
		Hasher:      authfile.Argon2{},
		Clock:       time.Now,
		Protocol:    cl.store.ClusterProtocol,
		Revocations: raftstore.SessionRevocations{Store: cl.store},
	}
	cl.flushRevocations = srv.Auth.FlushRevocations
	srv.OnRuntimesChanged = cl.beatNow
	cl.runtimes = func(ctx context.Context) []string {
		refs, _ := a.Runtimes.List(ctx)
		out := make([]string, 0, len(refs))
		for _, r := range refs {
			out = append(out, r.String())
		}
		return out
	}
	cl.extensions = func(ctx context.Context) map[string][]domain.InstalledExtension {
		return collectInstalledExtensions(ctx, a.Runtimes)
	}
	if svc, err := a.Branches(); err == nil {
		svc.Store, svc.Nodes, svc.DownAfter, svc.Node = cl.store, cl.store, NodeDownAfter, node
		if a.modStorage == nil {
			svc.Streams, svc.Source = zfs.New(execx.Runner{}), cl
		}
	}
	// Only the leader downloads runtimes from upstream; the others fetch
	// from it and verify against their own pinned digests.
	if a.Upstream != nil {
		a.Upstream.ClusterArtifacts = cl.store.RuntimeArtifacts
		a.Upstream.ClusterExtensionArtifacts = cl.store.RuntimeExtensionArtifacts
		a.Upstream.IsLeader = cl.store.IsLeader
		a.Upstream.PeerResolve = cl.resolveArtifact
		a.Upstream.PeerResolveExtension = cl.resolveExtension
	}
	if cache, ok := a.Runtimes.Cache.(artifact.Cache); ok {
		cache.Fetch = cl.fetchArtifact
		a.Runtimes.Cache = cache
	}
	offerRuntimes() // the cache is final: the modules' builds join the catalog
	srv.Runtimes = a.Runtimes
	srv.Cluster = cl
	go cl.runtimeLoop(runCtx, a.Runtimes, ops, log)
	return node
}

func collectInstalledExtensions(ctx context.Context, rts runtime.Service) map[string][]domain.InstalledExtension {
	refs, _ := rts.List(ctx)
	var out map[string][]domain.InstalledExtension
	for _, r := range refs {
		if r.Engine != domain.Postgres {
			continue
		}
		exts, err := rts.ListExtensions(ctx, r)
		if err != nil || len(exts) == 0 {
			continue
		}
		if out == nil {
			out = map[string][]domain.InstalledExtension{}
		}
		out[r.String()] = exts
	}
	return out
}

func initModuleProblems(rtLoadProblems map[string]string, cl *clusterRuntime) *moduleProblems {
	problems := &moduleProblems{m: map[string]string{}}
	for name, msg := range rtLoadProblems {
		problems.set(name, msg)
	}
	if cl != nil {
		problems.onChange = cl.beatNow
	}
	return problems
}

func loadAgentModules(cfg config.Config, problems *moduleProblems, log *slog.Logger) []*plugin.Loaded {
	modulesRoot := filepath.Join(cfg.DataDir, "modules")
	mods, err := plugin.LoadWith(ModulesDir, log, plugin.Options{
		ServiceCred: moduleServiceCredential(log),
		PrepareDir: func(name string, cred *syscall.Credential) error {
			return prepareModuleDir(modulesRoot, name, cred)
		},
	})
	if err != nil {
		log.Error("loading modules", "err", err)
		recordLoadErrors(problems, err)
	}
	return mods
}

func registerAgentModules(runCtx context.Context, a *App, cl *clusterRuntime, srv *httpapi.Server, ops *operation.Manager, mods []*plugin.Loaded, problems *moduleProblems, log *slog.Logger) (*moduleRegistry, []string, map[string][]ext.Setting) {
	reg := &moduleRegistry{}
	var loaded []ext.Module
	var loadedNames []string
	moduleSettings := map[string][]ext.Setting{}
	for _, m := range mods {
		loaded = append(loaded, m.Module)
		loadedNames = append(loadedNames, m.Info.Name)
		moduleSettings[m.Info.Name] = m.Info.Settings
		if m.Module.Starter == nil {
			reg.add(m.Info.Name, m.Info.Version)
		}
		if m.Module.RequiresLicense {
			srv.PaidModules = append(srv.PaidModules, m.Info.Name)
		}
	}
	srv.Ext, srv.Log = ext.Combine(loaded), log
	srv.ActiveModules = reg.list
	srv.ModuleProblems = problems.all
	srv.ExtHandlers = map[string]ext.Handler{}
	for _, m := range mods {
		registerModuleEndpoints(srv, m)
	}
	attachStorage(runCtx, a, mods, log)
	attachMaskers(a, mods, srv.Ext, maskLauncher{ops: ops, log: log, node: srv.Node, remote: srv.StartMaskOn, published: func(n domain.Name) {
		if cl == nil {
			srv.PublishBase(runCtx, n)
		}
	}})
	return reg, loadedNames, moduleSettings
}

func registerModuleEndpoints(srv *httpapi.Server, m *plugin.Loaded) {
	if m.Module.Handler != nil {
		srv.ExtHandlers[m.Info.Name] = m.Module.Handler
	}
	if len(m.Module.PublicPaths) > 0 {
		if srv.ExtPublic == nil {
			srv.ExtPublic = map[string][]string{}
		}
		srv.ExtPublic[m.Info.Name] = m.Module.PublicPaths
	}
	for _, lm := range m.Module.LoginMethods {
		srv.LoginMethods = append(srv.LoginMethods, httpapi.LoginMethod{Module: m.Info.Name, Label: lm.Label, Path: lm.Path, StatusPath: lm.StatusPath})
	}
	for _, p := range m.Module.Pages {
		srv.ExtPages = append(srv.ExtPages, httpapi.ModulePage{Module: m.Info.Name, Path: p.Path, Title: p.Title})
	}
}

func wireBranchAndAuthServices(runCtx context.Context, a *App, cl *clusterRuntime, srv *httpapi.Server) (*token.Service, *oauth.Service) {
	svc, err := a.Branches()
	if err != nil {
		return nil, nil
	}
	svc.LifecycleCtx = runCtx
	svc.OnBranchChanged = func(n domain.Name) {
		if cl == nil {
			srv.PublishBranch(runCtx, n)
		}
	}
	svc.OnCloseBranchTunnels = func(branchName, reason string) {
		if srv.Tunnels != nil {
			srv.Tunnels.CloseBranchWithReason(branchName, reason)
		}
	}
	if cl != nil {
		srv.OnRevokeTunnels = func(ctx context.Context, target, reason string) {
			if err := cl.store.RevokePrincipalTunnels(ctx, target, reason); err != nil && srv.Log != nil {
				srv.Log.Warn("broadcasting tunnel revocation", "target", target, "reason", reason, "err", err)
			}
		}
	}
	if cl == nil {
		if fs, ok := svc.Store.(*filestore.Store); ok {
			credStore := srv.Auth.Store
			fs.LegacyAdminActive = func() bool {
				c, cerr := credStore.Load()
				return cerr == nil && len(c.Hash) > 0
			}
			srv.Auth.Users = fs
		}
	}
	wireModuleHooks(svc, srv.Ext)
	return wireTokenAndOAuthServices(svc, cl, srv)
}

func wireTokenAndOAuthServices(svc *dbbranch.Service, cl *clusterRuntime, srv *httpapi.Server) (*token.Service, *oauth.Service) {
	var tokens *token.Service
	var oauthSvc *oauth.Service
	if st, ok := svc.Store.(domain.TokenStore); ok {
		tokens = &token.Service{Store: st, Clock: time.Now}
		if cl != nil {
			tokens.Settle = 2 * time.Second // a token made on another node may not have arrived yet
		}
		srv.Tokens, srv.TokenAuth = tokens, tokens
	}
	if ost, ok := svc.Store.(domain.OAuthStore); ok {
		oauthSvc = &oauth.Service{Store: ost, Clock: time.Now}
		if cl != nil {
			oauthSvc.Settle = 2 * time.Second
		}
		srv.OAuth = oauthSvc
	}
	if tokens != nil || oauthSvc != nil {
		srv.Auth.RevokeTokens = func(ctx context.Context, owner string) error {
			var errs []error
			if tokens != nil {
				errs = append(errs, tokens.RevokeByOwner(ctx, owner))
			}
			if oauthSvc != nil {
				errs = append(errs, oauthSvc.RevokeByOwner(ctx, owner))
			}
			return errors.Join(errs...)
		}
	}
	return tokens, oauthSvc
}

func wireRuntimeServices(runCtx context.Context, a *App, cfg config.Config, cl *clusterRuntime, node string, srv *httpapi.Server, ops *operation.Manager, bus *operation.Bus, mods []*plugin.Loaded, moduleSettings map[string][]ext.Setting, loadedNames []string, loadedRuntimes map[string]string, rtModuleList []string, reg *moduleRegistry, problems *moduleProblems, tokens *token.Service, runtimeWarnings []string, log *slog.Logger) {
	var onStarted func()
	if cl != nil {
		onStarted = cl.beatNow
	}
	starter := startModules(runCtx, a, cfg, node, mods, srv.BranchHost(), srv.ModuleAPI, newUserHost(srv.Auth, tokens, log), seatReleaser(srv, log), reg, problems, onStarted, log)
	go starter.retryLoop(runCtx)
	srv.Modules = reg.list()
	srv.RuntimeModules = rtModuleList
	if cl != nil {
		cl.modulesFn = reg.list
		cl.runtimeModules = rtModuleList
		cl.checkpoints = svcCheckpoints(a)
		cl.beatNow()
	}
	arc := &arcNode{ctl: &arccap.Controller{Sys: zfsarc.System, Initial: func() (uint64, error) { return initialArc(cfg, zfsarc.System) }}}
	nodes := wireHostAndClusterNodes(a, cl, arc, problems)
	wireNodeSettingsAndUpdates(runCtx, a, cfg, cl, node, srv, reg, problems, bus, mods, moduleSettings, loadedNames, loadedRuntimes, nodes, arc, runtimeWarnings, log)
	// Connection routing is a module (db-branch-proxysql): only with it does
	// the agent configure a proxy.
	if rt := proxyRouting(a, cl, node, srv.Host, srv.Ext.Router); rt != nil {
		srv.Routing = rt
		srv.ProxyPorts = map[domain.Engine]int{}
		for engine, port := range srv.Ext.Ports {
			srv.ProxyPorts[domain.Engine(engine)] = port
		}
		go routingLoop(runCtx, rt, branchKicks(runCtx, bus), 5*time.Second, log)
	}
}

func wireHostAndClusterNodes(a *App, cl *clusterRuntime, arc *arcNode, problems *moduleProblems) func() int {
	nodes := func() int { return 1 }
	if cl == nil {
		// A single node has no heartbeat to report its memory: placement asks directly.
		if svc, err := a.Branches(); err == nil {
			svc.HostMemory = func() (uint64, uint64) {
				total, err := zfsarc.System.MemTotal()
				if err != nil {
					return 0, 0
				}
				mb, _ := arc.report()
				return total >> 20, mb
			}
		}
		return nodes
	}
	cl.problems = problems.all
	cl.arc = arc.report
	return func() int { return len(cl.store.State().Nodes) }
}

func wireNodeSettingsAndUpdates(runCtx context.Context, a *App, cfg config.Config, cl *clusterRuntime, node string, srv *httpapi.Server, reg *moduleRegistry, problems *moduleProblems, bus *operation.Bus, mods []*plugin.Loaded, moduleSettings map[string][]ext.Setting, loadedNames []string, loadedRuntimes map[string]string, nodes func() int, arc *arcNode, runtimeWarnings []string, log *slog.Logger) {
	svc, err := a.Branches()
	if err != nil {
		return
	}
	var rolled func(context.Context) map[string]string
	var rolling func(context.Context) bool
	if upd := wireUpdates(runCtx, svc.Store, cl, node, reg.list, problems.all, bus, log); upd != nil {
		srv.Updates, rolled, rolling = upd, upd.Rolled, upd.Running
	}
	leading := func() bool { return true }
	if cl != nil {
		leading = cl.store.IsLeader
	}
	srv.RuntimeWarnings = runtimeWarnings
	var fetchModuleArt func(context.Context, string, string, string) (io.ReadCloser, error)
	if cl != nil {
		fetchModuleArt = cl.fetchModuleArtifact
	}
	mgr := wireModulesAndSettings(runCtx, cfg, svc, srv, mods, moduleSettings, loadedNames, loadedRuntimes, nodes, problems, arc, rolled, rolling, leading, log, fetchModuleArt)
	if cl != nil {
		cl.moduleChanged = mgr
	} else if srv.Bus != nil {
		moduleKicks(runCtx, srv.Bus, mgr)
	}
}

func wireHostMetrics(a *App, cl *clusterRuntime, latest func() *domain.Metrics) {
	if cl != nil {
		cl.metrics = latest
		return
	}
	if svc, err := a.Branches(); err == nil {
		svc.HostMetrics = latest
	}
}

func startUsageCollector(runCtx context.Context, a *App, cl *clusterRuntime, srv *httpapi.Server, pool, node string, log *slog.Logger) {
	col := &usage.Collector{Pool: pool, Reader: zfs.New(execx.Runner{}), Clock: time.Now}
	srv.TouchBranchAccess = func(name string) { col.TouchAccess(name, time.Now().UTC()) }
	if cl != nil {
		cl.usageSnapshot = col.Snapshot
	}
	svc, err := a.Branches()
	if err != nil {
		return
	}
	svc.CachedUsage = col.Snapshot
	svc.TokenTeams = func(ctx context.Context) map[string]string {
		if srv.Tokens == nil {
			return nil
		}
		list, err := srv.Tokens.ListService(ctx)
		if err != nil {
			return nil
		}
		out := make(map[string]string, len(list))
		for _, t := range list {
			if t.Team != "" {
				out["token:"+t.ID] = t.Team
			}
		}
		return out
	}
	if pool == "" {
		return
	}
	_ = col.Collect(runCtx)
	if cl != nil {
		cl.beatNow()
	}
	go runUsageLoop(runCtx, col, svc, srv, cl, node, log)
}

func runUsageLoop(ctx context.Context, col *usage.Collector, svc *dbbranch.Service, srv *httpapi.Server, cl *clusterRuntime, node string, log *slog.Logger) {
	for {
		interval := time.Duration(usageCollectEvery.Load())
		if interval <= 0 {
			interval = usage.DefaultCollectInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		collectAndAuditUsage(ctx, col, svc, srv, cl, node, log)
	}
}

func collectAndAuditUsage(ctx context.Context, col *usage.Collector, svc *dbbranch.Service, srv *httpapi.Server, cl *clusterRuntime, node string, log *slog.Logger) {
	if err := col.Collect(ctx); err != nil {
		if log != nil {
			log.Debug("collecting zfs disk usage", "err", err)
		}
		return
	}
	if branches, err := svc.Store.ListBranches(ctx); err == nil {
		live := make(map[string]bool, len(branches))
		for _, b := range branches {
			live[b.Name.String()] = true
		}
		col.PruneAccess(live)
	}
	if cl != nil {
		cl.beatNow()
	}
	rep, err := svc.UsageReport(ctx)
	if err != nil {
		return
	}
	for _, w := range col.EvaluateNewWarnings(rep, time.Now().UTC(), time.Hour) {
		ev := ext.Event{
			Time:      time.Now().UTC(),
			Node:      node,
			Principal: ext.Principal{ID: "system", Name: "system", Roles: []string{"admin"}},
			Action:    "quota.warning",
			Resource:  ext.Resource{Kind: w.Scope, Name: w.Subject},
			Outcome:   ext.OutcomeOK,
			Status:    http.StatusOK,
			Meta: map[string]string{
				"scope":   w.Scope,
				"subject": w.Subject,
				"status":  string(w.Status),
				"percent": fmt.Sprintf("%.1f", w.UsagePercent),
			},
		}
		if srv.Ext.AuditSink != nil {
			if err := srv.Ext.AuditSink.Record(ctx, ev); err != nil && log != nil {
				log.Error("audit sink failed", "action", ev.Action, "err", err)
			}
		}
		if log != nil {
			log.Warn("disk quota threshold reached", "scope", w.Scope, "subject", w.Subject, "status", w.Status, "percent", fmt.Sprintf("%.1f", w.UsagePercent))
		}
	}
}

func wireTelemetryAndStorage(runCtx context.Context, a *App, cfg config.Config, cl *clusterRuntime, srv *httpapi.Server, pool, node string, api *lateHandler) *backup.Service {
	// Performance: a sample every 10s, the last hour kept here; the latest
	// travels in the heartbeat.
	sampler, history := &sysmetrics.Sampler{Root: "/"}, sysmetrics.NewHistory(360)
	history.Add(sampler.Sample())
	go every(runCtx, 10*time.Second, func() { history.Add(sampler.Sample()) })
	srv.Metrics = history.List
	latestMetrics := func() *domain.Metrics {
		if h := history.List(); len(h) > 0 {
			return &h[len(h)-1]
		}
		return nil
	}
	wireHostMetrics(a, cl, latestMetrics)
	startUsageCollector(runCtx, a, cl, srv, pool, node, srv.Log)
	if pool != "" { // a node with its own ZFS pool (shared storage reports none)
		srv.Storage = func(ctx context.Context) (domain.StorageReport, error) {
			z := zfs.New(execx.Runner{})
			root := pool + "/db-branch"
			nodes, err := z.Tree(ctx, root)
			if err != nil {
				return domain.StorageReport{}, err
			}
			size, free, err := z.Space(ctx, pool)
			if err != nil {
				return domain.StorageReport{}, err
			}
			return domain.StorageReport{Pool: pool, PoolSize: size, PoolFree: free, Root: root, Nodes: nodes}, nil
		}
	}
	srv.Providers = a.Providers()
	srv.Uploads = uploadStore(cfg)
	var backups *backup.Service
	if cl != nil {
		// Each node keeps its own backups of the (replicated) state, so a
		// copy survives the loss of any node.
		backups = &backup.Service{Source: cl.store, Node: node, Clock: time.Now,
			Dir:   backupDir{cfg: cfg},
			Keep:  func() int { return int(backupKeep.Load()) },
			Every: func() time.Duration { return time.Duration(backupEvery.Load()) }}
		srv.Backups = backups
	}
	srv.PoolFree = func() uint64 {
		if _, free := poolStats(runCtx, pool); free > 0 {
			return free
		}
		return math.MaxUint64 // unknown: let the load report it
	}
	if cl == nil && pool != "" {
		srv.PoolStats = func(ctx context.Context) (uint64, uint64) {
			return poolStats(ctx, pool)
		}
	}
	srv.OnPasswordReset = func() { _ = os.Remove(InitialPasswordFile) }
	api.set(srv.Handler(true))
	return backups
}

func startAgentListeners(runCtx context.Context, cfg config.Config, node string, srv *httpapi.Server, cl *clusterRuntime, bus *operation.Bus, log *slog.Logger) (net.Listener, net.Listener, error) {
	sock, err := listenSocket(cfg.Socket)
	if err != nil {
		return nil, nil, err
	}
	certFile, keyFile, err := tlscert.Resolve(cfg.Console.TLSCert, cfg.Console.TLSKey, filepath.Join(cfg.DataDir, "tls"), []string{node, srv.Host})
	if err != nil {
		sock.Close()
		return nil, nil, err
	}
	reloader, err := tlscert.NewReloader(certFile, keyFile, log)
	if err != nil {
		sock.Close()
		return nil, nil, err
	}
	srv.TLSCert = reloader.CertPEM
	// Start cluster background publishers/heartbeats only after srv and cl are fully wired.
	if cl != nil {
		go cl.publish(runCtx, srv, bus)
		go cl.heartbeat(runCtx, log)
	}
	console, err := tls.Listen("tcp", cfg.Console.Listen, &tls.Config{
		GetCertificate: reloader.GetCertificate,
		MinVersion:     tls.VersionTLS13,
	})
	if err != nil {
		sock.Close()
		return nil, nil, fmt.Errorf("console listen %s: %w", cfg.Console.Listen, err)
	}
	if addr, ok := console.Addr().(*net.TCPAddr); ok && addr.Port > 0 {
		srv.ConsolePort = addr.Port
	}
	return sock, console, nil
}

func serveAgentListeners(sock, console net.Listener, srv *httpapi.Server, cfg config.Config, opts AgentOptions, log *slog.Logger) (<-chan error, func()) {
	local := &http.Server{Handler: srv.Handler(true), ReadHeaderTimeout: 10 * time.Second}
	remote := &http.Server{Handler: srv.Handler(false), ReadHeaderTimeout: 10 * time.Second}
	errs := make(chan error, 2)
	go func() { errs <- local.Serve(sock) }()
	go func() { errs <- remote.Serve(console) }()
	log.Info("agent started", "version", opts.Version, "socket", cfg.Socket, "console", console.Addr().String())
	shutdownServers := func() {
		if srv.Tunnels != nil {
			srv.Tunnels.CloseAll()
		}
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = local.Shutdown(shutdown)
		_ = remote.Shutdown(shutdown)
	}
	return errs, shutdownServers
}

func waitClusterJoinAndPassword(ctx, runCtx context.Context, cfg config.Config, cl *clusterRuntime, cancelRun context.CancelFunc, shutdownServers func(), log *slog.Logger) (bool, error) {
	if cl == nil {
		return false, nil
	}
	if err := cl.waitLeader(runCtx); err != nil {
		cancelRun()
		shutdownServers()
		if ctx.Err() != nil {
			log.Info("agent stopped")
			return true, nil
		}
		return false, fmt.Errorf("cluster join: %w", err)
	}
	if err := cl.adoptPassword(authService(cfg).Store); err != nil {
		log.Error("sharing the console password with the cluster", "err", err)
	}
	return false, nil
}

func recoverAndStartLoops(runCtx context.Context, cfg config.Config, a *App, cl *clusterRuntime, srv *httpapi.Server, ops *operation.Manager, tokens *token.Service, oauthSvc *oauth.Service, backups *backup.Service, opts AgentOptions, log *slog.Logger) {
	if cl == nil || cl.store.IsLeader() {
		migrateAdminUserIfEmpty(runCtx, srv.Auth, log)
	}
	if err := ops.Recover(runCtx); err != nil {
		log.Error("recovering operations", "err", err)
	}
	svc, err := a.Branches()
	if err != nil {
		return
	}
	if err := svc.Adopt(runCtx); err != nil {
		log.Error("adopting unowned bases and branches", "err", err)
	}
	if cl == nil || cl.store.IsLeader() {
		migrateBranchOwners(runCtx, svc, log)
	}
	if err := svc.Recover(runCtx); err != nil {
		log.Error("recovery finished with errors", "err", err)
	}
	sweepBranchTunnels(runCtx, a, srv.Tunnels, srv.Node, log)
	go tunnelReapLoop(runCtx, srv.Tunnels)
	mon := newAutoPauseMonitor(svc, srv, ops, log)
	go autoPauseLoop(runCtx, mon, func() time.Duration {
		if opts.AutoPauseEvery > 0 {
			return opts.AutoPauseEvery
		}
		d := time.Duration(autoPauseCheckInterval.Load())
		if d > 0 && d < time.Second {
			return time.Second
		}
		return d
	})
	go expireLoop(runCtx, log, opts.ExpireEvery, func() {
		runPeriodicMaintenance(runCtx, cfg, a, cl, srv, svc, ops, tokens, oauthSvc, backups, log)
	})
	if cl != nil {
		go cl.replicationLoop(runCtx, svc.Replicate, log)
		go cl.healthLoop(runCtx, svc, log)
		go notifyLoop(runCtx, heartbeatEvery, cl.store.IsLeader, newNotifier(cl.store, cfg.Notify.AllowPrivateIPs, NodeDownAfter), log)
		go cl.membershipLoop(runCtx, log)
	} else {
		st := singleNotifyState{branches: svc.ListBranches, ops: ops.List}
		go notifyLoop(runCtx, heartbeatEvery, func() bool { return true }, newNotifier(st, cfg.Notify.AllowPrivateIPs, 0), log)
	}
}

func runPeriodicMaintenance(runCtx context.Context, cfg config.Config, a *App, cl *clusterRuntime, srv *httpapi.Server, svc *dbbranch.Service, ops *operation.Manager, tokens *token.Service, oauthSvc *oauth.Service, backups *backup.Service, log *slog.Logger) {
	expireOnce(runCtx, log, a)
	refreshDue(runCtx, log, svc, ops, func(n domain.Name) {
		if cl == nil {
			srv.PublishBase(runCtx, n)
		}
	})
	if n := uploadStore(cfg).Sweep(UploadMaxAge); n > 0 {
		log.Info("unused uploads deleted", "count", n)
	}
	if backups != nil && backups.Due() {
		if f, err := backups.Take(runCtx); err != nil {
			log.Error("backing up the cluster state", "err", err)
		} else {
			log.Info("cluster state backed up", "file", f.Name)
		}
	}
	sweepExpiredTokens(runCtx, tokens, func() bool { return cl == nil || cl.store.IsLeader() }, log)
	sweepExpiredOAuth(runCtx, oauthSvc, func() bool { return cl == nil || cl.store.IsLeader() }, log)
	sweepBranchTunnels(runCtx, a, srv.Tunnels, srv.Node, log)
}

func awaitAgentShutdown(ctx context.Context, errs <-chan error, shutdownServers func(), log *slog.Logger) error {
	var result error
	select {
	case <-ctx.Done():
	case err := <-errs:
		result = err
	}
	shutdownServers()
	log.Info("agent stopped")
	if errors.Is(result, http.ErrServerClosed) {
		return nil
	}
	return result
}

func migrateBranchOwners(ctx context.Context, svc *dbbranch.Service, log *slog.Logger) {
	mig, _ := svc.Store.(domain.BranchOwnerMigrator)
	toks, _ := svc.Store.(domain.TokenStore)
	if err := dbbranch.MigrateBranchOwners(ctx, svc.Store, mig, toks); err != nil && !errors.Is(err, domain.ErrClusterUpgrading) {
		log.Warn("migrating legacy branch owners", "err", err)
	}
}

func sweepExpiredTokens(ctx context.Context, tokens *token.Service, shouldSweep func() bool, log *slog.Logger) {
	if tokens == nil || (shouldSweep != nil && !shouldSweep()) {
		return
	}
	if n, err := tokens.SweepExpired(ctx); err != nil {
		log.Error("sweeping expired tokens", "err", err)
	} else if n > 0 {
		log.Info("expired API tokens deleted", "count", n)
	}
}

func sweepExpiredOAuth(ctx context.Context, oa *oauth.Service, shouldSweep func() bool, log *slog.Logger) {
	if oa == nil || (shouldSweep != nil && !shouldSweep()) {
		return
	}
	if n, err := oa.SweepExpired(ctx); err != nil {
		log.Error("sweeping expired OAuth records", "err", err)
	} else if n > 0 {
		log.Info("expired OAuth records deleted", "count", n)
	}
}
