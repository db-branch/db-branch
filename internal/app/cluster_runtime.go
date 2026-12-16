package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/artifact"
	"github.com/db-branch/db-branch/internal/infrastructure/clusterpki"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/interface/nodeapi"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/membership"
	"github.com/db-branch/db-branch/internal/usecase/operation"
)

// clusterRuntime is the agent's view of the cluster.
type clusterRuntime struct {
	store  *raftstore.Store
	ca     *clusterpki.CA
	self   ClusterConfig
	server *http.Server
	cfg    config.Config
	pool   string
	client *nodeapi.Client
	// changes carries applied commands from Raft to publish.
	changes chan raftstore.Command
	// runtimes lists this node's engines for the heartbeat. Optional.
	runtimes func(ctx context.Context) []string
	// extensions lists installed PostgreSQL extensions per runtime for heartbeat. Optional.
	extensions func(ctx context.Context) map[string][]domain.InstalledExtension
	// flushRevocations replicates logouts held in memory while upgrading. Optional.
	flushRevocations func() error
	// kick asks for a heartbeat now.
	kick chan struct{}
	// replicate asks for a replication pass now.
	replicate chan struct{}
	// syncRuntimes asks for a runtime check now.
	syncRuntimes chan struct{}
	// joinFailed is closed once when joinAsMember hits a permanent failure
	// (e.g. duplicate node name), broadcasting joinErrVal to every waiter.
	joinFailOnce sync.Once
	joinFailed   chan struct{}
	joinErrVal   error
	// checkpoints is whether this node's storage supports checkpoints, for the heartbeat.
	checkpoints bool
	// modules are the modules this agent runs, for the heartbeat.
	modules          []string
	modulesFn        func() []string
	runtimeModules   []string
	runtimeModulesFn func() []string
	// moduleChanged is called when the recorded modules change. Optional.
	moduleChanged func()
	// problems returns this node's module problems for the heartbeat. Optional.
	problems func() map[string]string
	// arc returns the ZFS ARC cap in effect (MB) and why the setting could
	// not be applied. Optional.
	arc func() (uint64, string)
	// metrics returns the latest performance sample for the heartbeat. Optional.
	metrics func() *domain.Metrics
	// system returns the node's OS, kernel and ZFS version for the heartbeat.
	// Optional.
	system func(context.Context) domain.NodeSystem
	// usageSnapshot returns cached branch usage, base usage, and branch access times.
	usageSnapshot func() (branches, bases map[string]domain.Usage, access map[string]time.Time, collectedAt time.Time)
}

func (c *clusterRuntime) leaderAddr() (string, error) {
	id, _ := c.store.Leader()
	n, ok := c.store.State().Nodes[id]
	if id == "" || !ok || n.Address == "" {
		return "", domain.ErrNoLeader
	}
	return n.Address, nil
}

// fetchArtifact gets a runtime archive from the leader; the leader itself
// downloads from upstream.
func (c *clusterRuntime) fetchArtifact(ctx context.Context, a domain.Artifact) (io.ReadCloser, error) {
	if c.store.IsLeader() {
		return nil, artifact.ErrUseURL
	}
	addr, err := c.leaderAddr()
	if err != nil {
		return nil, fmt.Errorf("fetch %s from the leader: %w", a.Ref, err)
	}
	if a.Extension != "" {
		return c.client.OpenExtensionArtifact(ctx, addr, a.Ref, a.Extension, a.Arch, a.Part)
	}
	return c.client.OpenArtifact(ctx, addr, a.Ref, a.Arch, a.Part)
}

// fetchModuleArtifact downloads a cluster-synced runtime module archive from
// the leader so followers do not need outbound GitHub access.
func (c *clusterRuntime) fetchModuleArtifact(ctx context.Context, name, version, arch string) (io.ReadCloser, error) {
	if c.store.IsLeader() {
		return nil, artifact.ErrUseURL
	}
	addr, err := c.leaderAddr()
	if err != nil {
		return nil, fmt.Errorf("fetch module %s %s from the leader: %w", name, version, err)
	}
	return c.client.OpenModuleArtifact(ctx, addr, name, version, arch)
}

func (c *clusterRuntime) resolveArtifact(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
	addr, err := c.leaderAddr()
	if err != nil {
		return nil, fmt.Errorf("resolve %s on the leader: %w", ref, err)
	}
	return c.client.ResolveArtifact(ctx, addr, ref, platform)
}

func (c *clusterRuntime) resolveExtension(ctx context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error) {
	addr, err := c.leaderAddr()
	if err != nil {
		return nil, "", fmt.Errorf("resolve %s/%s on the leader: %w", ref, extName, err)
	}
	return c.client.ResolveExtension(ctx, addr, ref, extName, platform)
}

// PutRuntimeArtifacts records resolved upstream artifacts in Raft.
func (c *clusterRuntime) PutRuntimeArtifacts(ctx context.Context, ref domain.RuntimeRef, platform string, arts []domain.Artifact) error {
	return c.store.PutRuntimeArtifacts(ctx, ref, platform, arts)
}

