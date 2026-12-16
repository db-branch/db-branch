package app

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/execx"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/infrastructure/zfs"
	"github.com/db-branch/db-branch/internal/infrastructure/zfsarc"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/membership"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"github.com/db-branch/db-branch/internal/usecase/runtime"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
)

// runtimeLoop installs the runtimes the cluster asks for that this node
// lacks, each as an operation so every console shows the progress.
func (c *clusterRuntime) runtimeLoop(ctx context.Context, rt runtime.Service, ops *operation.Manager, log *slog.Logger) {
	if err := c.waitLeader(ctx); err != nil {
		return
	}
	// Engines installed before installs became cluster-wide (or by hand) are
	// made cluster-wide too, so every node gets them.
	wanted := map[string]bool{}
	for _, r := range c.store.Runtimes() {
		wanted[r.String()] = true
	}
	if mine, err := rt.List(ctx); err == nil {
		for _, r := range mine {
			if !wanted[r.String()] {
				if err := c.store.AddRuntime(ctx, r); err != nil {
					log.Warn("sharing an installed runtime with the cluster", "runtime", r.String(), "err", err)
				}
			}
		}
	}
	var failMu sync.Mutex
	permanentFail := map[domain.RuntimeRef]bool{}
	permanentExtFail := map[string]bool{}
	localPlatform := domain.Platform(rt.Arch, rt.Distro)
	for {
		desired := c.store.Runtimes()
		desiredSet := map[domain.RuntimeRef]bool{}
		for _, r := range desired {
			desiredSet[r] = true
		}
		failMu.Lock()
		for r := range permanentFail {
			if !desiredSet[r] {
				delete(permanentFail, r)
			}
		}
		failMu.Unlock()

		missing, err := rt.Missing(ctx, desired)
		if err != nil {
			log.Warn("checking runtimes", "err", err)
		}
		for _, ref := range missing {
			failMu.Lock()
			skip := permanentFail[ref]
			failMu.Unlock()
			if skip || installingHere(ops, c.self.Node, ref) {
				continue
			}
			_, err := ops.StartResult("runtime.install", operation.Target{Resource: "runtime", Name: ref.String()},
				func(ctx context.Context, report func(string)) (any, error) {
					report("downloading")
					err := rt.Install(ctx, ref)
					c.beatNow()
					if errors.Is(err, domain.ErrRuntimeInstalled) {
						return domain.NewRuntimeInstallResult(ref, c.self.Node, nil), nil
					}
					if errors.Is(err, domain.ErrRuntimeIncompatible) || errors.Is(err, domain.ErrRuntimeNotFound) || errors.Is(err, domain.ErrUnsupportedDistro) {
						failMu.Lock()
						permanentFail[ref] = true
						failMu.Unlock()
					}
					return domain.NewRuntimeInstallResult(ref, c.self.Node, err), err
				})
			if err != nil {
				log.Warn("starting runtime install", "runtime", ref.String(), "err", err)
			}
		}

		c.syncMissingExtensions(ctx, rt, ops, log, localPlatform, &failMu, permanentExtFail)

		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		case <-c.syncRuntimes:
		}
	}
}

