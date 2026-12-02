package domain

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ProtocolRuntimeExtensions is the cluster protocol from which PostgreSQL
// runtime extensions and their resolved artifacts are replicated via Raft.
const ProtocolRuntimeExtensions = 34

var (
	// ErrExtensionNotFound is returned when a requested PostgreSQL extension is unknown or unavailable.
	ErrExtensionNotFound = errors.New("extension not found")
	// ErrExtensionInstalled is returned when installing an extension that is already present on the runtime.
	ErrExtensionInstalled = errors.New("extension already installed")
	// ErrExtensionNotInstalled is returned when removing an extension that is not present on the runtime.
	ErrExtensionNotInstalled = errors.New("extension not installed")
	// ErrInvalidExtension is returned for a malformed extension name.
	ErrInvalidExtension = errors.New("invalid extension name")
)

var extensionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// PGExtensionSpec describes one supported PostgreSQL extension and how it is
// packaged in PGDG, configured for shared_preload_libraries, and exposed to SQL.
type PGExtensionSpec struct {
	Name                string
	Aliases             []string
	Packages            []string // templates taking PostgreSQL major (e.g. "postgresql-%s-pgvector")
	SQLNames            []string // CREATE EXTENSION names associated with this package
	PreloadLibs         []string // shared_preload_libraries entries required/used by this extension
	TrustedByInstall    bool     // safe for non-superuser branch logins (marked trusted = true in .control)
	TrustedControlFiles []string // .control basenames to mark trusted = true when TrustedByInstall is true
	License             string
	Description         string
}

// PackageNames returns the PGDG package names for the given PostgreSQL major version.
func (s PGExtensionSpec) PackageNames(major string) []string {
	out := make([]string, len(s.Packages))
	for i, tpl := range s.Packages {
		out[i] = fmt.Sprintf(tpl, major)
	}
	return out
}

// Clone returns a deep copy of s so callers cannot mutate the built-in registry.
func (s PGExtensionSpec) Clone() PGExtensionSpec {
	s.Aliases = append([]string(nil), s.Aliases...)
	s.Packages = append([]string(nil), s.Packages...)
	s.SQLNames = append([]string(nil), s.SQLNames...)
	s.PreloadLibs = append([]string(nil), s.PreloadLibs...)
	s.TrustedControlFiles = append([]string(nil), s.TrustedControlFiles...)
	return s
}

var supportedPGExtensions = []PGExtensionSpec{
	{
		Name:                "pgvector",
		Aliases:             []string{"vector"},
		Packages:            []string{"postgresql-%s-pgvector"},
		SQLNames:            []string{"vector"},
		TrustedByInstall:    true,
		TrustedControlFiles: []string{"vector.control"},
		License:             "PostgreSQL",
		Description:         "Vector similarity search (ivfflat and HNSW indexes)",
	},
	{
		Name:                "postgis",
		Aliases:             []string{"postgis-3"},
		Packages:            []string{"postgresql-%s-postgis-3", "postgresql-%s-postgis-3-scripts"},
		SQLNames:            []string{"postgis", "postgis_topology", "postgis_raster", "postgis_sfcgal"},
		TrustedByInstall:    true,
		TrustedControlFiles: []string{"postgis-3.control", "postgis_topology-3.control"},
		License:             "GPL-2.0+",
		Description:         "Spatial and geographic objects, indexes, and topology",
	},
	{
		Name:        "pg_cron",
		Aliases:     []string{"cron"},
		Packages:    []string{"postgresql-%s-cron"},
		SQLNames:    []string{"pg_cron"},
		PreloadLibs: []string{"pg_cron"},
		License:     "PostgreSQL",
		Description: "Job scheduler inside PostgreSQL (requires shared_preload_libraries)",
	},
	{
		Name:        "pg_partman",
		Aliases:     []string{"partman"},
		Packages:    []string{"postgresql-%s-partman"},
		SQLNames:    []string{"pg_partman"},
		License:     "PostgreSQL",
		Description: "Time-based and serial-based table partition management",
	},
	{
		Name:        "pgaudit",
		Packages:    []string{"postgresql-%s-pgaudit"},
		SQLNames:    []string{"pgaudit"},
		PreloadLibs: []string{"pgaudit"},
		License:     "PostgreSQL",
		Description: "Detailed session and object audit logging (requires shared_preload_libraries)",
	},
	{
		Name:                "hypopg",
		Packages:            []string{"postgresql-%s-hypopg"},
		SQLNames:            []string{"hypopg"},
		TrustedByInstall:    true,
		TrustedControlFiles: []string{"hypopg.control"},
		License:             "PostgreSQL",
		Description:         "Hypothetical indexes for query plan evaluation",
	},
	{
		Name:        "pg_repack",
		Aliases:     []string{"repack"},
		Packages:    []string{"postgresql-%s-repack"},
		SQLNames:    []string{"pg_repack"},
		License:     "BSD-3-Clause",
		Description: "Online table and index reorganization with minimal locks",
	},
	{
		Name:        "timescaledb",
		Packages:    []string{"postgresql-%s-timescaledb"},
		SQLNames:    []string{"timescaledb"},
		PreloadLibs: []string{"timescaledb"},
		License:     "Apache-2.0",
		Description: "Time-series hypertables and continuous aggregates (Apache-2.0 edition)",
	},
}

