package dbbranch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

// CreateBranchRequest describes a new branch.
type CreateBranchRequest struct {
	Name domain.Name
	Base domain.Name
	// Snapshot of the base to clone; empty means the latest.
	Snapshot string
	// InitSQL runs once after cloning (e.g. masking); its result is what reset returns to.
	InitSQL string
	// TTL deletes the branch after this long; zero keeps it until deleted.
	TTL time.Duration
	// Node to create the branch on; empty lets PlaceBranch choose.
	Node string
	// Owner is the principal ID who manages the branch; OwnerName is their
	// display name; OwnerTeam is their team (if any); Access is domain.AccessPrivate ("") or AccessOpen.
	Owner, OwnerName, OwnerTeam, Access string
	// Record asks for the branch's changes to be recorded by the history module.
	Record bool
	// IdlePause overrides the base/cluster auto-pause timeout (nil: inherit, 0: off).
	IdlePause *time.Duration
	// Runtime, when set, upgrades the new branch to it right after creation
	// (CreateBranchUpgraded); Force and PoolFree are as in UpgradeRequest.
	Runtime  domain.RuntimeRef
	Force    bool
	PoolFree uint64
}

// PlaceBranch checks the request against the base and chooses the node that
// should create the branch: one holding the snapshot, up, with memory left.
func (s *Service) PlaceBranch(ctx context.Context, req CreateBranchRequest) (string, error) {
	if _, err := s.CheckDiskQuota(ctx, req.Owner, s.effectiveTeam(ctx, req.Owner, req.OwnerTeam), ""); err != nil {
		return "", err
	}
	base, snap, err := s.branchSource(ctx, req)
	if err != nil {
		return "", err
	}
	p := s.newPlacement(base.Runtime.Engine)
	p.Want = req.Node
	if p.Nodes, err = s.nodes(ctx); err != nil {
		return "", err
	}
	p.Candidates = s.holders(base, snap.Name, p.Nodes)
	p.Distro = s.originDistro(base, snap, p.Nodes)
	if p.Branches, err = s.placementBranches(ctx); err != nil {
		return "", err
	}
	node, err := p.Choose()
	if err != nil && base.ReplicaNodes != nil {
		err = fmt.Errorf("%w; base %s is kept only on its node %s and %s (see 'base replicas')", err, base.Name, base.Node, replicaList(*base.ReplicaNodes))
	}
	return node, err
}

func replicaList(nodes []string) string {
	if len(nodes) == 0 {
		return "no other node"
	}
	return strings.Join(nodes, ", ")
}

// nodes lists the cluster's nodes (a single node is always up and has no
// budget on record).
func (s *Service) nodes(ctx context.Context) ([]domain.Node, error) {
	if s.Nodes == nil {
		n := domain.Node{Name: s.Node, LastSeen: s.Clock(), System: domain.NodeSystem{Distro: s.Distro}}
		if s.HostMemory != nil {
			n.MemoryMB, n.ArcMaxMB = s.HostMemory()
		}
		if s.HostMetrics != nil {
			n.Metrics = s.HostMetrics()
		}
		for eng := range s.Servers {
			if !domain.IsBuiltinEngine(eng) {
				n.RuntimeModules = append(n.RuntimeModules, domain.RuntimeModuleName(string(eng))+" local")
			}
		}
		return []domain.Node{n}, nil
	}
	return s.Nodes.ListNodes(ctx)
}

// holders are the nodes that can clone the base's snapshot: every node on
// shared storage, else the base's node and those with a copy that still want
// it (a node draining its copy is not one).
func (s *Service) holders(base domain.Base, snapshot string, nodes []domain.Node) []string {
	if s.Shared != nil {
		out := make([]string, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, n.Name)
		}
		return out
	}
	h := base.Placeable(snapshot)
	if h[0] == "" {
		h[0] = s.Node
	}
	return h
}