func (c *clusterRuntime) syncMissingExtensions(ctx context.Context, rt runtime.Service, ops *operation.Manager, log *slog.Logger, localPlatform string, failMu *sync.Mutex, permanentExtFail map[string]bool) {
	localRefs, err := rt.List(ctx)
	if err != nil {
		return
	}
	desiredKeys := map[string]bool{}
	for _, ref := range localRefs {
		if ref.Engine != domain.Postgres {
			continue
		}
		desiredExts := c.store.RuntimeExtensions(ref)
		if len(desiredExts) == 0 {
			continue
		}
		localExts, _ := rt.ListExtensions(ctx, ref)
		haveExt := make(map[string]bool, len(localExts))
		for _, e := range localExts {
			haveExt[e.Name] = true
		}
		for _, ext := range desiredExts {
			key := ref.String() + "/" + ext.Name
			desiredKeys[key] = true
			if haveExt[ext.Name] || installingExtHere(ops, c.self.Node, ref, ext.Name) {
				continue
			}
			failMu.Lock()
			skip := permanentExtFail[key]
			failMu.Unlock()
			if skip {
				continue
			}
			refCopy, extCopy := ref, ext
			_, err := ops.StartResult("runtime.extension.install", operation.Target{Resource: "runtime_extension", Name: key},
				func(ctx context.Context, report func(string)) (any, error) {
					report("downloading")
					var inst domain.InstalledExtension
					var ierr error
					if arts, ok := c.store.RuntimeExtensionArtifacts(refCopy, extCopy.Name, localPlatform); ok && len(arts) > 0 {
						inst, ierr = rt.InstallExtensionFromArtifacts(ctx, refCopy, extCopy.Name, extCopy.Version, arts)
					} else {
						inst, ierr = rt.InstallExtension(ctx, refCopy, extCopy.Name)
					}
					c.beatNow()
					if errors.Is(ierr, domain.ErrExtensionInstalled) {
						res := domain.NewRuntimeInstallResult(refCopy, c.self.Node, nil)
						res.Extension = extCopy.Name
						return res, nil
					}
					if errors.Is(ierr, domain.ErrRuntimeIncompatible) || errors.Is(ierr, domain.ErrExtensionNotFound) || errors.Is(ierr, domain.ErrRuntimeNotFound) || errors.Is(ierr, domain.ErrUnsupportedDistro) {
						failMu.Lock()
						permanentExtFail[key] = true
						failMu.Unlock()
					}
					res := domain.NewRuntimeInstallResult(refCopy, c.self.Node, ierr)
					res.Extension = extCopy.Name
					res.Preload = inst.PreloadLibs
					res.RestartRequired = inst.AffectedInstances
					return res, ierr
				})
			if err != nil {
				log.Warn("starting runtime extension install", "runtime", refCopy.String(), "extension", extCopy.Name, "err", err)
			}
		}
	}
	failMu.Lock()
	for k := range permanentExtFail {
		if !desiredKeys[k] {
			delete(permanentExtFail, k)
		}
	}
	failMu.Unlock()
}

// replicationLoop keeps copies of other nodes' bases current.
// A failed pass is retried soon: the usual cause is the base's node not
// having applied the newest snapshot record yet.
func (c *clusterRuntime) replicationLoop(ctx context.Context, run func(context.Context) error, log *slog.Logger) {
	for {
		wait := 30 * time.Second
		if err := run(ctx); err != nil {
			log.Warn("replicating base snapshots", "err", err)
			wait = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-c.replicate:
		}
	}
}

func (c *clusterRuntime) heartbeat(ctx context.Context, log *slog.Logger) {
	beat := func() {
		size, free := poolStats(ctx, c.pool)
		n := domain.Node{
			Name: c.self.Node, Address: c.self.APIAddr, RaftAddress: c.self.RaftAddr, Host: AdvertiseHost(c.cfg),
			Version: version, LastSeen: time.Now().UTC().Truncate(time.Second), PoolSize: size, PoolFree: free,
			Protocol: raftstore.Protocol, Checkpoints: c.checkpoints,
		}
		if total, err := zfsarc.System.MemTotal(); err == nil {
			n.MemoryMB = total >> 20
		}
		if c.system != nil {
			n.System = c.system(ctx)
		}
		n.ServiceIDs, n.IDProblem = c.checkServiceIDs(ctx, log)
		if c.runtimes != nil {
			n.Runtimes = c.runtimes(ctx)
		}
		if c.extensions != nil {
			n.Extensions = c.extensions(ctx)
		}
		if c.metrics != nil {
			n.Metrics = c.metrics()
		}
		if c.problems != nil {
			if p := c.problems(); len(p) > 0 {
				n.ModuleProblems = p
			}
		}
		if c.arc != nil {
			n.ArcMaxMB, n.ArcProblem = c.arc()
		}
		if c.modulesFn != nil {
			n.Modules = c.modulesFn()
		} else if c.modules != nil {
			n.Modules = c.modules
		}
		if c.runtimeModulesFn != nil {
			n.RuntimeModules = c.runtimeModulesFn()
		} else if c.runtimeModules != nil {
			n.RuntimeModules = c.runtimeModules
		}
		if c.usageSnapshot != nil {
			br, ba, acc, ts := c.usageSnapshot()
			if !ts.IsZero() {
				n.Usage, n.BaseUsage, n.BranchAccess = br, ba, acc
			} else if c.pool != "" {
				n.Usage = branchUsage(ctx, c.pool)
			}
		} else if c.pool != "" {
			n.Usage = branchUsage(ctx, c.pool)
		}
		if err := c.store.PutNode(ctx, n); err != nil {
			log.Debug("heartbeat", "err", err)
		}
	}
	beat()
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			beat()
		case <-c.kick:
			beat()
		}
	}
}