// SupportedPGExtensions returns all supported add-on PostgreSQL extension specs.
func SupportedPGExtensions() []PGExtensionSpec {
	out := make([]PGExtensionSpec, len(supportedPGExtensions))
	for i, s := range supportedPGExtensions {
		out[i] = s.Clone()
	}
	return out
}

// LookupPGExtension looks up a supported extension by canonical name or alias.
func LookupPGExtension(name string) (PGExtensionSpec, bool) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if !extensionNamePattern.MatchString(norm) {
		return PGExtensionSpec{}, false
	}
	for _, s := range supportedPGExtensions {
		if s.Name == norm {
			return s.Clone(), true
		}
		for _, a := range s.Aliases {
			if a == norm {
				return s.Clone(), true
			}
		}
	}
	return PGExtensionSpec{}, false
}

// ValidateExtensionName validates and canonicalizes a PostgreSQL extension name.
func ValidateExtensionName(name string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if !extensionNamePattern.MatchString(norm) {
		return "", fmt.Errorf("%w %q", ErrInvalidExtension, name)
	}
	spec, ok := LookupPGExtension(norm)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrExtensionNotFound, norm)
	}
	return spec.Name, nil
}

// InstalledExtension describes an add-on extension installed into a runtime.
type InstalledExtension struct {
	Name              string   `json:"name"`
	Version           string   `json:"version,omitempty"`
	SQLNames          []string `json:"sql_names,omitempty"`
	PreloadLibs       []string `json:"preload,omitempty"`
	Files             []string `json:"files,omitempty"`
	RestartRequired   bool     `json:"restart_required,omitempty"`
	AffectedInstances []string `json:"affected_instances,omitempty"`
}

// AvailableExtension describes one PostgreSQL extension offered for a runtime
// or major version, together with cluster/host compatibility metadata.
type AvailableExtension struct {
	Name        string   `json:"name"`
	Runtime     string   `json:"runtime,omitempty"`
	Version     string   `json:"version,omitempty"`
	Description string   `json:"description,omitempty"`
	License     string   `json:"license,omitempty"`
	Preload     bool     `json:"preload,omitempty"`
	Installed   bool     `json:"installed,omitempty"`
	Compatible  bool     `json:"compatible"`
	ReasonCode  string   `json:"reason_code,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Nodes       []string `json:"nodes,omitempty"`
}

// AvailableExtensionReport is returned by extension availability queries.
type AvailableExtensionReport struct {
	Items          []AvailableExtension `json:"items"`
	Warnings       []string             `json:"warnings,omitempty"`
	UpstreamErrors []UpstreamError      `json:"upstream_errors,omitempty"`
}

// ExtensionResolver is optionally implemented by catalogs that resolve PGDG
// extension packages and report per-platform extension availability.
type ExtensionResolver interface {
	ResolveExtension(ctx context.Context, ref RuntimeRef, extName, platform string) ([]Artifact, string, error)
	AvailableExtensions(ctx context.Context, ref RuntimeRef, platforms []string) AvailableExtensionReport
}

// ExtensionStore is optionally implemented by RuntimeStore implementations
// that manage add-on PostgreSQL extensions inside installed runtimes.
type ExtensionStore interface {
	ListExtensions(ctx context.Context, ref RuntimeRef) ([]InstalledExtension, error)
	HasExtension(ctx context.Context, ref RuntimeRef, name string) (bool, error)
	InstallExtension(ctx context.Context, ref RuntimeRef, ext InstalledExtension, archives []string) error
	RemoveExtension(ctx context.Context, ref RuntimeRef, name string) error
}

// ExtensionInspector queries the SQL extensions and preload libraries actively
// referenced by a database server instance.
type ExtensionInspector interface {
	InstanceExtensions(ctx context.Context, s Server) ([]string, error)
	InstancePreloads(s Server) []string
}