// branchSource returns the base and snapshot a new branch would be cloned from.
func (s *Service) branchSource(ctx context.Context, req CreateBranchRequest) (domain.Base, domain.BaseSnapshot, error) {
	base, err := s.Store.GetBase(ctx, req.Base)
	if err != nil {
		return base, domain.BaseSnapshot{}, err
	}
	snap, ok := base.LatestSnapshot()
	if req.Snapshot != "" {
		if snap, ok = base.Snapshot(req.Snapshot); !ok {
			return base, snap, fmt.Errorf("snapshot %s of base %s: %w", req.Snapshot, base.Name, domain.ErrNotFound)
		}
	}
	if !ok {
		return base, snap, fmt.Errorf("%w: base %s has no snapshot yet", domain.ErrConflict, base.Name)
	}
	return base, snap, nil
}

// CreateBranch clones a base snapshot, prepares the branch and takes its reset point.
func (s *Service) CreateBranch(ctx context.Context, req CreateBranchRequest, report Reporter) (domain.Branch, error) {
	if err := s.validateIdlePause(ctx, req.IdlePause); err != nil {
		return domain.Branch{}, err
	}
	br, err := s.reserveBranch(ctx, req)
	if err != nil {
		return domain.Branch{}, err
	}
	if err := s.buildBranch(ctx, &br, req.InitSQL, report); err != nil {
		return br, s.fail(ctx, br, err)
	}
	br.Status = domain.BranchReady
	if err := s.Store.PutBranch(ctx, br); err != nil {
		_ = s.stopBranchImmediate(ctx, br)
		return br, err
	}
	return br, nil
}

func (s *Service) reserveBranch(ctx context.Context, req CreateBranchRequest) (domain.Branch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.Store.GetBranch(ctx, req.Name); err == nil {
		return domain.Branch{}, fmt.Errorf("branch %s: %w", req.Name, domain.ErrAlreadyExists)
	}
	lim := s.resourceLimits()
	ttl, err := lim.checkTTL(req.TTL)
	if err != nil {
		return domain.Branch{}, err
	}
	req.TTL = ttl
	if err := s.checkBranchCount(ctx, req.Owner, lim); err != nil {
		return domain.Branch{}, err
	}
	team := s.effectiveTeam(ctx, req.Owner, req.OwnerTeam)
	if _, err := s.CheckDiskQuota(ctx, req.Owner, team, ""); err != nil {
		return domain.Branch{}, err
	}
	if err := s.checkPoolRoom(ctx); err != nil {
		return domain.Branch{}, err
	}
	node, err := s.PlaceBranch(ctx, req)
	if err != nil {
		return domain.Branch{}, err
	}
	if node != s.Node {
		return domain.Branch{}, fmt.Errorf("%w: branch %s belongs on node %s", ErrOtherNode, req.Name, node)
	}
	base, snap, err := s.branchSource(ctx, req)
	if err != nil {
		return domain.Branch{}, err
	}
	if _, err := s.server(base.Runtime); err != nil {
		return domain.Branch{}, err
	}
	if s.deletingBases[base.Name] {
		return domain.Branch{}, fmt.Errorf("%w: base %s is being deleted", domain.ErrConflict, base.Name)
	}
	port, err := s.allocatePort(ctx)
	if err != nil {
		return domain.Branch{}, err
	}
	br := domain.Branch{
		Name: req.Name, Base: base.Name, Snapshot: snap.Name, Runtime: base.Runtime,
		Status: domain.BranchProvisioning, Port: port, Node: s.Node, User: req.Name.String(), Password: s.Password(),
		CreatedAt: s.Clock(), InitSQL: req.InitSQL, Owner: req.Owner, OwnerName: req.OwnerName, OwnerTeam: team, Access: domain.AccessPrivate, Record: req.Record,
		IdlePause: domain.CloneIdlePause(req.IdlePause),
	}
	if !br.Record && s.RecordNew != nil {
		// The one moment it can be decided: never again after this.
		br.Record = s.RecordNew(ctx, br)
	}
	if req.Access == domain.AccessOpen {
		br.Access = domain.AccessOpen
		if s.OpenPassword != nil && s.OpenPassword() != "" {
			br.Password = s.OpenPassword()
		}
	}
	br.SetTTL(s.Clock(), req.TTL)
	return br, s.Store.InsertBranch(ctx, br)
}

