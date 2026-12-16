package dbbranch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

const persistActiveEvery = 5 * time.Minute

func (s *Service) clusterAllowsAutoPause(ctx context.Context) error {
	if s.Nodes == nil {
		return nil
	}
	nodes, err := s.Nodes.ListNodes(ctx)
	if err != nil {
		return err
	}
	if domain.ClusterProtocol(nodes, domain.ProtocolAutoPause) < domain.ProtocolAutoPause {
		return fmt.Errorf("%w: auto-pause is available once every node runs the new version", domain.ErrClusterUpgrading)
	}
	return nil
}

func (s *Service) autoPauseEnabledInCluster(ctx context.Context) bool {
	return s.clusterAllowsAutoPause(ctx) == nil
}

func validateIdlePauseValue(d *time.Duration) error {
	if d != nil && *d < 0 {
		return fmt.Errorf("%w: idle_pause must not be negative", domain.ErrInvalidIdlePause)
	}
	return nil
}

func (s *Service) validateIdlePause(ctx context.Context, d *time.Duration) error {
	if d == nil {
		return nil
	}
	if err := s.clusterAllowsAutoPause(ctx); err != nil {
		return err
	}
	return validateIdlePauseValue(d)
}

// SetBaseIdlePause sets or clears the per-base idle auto-pause override.
// nil inherits the cluster setting, 0 disables auto-pause, >0 sets the timeout.
func (s *Service) SetBaseIdlePause(ctx context.Context, name domain.Name, idlePause *time.Duration) (domain.Base, error) {
	if err := s.clusterAllowsAutoPause(ctx); err != nil {
		return domain.Base{}, err
	}
	if err := validateIdlePauseValue(idlePause); err != nil {
		return domain.Base{}, err
	}
	if _, err := s.Store.GetBase(ctx, name); err != nil {
		return domain.Base{}, err
	}
	if err := s.Store.SetBaseIdlePause(ctx, name, idlePause); err != nil {
		return domain.Base{}, err
	}
	return s.Store.GetBase(ctx, name)
}

