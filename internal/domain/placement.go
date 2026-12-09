package domain

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// ErrNoCapacity is returned when no node can take a new branch.
var ErrNoCapacity = errors.New("no node can take the branch")

// Placement chooses the node for a new branch: a node that is up, holds the
// base snapshot (Candidates) and has memory left, preferring the one with the
// fewest branches.
type Placement struct {
	Nodes      []Node
	Branches   []Branch
	Candidates []string
	// EngineBudget enables per-engine memory accounting (CacheMB + engine
	// overhead) even when CacheMB is 0 and Overheads is empty.
	EngineBudget bool
	// CacheMB is each branch's engine cache (branch.memory_mb). When set (or
	// when Overheads/EngineBudget is set), each running branch is estimated as
	// CacheMB plus its engine's overhead rather than a flat BranchMB.
	CacheMB int
	// Overheads overrides EngineOverheadMB per engine (from cluster settings).
	Overheads map[Engine]int
	// BranchMB is the legacy flat estimate used when CacheMB and Overheads are
	// unset (kept for existing tests and callers).
	BranchMB  int
	Now       time.Time
	DownAfter time.Duration
	// Want is a node the caller asked for; empty lets Choose decide.
	Want string
	// Distro is the distribution the base snapshot was made on, set for
	// engines whose data depends on the OS (see CollationBound): only nodes
	// of the same distribution qualify. Empty: any node.
	Distro string
	// Engine is the database engine the branch runs. For non-built-in engines,
	// only nodes with the corresponding runtime module loaded qualify.
	Engine Engine
}

// CollationBound reports whether an engine's data files depend on the
// operating system's collation libraries (glibc locale data, ICU). PostgreSQL
// uses them for text ordering, so indexes built on one distribution release
// can be wrong on another. MySQL ships its own collations in the runtime.
func CollationBound(e Engine) bool {
	spec, ok := DefaultRuntimes.Spec(e)
	return ok && spec.CollationBound
}

// SameDistro reports whether a node on have may run data made on want. A side
// that is not known (nodes of older versions do not report it) does not
// block: it cannot be shown to differ.
func SameDistro(want, have string) bool { return want == "" || have == "" || want == have }

// OriginDistro is the distribution a copy of snap of base must run on, or ""
// when the engine does not care or it is not known. It is the one recorded on
// the snapshot, else (for snapshots made before it was recorded) the one the
// base's node reports now.
func OriginDistro(base Base, snap BaseSnapshot, nodes []Node) string {
	if !CollationBound(base.Runtime.Engine) {
		return ""
	}
	if snap.Distro != "" {
		return snap.Distro
	}
	for _, n := range nodes {
		if n.Name == base.Node {
			return n.System.Distro
		}
	}
	return ""
}

// ErrEngineNotLoaded explains why a branch of an external engine cannot be
// placed on a node that has not loaded its runtime module. It is a conflict (HTTP 409).
func ErrEngineNotLoaded(node string, engine Engine) error {
	return fmt.Errorf("%w: node %s does not have runtime module %s loaded", ErrConflict, node, engine)
}

// ErrDistroMismatch explains why a PostgreSQL base cannot be used on a node
// of another distribution. It is a conflict (HTTP 409).
func ErrDistroMismatch(node, have, want string) error {
	return fmt.Errorf("%w: node %s runs %s but the PostgreSQL base was made on %s; "+
		"its data depends on the operating system's collation libraries (glibc locale data, ICU), "+
		"and a different release can leave text indexes corrupt or give wrong query results; "+
		"use a node running %s, or dump and reload the data into a base made on %s",
		ErrConflict, node, have, want, want, have)
}

// MemoryShare is the part of a node's memory branches may use; the rest is
// left to the OS and the ZFS ARC.
const MemoryShare = 0.75

// MinAvailReserveMB is the minimum host MemAvailable (in MiB) kept free for
// the OS and bursts after placing a new branch when Metrics are reported.
const MinAvailReserveMB = 256

// EngineUsage summarizes estimated memory used by running branches of one engine on a node.
type EngineUsage struct {
	Engine      Engine
	Count       int
	PerBranchMB int
	TotalMB     int
}

// NodeMemoryUsage summarizes estimated branch memory and reported available memory on a node.
type NodeMemoryUsage struct {
	TotalMB    int
	BudgetMB   float64
	ByEngine   []EngineUsage
	HasMetrics bool
	AvailMB    float64
}

func (p Placement) branchCost(e Engine) int {
	if p.EngineBudget || p.CacheMB > 0 || len(p.Overheads) > 0 {
		if oh, ok := p.Overheads[e]; ok {
			return max(p.CacheMB, 0) + max(oh, 0)
		}
		return max(p.CacheMB, 0) + EngineOverheadMB(e)
	}
	return max(p.BranchMB, 0)
}