func (s *Service) buildBranch(ctx context.Context, br *domain.Branch, initSQL string, report Reporter) error {
	if _, err := s.server(br.Runtime); err != nil {
		return err
	}
	base, err := s.Store.GetBase(ctx, br.Base)
	if err != nil {
		return err
	}
	ds := s.branchDataset(br.Name)
	report.report("cloning")
	if err := s.Storage.Clone(ctx, domain.Snapshot{Dataset: s.sourceDataset(base), Name: br.Snapshot}, ds); err != nil {
		return err
	}
	return s.finishClonedBranch(ctx, br, initSQL, "", report)
}

func (s *Service) finishClonedBranch(ctx context.Context, br *domain.Branch, initSQL, replayNote string, report Reporter) error {
	srv, err := s.server(br.Runtime)
	if err != nil {
		return err
	}
	ds := s.branchDataset(br.Name)
	// A clone takes the properties of its new parent, not of its origin.
	if err := s.applyEngineProps(ctx, br.Runtime, ds); err != nil {
		return err
	}
	if err := s.applyQuota(ctx, ds); err != nil {
		return err
	}
	if replayNote != "" {
		if err := s.replayForkBranch(ctx, *br, srv, ds, replayNote, report); err != nil {
			return err
		}
	}
	spec, err := s.branchSpec(ctx, *br, ds, false, true)
	if err != nil {
		return err
	}
	if err := srv.PrepareClone(ctx, spec); err != nil {
		return err
	}
	if err := s.initClonedServer(ctx, srv, spec, *br, initSQL, report); err != nil {
		return err
	}
	report.report("snapshotting")
	resetSnap := domain.Snapshot{Dataset: ds, Name: ResetSnapshot}
	if err := s.Storage.Snapshot(ctx, resetSnap); err != nil {
		return err
	}
	if br.ParentBranch != (domain.Name{}) && s.Lineage != nil && br.Runtime != (domain.RuntimeRef{}) {
		if err := s.Lineage.SetProps(ctx, resetSnap.String(), map[string]string{domain.PropRuntime: domain.RuntimeProp(br.Runtime)}); err != nil {
			return err
		}
	}
	report.report("starting")
	return srv.Start(ctx, spec)
}

func (s *Service) initClonedServer(ctx context.Context, srv domain.DBServer, spec domain.Server, br domain.Branch, initSQL string, report Reporter) error {
	started := false
	defer func() {
		if started {
			_ = srv.Stop(context.WithoutCancel(ctx), spec, domain.StopImmediate)
		}
	}()
	report.report("starting")
	if err := srv.Start(ctx, spec); err != nil {
		return err
	}
	started = true
	report.report("init_sql")
	if err := srv.CreateUser(ctx, spec, br.User, br.Password); err != nil {
		return err
	}
	if br.ParentBranch != (domain.Name{}) {
		if err := s.dropInheritedUsers(ctx, br, srv, spec); err != nil {
			return err
		}
	}
	if initSQL != "" {
		// As the branch login, not the admin: the SQL comes from whoever asked for the branch.
		if err := srv.ExecAs(ctx, spec, br.User, br.Password, initSQL); err != nil {
			return fmt.Errorf("init sql: %w", err)
		}
	}
	if br.ParentBranch != (domain.Name{}) && br.Record {
		if hr, ok := srv.(domain.CloneHistoryResetter); ok {
			if err := hr.ResetCloneHistory(ctx, spec); err != nil {
				return fmt.Errorf("reset clone history: %w", err)
			}
		}
	}
	report.report("stopping")
	if err := srv.Stop(ctx, spec, domain.StopClean); err != nil {
		return err
	}
	started = false
	return nil
}