// DeleteRuntimeArtifacts removes recorded upstream artifacts for ref in Raft.
func (c *clusterRuntime) DeleteRuntimeArtifacts(ctx context.Context, ref domain.RuntimeRef) error {
	return c.store.DeleteRuntimeArtifacts(ctx, ref)
}

// AddRuntime implements httpapi.Cluster.
func (c *clusterRuntime) AddRuntime(ctx context.Context, ref domain.RuntimeRef) error {
	return c.store.AddRuntime(ctx, ref)
}

// RemoveRuntime implements httpapi.Cluster.
func (c *clusterRuntime) RemoveRuntime(ctx context.Context, ref domain.RuntimeRef) error {
	return c.store.RemoveRuntime(ctx, ref)
}

func (c *clusterRuntime) AddRuntimeExtension(ctx context.Context, ref domain.RuntimeRef, ext domain.InstalledExtension) error {
	return c.store.AddRuntimeExtension(ctx, ref, ext)
}

func (c *clusterRuntime) RemoveRuntimeExtension(ctx context.Context, ref domain.RuntimeRef, extName string) error {
	return c.store.RemoveRuntimeExtension(ctx, ref, extName)
}

func (c *clusterRuntime) RuntimeExtensions(ref domain.RuntimeRef) []domain.InstalledExtension {
	return c.store.RuntimeExtensions(ref)
}

func (c *clusterRuntime) PutRuntimeExtensionArtifacts(ctx context.Context, ref domain.RuntimeRef, extName, platform string, arts []domain.Artifact) error {
	return c.store.PutRuntimeExtensionArtifacts(ctx, ref, extName, platform, arts)
}

func (c *clusterRuntime) DeleteRuntimeExtensionArtifacts(ctx context.Context, ref domain.RuntimeRef, extName string) error {
	return c.store.DeleteRuntimeExtensionArtifacts(ctx, ref, extName)
}

func installingHere(ops *operation.Manager, node string, ref domain.RuntimeRef) bool {
	for _, op := range ops.List() {
		if op.State == operation.Running && op.Node == node && op.Kind == "runtime.install" && op.Target.Name == ref.String() {
			return true
		}
	}
	return false
}

func installingExtHere(ops *operation.Manager, node string, ref domain.RuntimeRef, extName string) bool {
	target := ref.String() + "/" + extName
	for _, op := range ops.List() {
		if op.State == operation.Running && op.Node == node && op.Kind == "runtime.extension.install" && op.Target.Name == target {
			return true
		}
	}
	return false
}

type openArtifact = func(ctx context.Context, ref domain.RuntimeRef, arch string, part int) (io.ReadCloser, error)
type resolveArtifact = func(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error)
type openExtArtifact = func(ctx context.Context, ref domain.RuntimeRef, extName, arch string, part int) (io.ReadCloser, error)
type resolveExtArtifact = func(ctx context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error)

type sendBase = func(ctx context.Context, base domain.Name, from, to string, w io.Writer) error

// Open implements domain.SnapshotSource over the node API.
func (c *clusterRuntime) Open(ctx context.Context, node string, base domain.Name, from, to string) (io.ReadCloser, error) {
	addr, err := memberAddress(c.store.State().Nodes, node)
	if err != nil {
		return nil, err
	}
	return c.client.OpenStream(ctx, addr, base, from, to)
}

// replicateNow asks for a replication pass soon (e.g. after a base changed).
func (c *clusterRuntime) replicateNow() {
	select {
	case c.replicate <- struct{}{}:
	default:
	}
}

// beatNow sends a heartbeat soon (e.g. after the engines changed).
func (c *clusterRuntime) beatNow() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// adoptPassword makes the console password cluster-wide: the first node to
// offer one sets it (decided in the Raft log, so a node still catching up
// cannot overwrite it); a node whose own password lost drops its stale
// initial-password file.
func (c *clusterRuntime) adoptPassword(local auth.Store) error {
	mine, err := local.Load()
	if err != nil {
		return nil // nothing to offer; `admin reset-password` sets one
	}
	cur, err := raftstore.AdminStore{Store: c.store}.Init(mine)
	if err != nil {
		return err
	}
	adoptClusterAdminUser(context.Background(), c.store, cur)
	if string(mine.Hash) != string(cur.Hash) {
		_ = os.Remove(InitialPasswordFile)
	}
	return nil
}

var _ httpapi.Cluster = (*clusterRuntime)(nil)

func (c *clusterRuntime) close() {
	_ = c.server.Close()
	_ = c.store.Close()
}

