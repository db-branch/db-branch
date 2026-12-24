package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrNotFound is returned when a base or branch does not exist.
	ErrNotFound = errors.New("not found")
	// ErrAlreadyExists is returned when creating a base or branch whose name is taken.
	ErrAlreadyExists = errors.New("already exists")
	// ErrConflict is returned when an operation does not fit the current status.
	ErrConflict = errors.New("conflict")
	// ErrQuotaExceeded is returned when a configured limit (branches per user) is reached.
	ErrQuotaExceeded = errors.New("quota exceeded")
	// ErrDiskQuotaExceeded is returned when a disk quota (branch, user, or team) is reached.
	ErrDiskQuotaExceeded = errors.New("disk quota exceeded")
	// ErrInvalidQuota is returned when a disk quota configuration is malformed.
	ErrInvalidQuota = errors.New("invalid quota")
	// ErrInvalidTTL is returned for a non-positive TTL extension.
	ErrInvalidTTL = errors.New("invalid ttl")
	// ErrInvalidDescription is returned when a base description exceeds the limit.
	ErrInvalidDescription = errors.New("invalid description")
	// ErrQueryFailed is returned when executing user-supplied SQL on a base fails.
	ErrQueryFailed = errors.New("query failed")
	// ErrInUse is returned when deleting something others still depend on.
	ErrInUse = errors.New("in use")
	// ErrUnsupportedEngine is returned when no DBServer is available for an engine.
	ErrUnsupportedEngine = errors.New("unsupported engine")
	// ErrUncleanShutdown is returned when a clean stop cannot be confirmed; no snapshot may be taken.
	ErrUncleanShutdown = errors.New("unclean shutdown")
)

// BaseStatus is the lifecycle state of a base.
type BaseStatus string

const (
	BaseProvisioning BaseStatus = "provisioning"
	BaseReady        BaseStatus = "ready"
	// BaseMaintenance: the base server is stopped while a snapshot is taken.
	BaseMaintenance BaseStatus = "maintenance"
	BaseFailed      BaseStatus = "failed"
)

// BaseSnapshot is a consistent snapshot of a base, taken after a clean shutdown.
type BaseSnapshot struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// Public lets anyone, without logging in, branch from this snapshot.
	Public bool `json:"public,omitempty"`
	// Mask is set when the snapshot holds a masked copy of another base.
	Mask *MaskInfo `json:"mask,omitempty"`
	// Distro is the distribution key of the node the snapshot was taken on
	// (empty for snapshots from before it was recorded). PostgreSQL data
	// depends on that system's collation libraries; see CollationDistro.
	Distro string `json:"distro,omitempty"`
}