func (s *Service) replayForkBranch(ctx context.Context, br domain.Branch, srv domain.DBServer, ds, replayNote string, report Reporter) error {
	maint, err := s.branchSpec(ctx, br, ds, true, true)
	if err != nil {
		return err
	}
	if !br.Record {
		maint.Extra = append(maint.Extra, "gtid_mode=ON", "enforce_gtid_consistency=ON", "skip_log_bin")
	}
	if err := srv.PrepareClone(ctx, maint); err != nil {
		return err
	}
	report.report("replaying")
	if err := srv.Start(ctx, maint); err != nil {
		return err
	}
	if err := s.AfterRestore(ctx, br, replayNote); err != nil {
		_ = srv.Stop(context.WithoutCancel(ctx), maint, domain.StopImmediate)
		return err
	}
	return s.stopServer(context.WithoutCancel(ctx), srv, maint)
}

func (s *Service) stopBranchImmediate(ctx context.Context, br domain.Branch) error {
	srv, err := s.server(br.Runtime)
	if err != nil {
		return nil
	}
	return srv.Stop(context.WithoutCancel(ctx), domain.Server{ID: branchServerID(br.Name), Runtime: br.Runtime}, domain.StopImmediate)
}

// fail marks the branch failed with cause and returns cause.
func (s *Service) fail(ctx context.Context, br domain.Branch, cause error) error {
	return errors.Join(cause, s.markFailed(ctx, br, cause))
}

func (s *Service) markFailed(ctx context.Context, br domain.Branch, cause error) error {
	br.Status, br.Error = domain.BranchFailed, cause.Error()
	return s.saveBranch(context.WithoutCancel(ctx), br)
}

func (s *Service) transitionBranch(ctx context.Context, name domain.Name, check func(domain.Branch) error, to domain.BranchStatus, guards ...func(context.Context, domain.Branch) error) (domain.Branch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	br, err := s.Store.GetBranch(ctx, name)
	if err != nil {
		return br, err
	}
	if err := s.checkOwner("branch", br.Name, br.Node); err != nil {
		return br, err
	}
	if err := check(br); err != nil {
		return br, err
	}
	if err := s.checkNotDryRun(name); err != nil {
		return br, err
	}
	for _, g := range guards {
		if err := g(ctx, br); err != nil {
			return br, err
		}
	}
	br.Status = to
	if err := s.Store.PutBranch(ctx, br); err != nil {
		return br, err
	}
	switch to {
	case domain.BranchPausing:
		s.closeBranchTunnels(br.Name.String(), "branch_paused")
	case domain.BranchDeleting:
		s.closeBranchTunnels(br.Name.String(), "branch_deleted")
	case domain.BranchResetting:
		s.closeBranchTunnels(br.Name.String(), "branch_reset")
	}
	return br, nil
}

func (s *Service) closeBranchTunnels(branchName, reason string) {
	if s.OnCloseBranchTunnels != nil {
		s.OnCloseBranchTunnels(branchName, reason)
	}
}

func (s *Service) dropBranchTunnelUsers(ctx context.Context, srv domain.DBServer, spec domain.Server) {
	if cleaner, ok := srv.(domain.TunnelUserCleaner); ok {
		_ = cleaner.DropUsersByPrefix(ctx, spec, "_t_", nil)
	}
}

// ResetBranch discards every change since the reset point.
func (s *Service) ResetBranch(ctx context.Context, name domain.Name, report Reporter) (domain.Branch, error) {
	br, err := s.transitionBranch(ctx, name, domain.Branch.CanReset, domain.BranchResetting)
	if err != nil {
		return br, err
	}
	s.cancelStats(name)
	return s.doReset(ctx, br, report)
}