// SetBranchIdlePause sets or clears a branch's idle auto-pause override.
func (s *Service) SetBranchIdlePause(ctx context.Context, name domain.Name, idlePause *time.Duration) (domain.Branch, error) {
	if err := s.clusterAllowsAutoPause(ctx); err != nil {
		return domain.Branch{}, err
	}
	if err := validateIdlePauseValue(idlePause); err != nil {
		return domain.Branch{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	br, err := s.Store.GetBranch(ctx, name)
	if err != nil {
		return domain.Branch{}, err
	}
	if br.Status == domain.BranchDeleting {
		return br, fmt.Errorf("%w: branch %s is %s", domain.ErrConflict, br.Name, br.Status)
	}
	br.IdlePause = domain.CloneIdlePause(idlePause)
	return br, s.Store.PutBranch(ctx, br)
}

// TouchBranchConnection records the latest observed connection time for a branch.
func (s *Service) TouchBranchConnection(ctx context.Context, name domain.Name, at time.Time) error {
	if err := s.clusterAllowsAutoPause(ctx); err != nil {
		if errors.Is(err, domain.ErrClusterUpgrading) {
			return nil
		}
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	br, err := s.Store.GetBranch(ctx, name)
	if err != nil {
		return err
	}
	if br.LastConnectedAt != nil && !at.After(*br.LastConnectedAt) {
		return nil
	}
	t := at.UTC()
	br.LastConnectedAt = &t
	return s.Store.PutBranch(ctx, br)
}

// AutoPauseBranch stops an idle ready branch using the standard pause flow and
// marks PausedReason as "idle" with an optional lastConnectedAt timestamp.
func (s *Service) AutoPauseBranch(ctx context.Context, name domain.Name, lastConnectedAt *time.Time, report Reporter) (domain.Branch, error) {
	if err := s.clusterAllowsAutoPause(ctx); err != nil {
		return domain.Branch{}, err
	}
	br, err := s.transitionBranch(ctx, name, func(b domain.Branch) error {
		if err := b.CanPause(); err != nil {
			return err
		}
		if b.Record {
			return fmt.Errorf("%w: branch %s is recording history and cannot be auto-paused", domain.ErrConflict, b.Name)
		}
		if s.IsBranchBusy(b.Name) {
			return fmt.Errorf("%w: branch %s has an operation in progress", domain.ErrConflict, b.Name)
		}
		return nil
	}, domain.BranchPausing)
	if err != nil {
		return br, err
	}
	s.cancelStats(name)
	if lastConnectedAt != nil {
		t := lastConnectedAt.UTC()
		if br.LastConnectedAt == nil || t.After(*br.LastConnectedAt) {
			br.LastConnectedAt = &t
		}
	}
	return s.doPauseWithReason(ctx, br, domain.PausedReasonIdle, report)
}

// IsBranchBusy reports whether branch n currently has an in-memory operation
// (such as merge dry-run) preventing auto-pause.
func (s *Service) IsBranchBusy(n domain.Name) bool {
	s.dryRunMu.Lock()
	dry := s.mergingDryRun[n]
	s.dryRunMu.Unlock()
	return dry
}

// AutoPauseMonitor periodically inspects local ready branches on this node and
// auto-pauses those that have zero DB client connections and zero tunnel
// sessions for at least their effective idle_after duration.
type AutoPauseMonitor struct {
	Service          *Service
	DefaultIdleAfter func() time.Duration
	HasTunnel        func(branch string) bool
	IsBusy           func(branch string) bool
	PauseRunner      func(ctx context.Context, name domain.Name, run func(context.Context, Reporter) (domain.Branch, error)) (domain.Branch, error)
	OnAutoPause      func(br domain.Branch, idleAfter time.Duration)
	OnBranchChanged  func(name domain.Name)
	Logf             func(format string, args ...any)

	mu         sync.Mutex
	idleSince  map[domain.Name]time.Time
	lastActive map[domain.Name]time.Time
}

// NotifyReady resets the idle timer for a branch that just became ready
// (created, forked, reset, restored, or resumed) so it is not paused early.
func (m *AutoPauseMonitor) NotifyReady(name domain.Name, at time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.idleSince == nil {
		m.idleSince = map[domain.Name]time.Time{}
	}
	m.idleSince[name] = at
}

// TouchActivity marks client activity on name (e.g. an API SQL query),
// clearing its idle timer and updating lastActive.
func (m *AutoPauseMonitor) TouchActivity(name domain.Name, at time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastActive == nil {
		m.lastActive = map[domain.Name]time.Time{}
	}
	m.lastActive[name] = at
	delete(m.idleSince, name)
}

// CheckOnce scans all branches owned by this node and auto-pauses any branch
// that has been idle for at least its effective idle_after duration.
func (m *AutoPauseMonitor) CheckOnce(ctx context.Context) {
	if m == nil || m.Service == nil {
		return
	}
	if !m.Service.autoPauseEnabledInCluster(ctx) {
		return
	}
	branches, err := m.Service.Store.ListBranches(ctx)
	if err != nil {
		return
	}
	bases, err := m.baseMap(ctx)
	if err != nil {
		return
	}
	var clusterDefault time.Duration
	if m.DefaultIdleAfter != nil {
		clusterDefault = m.DefaultIdleAfter()
	}
	for _, br := range branches {
		if ctx.Err() != nil {
			return
		}
		m.checkBranch(ctx, br, bases[br.Base], clusterDefault)
	}
	m.pruneStale(branches)
}

func (m *AutoPauseMonitor) pruneStale(branches []domain.Branch) {
	seen := make(map[domain.Name]struct{}, len(branches))
	for _, br := range branches {
		seen[br.Name] = struct{}{}
	}
	m.mu.Lock()
	for k := range m.idleSince {
		if _, ok := seen[k]; !ok {
			delete(m.idleSince, k)
		}
	}
	for k := range m.lastActive {
		if _, ok := seen[k]; !ok {
			delete(m.lastActive, k)
		}
	}
	m.mu.Unlock()
}

func (m *AutoPauseMonitor) baseMap(ctx context.Context) (map[domain.Name]domain.Base, error) {
	list, err := m.Service.Store.ListBases(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[domain.Name]domain.Base, len(list))
	for _, b := range list {
		out[b.Name] = b
	}
	return out, nil
}

func (m *AutoPauseMonitor) clearState(name domain.Name) {
	m.mu.Lock()
	delete(m.idleSince, name)
	delete(m.lastActive, name)
	m.mu.Unlock()
}

func (m *AutoPauseMonitor) branchBusy(br domain.Branch) bool {
	if m.Service.IsBranchBusy(br.Name) {
		return true
	}
	return m.IsBusy != nil && m.IsBusy(br.Name.String())
}

func (m *AutoPauseMonitor) tunnelActive(br domain.Branch) bool {
	return m.HasTunnel != nil && m.HasTunnel(br.Name.String())
}

func (m *AutoPauseMonitor) checkBranch(ctx context.Context, br domain.Branch, base domain.Base, clusterDefault time.Duration) {
	if !m.Service.owns(br.Node) || br.Status != domain.BranchReady {
		m.clearState(br.Name)
		return
	}
	if br.Record || m.branchBusy(br) {
		m.NotifyReady(br.Name, m.Service.Clock())
		return
	}
	idleAfter := domain.EffectiveIdlePause(clusterDefault, base.IdlePause, br.IdlePause)
	if idleAfter <= 0 {
		m.clearState(br.Name)
		return
	}
	now := m.Service.Clock()
	if m.tunnelActive(br) {
		m.recordActive(ctx, br, now)
		return
	}
	conns, supported, err := m.countConnections(ctx, br)
	if err != nil {
		if m.Logf != nil && !errors.Is(err, context.Canceled) {
			m.Logf("auto-pause: count connections for %s: %v", br.Name, err)
		}
		return
	}
	if !supported {
		return
	}
	if conns > 0 {
		m.recordActive(ctx, br, now)
		return
	}
	m.handleIdle(ctx, br, now, idleAfter)
}

func (m *AutoPauseMonitor) countConnections(ctx context.Context, br domain.Branch) (int, bool, error) {
	srv, spec, err := m.Service.BranchServer(ctx, br)
	if err != nil {
		return 0, false, err
	}
	counter, ok := srv.(domain.ConnectionCounter)
	if !ok {
		return 0, false, nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, err := counter.ActiveClientConnections(qCtx, spec)
	return n, true, err
}

func (m *AutoPauseMonitor) recordActive(ctx context.Context, br domain.Branch, now time.Time) {
	m.TouchActivity(br.Name, now)
	if br.LastConnectedAt == nil || now.Sub(*br.LastConnectedAt) >= persistActiveEvery {
		if err := m.Service.TouchBranchConnection(ctx, br.Name, now); err == nil && m.OnBranchChanged != nil {
			m.OnBranchChanged(br.Name)
		}
	}
}

func (m *AutoPauseMonitor) handleIdle(ctx context.Context, br domain.Branch, now time.Time, idleAfter time.Duration) {
	idleStart, lastConn, becameIdle := m.markIdle(br.Name, now)
	if becameIdle && lastConn != nil && (br.LastConnectedAt == nil || lastConn.After(*br.LastConnectedAt)) {
		if err := m.Service.TouchBranchConnection(ctx, br.Name, *lastConn); err == nil && m.OnBranchChanged != nil {
			m.OnBranchChanged(br.Name)
		}
	}
	if now.Sub(idleStart) < idleAfter {
		return
	}
	// Re-check tunnel, busy status, and idle timer under m.mu right before stopping to close TOCTOU races.
	if m.tunnelActive(br) || m.branchBusy(br) {
		m.recordActive(ctx, br, m.Service.Clock())
		return
	}
	lastConn, stillIdle := m.confirmStillIdle(br.Name, idleAfter, m.Service.Clock())
	if !stillIdle {
		return
	}
	m.executeAutoPause(ctx, br, lastConn, idleAfter)
}

func (m *AutoPauseMonitor) executeAutoPause(ctx context.Context, br domain.Branch, lastConn *time.Time, idleAfter time.Duration) {
	runPause := func(pctx context.Context, report Reporter) (domain.Branch, error) {
		// Check Service.IsBranchBusy rather than m.branchBusy (ops.Active) because PauseRunner
		// already holds the active operation slot for this pause.
		if m.Service.IsBranchBusy(br.Name) || m.tunnelActive(br) {
			return domain.Branch{}, domain.ErrConflict
		}
		if conns, supported, err := m.countConnections(pctx, br); err != nil {
			return domain.Branch{}, err
		} else if supported && conns > 0 {
			m.recordActive(pctx, br, m.Service.Clock())
			return domain.Branch{}, domain.ErrConflict
		}
		if _, ok := m.confirmStillIdle(br.Name, idleAfter, m.Service.Clock()); !ok {
			return domain.Branch{}, domain.ErrConflict
		}
		return m.Service.AutoPauseBranch(pctx, br.Name, lastConn, report)
	}
	var paused domain.Branch
	var err error
	if m.PauseRunner != nil {
		paused, err = m.PauseRunner(ctx, br.Name, runPause)
	} else {
		paused, err = runPause(ctx, nil)
	}
	if err != nil {
		if !errors.Is(err, domain.ErrConflict) && !errors.Is(err, context.Canceled) && m.Logf != nil {
			m.Logf("auto-pause: pause %s: %v", br.Name, err)
		}
		return
	}
	m.clearState(br.Name)
	if m.OnBranchChanged != nil {
		m.OnBranchChanged(br.Name)
	}
	if m.OnAutoPause != nil {
		m.OnAutoPause(paused, idleAfter)
	}
}

func (m *AutoPauseMonitor) confirmStillIdle(name domain.Name, idleAfter time.Duration, now time.Time) (*time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	start, ok := m.idleSince[name]
	if !ok || now.Sub(start) < idleAfter {
		return nil, false
	}
	if la, ok := m.lastActive[name]; ok {
		cp := la
		return &cp, true
	}
	return nil, true
}

func (m *AutoPauseMonitor) markIdle(name domain.Name, now time.Time) (idleStart time.Time, lastConn *time.Time, becameIdle bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.idleSince == nil {
		m.idleSince = map[domain.Name]time.Time{}
	}
	if la, ok := m.lastActive[name]; ok {
		cp := la
		lastConn = &cp
	}
	start, ok := m.idleSince[name]
	if !ok {
		start = now
		if lastConn != nil && lastConn.After(start) {
			start = *lastConn
		}
		m.idleSince[name] = start
		becameIdle = true
	}
	return start, lastConn, becameIdle
}
