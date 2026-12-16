package dbbranch

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

// Checkpoints are ZFS snapshots of a branch's live dataset, taken while the
// server runs. Layout, per branch x:
//
//	<pool>/db-branch/branches/x       the live dataset (the server's data directory)
//	<pool>/db-branch/history/x        container for the branch's other lines (no mount)
//	<pool>/db-branch/history/x/<n>    a line set aside by a restore, kept for its checkpoints
//	<pool>/db-branch/history/x/new    the clone of a restore that is being swapped in
//
// A branch that never took a checkpoint has only the live dataset, as before.

func (s *Service) historyRoot(n domain.Name) string {
	return s.Pool + "/db-branch/history/" + n.String()
}

func (s *Service) setHistoryProps(ctx context.Context, n domain.Name, props map[string]string) error {
	root := s.historyRoot(n)
	ok, err := s.Storage.Exists(ctx, root)
	if err != nil {
		return err
	}
	if !ok {
		if err := s.Storage.Create(ctx, root, map[string]string{"canmount": "off"}); err != nil {
			return err
		}
	}
	return s.Lineage.SetProps(ctx, root, props)
}

func (s *Service) unsetHistoryProps(ctx context.Context, n domain.Name, keys ...string) error {
	if s.Lineage == nil {
		return nil
	}
	root := s.historyRoot(n)
	ok, err := s.Storage.Exists(ctx, root)
	if err != nil || !ok {
		return err
	}
	return s.Lineage.Unset(ctx, root, keys...)
}

func (s *Service) lineDataset(n domain.Name, line int) string {
	return s.historyRoot(n) + "/" + strconv.Itoa(line)
}

func (s *Service) pendingDataset(n domain.Name) string { return s.historyRoot(n) + "/new" }

func (s *Service) maxCheckpoints() int {
	if s.MaxCheckpoints != nil {
		return s.MaxCheckpoints()
	}
	return domain.DefaultMaxCheckpoints
}

// CheckpointsAvailable reports whether this node's storage supports
// checkpoints (its own ZFS, not module or shared storage).
func (s *Service) CheckpointsAvailable() bool { return s.Lineage != nil }

func (s *Service) requireLineage() error {
	if s.Lineage == nil {
		return domain.ErrCheckpointsUnavailable
	}
	return nil
}

// ownBranch returns the branch this node holds.
func (s *Service) ownBranch(ctx context.Context, n domain.Name) (domain.Branch, error) {
	br, err := s.Store.GetBranch(ctx, n)
	if err != nil {
		return br, err
	}
	return br, s.checkOwner("branch", br.Name, br.Node)
}

func (s *Service) readLine(ctx context.Context, dataset string) (domain.Line, error) {
	props, err := s.Lineage.Props(ctx, dataset)
	if err != nil {
		return domain.Line{}, err
	}
	snaps, err := s.Lineage.SnapshotInfos(ctx, dataset)
	return domain.Line{Dataset: dataset, Props: props, Snapshots: snaps}, err
}

// family reads the live dataset and every line set aside for branch n.
func (s *Service) family(ctx context.Context, n domain.Name) ([]domain.Line, error) {
	var lines []domain.Line
	liveDS := s.branchDataset(n)
	live, err := s.Storage.Exists(ctx, liveDS)
	if err != nil {
		return nil, err
	}
	if live {
		l, err := s.readLine(ctx, liveDS)
		if err != nil {
			return nil, err
		}
		l.Live = true
		lines = append(lines, l)
	}
	root := s.historyRoot(n)
	ok, err := s.Storage.Exists(ctx, root)
	if err != nil || !ok {
		return lines, err
	}
	names, err := s.Lineage.Datasets(ctx, root)
	if err != nil {
		return nil, err
	}
	for _, ds := range names {
		l, err := s.readLine(ctx, ds)
		if err != nil {
			return nil, err
		}
		l.Pending = ds == s.pendingDataset(n)
		lines = append(lines, l)
	}
	return lines, nil
}

func liveOf(lines []domain.Line) (domain.Line, bool) {
	for _, l := range lines {
		if l.Live {
			return l, true
		}
	}
	return domain.Line{}, false
}

func lineNumber(props map[string]string) int {
	n, _ := strconv.Atoi(props[domain.PropLine])
	return n
}

// ListCheckpoints returns the checkpoints of every line of branch n, oldest first.
func (s *Service) ListCheckpoints(ctx context.Context, n domain.Name) ([]domain.Checkpoint, error) {
	if err := s.requireLineage(); err != nil {
		return nil, err
	}
	if _, err := s.ownBranch(ctx, n); err != nil {
		return nil, err
	}
	lines, err := s.family(ctx, n)
	if err != nil {
		return nil, err
	}
	head := ""
	if l, ok := liveOf(lines); ok {
		head = l.Props[domain.PropHead]
	}
	return domain.ListCheckpoints(lines, head), nil
}