func (s *Service) doReset(ctx context.Context, br domain.Branch, report Reporter) (domain.Branch, error) {
	if in, swap, err := s.resetBySwap(ctx, br); err != nil {
		// Nothing was touched: the branch is still what it was.
		br.Status = domain.BranchReady
		saveErr := s.saveBranch(ctx, br)
		if saveErr == nil && br.StatsUpdating {
			s.startBackgroundStats(br)
		}
		return br, errors.Join(err, saveErr)
	} else if swap {
		return s.runRestore(ctx, br, in, report)
	}
	srv, err := s.server(br.Runtime)
	if err != nil {
		return br, s.fail(ctx, br, err)
	}
	ds := s.branchDataset(br.Name)
	spec, err := s.branchSpec(ctx, br, ds, false, false)
	if err != nil {
		return br, s.fail(ctx, br, err)
	}
	// The current state is thrown away, so there is no point in a clean shutdown.
	report.report("stopping")
	if err := srv.Stop(ctx, spec, domain.StopImmediate); err != nil {
		return br, s.fail(ctx, br, err)
	}
	report.report("rolling_back")
	if err := s.Storage.Rollback(ctx, domain.Snapshot{Dataset: ds, Name: ResetSnapshot}); err != nil {
		return br, s.fail(ctx, br, err)
	}
	if s.Lineage != nil {
		if err := s.Lineage.Unset(ctx, ds, domain.PropHead); err != nil {
			return br, s.fail(ctx, br, err)
		}
	}
	// The reset point is the base's state (or the fork state for a forked branch).
	if rt := s.runtimeOf(ctx, br, ""); rt != br.Runtime || br.LegacyAuth != br.ForkLegacyAuth {
		br.Runtime, br.LegacyAuth = rt, br.ForkLegacyAuth
		if err := s.saveBranch(ctx, br); err != nil {
			return br, s.fail(ctx, br, err)
		}
		if srv, err = s.server(br.Runtime); err != nil {
			return br, s.fail(ctx, br, err)
		}
		if spec, err = s.branchSpec(ctx, br, ds, false, false); err != nil {
			return br, s.fail(ctx, br, err)
		}
	}
	report.report("starting")
	if err := srv.Start(ctx, spec); err != nil {
		return br, s.fail(ctx, br, err)
	}
	if err := s.putLoginRight(ctx, br, srv, spec); err != nil {
		_ = srv.Stop(context.WithoutCancel(ctx), spec, domain.StopImmediate)
		return br, s.fail(ctx, br, err)
	}
	s.dropBranchTunnelUsers(ctx, srv, spec)
	now := s.Clock()
	br.Status, br.ResetAt, br.PausedReason, br.Error = domain.BranchReady, &now, "", ""
	br.StatsUpdating, br.StatsWarning = false, ""
	if err := s.saveBranch(ctx, br); err != nil {
		_ = srv.Stop(context.WithoutCancel(ctx), spec, domain.StopImmediate)
		return br, err
	}
	return br, nil
}

// DeleteBranch removes the branch's server, dataset and record. A lost
// branch may be deleted from any node: it is marked deleting, and its node
// finishes the job when it returns.
func (s *Service) DeleteBranch(ctx context.Context, name domain.Name, report Reporter) error {
	if done, err := s.abandonLost(ctx, name); done || err != nil {
		return err
	}
	br, err := s.transitionBranch(ctx, name, domain.Branch.CanDelete, domain.BranchDeleting, s.checkNoForkChildren)
	if err != nil {
		return err
	}
	s.cancelStats(name)
	return s.doDelete(ctx, br, report)
}

func (s *Service) doDelete(ctx context.Context, br domain.Branch, report Reporter) error {
	srv, err := s.server(br.Runtime)
	if err != nil {
		return s.fail(ctx, br, err)
	}
	report.report("stopping")
	if err := srv.Remove(ctx, domain.Server{ID: branchServerID(br.Name), Runtime: br.Runtime}); err != nil {
		return s.fail(ctx, br, err)
	}
	report.report("destroying")
	if err := s.destroyBranchData(ctx, br.Name); err != nil {
		return s.fail(ctx, br, err)
	}
	if err := s.Store.DeleteBranch(ctx, br.Name); err != nil {
		return err
	}
	s.cleanupParentFork(ctx, br)
	return nil
}