// version is set by the agent from its build version.
var version = "dev"

func poolStats(ctx context.Context, pool string) (size, free uint64) {
	if pool == "" {
		return 0, 0
	}
	out, err := execx.Runner{}.Run(ctx, "zfs", "get", "-Hp", "-o", "value", "used,available", pool)
	if err != nil {
		return 0, 0
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return 0, 0
	}
	used, _ := strconv.ParseUint(f[0], 10, 64)
	avail, _ := strconv.ParseUint(f[1], 10, 64)
	return used + avail, avail
}

// publish turns replicated changes into events for this node's subscribers.
func (c *clusterRuntime) publish(ctx context.Context, srv *httpapi.Server, bus *operation.Bus) {
	for {
		select {
		case <-ctx.Done():
			return
		case cmd := <-c.changes:
			switch cmd.Op {
			case "add_runtime", "add_runtime_extension", "put_runtime_extension_artifacts":
				select {
				case c.syncRuntimes <- struct{}{}:
				default:
				}
			case "put_node":
				bus.PublishTo(operation.Audience{Action: "cluster.read"}, "node.updated", map[string]string{"name": cmd.Node.Name})
			case "put_module":
				bus.PublishTo(operation.Audience{Action: "module.read"}, "module.updated", *cmd.Module)
				if c.moduleChanged != nil {
					c.moduleChanged()
				}
				if srv.Tunnels != nil && cmd.Module != nil && cmd.Module.Name == "tunnel" && !cmd.Module.Wanted {
					go srv.Tunnels.CloseAll()
				}
			case "delete_module":
				bus.PublishTo(operation.Audience{Action: "module.read"}, "module.updated", map[string]string{"name": cmd.Name})
				if srv.Tunnels != nil && cmd.Name == "tunnel" {
					go srv.Tunnels.CloseAll()
				}
			case "put_settings":
				bus.PublishTo(operation.Audience{Action: "setting.read"}, "setting.updated", map[string]string{"scope": cmd.Name})
			case "put_update_check", "start_rollout", "record_rollout":
				bus.PublishTo(operation.Audience{Action: "update.read"}, "update.updated", map[string]string{"what": cmd.Op})
			case "put_operation":
				bus.PublishTo(operation.Audience{Owner: cmd.Operation.Owner}, "operation.updated", *cmd.Operation)
			case "put_branch", "insert_branch":
				srv.PublishBranch(ctx, cmd.Branch.Name)
				if srv.Tunnels != nil && cmd.Branch.Status != domain.BranchReady {
					go srv.Tunnels.CloseBranchWithReason(cmd.Branch.Name.String(), "branch_"+string(cmd.Branch.Status))
				}
			case "migrate_branch_owner":
				if cmd.BranchOwner != nil {
					if n, err := domain.ParseName(cmd.BranchOwner.Name); err == nil {
						srv.PublishBranch(ctx, n)
					}
				}
			case "delete_branch":
				if n, err := domain.ParseName(cmd.Name); err == nil {
					srv.PublishBranch(ctx, n)
				}
				if srv.Tunnels != nil {
					go srv.Tunnels.CloseBranchWithReason(cmd.Name, "branch_deleted")
				}
			case "revoke_principal_tunnels", "revoke_session", "delete_token", "delete_oauth_grant", "put_user", "delete_user", "set_admin":
				publishTunnelRevocation(srv.Tunnels, cmd)
			case "put_base", "insert_base":
				srv.PublishBase(ctx, cmd.Base.Name)
				c.replicateNow()
			case "add_replica":
				if n, err := domain.ParseName(cmd.Replica.Base); err == nil {
					srv.PublishBase(ctx, n)
				}
			case "delete_base":
				if n, err := domain.ParseName(cmd.Name); err == nil {
					srv.PublishBase(ctx, n)
				}
				c.replicateNow()
			}
		}
	}
}

