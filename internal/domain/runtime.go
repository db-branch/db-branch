package domain

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// Engine is a database engine db-branch can run.
type Engine string

const (
	MySQL    Engine = "mysql"
	MariaDB  Engine = "mariadb"
	Postgres Engine = "postgres"
)

const (
	// LoopbackHost is the local loopback IPv4 address used by local listeners and database connections.
	LoopbackHost = "127.0.0.1"
	// DefaultPostgresDB is the default maintenance database for PostgreSQL connections.
	DefaultPostgresDB = "postgres"
)

// IsMySQLLike reports whether e uses MySQL-compatible SQL syntax and wire protocol.
func (e Engine) IsMySQLLike() bool {
	return e == MySQL || e == MariaDB
}

// DefaultDBForEngine returns the default database name to connect to when none is specified.
func DefaultDBForEngine(e Engine) string {
	if e == Postgres {
		return DefaultPostgresDB
	}
	return ""
}

// ErrInvalidRuntime is returned for a malformed runtime reference such as "mysql@latest".
var ErrInvalidRuntime = errors.New("invalid runtime")

// RuntimeRef names one version of an engine, written "engine@version" (e.g. "mysql@8.4.13").
type RuntimeRef struct {
	Engine  Engine
	Version string
}

// major.minor[.patch[.hotfix]] with an optional suffix such as "-custom".
var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+){0,2}(-[a-z0-9]+(\.[a-z0-9]+)*)?$`)

// ParseRuntimeRef parses "engine@version" for an engine of DefaultRuntimes.
func ParseRuntimeRef(s string) (RuntimeRef, error) { return DefaultRuntimes.Parse(s) }

func (r RuntimeRef) String() string { return string(r.Engine) + "@" + r.Version }

// ProtocolRuntimeArtifacts is the cluster protocol from which resolved
// upstream runtime artifacts are replicated via Raft.
const ProtocolRuntimeArtifacts = 33

// ProtocolMariaDB is the cluster protocol from which MariaDB runtimes, bases,
// and branches are replicated via Raft. Older nodes (0.4.5 and earlier) reject
// "mariadb" in RuntimeRef.UnmarshalText when decoding Raft commands or snapshots.
const ProtocolMariaDB = 36

// Artifact is a downloadable runtime archive pinned by its SHA-256 digest.
type Artifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// Ref and Arch say what the archive is, so it can be asked for by name
	// (from the cluster leader) as well as by URL.
	Ref  RuntimeRef `json:"ref,omitzero"`
	Arch string     `json:"arch,omitempty"`
	// Part numbers the archives of a runtime made of several (from 0).
	Part int `json:"part,omitempty"`
	// Extension is set when the artifact is an add-on runtime extension package.
	Extension string `json:"extension,omitempty"`
}

var (
	// ErrRuntimeNotFound is returned when the catalog has no artifact for a runtime.
	ErrRuntimeNotFound = errors.New("runtime not found")
	// ErrRuntimeInstalled is returned when installing a runtime that is already present.
	ErrRuntimeInstalled = errors.New("runtime already installed")
	// ErrRuntimeNotInstalled is returned when removing a runtime that is not present.
	ErrRuntimeNotInstalled = errors.New("runtime not installed")
	// ErrSignatureInvalid is returned when upstream signature verification fails.
	ErrSignatureInvalid = errors.New("upstream signature verification failed")
	// ErrUpstreamUnreachable is returned when an upstream catalog/repository cannot be reached.
	ErrUpstreamUnreachable = errors.New("upstream repository unreachable")
	// ErrDownloadFailed is returned when downloading or digest-verifying an archive fails.
	ErrDownloadFailed = errors.New("runtime download failed")
	// ErrUnsupportedArch is returned when a runtime has no build for the node's CPU architecture.
	ErrUnsupportedArch = errors.New("architecture not supported")
)

// AvailableRuntime describes one version offered for installation along with
// cluster/node compatibility metadata.
type AvailableRuntime struct {
	Ref        RuntimeRef `json:"-"`
	Runtime    string     `json:"runtime"`
	Engine     string     `json:"engine"`
	Version    string     `json:"version"`
	Builtin    bool       `json:"builtin,omitempty"`
	Compatible bool       `json:"compatible"`
	ReasonCode string     `json:"reason_code,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	Nodes      []string   `json:"nodes,omitempty"`
}