// ExtendBranch moves the expiry to now+ttl.
func (s *Service) ExtendBranch(ctx context.Context, name domain.Name, ttl time.Duration) (domain.Branch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	br, err := s.Store.GetBranch(ctx, name)
	if err != nil {
		return br, err
	}
	if br.Status == domain.BranchDeleting {
		return br, fmt.Errorf("%w: branch %s is %s", domain.ErrConflict, br.Name, br.Status)
	}
	if ttl > 0 {
		if _, err := s.resourceLimits().checkTTL(ttl); err != nil {
			return br, err
		}
	}
	if err := br.Extend(s.Clock(), ttl); err != nil {
		return br, err
	}
	return br, s.Store.PutBranch(ctx, br)
}

// Expire deletes branches whose TTL has run out and returns their names.
// Parents with surviving forked children are skipped until their children go.
func (s *Service) Expire(ctx context.Context) ([]domain.Name, error) {
	branches, err := s.Store.ListBranches(ctx)
	if err != nil {
		return nil, err
	}
	var deleted []domain.Name
	var errs []error
	for {
		progressed := false
		var deferred []domain.Branch
		for _, b := range branches {
			if !s.owns(b.Node) || !b.Expired(s.Clock()) || b.CanDelete() != nil {
				continue
			}
			if err := s.DeleteBranch(ctx, b.Name, nil); err != nil {
				if errors.Is(err, domain.ErrInUse) {
					deferred = append(deferred, b)
					continue
				}
				errs = append(errs, err)
				continue
			}
			deleted = append(deleted, b.Name)
			progressed = true
		}
		if !progressed || len(deferred) == 0 {
			break
		}
		branches = deferred
	}
	return deleted, errors.Join(errs...)
}

// sweepDumps removes the source dumps a crash left behind (unmasked
// production data). A refresh already running keeps its dump.
func (s *Service) sweepDumps() {
	if sw, ok := s.Dumper.(interface{ Sweep() int }); ok {
		// The API is up before Recover runs: a refresh already dumping owns its files.
		s.refreshMu.Lock()
		defer s.refreshMu.Unlock()
		if len(s.running) > 0 {
			return
		}
		if n := sw.Sweep(); n > 0 && s.Logf != nil {
			s.Logf("removed %d source dumps left in the refresh work directory", n)
		}
	}
}

// Recover brings branches back to a steady state after the agent restarts:
// ready branches are started (paused ones are left stopped), interrupted
// resets, deletes, pauses and resumes are finished,
// and interrupted creates are marked failed.
func (s *Service) Recover(ctx context.Context) error {
	s.sweepDumps()
	s.sweepMergeWork(ctx)
	baseErr := s.recoverBases(ctx)
	branches, err := s.Store.ListBranches(ctx)
	if err != nil {
		return errors.Join(baseErr, err)
	}
	errs := []error{baseErr}
	var deleting []domain.Branch
	for _, br := range branches {
		if !s.owns(br.Node) {
			continue
		}
		switch br.Status {
		case domain.BranchReady:
			_ = s.clearMergeIntent(ctx, br.Name)
			rerr := s.recoverRunning(ctx, br, true)
			errs = append(errs, rerr)
			if rerr == nil && br.StatsUpdating {
				s.startBackgroundStats(br)
			}
		case domain.BranchPaused:
			_ = s.clearMergeIntent(ctx, br.Name)
			if br.StatsUpdating {
				br.StatsUpdating = false
				errs = append(errs, s.saveBranch(ctx, br))
			}
		case domain.BranchResetting:
			_, err := s.doReset(ctx, br, nil)
			errs = append(errs, err)
		case domain.BranchRestoring:
			errs = append(errs, s.resumeRestore(ctx, br))
		case domain.BranchPausing:
			_, err := s.doPause(ctx, br, nil)
			errs = append(errs, err)
		case domain.BranchResuming:
			_, err := s.doResume(ctx, br, nil)
			errs = append(errs, err)
		case domain.BranchForking:
			errs = append(errs, s.recoverForking(ctx, br))
		case domain.BranchUpgrading:
			errs = append(errs, s.resumeUpgrade(ctx, br))
		case domain.BranchMerging:
			errs = append(errs, s.resumeMerge(ctx, br))
		case domain.BranchFailed:
			errs = append(errs, s.resumeFailed(ctx, br))
		case domain.BranchDeleting:
			deleting = append(deleting, br)
		case domain.BranchProvisioning:
			errs = append(errs, s.stopBranchImmediate(ctx, br), s.markFailed(ctx, br, errors.New("interrupted by an agent restart; delete and create it again")))
		}
	}
	// Finish interrupted deletes after parents have settled so cleanupParentFork
	// never races a parent's upgrade/restore/reset/fork recovery.
	for _, br := range deleting {
		errs = append(errs, s.doDelete(ctx, br, nil))
	}
	return errors.Join(errs...)
}

