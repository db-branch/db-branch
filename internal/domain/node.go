package domain

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Node is one machine in the cluster.
type Node struct {
	Name string `json:"name"`
	// Address is the node-to-node API (host:7070).
	Address string `json:"address"`
	// RaftAddress is the Raft transport (host:7071).
	RaftAddress string `json:"raft_address"`
	// Host is what clients use to reach the node's database servers.
	Host     string    `json:"host"`
	Version  string    `json:"version"`
	LastSeen time.Time `json:"last_seen"`
	// PoolSize and PoolFree describe the ZFS pool in bytes.
	PoolSize uint64 `json:"pool_size"`
	PoolFree uint64 `json:"pool_free"`
	MemoryMB uint64 `json:"memory_mb"`
	// ArcMaxMB is the ZFS ARC cap in effect on the node (0: not reported, as
	// by older versions), and ArcProblem why the cap set for the cluster could
	// not be applied there.
	ArcMaxMB   uint64 `json:"arc_max_mb,omitempty"`
	ArcProblem string `json:"arc_problem,omitempty"`
	// Usage is the space each branch on the node uses, by branch name, so
	// every node can show it.
	Usage map[string]Usage `json:"usage,omitempty"`
	// BaseUsage is the space each base and replica on the node uses, by base name.
	BaseUsage map[string]Usage `json:"base_usage,omitempty"`
	// BranchAccess records the latest observed access time of branches on this node.
	BranchAccess map[string]time.Time `json:"branch_access,omitempty"`
	// Checkpoints is whether the node's storage supports branch checkpoints
	// (its own ZFS). Nodes from before checkpoints do not report it.
	Checkpoints bool `json:"checkpoints,omitempty"`
	// Protocol is the newest cluster protocol the node's binary speaks
	// (0 for binaries from before protocols were reported, meaning 1).
	Protocol int `json:"protocol,omitempty"`
	// Runtimes are the engine versions installed on the node.
	Runtimes []string `json:"runtimes,omitempty"`
	// Extensions maps runtime ("postgres@18.7") to installed PostgreSQL extensions on the node.
	Extensions map[string][]InstalledExtension `json:"extensions,omitempty"`
	// Modules are the modules the node's agent runs, as "name version".
	Modules []string `json:"modules,omitempty"`
	// RuntimeModules are the external runtime modules loaded on the node, as "rt-<engine> <version>".
	RuntimeModules []string `json:"runtime_modules,omitempty"`
	// Metrics is the node's latest performance sample.
	Metrics *Metrics `json:"metrics,omitempty"`
	// ModuleProblems are modules' last configuration errors (e.g. licence).
	ModuleProblems map[string]string `json:"module_problems,omitempty"`
	// System describes the node's OS, kernel and ZFS (empty for nodes of
	// versions that do not report it).
	System NodeSystem `json:"system,omitzero"`
	// ServiceIDs are the node's local db-branch uid/gid, and IDProblem how
	// they differ from the cluster's (empty: they match, or the node is of a
	// version that does not report it). Such a node takes no new branches.
	ServiceIDs ServiceIDs `json:"service_ids,omitzero"`
	IDProblem  string     `json:"id_problem,omitempty"`
}

// Unknown is what clients show for a system fact a node does not report.
const Unknown = "unknown"

// NodeSystem is what a node says about the system it runs on.
type NodeSystem struct {
	// Arch is the CPU architecture in Go notation ("amd64", "arm64").
	Arch string `json:"arch,omitempty"`
	// Distro is the distribution key, "<ID>-<VERSION_ID>" (e.g. ubuntu-26.04).
	Distro string `json:"distro,omitempty"`
	// OS is the distribution's pretty name (e.g. "Ubuntu 26.04.1 LTS").
	OS string `json:"os,omitempty"`
	// Kernel is the running kernel release (uname -r).
	Kernel string `json:"kernel,omitempty"`
	// ZFS is the ZFS version, with the kernel module's when it differs.
	ZFS string `json:"zfs,omitempty"`
}