// Base is a dataset branches are cloned from.
type Base struct {
	Name    Name       `json:"name"`
	Runtime RuntimeRef `json:"runtime"`
	Status  BaseStatus `json:"status"`
	Port    int        `json:"port"`
	// Node is the node that holds the base's origin dataset and runs its server.
	Node      string         `json:"node,omitempty"`
	Snapshots []BaseSnapshot `json:"snapshots"`
	// Replicas lists, by snapshot name, the other nodes that hold a copy.
	// Stores keep it across PutBase; only AddReplica changes it.
	Replicas map[string][]string `json:"replicas,omitempty"`
	// ReplicaNodes limits the other nodes that keep a copy: nil means every
	// node (the default); an empty list means the base's node only. Stores
	// keep it across PutBase; only SetReplicaNodes changes it.
	ReplicaNodes *[]string `json:"replica_nodes,omitempty"`
	Error        string    `json:"error,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	// Description says what the base holds, for people choosing one.
	Description string `json:"description,omitempty"`
	// Anonymous limits the branches callers without credentials may make from
	// this base (zero: inherit the cluster-wide settings). Stores keep it
	// across PutBase; only SetBaseAnonymous changes it.
	Anonymous AnonymousLimits `json:"anonymous,omitzero"`
	// ConfigOverride is the per-base database config override fragment
	// (lines for my.cnf [mysqld] or postgresql.conf). Stores keep it across
	// PutBase; only SetBaseConfig changes it.
	ConfigOverride string `json:"config_override,omitempty"`
	// IdlePause overrides the cluster-wide auto_pause.idle_after for branches
	// of this base: nil inherits, 0 disables auto-pause, >0 sets the timeout.
	// Stores keep it across PutBase; only SetBaseIdlePause changes it.
	IdlePause *time.Duration `json:"idle_pause,omitempty"`
}

// LatestSnapshot returns the newest snapshot.
func (b Base) LatestSnapshot() (BaseSnapshot, bool) {
	if len(b.Snapshots) == 0 {
		return BaseSnapshot{}, false
	}
	return b.Snapshots[len(b.Snapshots)-1], true
}

// Holders returns the nodes that hold snapshot: the base's own node first,
// then the replicas.
func (b Base) Holders(snapshot string) []string {
	return append([]string{b.Node}, b.Replicas[snapshot]...)
}

// HasReplica reports whether node holds a copy of snapshot.
func (b Base) HasReplica(snapshot, node string) bool {
	for _, n := range b.Replicas[snapshot] {
		if n == node {
			return true
		}
	}
	return false
}

// AddReplica records that node holds snapshot; it is idempotent.
func (b *Base) AddReplica(snapshot, node string) {
	if b.HasReplica(snapshot, node) {
		return
	}
	if b.Replicas == nil {
		b.Replicas = map[string][]string{}
	}
	b.Replicas[snapshot] = append(b.Replicas[snapshot], node)
}

// Wants reports whether node should keep a copy of the base: the base's own
// node always does, the others when ReplicaNodes is unset or lists them.
func (b Base) Wants(node string) bool {
	if b.ReplicaNodes == nil || node == b.Node {
		return true
	}
	for _, n := range *b.ReplicaNodes {
		if n == node {
			return true
		}
	}
	return false
}

// Placeable returns the nodes a branch of snapshot may be cloned on: those
// that hold it and still want it (a node being drained is left out).
func (b Base) Placeable(snapshot string) []string {
	var out []string
	for _, n := range b.Holders(snapshot) {
		if b.Wants(n) {
			out = append(out, n)
		}
	}
	return out
}

// HoldsAny reports whether node holds a copy of any snapshot other than as
// the base's own node.
func (b Base) HoldsAny(node string) bool {
	for _, nodes := range b.Replicas {
		for _, n := range nodes {
			if n == node {
				return true
			}
		}
	}
	return false
}

// Draining reports whether node still holds a copy it no longer wants.
func (b Base) Draining(node string) bool { return !b.Wants(node) && b.HoldsAny(node) }

// RemoveReplica forgets every copy node held.
func (b *Base) RemoveReplica(node string) {
	out := make(map[string][]string, len(b.Replicas))
	for snap, nodes := range b.Replicas {
		for _, n := range nodes {
			if n != node {
				out[snap] = append(out[snap], n)
			}
		}
	}
	b.Replicas = out
}

// Snapshot returns the snapshot called name.
func (b Base) Snapshot(name string) (BaseSnapshot, bool) {
	for _, s := range b.Snapshots {
		if s.Name == name {
			return s, true
		}
	}
	return BaseSnapshot{}, false
}

// Who may connect to a branch.
const (
	AccessPrivate = "private"
	AccessOpen    = "open"
)

// ValidAccess reports whether a is an access mode ("" means private).
func ValidAccess(a string) bool { return a == "" || a == AccessPrivate || a == AccessOpen }

// Open reports whether anyone may connect to the branch.
func (b Branch) Open() bool { return b.Access == AccessOpen }

// SetPublic marks snapshot as public or not; false if there is none.
func (b *Base) SetPublic(snapshot string, public bool) bool {
	for i := range b.Snapshots {
		if b.Snapshots[i].Name == snapshot {
			b.Snapshots[i].Public = public
			return true
		}
	}
	return false
}

// BranchStatus is the lifecycle state of a branch.
type BranchStatus string

const (
	BranchProvisioning BranchStatus = "provisioning"
	BranchReady        BranchStatus = "ready"
	BranchResetting    BranchStatus = "resetting"
	// BranchRestoring: a checkpoint is being restored (see checkpoint.go).
	BranchRestoring BranchStatus = "restoring"
	BranchDeleting  BranchStatus = "deleting"
	BranchFailed    BranchStatus = "failed"
	// BranchLost: the node holding the branch is gone.
	BranchLost BranchStatus = "lost"
	// BranchUpgrading: the branch is moving to another runtime (see upgrade.go).
	BranchUpgrading BranchStatus = "upgrading"
	// BranchPausing, BranchPaused, BranchResuming: the branch's server is being
	// stopped, is stopped with the data kept (nothing runs, no memory is held),
	// or is being started again (see pause.go).
	BranchPausing  BranchStatus = "pausing"
	BranchPaused   BranchStatus = "paused"
	BranchResuming BranchStatus = "resuming"
	// BranchForking: the branch's server is stopped briefly while a clean fork
	// snapshot is taken and cloned.
	BranchForking BranchStatus = "forking"
	// BranchMerging: a history line is being merged into the branch's live line.
	BranchMerging BranchStatus = "merging"
)

// Branch is a writable clone of a base snapshot served by its own database server.
type Branch struct {
	Name     Name         `json:"name"`
	Base     Name         `json:"base"`
	Snapshot string       `json:"snapshot"`
	Runtime  RuntimeRef   `json:"runtime"`
	Status   BranchStatus `json:"status"`
	Port     int          `json:"port"`
	// Node is the node that holds the branch's dataset and runs its server.
	Node     string `json:"node,omitempty"`
	User     string `json:"user"`
	Password string `json:"password"`
	// Owner is the immutable principal ID of who manages the branch ("" for
	// branches made before owners).
	Owner string `json:"owner,omitempty"`
	// OwnerName is the display name of the owner (empty for legacy branches
	// recorded before Owner and OwnerName were separated).
	OwnerName string `json:"owner_name,omitempty"`
	// OwnerTeam is the team associated with the branch owner at creation (if any).
	OwnerTeam string `json:"owner_team,omitempty"`
	// Access says who may connect: AccessPrivate (a random password for the
	// owner) or AccessOpen (the cluster's shared password, for anyone).
	Access    string     `json:"access,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// InitSQL is kept so the branch can be recreated on another node.
	InitSQL string `json:"init_sql,omitempty"`
	// Record asks for the branch's changes to be recorded (the history
	// module honours it; without the module it has no effect).
	Record bool `json:"record,omitempty"`
	// LegacyAuth keeps MySQL 8.4's mysql_native_password plugin loaded for a
	// branch upgraded with accounts that use it.
	LegacyAuth bool   `json:"legacy_auth,omitempty"`
	Error      string `json:"error,omitempty"`
	// LostFrom is the status a lost branch had when its node stopped
	// answering, kept only for the quiet ones (paused, failed) so that the
	// node coming back restores that status instead of starting the branch.
	// Older nodes drop it, and then treat the branch as they always did.
	LostFrom       BranchStatus `json:"lost_from,omitempty"`
	// ParentBranch and ParentSnapshot record the parent branch and its snapshot
	// when this branch was forked from another branch.
	ParentBranch   Name       `json:"parent_branch,omitzero"`
	ParentSnapshot string     `json:"parent_snapshot,omitempty"`
	// ForkRuntime and ForkLegacyAuth remember the runtime and legacy_auth setting
	// the forked branch started with, so reset returns to them rather than the base's.
	ForkRuntime    RuntimeRef `json:"fork_runtime,omitzero"`
	ForkLegacyAuth bool       `json:"fork_legacy_auth,omitempty"`
	// StatsUpdating is true while background optimizer statistics are being
	// collected after a PostgreSQL major upgrade (the branch is already ready).
	StatsUpdating bool `json:"stats_updating,omitempty"`
	// StatsWarning holds a warning if background statistics collection failed;
	// the branch stays ready and usable.
	StatsWarning string `json:"stats_warning,omitempty"`
	// IdlePause overrides the base/cluster auto-pause timeout for this branch:
	// nil inherits, 0 disables auto-pause, >0 sets the timeout.
	IdlePause *time.Duration `json:"idle_pause,omitempty"`
	// PausedReason explains why a paused branch stopped (e.g. "idle" for auto-pause).
	PausedReason string `json:"paused_reason,omitempty"`
	// LastConnectedAt records the most recent observed client/tunnel activity.
	LastConnectedAt *time.Time `json:"last_connected_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	ResetAt         *time.Time `json:"reset_at,omitempty"`
}

// ProtocolBranchOwnerID is the cluster protocol from which branch owners use
// immutable principal IDs separately from OwnerName, and migrate_branch_owner
// is understood by every node.
const ProtocolBranchOwnerID = 23

// ProtocolSessionRevocation is the cluster protocol from which revoke_session
// (a logout shared by every node) is understood by every node.
const ProtocolSessionRevocation = 24

// ProtocolBranchFork is the cluster protocol from which a branch may be forked
// from another branch (carrying parent_branch, parent_snapshot, fork_runtime,
// fork_legacy_auth and the forking status inside put_branch / insert_branch).
const ProtocolBranchFork = 25

// ProtocolBranchMerge is the cluster protocol from which a branch's history
// line may be merged into its live line (carrying the merging status inside
// put_branch / insert_branch).
const ProtocolBranchMerge = 26

// DisplayOwner returns the human-readable owner label: OwnerName when set,
// otherwise Owner.
func (b Branch) DisplayOwner() string {
	if b.OwnerName != "" {
		return b.OwnerName
	}
	return b.Owner
}

// Expired reports whether the branch's TTL has run out at now.
func (b Branch) Expired(now time.Time) bool {
	return b.ExpiresAt != nil && !now.Before(*b.ExpiresAt)
}

// SetTTL sets the expiry to now+ttl, or removes it when ttl is zero.
func (b *Branch) SetTTL(now time.Time, ttl time.Duration) {
	if ttl <= 0 {
		b.ExpiresAt = nil
		return
	}
	t := now.Add(ttl)
	b.ExpiresAt = &t
}

// Extend moves the expiry to now+ttl.
func (b *Branch) Extend(now time.Time, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("%w: %s must be positive", ErrInvalidTTL, ttl)
	}
	b.SetTTL(now, ttl)
	return nil
}

// CanReset reports whether a reset may start.
func (b Branch) CanReset() error {
	if b.Status != BranchReady {
		return fmt.Errorf("%w: branch %s is %s", ErrConflict, b.Name, b.Status)
	}
	return nil
}

// CanDelete reports whether a delete may start.
func (b Branch) CanDelete() error {
	switch b.Status {
	case BranchReady, BranchPaused, BranchFailed, BranchLost:
		return nil
	}
	return fmt.Errorf("%w: branch %s is %s", ErrConflict, b.Name, b.Status)
}

// CanPause reports whether the branch's server may be stopped (keeping the data).
func (b Branch) CanPause() error {
	if b.Status != BranchReady {
		return fmt.Errorf("%w: branch %s is %s; only a ready branch can be paused", ErrConflict, b.Name, b.Status)
	}
	return nil
}

// CanResume reports whether the branch's server may be started again.
func (b Branch) CanResume() error {
	if b.Status != BranchPaused {
		return fmt.Errorf("%w: branch %s is %s; only a paused branch can be resumed", ErrConflict, b.Name, b.Status)
	}
	return nil
}

// CanFork reports whether a child branch may be forked from this branch:
// ready or paused only.
func (b Branch) CanFork() error {
	switch b.Status {
	case BranchReady, BranchPaused:
		return nil
	}
	return fmt.Errorf("%w: branch %s is %s; only a ready or paused branch can be forked", ErrConflict, b.Name, b.Status)
}

// CanMerge reports whether a history line may be merged into this branch's
// live line: ready or paused only.
func (b Branch) CanMerge() error {
	switch b.Status {
	case BranchReady, BranchPaused:
		return nil
	}
	return fmt.Errorf("%w: branch %s is %s; only a ready or paused branch can be merged", ErrConflict, b.Name, b.Status)
}

// CanRecreate reports whether the branch may be built again elsewhere: only
// when the node holding it is gone, and never for a forked branch (whose origin
// snapshot lives only on its parent's node).
func (b Branch) CanRecreate() error {
	if b.ParentBranch != (Name{}) {
		return fmt.Errorf("%w: forked branch %s cannot be recreated on another node", ErrConflict, b.Name)
	}
	if b.Status != BranchLost {
		return fmt.Errorf("%w: branch %s is %s; only a lost branch can be recreated", ErrConflict, b.Name, b.Status)
	}
	return nil
}

// DSN is the connection URL for clients reaching the branch at host. The
// engine decides its shape (EngineSpec.FormatDSN).
func (b Branch) DSN(host string) string {
	spec, ok := DefaultRuntimes.Spec(b.Runtime.Engine)
	if !ok {
		spec = EngineSpec{Engine: b.Runtime.Engine}
	}
	return spec.DSN(host, b.Port, b.User, b.Password)
}

// Store persists bases and branches. Single node: a local file; cluster: Raft.
type Store interface {
	GetBase(ctx context.Context, name Name) (Base, error)
	ListBases(ctx context.Context) ([]Base, error)
	PutBase(ctx context.Context, b Base) error
	// AddReplica records that node holds a copy of the base's snapshot.
	AddReplica(ctx context.Context, base Name, snapshot, node string) error
	// RemoveReplica forgets the copies node held of the base.
	RemoveReplica(ctx context.Context, base Name, node string) error
	// SetBaseReplicaNodes sets Base.ReplicaNodes (nil: every node).
	SetBaseReplicaNodes(ctx context.Context, base Name, nodes *[]string) error
	// SetBaseAnonymous sets Base.Anonymous (the zero value: inherit).
	SetBaseAnonymous(ctx context.Context, base Name, l AnonymousLimits) error
	// SetBaseConfig sets Base.ConfigOverride (empty clears it).
	SetBaseConfig(ctx context.Context, base Name, config string) error
	// SetBaseIdlePause sets Base.IdlePause (nil inherits, 0 disables, >0 overrides).
	SetBaseIdlePause(ctx context.Context, base Name, idlePause *time.Duration) error
	// InsertBase stores a new base, or fails with ErrAlreadyExists.
	InsertBase(ctx context.Context, b Base) error
	DeleteBase(ctx context.Context, name Name) error

	GetBranch(ctx context.Context, name Name) (Branch, error)
	ListBranches(ctx context.Context) ([]Branch, error)
	PutBranch(ctx context.Context, b Branch) error
	// InsertBranch stores a new branch, or fails with ErrAlreadyExists.
	InsertBranch(ctx context.Context, b Branch) error
	DeleteBranch(ctx context.Context, name Name) error
}

// BranchOwnerMigrator atomically migrates a legacy branch's Owner to an
// immutable principal ID and records its display OwnerName.
type BranchOwnerMigrator interface {
	MigrateBranchOwner(ctx context.Context, name Name, owner, ownerName string) error
}

// StopMode chooses how a database server is stopped.
type StopMode int

const (
	// StopClean flushes everything to disk and verifies the shutdown was clean,
	// so a snapshot taken afterwards starts without crash recovery.
	StopClean StopMode = iota
	// StopImmediate kills the server; used when the data is about to be discarded.
	StopImmediate
)

// Server describes one database server instance (a base's or a branch's).
type Server struct {
	// ID is unique per node, e.g. "base-prod" or "branch-feature-x".
	ID      string
	Runtime RuntimeRef
	DataDir string
	Port    int
	// MemoryMB sizes the engine's own cache (InnoDB buffer pool / shared_buffers).
	MemoryMB int
	// MySQLProfile selects the mysqld/mariadbd configuration profile ("light" or
	// "standard"; empty defaults to "light"). Ignored by other engines.
	MySQLProfile string
	// PerformanceSchema enables MySQL / MariaDB performance_schema (ignored elsewhere).
	PerformanceSchema bool
	// Extra are further lines for the server's configuration file, from a
	// module (ext.ServerOptioner). MySQL: the [mysqld] section of my.cnf.
	// PostgreSQL: written to db-branch.override.conf after user overrides.
	Extra []string
	// EngineConfig is the cluster-wide default config override fragment for
	// the server's engine.
	EngineConfig string
	// BaseConfig is the per-base config override fragment.
	BaseConfig string
	// OnConfigWarnings receives non-fatal config override warnings (such as
	// an engine/base key shadowed by a module line or adapted for the series).
	OnConfigWarnings func([]string)
	// LegacyAuth loads MySQL 8.4's mysql_native_password plugin (ignored elsewhere).
	LegacyAuth bool
	// Maintenance starts the server for work on its data only (a module
	// replaying changes after a restore): it takes no network connections.
	Maintenance bool
}

// DBServer runs database server instances for one engine.
// StatsUpdater is a DBServer that can refresh the optimizer statistics of
// every database (and, where the engine has them, mark rows as visible to
// all), so a base snapshot carries them. Without it, a snapshot taken right
// after a load carries the statistics of the empty tables (InnoDB computes
// them in the background, PostgreSQL's autovacuum comes later): every
// branch then plans range queries as full scans, and on PostgreSQL the first
// read of each page in every branch rewrites it to set hint bits.
type StatsUpdater interface {
	UpdateStats(ctx context.Context, s Server) error
}

// CloneHistoryResetter is a DBServer that can clear inherited replication /
// binary logs and GTID history on a freshly forked branch before its reset
// point is taken, so a recorded child starts its own history cleanly.
type CloneHistoryResetter interface {
	ResetCloneHistory(ctx context.Context, s Server) error
}

// LoginPluginReader is a DBServer that can name the authentication plugins
// the accounts of a login name use (the proxy logs in by one plugin only).
type LoginPluginReader interface {
	LoginPlugins(ctx context.Context, s Server, user string) ([]string, error)
}

// CloneUserCleaner is a DBServer that can drop inherited branch logins from a
// freshly forked branch before its reset point is taken, so the parent's
// credentials cannot connect to the child.
type CloneUserCleaner interface {
	DropUser(ctx context.Context, s Server, user string) error
}

// TunnelUserCleaner is a DBServer that can drop ephemeral JIT tunnel logins
// (for example on branch fork, reset, restore, or startup sweep).
type TunnelUserCleaner interface {
	DropUsersByPrefix(ctx context.Context, s Server, prefix string, activeUsers map[string]bool) error
}

// LiveCheckpointer is an optional DBServer capability that flushes dirty pages
// to disk (for example PostgreSQL CHECKPOINT) immediately before taking a live
// ZFS snapshot, so restoring from that snapshot replays minimal WAL.
type LiveCheckpointer interface {
	FlushCheckpoint(ctx context.Context, s Server) error
}

type DBServer interface {
	// Initialize creates an empty data directory with a passwordless local admin.
	Initialize(ctx context.Context, s Server) error
	// PrepareClone removes per-instance identity (server UUID, pid files) from a cloned data directory.
	PrepareClone(ctx context.Context, s Server) error
	Start(ctx context.Context, s Server) error
	Stop(ctx context.Context, s Server, mode StopMode) error
	Running(ctx context.Context, s Server) (bool, error)
	// Exec runs SQL as the local admin. Only SQL db-branch wrote itself goes here.
	Exec(ctx context.Context, s Server, sql string) error
	// ExecAs runs SQL as the branch login, never as the admin: init SQL comes
	// from whoever asked for the branch, who may not be an admin. A client
	// command inside it (psql's \!, mysql's system) must not run on the node.
	ExecAs(ctx context.Context, s Server, user, password, sql string) error
	// CreateUser makes (or keeps, and puts right) the login clients use. The
	// login may read and change the data and the objects in it, and nothing
	// else: no superuser, no server files, no programs. The name is a branch
	// name and the password letters and digits only.
	CreateUser(ctx context.Context, s Server, user, password string) error
	// Load imports a SQL dump (optionally gzip-compressed) as the local admin.
	Load(ctx context.Context, s Server, dumpPath string) error
	// Remove deletes the instance's configuration and logs (not its data).
	Remove(ctx context.Context, s Server) error
	// Admin is how local tools reach the running server as its admin.
	Admin(s Server) AdminAccess
}