func (s *Service) recoverRunning(ctx context.Context, br domain.Branch, withOwnUser bool) error {
	srv, spec, started, err := s.startServerIfDown(ctx, br)
	if errors.Is(err, ErrRecordRequired) {
		// Say why it is down; the next start retries (resumeFailedRestore).
		err = errors.Join(err, s.markFailed(ctx, br, err))
	}
	if err != nil {
		if s.branchRunning(ctx, br) {
			err = errors.Join(err, s.releaseFreeze(ctx, br))
		}
		return err
	}
	stopIfStarted := func() {
		if started {
			_ = srv.Stop(context.WithoutCancel(ctx), spec, domain.StopImmediate)
		}
	}
	// Release any leftover live freeze before running writes (ownUser/putLoginRight).
	if err := s.releaseFreeze(ctx, br); err != nil {
		stopIfStarted()
		return err
	}
	var ownErr error
	if withOwnUser {
		ownErr = s.ownUser(ctx, br)
	}
	if err := s.putLoginRight(ctx, br, srv, spec); err != nil {
		stopIfStarted()
		return errors.Join(ownErr, err)
	}
	return ownErr
}

func (s *Service) branchRunning(ctx context.Context, br domain.Branch) bool {
	srv, err := s.server(br.Runtime)
	if err != nil {
		return false
	}
	ok, _ := srv.Running(ctx, domain.Server{ID: branchServerID(br.Name), Runtime: br.Runtime})
	return ok
}

func (s *Service) ensureRunning(ctx context.Context, br domain.Branch) error {
	srv, spec, started, err := s.startServerIfDown(ctx, br)
	if err != nil || !started {
		return err
	}
	if err := s.putLoginRight(ctx, br, srv, spec); err != nil {
		_ = srv.Stop(context.WithoutCancel(ctx), spec, domain.StopImmediate)
		return err
	}
	return nil
}

// startServerIfDown starts the branch's server when it is not running and
// returns its server handle, spec and whether it was started.
func (s *Service) startServerIfDown(ctx context.Context, br domain.Branch) (srv domain.DBServer, spec domain.Server, started bool, err error) {
	srv, err = s.server(br.Runtime)
	if err != nil {
		return nil, spec, false, err
	}
	spec, err = s.branchSpec(ctx, br, s.branchDataset(br.Name), false, false)
	if err != nil {
		return nil, spec, false, err
	}
	if ok, _ := srv.Running(ctx, spec); ok {
		return srv, spec, false, nil
	}
	if err := srv.Start(ctx, spec); err != nil {
		return nil, spec, false, err
	}
	return srv, spec, true, nil
}

// putLoginRight makes the branch's login what clients get now (see
// DBServer.CreateUser). A branch made before that has the old login in its
// data, and a reset or a restore brings that data back, so this runs whenever
// a branch server starts and when the agent starts.
func (s *Service) putLoginRight(ctx context.Context, br domain.Branch, srv domain.DBServer, spec domain.Server) error {
	if br.User == "" {
		return nil
	}
	return srv.CreateUser(ctx, spec, br.User, br.Password)
}

// GetBranch returns one branch.
func (s *Service) GetBranch(ctx context.Context, name domain.Name) (domain.Branch, error) {
	return s.Store.GetBranch(ctx, name)
}