// Status implements httpapi.Cluster.
func (c *clusterRuntime) Status(ctx context.Context) (httpapi.ClusterStatus, error) {
	nodes, err := c.store.ListNodes(ctx)
	if err != nil {
		return httpapi.ClusterStatus{}, err
	}
	leader, _ := c.store.Leader()
	voters := map[string]bool{}
	if servers, err := c.store.Servers(ctx); err == nil {
		for _, sv := range servers {
			voters[sv.ID] = sv.Voter
		}
	}
	st := httpapi.ClusterStatus{Mode: "cluster", Leader: leader, Protocol: c.store.ClusterProtocol(), ServiceIDs: c.store.ServiceIDs()}
	now := time.Now()
	for _, n := range nodes {
		st.Nodes = append(st.Nodes, httpapi.NodeStatus{
			Name: n.Name, Host: n.Host, Address: n.Address, Version: n.Version, Leader: n.Name == leader, Voter: voters[n.Name],
			Down: n.Down(now, NodeDownAfter), LastSeen: n.LastSeen, PoolSize: n.PoolSize, PoolFree: n.PoolFree, Runtimes: n.Runtimes, Extensions: n.Extensions, Modules: n.Modules, RuntimeModules: n.RuntimeModules, Metrics: n.Metrics, ModuleProblems: n.ModuleProblems, ArcMaxMB: n.ArcMaxMB, ArcProblem: n.ArcProblem, System: n.System, ServiceIDs: n.ServiceIDs, IDProblem: n.IDProblem,
			Protocol: max(n.Protocol, 1),
		})
	}
	return st, nil
}

// RemoveNode implements httpapi.Cluster.
func (c *clusterRuntime) RemoveNode(ctx context.Context, node string, force bool) (membership.RemoveReport, error) {
	r := membership.Remover{Roster: c.store, Catalog: removalCatalog{c.store}, Self: c.self.Node, Clock: time.Now, DownAfter: NodeDownAfter}
	return r.Remove(ctx, node, force)
}

// removalCatalog adapts the store to membership.Catalog.
type removalCatalog struct{ *raftstore.Store }

func (c removalCatalog) SetReplicaNodes(ctx context.Context, base domain.Name, nodes []string) error {
	return c.SetBaseReplicaNodes(ctx, base, &nodes)
}

// NewToken implements httpapi.Cluster.
func (c *clusterRuntime) NewToken(ctx context.Context, ttl time.Duration) (string, time.Time, error) {
	explicitTTL := ttl > 0
	if !explicitTTL {
		ttl = time.Duration(clusterJoinTokenTTL.Load())
		if ttl <= 0 {
			ttl = clusterpki.DefaultJoinTokenTTL
		}
	}
	secret := clusterpki.NewSecret()
	hash := clusterpki.HashSecret(secret)
	exp := time.Now().UTC().Add(ttl)
	if err := c.store.SetJoinToken(ctx, hash, exp); err != nil {
		if explicitTTL || !errors.Is(err, domain.ErrClusterUpgrading) {
			return "", time.Time{}, err
		}
		// Mixed-version cluster with default TTL: fall back to Protocol 1 until all nodes speak ProtocolJoinToken.
		if err := c.store.SetJoinSecretHash(ctx, hash); err != nil {
			return "", time.Time{}, err
		}
		return clusterpki.Token{Fingerprint: c.ca.Fingerprint(), Secret: secret}.String(), time.Time{}, nil
	}
	return clusterpki.Token{Fingerprint: c.ca.Fingerprint(), Secret: secret}.String(), exp, nil
}

// memberAddress is the API address of a cluster member; a node that is not
// one (or has no address yet) is domain.ErrNodeNotFound.
func memberAddress(nodes map[string]domain.Node, node string) (string, error) {
	n, ok := nodes[node]
	if !ok || n.Address == "" {
		return "", fmt.Errorf("%w: %s is not a known cluster member", domain.ErrNodeNotFound, node)
	}
	return n.Address, nil
}

// Forward implements httpapi.Cluster.
func (c *clusterRuntime) Forward(node string) (http.Handler, error) {
	addr, err := memberAddress(c.store.State().Nodes, node)
	if err != nil {
		return nil, err
	}
	return c.client.Proxy(addr), nil
}

// ForwardUpgrade implements httpapi.UpgradeCluster for HTTP/1.1 WebSocket tunnels.
func (c *clusterRuntime) ForwardUpgrade(node string) (http.Handler, error) {
	addr, err := memberAddress(c.store.State().Nodes, node)
	if err != nil {
		return nil, err
	}
	return c.client.UpgradeProxy(addr), nil
}

// BranchUsage implements httpapi.Cluster.
func (c *clusterRuntime) BranchUsage(node, branch string) (domain.Usage, bool) {
	u, ok := c.store.State().Nodes[node].Usage[branch]
	return u, ok
}

// NodeCheckpoints implements httpapi.Cluster.
func (c *clusterRuntime) NodeCheckpoints(node string) bool {
	return c.store.State().Nodes[node].Checkpoints
}

// NodeHost implements httpapi.Cluster.
func (c *clusterRuntime) NodeHost(node string) string {
	return c.store.State().Nodes[node].Host
}