// UpstreamError describes a failure to query an upstream runtime source.
type UpstreamError struct {
	Engine  string `json:"engine"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// AvailableReport is the full listing returned by an upstream-aware catalog.
type AvailableReport struct {
	Items          []AvailableRuntime `json:"items"`
	Warnings       []string           `json:"warnings,omitempty"`
	UpstreamErrors []UpstreamError    `json:"upstream_errors,omitempty"`
}

// RuntimeCatalog lists the runtimes that can be downloaded.
type RuntimeCatalog interface {
	// Lookup returns the archives that make up ref for arch, in install order.
	Lookup(ref RuntimeRef, arch string) ([]Artifact, error)
	Available(engine Engine, arch string) []RuntimeRef
}

// ContextualCatalog is an optional extension of RuntimeCatalog for catalogs
// that resolve upstream artifacts over the network and report detailed
// availability and compatibility reasons.
type ContextualCatalog interface {
	RuntimeCatalog
	ResolveRuntime(ctx context.Context, ref RuntimeRef, platform string) ([]Artifact, error)
	AvailableReport(ctx context.Context, engine Engine, series string, platforms []string) AvailableReport
}

// ArtifactCache returns a local, digest-verified copy of an artifact, downloading it if needed.
type ArtifactCache interface {
	Get(ctx context.Context, a Artifact) (path string, err error)
}

// RuntimeStore holds the runtimes installed on this node.
type RuntimeStore interface {
	List(ctx context.Context) ([]RuntimeRef, error)
	Has(ctx context.Context, ref RuntimeRef) (bool, error)
	// Install unpacks the archives (tar.xz or .deb, told apart by content) into one runtime.
	Install(ctx context.Context, ref RuntimeRef, archives []string) error
	Remove(ctx context.Context, ref RuntimeRef) error
}

// MarshalText stores a RuntimeRef as "engine@version" (empty when unset).
func (r RuntimeRef) MarshalText() ([]byte, error) {
	if r == (RuntimeRef{}) {
		return []byte{}, nil
	}
	return []byte(r.String()), nil
}

// UnmarshalText validates the reference syntax while decoding so stored state
// can be decoded even on nodes where an external runtime module is not loaded
// yet. If the engine is already registered, its custom VersionPattern is checked.
func (r *RuntimeRef) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*r = RuntimeRef{}
		return nil
	}
	parsed, err := DefaultRuntimes.ParseStored(string(b))
	if err != nil {
		return err
	}
	*r = parsed
	return nil
}

// ErrUnsupportedDistro is returned when a runtime has distribution specific
// builds and none matches this node's operating system.
var ErrUnsupportedDistro = errors.New("operating system not supported")

// A platform names what a runtime archive is built for: the CPU architecture
// (amd64, arm64) and, for builds that link the system libraries, the
// distribution ("ubuntu-24.04"), written "amd64/ubuntu-24.04". Runtimes that
// run anywhere (the MySQL tarballs) are looked up by the architecture alone.

// Platform joins arch and distro ("" distro: the architecture alone).
func Platform(arch, distro string) string {
	if distro == "" {
		return arch
	}
	return arch + "/" + distro
}

// SplitPlatform is the inverse of Platform.
func SplitPlatform(platform string) (arch, distro string) {
	arch, distro, _ = strings.Cut(platform, "/")
	return arch, distro
}

// PeerPlatform completes the platform a cluster member asks for. Members
// older than the distribution aware catalog send the architecture alone;
// they only ran on Ubuntu 24.04.
func PeerPlatform(platform string) string {
	if _, distro := SplitPlatform(platform); distro != "" {
		return platform
	}
	return Platform(platform, "ubuntu-24.04")
}
