package dbbranch

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
)

// Restoring a checkpoint (and resetting a branch that has checkpoints) swaps
// a clone in as the live dataset instead of rolling back, so the checkpoints
// taken since stay restorable:
//
//  1. record the intent on the history container (what to restore, which
//     line number the new data gets)
//  2. clone the checkpoint to history/<n>/new (not mounted)
//  3. stop the server
//  4. unmount the live dataset and rename it to history/<n>/<its line>
//  5. rename history/<n>/new to the live name, mount it
//  6. promote it, so the lines set aside are clones of it and can be destroyed
//  7. start the server, clear the intent, destroy lines without checkpoints
//
// Every step looks at what is on disk before it acts, so running the whole
// sequence again after a crash picks up where it stopped. The live dataset
// is missing only between steps 4 and 5, and the sequence always continues
// forward from there.

// What an intent does.
const (
	opRestore = "restore"
	opReset   = "reset"
)

// restoreIntent is the persistent record of a restore in progress.
type restoreIntent struct {
	Op string
	// Source is the snapshot name to clone.
	Source string
	// NewLine is the line number the restored data carries.
	NewLine int
	// Auto is the automatic checkpoint taken before the swap. A restore and a
	// reset take none: the state they replace is not saved (the user saves a
	// checkpoint first if it matters). Only a rollback after a failed upgrade
	// names one. "" for none.
	Auto string
	// Note is a module's: handed to AfterRestore once the data is in place.
	Note string
	// Runtime is what the restored data needs: the branch switches to it
	// when the data is swapped in (zero: unchanged).
	Runtime domain.RuntimeRef
}

// head is the checkpoint the restored data descends from.
func (in restoreIntent) head() string {
	if in.Op != opRestore {
		return ""
	}
	n, ok := domain.CheckpointOf(in.Source)
	if !ok {
		return "" // the creation state is no checkpoint
	}
	return n
}

func (s *Service) writeIntent(ctx context.Context, n domain.Name, in restoreIntent) error {
	return s.setHistoryProps(ctx, n, map[string]string{
		domain.PropOp: in.Op, domain.PropSource: in.Source, domain.PropNewLine: strconv.Itoa(in.NewLine),
		domain.PropAutoName: orNone(in.Auto), domain.PropNote: orNone(encodeNote(in.Note)),
		domain.PropRuntime: orNone(domain.RuntimeProp(in.Runtime)),
	})
}

// maxNote bounds a module's note (a zfs property holds 8 KiB once encoded).
const maxNote = 4096

// encodeNote writes a note as a zfs property value (the driver accepts only
// letters, digits and a few signs).
func encodeNote(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func decodeNote(v string) string {
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return "" // "-" (no note) and anything unreadable
	}
	return string(b)
}