// CheckpointGraph returns the checkpoints and the structure of the lines
// they are on: which line is live, and from which line and checkpoint each
// other line was restored.
func (s *Service) CheckpointGraph(ctx context.Context, n domain.Name) (domain.Graph, error) {
	if err := s.requireLineage(); err != nil {
		return domain.Graph{}, err
	}
	if _, err := s.ownBranch(ctx, n); err != nil {
		return domain.Graph{}, err
	}
	lines, err := s.family(ctx, n)
	if err != nil {
		return domain.Graph{}, err
	}
	head, live := "", 0
	if l, ok := liveOf(lines); ok {
		head, live = l.Props[domain.PropHead], lineNumber(l.Props)
	}
	return domain.Graph{Checkpoints: domain.ListCheckpoints(lines, head), Lines: domain.LineViews(lines), Live: live, Head: head}, nil
}

// CreateCheckpoint takes a checkpoint of the running branch. The server
// keeps running: the data directory and its write-ahead log are in one
// dataset, so the snapshot is what a crash would leave, which the database
// recovers from at once. An empty name is chosen from the time.
func (s *Service) CreateCheckpoint(ctx context.Context, n domain.Name, name string) (domain.Checkpoint, error) {
	if err := s.requireLineage(); err != nil {
		return domain.Checkpoint{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	br, err := s.ownBranch(ctx, n)
	if err != nil {
		return domain.Checkpoint{}, err
	}
	if err := br.CanCheckpoint(); err != nil {
		return domain.Checkpoint{}, err
	}
	if err := s.checkNotDryRun(n); err != nil {
		return domain.Checkpoint{}, err
	}
	if err := s.checkPoolRoom(ctx); err != nil {
		return domain.Checkpoint{}, err
	}
	if _, err := s.CheckDiskQuota(ctx, br.Owner, s.effectiveTeam(ctx, br.Owner, br.OwnerTeam), br.Name.String()); err != nil {
		return domain.Checkpoint{}, err
	}
	lines, err := s.family(ctx, n)
	if err != nil {
		return domain.Checkpoint{}, err
	}
	if name == "" {
		name = domain.UniqueCheckpointName(lines, domain.DefaultCheckpointName(s.Clock()))
	} else if name, err = domain.ParseCheckpointName(name); err != nil {
		return domain.Checkpoint{}, err
	}
	if _, _, taken := domain.FindCheckpoint(lines, name); taken {
		return domain.Checkpoint{}, fmt.Errorf("checkpoint %s of branch %s: %w", name, n, domain.ErrAlreadyExists)
	}
	if err := domain.CheckLimit(n.String(), domain.CountManual(domain.ListCheckpoints(lines, "")), s.maxCheckpoints()); err != nil {
		return domain.Checkpoint{}, err
	}
	liveLine, ok := liveOf(lines)
	if !ok {
		return domain.Checkpoint{}, fmt.Errorf("branch %s: %w: its dataset is missing", n, domain.ErrNotFound)
	}
	if err := s.withLiveFreeze(ctx, br, liveLine.Dataset, func() error {
		s.flushCheckpoint(ctx, br, liveLine.Dataset)
		return s.takeCheckpoint(ctx, liveLine, name, false, br.Runtime)
	}); err != nil {
		return domain.Checkpoint{}, err
	}
	if err := s.Lineage.SetProps(ctx, liveLine.Dataset, map[string]string{domain.PropHead: name}); err != nil {
		return domain.Checkpoint{}, err
	}
	lines, err = s.family(ctx, n)
	if err != nil {
		return domain.Checkpoint{}, err
	}
	for _, c := range domain.ListCheckpoints(lines, name) {
		if c.Name == name {
			return c, nil
		}
	}
	return domain.Checkpoint{}, fmt.Errorf("checkpoint %s: %w", name, domain.ErrNotFound)
}

// takeCheckpoint snapshots line's dataset as checkpoint name and records the
// line it belongs to. A snapshot that was made but cannot be labelled is removed.
func (s *Service) takeCheckpoint(ctx context.Context, line domain.Line, name string, auto bool, rt domain.RuntimeRef) error {
	snap := domain.Snapshot{Dataset: line.Dataset, Name: domain.CheckpointSnapshot(name)}
	if err := s.Storage.Snapshot(ctx, snap); err != nil {
		return err
	}
	return s.labelCheckpoint(ctx, snap, line.Props, auto, rt)
}

const defaultCheckpointFlushTimeout = 30 * time.Second

func (s *Service) checkpointFlushTimeout() time.Duration {
	if s.CheckpointFlushTimeout > 0 {
		return s.CheckpointFlushTimeout
	}
	return defaultCheckpointFlushTimeout
}

// flushCheckpoint runs PostgreSQL CHECKPOINT before a live ZFS snapshot so
// restoring the snapshot replays minimal WAL. Any failure (connection error,
// permissions, timeout) is logged as a warning and never aborts the snapshot.
// MySQL/MariaDB and non-running branches are left untouched.
func (s *Service) flushCheckpoint(ctx context.Context, br domain.Branch, dataset string) {
	if br.Runtime.Engine != domain.Postgres || br.Status != domain.BranchReady {
		return
	}
	srv, err := s.server(br.Runtime)
	if err != nil {
		s.logf("branch %s: skipping pre-checkpoint CHECKPOINT: %v", br.Name, err)
		return
	}
	lc, ok := srv.(domain.LiveCheckpointer)
	if !ok {
		return
	}
	spec, err := s.spec(ctx, branchServerID(br.Name), dataset, br.Runtime, br.Port)
	if err != nil {
		s.logf("branch %s: skipping pre-checkpoint CHECKPOINT: %v", br.Name, err)
		return
	}
	flushCtx, cancel := context.WithTimeout(ctx, s.checkpointFlushTimeout())
	defer cancel()
	if err := lc.FlushCheckpoint(flushCtx, spec); err != nil {
		s.logf("branch %s: pre-checkpoint CHECKPOINT failed (continuing with snapshot): %v", br.Name, err)
	}
}

// labelCheckpoint records on the snapshot the runtime the branch ran, the line it belongs to, and where
// that line came from: a line that a later restore promotes away loses its
// dataset, and the checkpoints are all that is left to draw it from.
func (s *Service) labelCheckpoint(ctx context.Context, snap domain.Snapshot, lineProps map[string]string, auto bool, rt domain.RuntimeRef) error {
	flag := "off"
	if auto {
		flag = "on"
	}
	props := map[string]string{domain.PropLine: strconv.Itoa(lineNumber(lineProps)), domain.PropAuto: flag}
	if rt != (domain.RuntimeRef{}) {
		props[domain.PropRuntime] = domain.RuntimeProp(rt)
	}
	for _, k := range []string{domain.PropFrom, domain.PropParent} {
		if v := lineProps[k]; v != "" {
			props[k] = v
		}
	}
	if err := s.Lineage.SetProps(ctx, snap.String(), props); err != nil {
		return errors.Join(err, s.Storage.DestroySnapshot(ctx, snap))
	}
	return nil
}

// DeleteCheckpoint removes one checkpoint. Other checkpoints are untouched.
// A checkpoint a restored line was cloned from cannot be destroyed while that
// line lives; it is renamed out of sight and destroyed with the line.
func (s *Service) DeleteCheckpoint(ctx context.Context, n domain.Name, name string) error {
	if err := s.requireLineage(); err != nil {
		return err
	}
	if _, err := domain.ParseCheckpointName(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	br, err := s.ownBranch(ctx, n)
	if err != nil {
		return err
	}
	if err := br.CanCheckpoint(); err != nil {
		return err
	}
	if err := s.checkNotDryRun(n); err != nil {
		return err
	}
	return s.deleteCheckpointLocked(ctx, n, name)
}

// deleteCheckpointLocked is DeleteCheckpoint without the checks of the
// branch's state; the caller holds s.mu.
func (s *Service) deleteCheckpointLocked(ctx context.Context, n domain.Name, name string) error {
	lines, err := s.family(ctx, n)
	if err != nil {
		return err
	}
	ds, info, ok := domain.FindCheckpoint(lines, name)
	if !ok {
		return fmt.Errorf("checkpoint %s of branch %s: %w", name, n, domain.ErrNotFound)
	}
	snap := domain.Snapshot{Dataset: ds, Name: info.Name}
	if len(info.Clones) > 0 {
		err = s.Lineage.RenameSnapshot(ctx, snap, fmt.Sprintf("%s%d", domain.GonePrefix, s.Clock().UnixNano()))
	} else {
		err = s.Storage.DestroySnapshot(ctx, snap)
	}
	if err != nil {
		return err
	}
	s.collectLogged(ctx, n)
	return nil
}

// rotateAuto keeps the newest domain.MaxAutoCheckpoints automatic
// checkpoints of branch n and deletes the older ones the normal way (lines
// and garbage are handled there). It never fails a restore: a problem is
// logged and the next restore tries again.
func (s *Service) rotateAuto(ctx context.Context, n domain.Name) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines, err := s.family(ctx, n)
	if err != nil {
		s.logf("branch %s: rotating automatic checkpoints: %v", n, err)
		return
	}
	for _, c := range domain.AutoToRotate(domain.ListCheckpoints(lines, ""), domain.MaxAutoCheckpoints) {
		if err := s.deleteCheckpointLocked(ctx, n, c.Name); err != nil {
			s.logf("branch %s: deleting old automatic checkpoint %s: %v", n, c.Name, err)
			return
		}
	}
}

func (s *Service) collectLogged(ctx context.Context, n domain.Name) {
	if err := s.collect(ctx, n); err != nil && s.Logf != nil {
		s.Logf("branch %s: cleaning up checkpoints: %v", n, err)
	}
}

// collect destroys the lines that hold no checkpoint any more and the
// deleted checkpoints (and orphaned fork snapshots) nothing depends on.
// Removing a line can free what it was cloned from, so it repeats until nothing
// is left.
func (s *Service) collect(ctx context.Context, n domain.Name) error {
	for range 64 {
		lines, err := s.family(ctx, n)
		if err != nil {
			return err
		}
		g := domain.Garbage(lines)
		g.Snapshots = append(g.Snapshots, s.orphanedForkSnapshots(ctx, lines, g.Datasets)...)
		g.Snapshots = append(g.Snapshots, s.orphanedMergeSnapshots(ctx, n, lines, g.Datasets)...)
		if len(g.Snapshots)+len(g.Datasets) == 0 {
			return s.dropEmptyRoot(ctx, n, lines)
		}
		for _, snap := range g.Snapshots {
			if err := s.Storage.DestroySnapshot(ctx, snap); err != nil {
				return err
			}
		}
		for _, ds := range g.Datasets {
			if err := s.Storage.Destroy(ctx, ds); err != nil {
				return err
			}
		}
	}
	return nil
}

// orphanedForkSnapshots finds uncloned fork-<child> snapshots whose child
// branch no longer exists in Store (for instance when the child was deleted
// while the parent was upgrading or restoring).
func (s *Service) orphanedForkSnapshots(ctx context.Context, lines []domain.Line, dropping []string) []domain.Snapshot {
	dropSet := make(map[string]bool, len(dropping))
	for _, ds := range dropping {
		dropSet[ds] = true
	}
	var out []domain.Snapshot
	for _, l := range lines {
		if l.Pending || dropSet[l.Dataset] {
			continue
		}
		for _, sn := range l.Snapshots {
			if !domain.IsForkSnapshot(sn.Name) || len(sn.Clones) > 0 {
				continue
			}
			childName, err := domain.ParseName(strings.TrimPrefix(sn.Name, domain.ForkPrefix))
			if err != nil {
				continue
			}
			if _, err := s.Store.GetBranch(ctx, childName); errors.Is(err, domain.ErrNotFound) {
				out = append(out, domain.Snapshot{Dataset: l.Dataset, Name: sn.Name})
			}
		}
	}
	return out
}

// dropEmptyRoot removes the history container once no line is left in it.
func (s *Service) dropEmptyRoot(ctx context.Context, n domain.Name, lines []domain.Line) error {
	root := s.historyRoot(n)
	for _, l := range lines {
		if !l.Live {
			return nil
		}
	}
	ok, err := s.Storage.Exists(ctx, root)
	if err != nil || !ok {
		return err
	}
	if _, pending, err := s.readIntent(ctx, n); err != nil || pending {
		return err
	}
	if _, upgrading, err := s.readUpgradeIntent(ctx, n); err != nil || upgrading {
		return err
	}
	if _, merging, err := s.readMergeIntent(ctx, n); err != nil || merging {
		return err
	}
	return s.Storage.Destroy(ctx, root)
}

// destroyBranchData removes everything a branch owns on this node: the live
// dataset, every line set aside, the restore in progress and all checkpoints.
// Datasets are destroyed one by one, clones before the datasets they were
// cloned from, so no zfs destroy -R is needed; it refuses when a snapshot of
// the branch has a clone elsewhere.
func (s *Service) destroyBranchData(ctx context.Context, n domain.Name) error {
	if s.Lineage == nil {
		return s.destroyIfExists(ctx, s.branchDataset(n))
	}
	lines, err := s.family(ctx, n)
	if err != nil {
		return err
	}
	order, err := domain.DestroyOrder(lines)
	if err != nil {
		return err
	}
	for _, ds := range order {
		if err := s.Storage.Destroy(ctx, ds); err != nil {
			return err
		}
	}
	root := s.historyRoot(n)
	ok, err := s.Storage.Exists(ctx, root)
	if err != nil || !ok {
		return err
	}
	return s.Storage.Destroy(ctx, root)
}

// historyUsage adds the space of the lines set aside to a branch's own.
func (s *Service) historyUsage(ctx context.Context, n domain.Name, info domain.DatasetInfo) domain.DatasetInfo {
	if s.Lineage == nil {
		return info
	}
	root := s.historyRoot(n)
	if ok, err := s.Storage.Exists(ctx, root); err != nil || !ok {
		return info
	}
	if h, err := s.Storage.Info(ctx, root); err == nil {
		info.Used += h.Used
	}
	return info
}