func availableMB(m *Metrics) float64 {
	if m == nil || m.MemTotal == 0 {
		return 0
	}
	if m.MemUsed >= m.MemTotal {
		return 0
	}
	return float64(m.MemTotal-m.MemUsed) / (1 << 20)
}

// NodeUsage computes the per-engine estimated memory usage of running branches on n.
func (p Placement) NodeUsage(n Node) NodeMemoryUsage {
	counts := map[Engine]int{}
	for _, b := range p.Branches {
		if b.Status != BranchPaused && b.Node == n.Name {
			counts[b.Runtime.Engine]++
		}
	}
	engines := make([]Engine, 0, len(counts))
	for e := range counts {
		engines = append(engines, e)
	}
	sort.Slice(engines, func(i, j int) bool { return engines[i] < engines[j] })
	byEngine := make([]EngineUsage, 0, len(engines))
	total := 0
	for _, e := range engines {
		per := p.branchCost(e)
		sub := counts[e] * per
		total += sub
		byEngine = append(byEngine, EngineUsage{
			Engine:      e,
			Count:       counts[e],
			PerBranchMB: per,
			TotalMB:     sub,
		})
	}
	u := NodeMemoryUsage{
		TotalMB:  total,
		BudgetMB: n.BranchBudgetMB(),
		ByEngine: byEngine,
	}
	if n.Metrics != nil && n.Metrics.MemTotal > 0 {
		stale := !n.Metrics.Time.IsZero() && p.DownAfter > 0 && !p.Now.IsZero() && p.Now.Sub(n.Metrics.Time) > p.DownAfter
		if !stale {
			u.HasMetrics = true
			u.AvailMB = availableMB(n.Metrics)
		}
	}
	return u
}

func engineLabel(e Engine) string {
	if e == "" {
		return "other"
	}
	return string(e)
}

func formatEngineBreakdown(byEngine []EngineUsage) string {
	if len(byEngine) == 0 {
		return ""
	}
	parts := make([]string, len(byEngine))
	for i, u := range byEngine {
		parts[i] = fmt.Sprintf("%s: %d×%d MiB", engineLabel(u.Engine), u.Count, u.PerBranchMB)
	}
	return strings.Join(parts, ", ")
}

func (p Placement) memoryRejectReason(n Node, neededLabel string, neededMB int) string {
	if n.MemoryMB == 0 || neededMB <= 0 {
		return ""
	}
	u := p.NodeUsage(n)
	budgetMB := int(math.Floor(u.BudgetMB))
	breakdown := formatEngineBreakdown(u.ByEngine)
	usedPart := fmt.Sprintf("%d MiB used", u.TotalMB)
	if breakdown != "" {
		usedPart += " (" + breakdown + ")"
	}
	if u.TotalMB+neededMB > budgetMB {
		return fmt.Sprintf("%s: %s + %d MiB needed (%s) > %d MiB budget", n.Name, usedPart, neededMB, neededLabel, budgetMB)
	}
	if u.HasMetrics {
		availMB := int(math.Floor(u.AvailMB))
		if availMB < neededMB+MinAvailReserveMB {
			estDetail := fmt.Sprintf("%d MiB used", u.TotalMB)
			if breakdown != "" {
				estDetail += " [" + breakdown + "]"
			}
			return fmt.Sprintf("%s: %d MiB available < %d MiB needed (%s) + %d MiB reserve (estimate: %s / %d MiB budget)",
				n.Name, availMB, neededMB, neededLabel, MinAvailReserveMB, estDetail, budgetMB)
		}
	}
	return ""
}

func (p Placement) nodeRejectReason(n Node, hasSnapshot bool) string {
	if !hasSnapshot {
		return fmt.Sprintf("%s: lacks snapshot", n.Name)
	}
	if n.Down(p.Now, p.DownAfter) {
		return fmt.Sprintf("%s: down", n.Name)
	}
	return p.memoryRejectReason(n, engineLabel(p.Engine), p.branchCost(p.Engine))
}

func (p Placement) fits(n Node) bool {
	return p.nodeRejectReason(n, true) == ""
}

// BranchBudgetMB is the memory branch servers may use on the node: its
// memory minus the ZFS ARC cap, but never more than MemoryShare of it (so a
// smaller cap does not squeeze the OS). Nodes that do not report the cap get
// MemoryShare alone.
func (n Node) BranchBudgetMB() float64 {
	budget := float64(n.MemoryMB) * MemoryShare
	if n.ArcMaxMB > 0 {
		budget = min(budget, float64(n.MemoryMB)-float64(n.ArcMaxMB))
	}
	return max(budget, 0)
}

// running counts the branches whose server holds memory, by node. A paused
// branch keeps its data but runs nothing, so it takes no memory budget.
func (p Placement) running() map[string]int {
	count := map[string]int{}
	for _, b := range p.Branches {
		if b.Status != BranchPaused {
			count[b.Node]++
		}
	}
	return count
}