// OrUnknown returns s with every fact the node did not report set to Unknown.
func (s NodeSystem) OrUnknown() NodeSystem {
	for _, f := range []*string{&s.Distro, &s.OS, &s.Kernel, &s.ZFS} {
		if *f == "" {
			*f = Unknown
		}
	}
	return s
}

// Usage is a dataset's space use in bytes (see DatasetInfo).
type Usage struct {
	Used       uint64 `json:"used"`
	Referenced uint64 `json:"referenced"`
	// Written is the space unique to the live dataset relative to its clone origin.
	Written uint64 `json:"written,omitempty"`
	// Snapshots is the space held by this dataset's snapshots and history lines.
	Snapshots uint64 `json:"snapshots,omitempty"`
}

// DiskBytes returns the actual disk space consumed (written + snapshots).
// For legacy nodes that only reported Used, it falls back to Used.
func (u Usage) DiskBytes() uint64 {
	if u.Written == 0 && u.Snapshots == 0 {
		return u.Used
	}
	return u.Written + u.Snapshots
}

// Down reports whether the node has not been heard from within timeout.
func (n Node) Down(now time.Time, timeout time.Duration) bool {
	return now.Sub(n.LastSeen) > timeout
}

// HasRuntimeModule reports whether n can host engine e (built-in engines are
// always available; external engines require a loaded runtime module). Pre-protocol-35
// nodes (0.4.5 and Protocol 34) never report RuntimeModules, so they are treated as
// compatible like other unreported node facts.
func (n Node) HasRuntimeModule(e Engine) bool {
	if IsBuiltinEngine(e) {
		return true
	}
	if n.RuntimeModuleVersion(e) != "" {
		return true
	}
	return n.Protocol >= ProtocolRuntimeModules && n.Protocol < ProtocolRuntimeModuleCluster
}

// RuntimeModuleVersion returns the loaded version of external engine e on n,
// or "" if not loaded.
func (n Node) RuntimeModuleVersion(e Engine) string {
	wantName := RuntimeModuleName(string(e))
	for _, entry := range n.RuntimeModules {
		name, ver, ok := strings.Cut(entry, " ")
		if ok && name == wantName && ver != "" {
			return ver
		}
	}
	return ""
}

// NodeStore records cluster members.
type NodeStore interface {
	PutNode(ctx context.Context, n Node) error
	ListNodes(ctx context.Context) ([]Node, error)
	DeleteNode(ctx context.Context, name string) error
}

// ProtocolJoinToken is the cluster protocol from which join tokens carry an
// expiration time and are consumed on first use through the Raft log.
const ProtocolJoinToken = 27

// ErrClusterUpgrading is returned for a change some cluster members cannot
// apply yet; it becomes possible once every node runs a newer version.
var ErrClusterUpgrading = errors.New("not every cluster node supports this yet; upgrade all nodes")

// ClusterProtocol is the protocol every member speaks: the lowest one.
func ClusterProtocol(nodes []Node, own int) int {
	if len(nodes) == 0 {
		return own
	}
	min := 0
	for _, n := range nodes {
		p := n.Protocol
		if p == 0 {
			p = 1
		}
		if min == 0 || p < min {
			min = p
		}
	}
	return min
}

// ErrNodeNotFound is returned when a request names a node (?node=) that is not
// a member of the cluster.
var ErrNodeNotFound = errors.New("node not found")

// ErrNoLeader is returned while the cluster has no leader to accept writes.
var ErrNoLeader = errors.New("no cluster leader")

// Metrics is one performance sample of a node.
type Metrics struct {
	Time time.Time `json:"time"`
	// CPU is the share of CPU time in use since the previous sample, 0-100.
	CPU   float64 `json:"cpu"`
	Load1 float64 `json:"load1"`
	// MemUsed is total minus available, in bytes.
	MemTotal uint64 `json:"mem_total"`
	MemUsed  uint64 `json:"mem_used"`
	// NetRx and NetTx are bytes per second over every interface but loopback.
	NetRx float64 `json:"net_rx"`
	NetTx float64 `json:"net_tx"`
	// ARC is the ZFS cache size in bytes (0 without ZFS).
	ARC uint64 `json:"arc"`
}