// orNone stands for an empty value, which zfs cannot store.
func orNone(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (s *Service) readIntent(ctx context.Context, n domain.Name) (restoreIntent, bool, error) {
	if s.Lineage == nil {
		return restoreIntent{}, false, nil
	}
	root := s.historyRoot(n)
	ok, err := s.Storage.Exists(ctx, root)
	if err != nil || !ok {
		return restoreIntent{}, false, err
	}
	p, err := s.Lineage.Props(ctx, root)
	if err != nil {
		return restoreIntent{}, false, err
	}
	line, err := strconv.Atoi(p[domain.PropNewLine])
	if p[domain.PropOp] == "" || p[domain.PropSource] == "" || err != nil {
		return restoreIntent{}, false, nil
	}
	in := restoreIntent{Op: p[domain.PropOp], Source: p[domain.PropSource], NewLine: line, Auto: p[domain.PropAutoName]}
	if in.Auto == "-" {
		in.Auto = ""
	}
	in.Note = decodeNote(p[domain.PropNote])
	in.Runtime, _ = domain.ParseRuntimeProp(p[domain.PropRuntime])
	return in, true, nil
}

func (s *Service) clearIntent(ctx context.Context, n domain.Name) error {
	return s.unsetHistoryProps(ctx, n, domain.PropOp, domain.PropSource, domain.PropNewLine, domain.PropAutoName, domain.PropNote, domain.PropRuntime)
}

// RestoreCheckpoint sets the branch back to checkpoint name. The data as it
// is now is replaced and nothing saves it automatically: every checkpoint
// taken so far stays restorable, and a user who may need the current state
// takes a checkpoint first.
func (s *Service) RestoreCheckpoint(ctx context.Context, n domain.Name, name string, report Reporter) (domain.Branch, error) {
	return s.RestoreCheckpointWith(ctx, n, name, "", report)
}

// RestoreCheckpointWith is RestoreCheckpoint for a module: note is handed
// to its RestoreFinisher once the checkpoint's data is in place and before
// anyone can connect, so it can bring the branch forward from there. The name
// domain.ResetPoint restores the branch's creation state the same way (a
// restore, not a reset: the checkpoints are kept).
func (s *Service) RestoreCheckpointWith(ctx context.Context, n domain.Name, name, note string, report Reporter) (domain.Branch, error) {
	if len(note) > maxNote {
		return domain.Branch{}, fmt.Errorf("%w: the note of a restore is at most %d bytes", domain.ErrInvalidName, maxNote)
	}
	if err := s.requireLineage(); err != nil {
		return domain.Branch{}, err
	}
	if name != domain.ResetPoint {
		if _, err := domain.ParseCheckpointName(name); err != nil {
			return domain.Branch{}, err
		}
	}
	br, in, err := s.beginRestore(ctx, n, name, note)
	if err != nil {
		return br, err
	}
	s.cancelStats(n)
	if err := s.writeIntent(ctx, n, in); err != nil {
		br.Status = domain.BranchReady
		saveErr := s.saveBranch(ctx, br)
		if saveErr == nil && br.StatsUpdating {
			s.startBackgroundStats(br)
		}
		return br, errors.Join(err, saveErr)
	}
	return s.runRestore(ctx, br, in, report)
}

// beginRestore checks the request and marks the branch restoring.
func (s *Service) beginRestore(ctx context.Context, n domain.Name, name, note string) (domain.Branch, restoreIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	br, err := s.ownBranch(ctx, n)
	if err != nil {
		return br, restoreIntent{}, err
	}
	if err := br.CanRestore(); err != nil {
		return br, restoreIntent{}, err
	}
	if err := s.checkNotDryRun(n); err != nil {
		return br, restoreIntent{}, err
	}
	lines, err := s.family(ctx, n)
	if err != nil {
		return br, restoreIntent{}, err
	}
	source := domain.CheckpointSnapshot(name)
	found := false
	prop := ""
	if name == domain.ResetPoint {
		source = ResetSnapshot
		_, found = domain.FindSnapshot(lines, ResetSnapshot)
	} else {
		var info domain.SnapshotInfo
		_, info, found = domain.FindCheckpoint(lines, name)
		prop = info.Props[domain.PropRuntime]
	}
	if !found {
		return br, restoreIntent{}, fmt.Errorf("checkpoint %s of branch %s: %w", name, n, domain.ErrNotFound)
	}
	rt := s.runtimeOf(ctx, br, prop)
	if err := s.requireInstalled(ctx, rt); err != nil {
		return br, restoreIntent{}, err
	}
	in := restoreIntent{
		Op: opRestore, Source: source, NewLine: domain.NextLine(lines), Note: note, Runtime: rt,
	}
	br.Status = domain.BranchRestoring
	if err := s.Store.PutBranch(ctx, br); err != nil {
		return br, in, err
	}
	s.closeBranchTunnels(br.Name.String(), "branch_restored")
	return br, in, nil
}

// runRestore does the work of in and settles the branch: ready when it
// succeeds; back to ready with nothing changed when it failed before the
// swap began; failed (and finished on the next start) when it failed later.
func (s *Service) runRestore(ctx context.Context, br domain.Branch, in restoreIntent, report Reporter) (domain.Branch, error) {
	err := s.continueRestore(ctx, &br, in, report)
	if err != nil {
		if s.beforeSwap(ctx, br.Name, in) {
			return br, errors.Join(err, s.abortRestore(ctx, br, in))
		}
		return br, s.fail(ctx, br, fmt.Errorf("%s interrupted, it is finished when the agent restarts: %w", in.Op, err))
	}
	br.Status, br.Error = domain.BranchReady, ""
	br.StatsUpdating, br.StatsWarning = false, ""
	if in.Op == opReset {
		now := s.Clock()
		br.ResetAt = &now
	}
	if err := s.saveBranch(ctx, br); err != nil {
		return br, err
	}
	s.collectIfSettled(ctx, br.Name)
	return br, nil
}

// swapped reports whether the live dataset already holds the restored data.
func (s *Service) swapped(ctx context.Context, n domain.Name, in restoreIntent) (live, exists bool, err error) {
	ds := s.branchDataset(n)
	if exists, err = s.Storage.Exists(ctx, ds); err != nil || !exists {
		return false, exists, err
	}
	p, err := s.Lineage.Props(ctx, ds)
	return p[domain.PropLine] == strconv.Itoa(in.NewLine), true, err
}

// beforeSwap reports whether nothing has been moved yet.
func (s *Service) beforeSwap(ctx context.Context, n domain.Name, in restoreIntent) bool {
	done, exists, err := s.swapped(ctx, n, in)
	return err == nil && exists && !done
}

func (s *Service) finishDatasetSwap(ctx context.Context, br domain.Branch, liveDS string, newLine int, head string, report Reporter) error {
	if err := s.Lineage.SetProps(ctx, liveDS, map[string]string{"canmount": "on", domain.PropLine: strconv.Itoa(newLine)}); err != nil {
		return err
	}
	var err error
	if head != "" {
		err = s.Lineage.SetProps(ctx, liveDS, map[string]string{domain.PropHead: head})
	} else {
		err = s.Lineage.Unset(ctx, liveDS, domain.PropHead)
	}
	if err != nil {
		return err
	}
	if err := s.Lineage.Mount(ctx, liveDS); err != nil {
		return err
	}
	report.report("promoting")
	return s.promoteOwn(ctx, br.Name)
}

func (s *Service) continueRestore(ctx context.Context, brp *domain.Branch, in restoreIntent, report Reporter) error {
	br := *brp
	srv, err := s.server(br.Runtime)
	if err != nil {
		return err
	}
	liveDS := s.branchDataset(br.Name)
	done, exists, err := s.swapped(ctx, br.Name, in)
	if err != nil {
		return err
	}
	if !done {
		if err := s.setAside(ctx, br, in, srv, exists, report); err != nil {
			return err
		}
	}
	if err := s.finishDatasetSwap(ctx, br, liveDS, in.NewLine, in.head(), report); err != nil {
		return err
	}
	// The data is in place: the branch runs what the data needs from here on.
	if err := s.switchRuntime(ctx, &br, in); err != nil {
		return err
	}
	*brp = br
	spec, err := s.branchSpec(ctx, br, liveDS, false, false)
	if err != nil {
		return err
	}
	report.report("starting")
	if err := srv.PrepareClone(ctx, spec); err != nil {
		return err
	}
	if in.Note != "" && s.AfterRestore != nil {
		if err := s.finishRestore(ctx, br, in, srv, liveDS, report); err != nil {
			return err
		}
	}
	started := false
	if running, _ := srv.Running(ctx, spec); !running {
		if err := srv.Start(ctx, spec); err != nil {
			return err
		}
		started = true
	}
	stopIfStarted := func() {
		if started {
			_ = srv.Stop(context.WithoutCancel(ctx), spec, domain.StopImmediate)
		}
	}
	if err := s.putLoginRight(ctx, br, srv, spec); err != nil {
		stopIfStarted()
		return err
	}
	s.dropBranchTunnelUsers(ctx, srv, spec)
	if err := s.clearIntent(ctx, br.Name); err != nil {
		stopIfStarted()
		return err
	}
	s.collectLogged(ctx, br.Name)
	if in.Auto != "" {
		s.rotateAuto(ctx, br.Name)
	}
	return nil
}

// finishRestore runs a module's AfterRestore on the restored data with the
// server in maintenance mode (no network connections), then stops it so the
// normal start follows. It runs again after a crash: the module's work must
// be repeatable. The module's failure does not fail the restore (the branch
// holds the checkpoint's data); it is logged, and the module reports it.
func (s *Service) finishRestore(ctx context.Context, br domain.Branch, in restoreIntent, srv domain.DBServer, liveDS string, report Reporter) error {
	normal, err := s.branchSpec(ctx, br, liveDS, false, false)
	if err != nil {
		return err
	}
	if running, _ := srv.Running(ctx, normal); running {
		if err := s.stopServer(ctx, srv, normal); err != nil {
			return err
		}
	}
	maint, err := s.branchSpec(ctx, br, liveDS, true, false)
	if err != nil {
		return err
	}
	report.report("replaying")
	if err := srv.Start(ctx, maint); err != nil {
		return err
	}
	hookErr := s.AfterRestore(ctx, br, in.Note)
	if hookErr != nil && s.Logf != nil {
		s.Logf("branch %s: a module's work after the restore failed: %v", br.Name, hookErr)
	}
	return s.stopServer(context.WithoutCancel(ctx), srv, maint)
}

// stopServer stops cleanly, or at once when that is not possible.
func (s *Service) stopServer(ctx context.Context, srv domain.DBServer, spec domain.Server) error {
	if err := srv.Stop(ctx, spec, domain.StopClean); err != nil {
		return srv.Stop(ctx, spec, domain.StopImmediate)
	}
	return nil
}

// setAside is steps 2 to 5: clone, stop, (the automatic checkpoint of an upgrade's rollback), swap.
func (s *Service) setAside(ctx context.Context, br domain.Branch, in restoreIntent, srv domain.DBServer, liveExists bool, report Reporter) error {
	liveDS, pending := s.branchDataset(br.Name), s.pendingDataset(br.Name)
	havePending, err := s.Storage.Exists(ctx, pending)
	if err != nil {
		return err
	}
	if !havePending {
		report.report("cloning")
		lines, err := s.family(ctx, br.Name)
		if err != nil {
			return err
		}
		ds, ok := domain.FindSnapshot(lines, in.Source)
		if !ok {
			return fmt.Errorf("snapshot %s of branch %s: %w", in.Source, br.Name, domain.ErrNotFound)
		}
		props := map[string]string{}
		for k, v := range engineProps(br.Runtime) { // the clone does not keep its origin's properties
			props[k] = v
		}
		props["canmount"] = "off"
		props[domain.PropLine] = strconv.Itoa(in.NewLine)
		props[domain.PropFrom] = in.Source
		props[domain.PropParent] = strconv.Itoa(domain.SnapshotLine(lines, in.Source))
		if err := s.Lineage.CloneWith(ctx, domain.Snapshot{Dataset: ds, Name: in.Source}, pending, props); err != nil {
			return err
		}
	}
	// The clone does not keep the branch's quota. Best effort: ZFS refuses a
	// quota below what the data already references (a limit lowered or set
	// after the branch grew), and such a branch must still be restorable.
	if err := s.applyQuota(ctx, pending); err != nil && s.Logf != nil {
		s.Logf("branch %s: not setting the size limit on the restored data: %v", br.Name, err)
	}
	if liveExists {
		if err := s.hideLive(ctx, br, in, srv, report); err != nil {
			return err
		}
	}
	if !liveExists {
		report.report("swapping")
	}
	return s.Lineage.Rename(ctx, pending, liveDS)
}

// hideLive stops the server, takes the automatic checkpoint when the intent
// names one (a rollback after a failed upgrade) and moves the live dataset
// into the history container.
func (s *Service) hideLive(ctx context.Context, br domain.Branch, in restoreIntent, srv domain.DBServer, report Reporter) error {
	liveDS := s.branchDataset(br.Name)
	props, err := s.Lineage.Props(ctx, liveDS)
	if err != nil {
		return err
	}
	line := lineNumber(props)
	spec, err := s.spec(ctx, branchServerID(br.Name), liveDS, br.Runtime, br.Port)
	if err != nil {
		return err
	}
	report.report("stopping")
	if in.Op == opReset {
		// The state is thrown away, so there is no point in a clean shutdown.
		err = srv.Stop(ctx, spec, domain.StopImmediate)
	} else if err = srv.Stop(ctx, spec, domain.StopClean); err != nil {
		err = srv.Stop(ctx, spec, domain.StopImmediate)
	}
	if err != nil {
		return err
	}
	if in.Auto != "" {
		report.report("checkpointing")
		if err := s.ensureAuto(ctx, liveDS, in.Auto, props, br.Runtime); err != nil {
			return err
		}
	}
	report.report("swapping")
	if err := s.Lineage.SetProps(ctx, liveDS, map[string]string{"canmount": "off"}); err != nil {
		return err
	}
	return s.Lineage.Rename(ctx, liveDS, s.lineDataset(br.Name, line))
}

// ensureAuto takes the automatic checkpoint unless an earlier attempt did,
// and labels it either way.
func (s *Service) ensureAuto(ctx context.Context, dataset, name string, props map[string]string, rt domain.RuntimeRef) error {
	snaps, err := s.Lineage.SnapshotInfos(ctx, dataset)
	if err != nil {
		return err
	}
	snap := domain.Snapshot{Dataset: dataset, Name: domain.CheckpointSnapshot(name)}
	for _, x := range snaps {
		if x.Name == snap.Name {
			return s.labelCheckpoint(ctx, snap, props, true, rt)
		}
	}
	return s.takeCheckpoint(ctx, domain.Line{Dataset: dataset, Props: props}, name, true, rt)
}

// abortRestore undoes a restore that failed before anything was moved: the
// branch is as it was, running, and the half-made clone is gone.
func (s *Service) abortRestore(ctx context.Context, br domain.Branch, in restoreIntent) error {
	liveDS := s.branchDataset(br.Name)
	var errs []error
	if ok, err := s.Storage.Exists(ctx, s.pendingDataset(br.Name)); err != nil {
		errs = append(errs, err)
	} else if ok {
		errs = append(errs, s.Storage.Destroy(ctx, s.pendingDataset(br.Name)))
	}
	if in.Auto != "" {
		// Nothing was lost: it only saved the state the branch still has.
		_ = s.Storage.DestroySnapshot(ctx, domain.Snapshot{Dataset: liveDS, Name: domain.CheckpointSnapshot(in.Auto)})
	}
	errs = append(errs, s.Lineage.SetProps(ctx, liveDS, map[string]string{"canmount": "on"}), s.Lineage.Mount(ctx, liveDS), s.ensureRunning(ctx, br))
	if err := errors.Join(errs...); err != nil {
		// The intent stays: the restore is finished when the agent restarts.
		return s.fail(ctx, br, err)
	}
	if err := s.clearIntent(ctx, br.Name); err != nil {
		return s.fail(ctx, br, err)
	}
	br.Status, br.Error = domain.BranchReady, ""
	if err := s.saveBranch(ctx, br); err != nil {
		return err
	}
	if br.StatsUpdating {
		s.startBackgroundStats(br)
	}
	s.collectIfSettled(ctx, br.Name)
	return nil
}

// resumeRestore finishes a restore the agent was interrupted in.
func (s *Service) resumeRestore(ctx context.Context, br domain.Branch) error {
	in, ok, err := s.readIntent(ctx, br.Name)
	if err != nil {
		return err
	}
	if !ok {
		// Interrupted before anything was written: the branch is as it was.
		if err := s.ensureRunning(ctx, br); err != nil {
			return err
		}
		br.Status, br.Error = domain.BranchReady, ""
		if err := s.saveBranch(ctx, br); err != nil {
			return err
		}
		if br.StatsUpdating {
			s.startBackgroundStats(br)
		}
		s.collectIfSettled(ctx, br.Name)
		return nil
	}
	_, err = s.runRestore(ctx, br, in, nil)
	return err
}

// resumeFailedRestore finishes a restore that failed after the swap began:
// the branch is failed, but the intent is still recorded.
func (s *Service) resumeFailedRestore(ctx context.Context, br domain.Branch) error {
	in, ok, err := s.readIntent(ctx, br.Name)
	if err != nil {
		return err
	}
	if !ok {
		return s.retryRecorded(ctx, br)
	}
	_, err = s.runRestore(ctx, br, in, nil)
	return err
}

// retryRecorded starts a recorded branch that was left failed because the
// module that records was not there; once it is, the branch is ready again.
func (s *Service) retryRecorded(ctx context.Context, br domain.Branch) error {
	if !br.Record || !strings.HasPrefix(br.Error, ErrRecordRequired.Error()) {
		return nil
	}
	srv, spec, started, err := s.startServerIfDown(ctx, br)
	if err != nil {
		return err
	}
	stopIfStarted := func() {
		if started {
			_ = srv.Stop(context.WithoutCancel(ctx), spec, domain.StopImmediate)
		}
	}
	if err := s.releaseFreeze(ctx, br); err != nil {
		stopIfStarted()
		return err
	}
	if err := s.putLoginRight(ctx, br, srv, spec); err != nil {
		stopIfStarted()
		return err
	}
	s.dropBranchTunnelUsers(ctx, srv, spec)
	br.Status, br.Error = domain.BranchReady, ""
	if err := s.saveBranch(ctx, br); err != nil {
		stopIfStarted()
		return err
	}
	return nil
}

// resetBySwap decides how to reset: by rolling back when the live dataset has
// only its reset point, else (it holds checkpoints, or the reset point lives
// on a line set aside) by swapping a clone of the reset point in, which keeps
// the checkpoints. An interrupted swap is resumed.
func (s *Service) resetBySwap(ctx context.Context, br domain.Branch) (restoreIntent, bool, error) {
	if s.Lineage == nil {
		return restoreIntent{}, false, nil
	}
	if in, ok, err := s.readIntent(ctx, br.Name); err != nil || (ok && in.Op == opReset) {
		return in, ok, err
	}
	lines, err := s.family(ctx, br.Name)
	if err != nil {
		return restoreIntent{}, false, err
	}
	if l, ok := liveOf(lines); ok && len(l.Snapshots) == 1 && l.Snapshots[0].Name == ResetSnapshot {
		return restoreIntent{}, false, nil
	}
	in := restoreIntent{Op: opReset, Source: ResetSnapshot, NewLine: domain.NextLine(lines), Runtime: s.runtimeOf(ctx, br, "")}
	if err := s.requireInstalled(ctx, in.Runtime); err != nil {
		return in, false, err
	}
	return in, true, s.writeIntent(ctx, br.Name, in)
}

// promoteOwn promotes the live dataset for as long as it was cloned from one
// of the branch's own lines, so that it owns the whole history and every
// line set aside is a clone of it (and can be destroyed on its own). It never
// promotes across the branch's own boundary: a live dataset cloned from its
// base keeps that origin, or the base would become a clone of the branch.
func (s *Service) promoteOwn(ctx context.Context, n domain.Name) error {
	liveDS, own := s.branchDataset(n), s.historyRoot(n)+"/"
	for range 1024 {
		origin, err := s.Lineage.Origin(ctx, liveDS)
		if err != nil || !strings.HasPrefix(origin, own) {
			return err
		}
		if err := s.Lineage.Promote(ctx, liveDS); err != nil {
			return err
		}
	}
	return fmt.Errorf("promoting %s: its origin chain does not end", liveDS)
}