// CheckNode checks whether the named node is up and has memory left for one
// more running branch of p.Engine, returning ErrNoCapacity with a breakdown if not.
func (p Placement) CheckNode(name string) error {
	for _, n := range p.Nodes {
		if n.Name == name {
			if reason := p.nodeRejectReason(n, true); reason != "" {
				return fmt.Errorf("%w: %s", ErrNoCapacity, reason)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: node %s is unknown", ErrNoCapacity, name)
}

// CheckExtra checks whether the named node has memory budget and available
// memory for extraMB (used by multi-instance operations like branch merge).
// Unknown nodes or nodes without MemoryMB reported are permitted.
func (p Placement) CheckExtra(name string, extraMB int, label string) error {
	for _, n := range p.Nodes {
		if n.Name == name {
			if reason := p.memoryRejectReason(n, label, extraMB); reason != "" {
				return fmt.Errorf("%w: %s", ErrNoCapacity, reason)
			}
			return nil
		}
	}
	return nil
}

// NodeFits reports whether the named node is up and has memory left for one
// more running branch (a paused branch resuming on it, for example).
func (p Placement) NodeFits(name string) bool {
	return p.CheckNode(name) == nil
}

func filterPlacementNodes(ok []string, nodes map[string]Node, keep func(Node) bool) []string {
	var out []string
	for _, c := range ok {
		if keep(nodes[c]) {
			out = append(out, c)
		}
	}
	return out
}

func (p Placement) noCapacityError(nodes map[string]Node, cands map[string]bool) error {
	holders := strings.Join(p.Candidates, ", ")
	if p.Want != "" {
		reason := p.Want + ": unknown node"
		if n, found := nodes[p.Want]; found {
			reason = p.nodeRejectReason(n, cands[p.Want])
		}
		return fmt.Errorf("%w: node %s is down, full or lacks the snapshot (holders: %s): %s", ErrNoCapacity, p.Want, holders, reason)
	}
	var reasons []string
	for _, c := range p.Candidates {
		if n, found := nodes[c]; found {
			reasons = append(reasons, p.nodeRejectReason(n, true))
		} else {
			reasons = append(reasons, c+": unknown node")
		}
	}
	if len(reasons) == 0 {
		return fmt.Errorf("%w: every node holding the snapshot (%s) is down or full", ErrNoCapacity, holders)
	}
	return fmt.Errorf("%w: every node holding the snapshot (%s) is down or full: %s", ErrNoCapacity, holders, strings.Join(reasons, "; "))
}

func (p Placement) filterCompatNodes(ok []string, nodes map[string]Node) ([]string, error) {
	sound := filterPlacementNodes(ok, nodes, func(n Node) bool { return n.IDProblem == "" })
	if len(sound) == 0 && len(ok) > 0 {
		return nil, ErrNodeIDMismatch(ok[0], nodes[ok[0]].IDProblem)
	}
	ok = sound
	if p.Distro != "" {
		same := filterPlacementNodes(ok, nodes, func(n Node) bool { return SameDistro(p.Distro, n.System.Distro) })
		if len(same) == 0 && len(ok) > 0 {
			return nil, ErrDistroMismatch(ok[0], nodes[ok[0]].System.Distro, p.Distro)
		}
		ok = same
	}
	if p.Engine != "" && !IsBuiltinEngine(p.Engine) {
		have := filterPlacementNodes(ok, nodes, func(n Node) bool { return n.HasRuntimeModule(p.Engine) })
		if len(have) == 0 && len(ok) > 0 {
			return nil, ErrEngineNotLoaded(ok[0], p.Engine)
		}
		ok = have
	}
	return ok, nil
}

// Choose returns the chosen node's name.
func (p Placement) Choose() (string, error) {
	count := p.running()
	nodes := map[string]Node{}
	for _, n := range p.Nodes {
		nodes[n.Name] = n
	}
	cands := map[string]bool{}
	var ok []string
	for _, c := range p.Candidates {
		cands[c] = true
		if n, found := nodes[c]; found && p.fits(n) && (p.Want == "" || p.Want == c) {
			ok = append(ok, c)
		}
	}
	ok, err := p.filterCompatNodes(ok, nodes)
	if err != nil {
		return "", err
	}
	if len(ok) == 0 {
		return "", p.noCapacityError(nodes, cands)
	}
	sort.Slice(ok, func(i, j int) bool {
		if count[ok[i]] != count[ok[j]] {
			return count[ok[i]] < count[ok[j]]
		}
		return ok[i] < ok[j]
	})
	return ok[0], nil
}

// ErrInvalidReplicas is returned for a replica node list naming an unknown node.
var ErrInvalidReplicas = errors.New("invalid replica nodes")