func (c *clusterRuntime) flushPendingRevocations(log *slog.Logger) {
	if c.flushRevocations == nil {
		return
	}
	if err := c.flushRevocations(); err != nil && !errors.Is(err, domain.ErrClusterUpgrading) {
		log.Warn("flushing pending session revocations", "err", err)
	}
}

// healthLoop keeps branch status in line with node health: the leader marks
// branches of silent nodes lost; every node resumes its own lost branches and
// removes local copies of branches recreated elsewhere.
func (c *clusterRuntime) healthLoop(ctx context.Context, svc *dbbranch.Service, log *slog.Logger) {
	for {
		c.flushPendingRevocations(log)
		if c.store.IsLeader() {
			migrateBranchOwners(ctx, svc, log)
			lost, err := svc.MarkLost(ctx)
			for _, n := range lost {
				log.Warn("branch lost with its node", "branch", n.String())
			}
			if err != nil {
				log.Warn("marking lost branches", "err", err)
			}
		}
		if err := svc.Reconcile(ctx); err != nil {
			log.Warn("reconciling branches", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(heartbeatEvery):
		}
	}
}

// membershipLoop keeps an odd, capped number of voters while this node leads
// (see usecase/membership and docs/cluster-plan.md).
func (c *clusterRuntime) membershipLoop(ctx context.Context, log *slog.Logger) {
	svc := &membership.Service{
		Members: c.store, Self: c.self.Node, Nodes: c.store.ListNodes, Clock: time.Now, DownAfter: NodeDownAfter,
	}
	for {
		if c.store.IsLeader() {
			changed, err := svc.Reconcile(ctx)
			if err != nil {
				log.Warn("changing cluster membership", "err", err)
			} else if changed {
				voters := c.store.Voters()
				log.Info("cluster membership changed", "voters", voters)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(heartbeatEvery):
		}
	}
}

// branchUsage is the space each branch uses on this node: its live dataset
// plus the lines and checkpoints set aside (history).
func branchUsage(ctx context.Context, pool string) map[string]domain.Usage {
	z := zfs.New(execx.Runner{})
	usage, err := z.Usage(ctx, pool+"/db-branch/branches")
	if err != nil {
		return nil
	}
	if history, err := z.Usage(ctx, pool+"/db-branch/history"); err == nil {
		for name, h := range history {
			if u, ok := usage[name]; ok {
				u.Used += h.Used
				usage[name] = u
			}
		}
	}
	return usage
}

// svcCheckpoints is whether this node's branch service supports checkpoints
// (false before the node is initialized).
func svcCheckpoints(a *App) bool {
	svc, err := a.Branches()
	return err == nil && svc.CheckpointsAvailable()
}

func publishTunnelRevocation(tm *tunnel.Manager, cmd raftstore.Command) {
	if tm == nil {
		return
	}
	go func() {
		switch cmd.Op {
		case "revoke_principal_tunnels":
			if authID, ok := strings.CutPrefix(cmd.Name, "auth:"); ok {
				tm.CloseByAuthID(authID, cmd.Key)
			} else {
				tm.CloseOwner(cmd.Name, cmd.Key)
			}
		case "revoke_session":
			tm.CloseByAuthID("session:"+cmd.Name, "logout")
		case "delete_token":
			tm.CloseByAuthID("token:"+cmd.Name, "token_revoked")
		case "delete_oauth_grant":
			tm.CloseByAuthID("oauth:"+cmd.Name, "token_revoked")
		case "put_user":
			if cmd.User != nil && cmd.User.Disabled {
				tm.CloseOwner(cmd.User.ID, "user_disabled")
			}
		case "delete_user":
			tm.CloseOwner(cmd.Name, "user_deleted")
		case "set_admin":
			tm.CloseOwner(domain.AdminUserID, "password_reset")
		}
	}()
}