// BranchServer resolves the DBServer implementation and Server descriptor for br.
func (s *Service) BranchServer(ctx context.Context, br domain.Branch) (domain.DBServer, domain.Server, error) {
	srv, err := s.server(br.Runtime)
	if err != nil {
		return nil, domain.Server{}, err
	}
	spec, err := s.branchSpec(ctx, br, s.branchDataset(br.Name), false, false)
	if err != nil {
		return nil, domain.Server{}, err
	}
	return srv, spec, nil
}

// ListBranches returns all branches.
func (s *Service) ListBranches(ctx context.Context) ([]domain.Branch, error) {
	return s.Store.ListBranches(ctx)
}

// BranchStorage reports how much space a branch uses on its own and shares with its base.
func (s *Service) BranchStorage(ctx context.Context, name domain.Name) (domain.DatasetInfo, error) {
	info, err := s.Storage.Info(ctx, s.branchDataset(name))
	if err != nil {
		return info, err
	}
	return s.historyUsage(ctx, name, info), nil
}

// RuntimeInUse reports whether a base or branch this node runs uses ref.
// Copies of other nodes' bases do not count: they never run a server.
func (s *Service) RuntimeInUse(ctx context.Context, ref domain.RuntimeRef) (bool, error) {
	bases, err := s.Store.ListBases(ctx)
	if err != nil {
		return false, err
	}
	for _, b := range bases {
		if b.Runtime == ref && s.owns(b.Node) {
			return true, nil
		}
	}
	branches, err := s.Store.ListBranches(ctx)
	if err != nil {
		return false, err
	}
	for _, b := range branches {
		if b.Runtime == ref && s.owns(b.Node) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) abandonLost(ctx context.Context, name domain.Name) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	br, err := s.Store.GetBranch(ctx, name)
	if err != nil || br.Status != domain.BranchLost || s.owns(br.Node) {
		return false, nil
	}
	if err := s.checkNoForkChildren(ctx, br); err != nil {
		return true, err
	}
	br.Status, br.Error = domain.BranchDeleting, abandoned
	return true, s.Store.PutBranch(ctx, br)
}

// abandoned marks a delete requested while the branch's node was away; that
// node finishes it in Recover or Reconcile.
const abandoned = "deleted while its node was unreachable"

// ownUser gives a branch made before branch-named users one, so the proxy
// can route to it by user name. The shared user keeps working.
func (s *Service) ownUser(ctx context.Context, br domain.Branch) error {
	if br.User != BranchUser {
		return nil
	}
	srv, err := s.server(br.Runtime)
	if err != nil {
		return err
	}
	spec, err := s.spec(ctx, branchServerID(br.Name), s.branchDataset(br.Name), br.Runtime, br.Port)
	if err != nil {
		return err
	}
	if err := srv.CreateUser(ctx, spec, br.Name.String(), br.Password); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.Store.GetBranch(ctx, br.Name)
	if err != nil || cur.User != BranchUser {
		return err
	}
	cur.User = br.Name.String()
	return s.Store.PutBranch(ctx, cur)
}

// saveBranch records the outcome of a long operation (reset, restore, pause,
// upgrade...). The operation worked on a copy read when it began, so what
// someone changed meanwhile (the TTL, the owner, the access) is taken from the
// stored record rather than written back over. Callers must not hold s.mu.
func (s *Service) saveBranch(ctx context.Context, br domain.Branch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.Store.GetBranch(ctx, br.Name)
	if err != nil {
		// Gone meanwhile (deleted elsewhere): do not bring it back.
		return err
	}
	br.ExpiresAt, br.Owner, br.OwnerName, br.Access, br.User = cur.ExpiresAt, cur.Owner, cur.OwnerName, cur.Access, cur.User
	br.IdlePause = domain.CloneIdlePause(cur.IdlePause)
	if br.LastConnectedAt == nil || (cur.LastConnectedAt != nil && cur.LastConnectedAt.After(*br.LastConnectedAt)) {
		br.LastConnectedAt = cur.LastConnectedAt
	}
	return s.Store.PutBranch(ctx, br)
}
