package domain

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"sync"
)

// ErrInvalidEngineSpec is returned when registering an engine declaration that breaks the contract.
var ErrInvalidEngineSpec = errors.New("invalid engine spec")

// ProtocolPort is one TCP port an engine needs (e.g. ClickHouse's "http" and "native").
type ProtocolPort struct {
	Name string
	// Primary marks the port that stands for the instance (Branch.Port).
	Primary bool
}

// EngineSpec declares what one database engine is and needs.
type EngineSpec struct {
	// Engine matches enginePattern, e.g. "mysql", "clickhouse".
	Engine      Engine
	DisplayName string
	// VersionPattern is the regular expression a version must match; empty: the standard one.
	VersionPattern string
	// CollationBound: the data depends on the OS's collation libraries, so
	// copies stay on nodes of the same distribution (see CollationBound).
	CollationBound bool
	// RunAsUser is the OS user the engine runs as; empty: the default one.
	RunAsUser string
	// MemoryOverheadMB is the estimated non-cache memory (in MiB) one
	// running branch server uses beyond branch.memory_mb. Zero means use
	// DefaultServerOverheadMB.
	MemoryOverheadMB int
	// ZFSProps are recommended ZFS properties for datasets holding the engine's data.
	ZFSProps map[string]string
	// Protocols are the TCP ports an instance needs; when set, exactly one is primary.
	Protocols    []ProtocolPort
	Capabilities RuntimeCaps
	// CheckUpgradePath, when set, vets a move between two versions of the
	// engine (same engine, from older to newer is already ensured).
	CheckUpgradePath func(from, to RuntimeRef) error
	// FormatDSN, when set, writes a client URL; nil: scheme://user:password@host:port/.
	FormatDSN func(host string, port int, user, password string) string

	versionRE *regexp.Regexp
}

// Clone copies the map and slice, so neither side can change the other's.
func (s EngineSpec) Clone() EngineSpec {
	if s.ZFSProps != nil {
		props := make(map[string]string, len(s.ZFSProps))
		for k, v := range s.ZFSProps {
			props[k] = v
		}
		s.ZFSProps = props
	}
	s.Protocols = append([]ProtocolPort(nil), s.Protocols...)
	return s
}

const (
	// DefaultServerOverheadMB is the fallback non-cache memory overhead in MiB
	// for an engine that does not declare one.
	DefaultServerOverheadMB = 256
	// DefaultMySQLOverheadMB is MySQL's non-buffer-pool RSS overhead under the
	// default "light" profile with performance_schema=OFF (measured 128-141 MiB
	// single-branch and 162 MiB/branch under 4-branch 20 GB RW load).
	DefaultMySQLOverheadMB = 160
	// DefaultMariaDBOverheadMB is MariaDB's non-buffer-pool RSS overhead under
	// the default "light" profile with performance_schema=OFF (measured 77-83 MiB).
	DefaultMariaDBOverheadMB = 96
	// DefaultMySQLPerfSchemaOverheadMB is the additional non-buffer-pool memory
	// used when performance_schema=ON under the "light" profile on MySQL
	// (measured +141-150 MiB, total overhead 269-291 MiB).
	DefaultMySQLPerfSchemaOverheadMB = 160
	// DefaultMariaDBPerfSchemaOverheadMB is the additional non-buffer-pool memory
	// used when performance_schema=ON under the "light" profile on MariaDB
	// (measured +104-105 MiB, total overhead 182-187 MiB).
	DefaultMariaDBPerfSchemaOverheadMB = 112
	// DefaultMySQLStandardOverheadMB is MySQL's non-buffer-pool RSS overhead under
	// the "standard" profile with performance_schema=ON (4 threads, measured 425-443 MiB beyond innodb_buffer_pool_size).
	DefaultMySQLStandardOverheadMB = 448
	// DefaultMySQLStandardNoPSOverheadMB is MySQL's non-buffer-pool RSS overhead
	// under "standard" when performance_schema=OFF (measured 175 MiB on 8.4).
	DefaultMySQLStandardNoPSOverheadMB = 192
	// DefaultMariaDBStandardOverheadMB matches MySQL's "standard" profile overhead with performance_schema=ON.
	DefaultMariaDBStandardOverheadMB = 448
	// DefaultMariaDBStandardNoPSOverheadMB is MariaDB's non-buffer-pool overhead
	// under "standard" when performance_schema=OFF (measured 111 MiB on 11.4).
	DefaultMariaDBStandardNoPSOverheadMB = 128
	// DefaultPostgresOverheadMB is PostgreSQL's non-shared-buffers PSS overhead
	// under load (measured 35-40 MiB beyond shared_buffers, plus work_mem headroom).
	DefaultPostgresOverheadMB = 64
	maxMemoryOverheadMB       = 1 << 20
)

// MySQL / MariaDB server configuration profiles (setting branch.mysql_profile).
const (
	MySQLProfileLight    = "light"
	MySQLProfileStandard = "standard"
	DefaultMySQLProfile  = MySQLProfileLight
)

// ValidateMySQLProfile reports whether v is a supported branch.mysql_profile value.
func ValidateMySQLProfile(v string) error {
	switch v {
	case MySQLProfileLight, MySQLProfileStandard:
		return nil
	default:
		return fmt.Errorf("must be %q or %q", MySQLProfileLight, MySQLProfileStandard)
	}
}

// DefaultMySQLOverheadForProfile returns the default non-cache overhead in MiB
// for engine e under profile ("light" or "standard"; empty defaults to "light")
// and whether performance_schema is enabled.
func DefaultMySQLOverheadForProfile(e Engine, profile string, perfSchema bool) int {
	switch e {
	case MySQL:
		if profile == MySQLProfileStandard {
			if perfSchema {
				return DefaultMySQLStandardOverheadMB
			}
			return DefaultMySQLStandardNoPSOverheadMB
		}
		if perfSchema {
			return DefaultMySQLOverheadMB + DefaultMySQLPerfSchemaOverheadMB
		}
		return DefaultMySQLOverheadMB
	case MariaDB:
		if profile == MySQLProfileStandard {
			if perfSchema {
				return DefaultMariaDBStandardOverheadMB
			}
			return DefaultMariaDBStandardNoPSOverheadMB
		}
		if perfSchema {
			return DefaultMariaDBOverheadMB + DefaultMariaDBPerfSchemaOverheadMB
		}
		return DefaultMariaDBOverheadMB
	default:
		return EngineOverheadMB(e)
	}
}

// EngineOverheadMB returns the placement overhead in MiB for engine e: the
// value declared on its EngineSpec when > 0, else DefaultServerOverheadMB.
func EngineOverheadMB(e Engine) int {
	if spec, ok := DefaultRuntimes.Spec(e); ok && spec.MemoryOverheadMB > 0 {
		return spec.MemoryOverheadMB
	}
	return DefaultServerOverheadMB
}

var enginePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// allowedZFSProps are dataset performance-tuning properties an engine spec may set.
var allowedZFSProps = map[string]bool{
	"recordsize":           true,
	"compression":          true,
	"atime":                true,
	"relatime":             true,
	"xattr":                true,
	"logbias":              true,
	"sync":                 true,
	"primarycache":         true,
	"secondarycache":       true,
	"redundant_metadata":   true,
	"dnodesize":            true,
	"special_small_blocks": true,
}

var zfsPropValuePattern = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*$`)

func (s EngineSpec) validateZFSProps(bad func(string, ...any) error) error {
	for k, v := range s.ZFSProps {
		if !allowedZFSProps[k] {
			return bad("ZFS property %q is not allowed", k)
		}
		if !zfsPropValuePattern.MatchString(v) {
			return bad("ZFS property %q has invalid value %q", k, v)
		}
	}
	return nil
}

func (s EngineSpec) validateProtocols(bad func(string, ...any) error) error {
	if len(s.Protocols) == 0 {
		return nil
	}
	primaries := 0
	seen := map[string]bool{}
	for _, p := range s.Protocols {
		if p.Name == "" || seen[p.Name] {
			return bad("protocol names must be set and unique")
		}
		seen[p.Name] = true
		if p.Primary {
			primaries++
		}
	}
	if primaries != 1 {
		return bad("exactly one protocol must be primary, got %d", primaries)
	}
	return nil
}

func (s EngineSpec) validate() (*regexp.Regexp, error) {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: engine %q: %s", ErrInvalidEngineSpec, s.Engine, fmt.Sprintf(format, a...))
	}
	if !enginePattern.MatchString(string(s.Engine)) {
		return nil, bad("name must match %s", enginePattern)
	}
	if s.RunAsUser == "root" {
		return nil, bad("must not run as root")
	}
	if s.MemoryOverheadMB < 0 || s.MemoryOverheadMB > maxMemoryOverheadMB {
		return nil, bad("memory_overhead_mb %d out of range [0, %d]", s.MemoryOverheadMB, maxMemoryOverheadMB)
	}
	if err := s.validateZFSProps(bad); err != nil {
		return nil, err
	}
	if err := s.validateProtocols(bad); err != nil {
		return nil, err
	}
	re := versionPattern
	if s.VersionPattern != "" {
		var err error
		if re, err = compileVersionPattern(s.VersionPattern); err != nil {
			return nil, bad("version pattern: %v", err)
		}
	}
	return re, nil
}

// RuntimeRegistry knows the engines db-branch can run.
type RuntimeRegistry struct {
	mu    sync.RWMutex
	specs map[Engine]EngineSpec
}

// NewRuntimeRegistry returns an empty registry.
func NewRuntimeRegistry() *RuntimeRegistry {
	return &RuntimeRegistry{specs: map[Engine]EngineSpec{}}
}

// Register adds an engine; one that breaks the contract, or is registered already, is refused.
func (r *RuntimeRegistry) Register(s EngineSpec) error {
	re, err := s.validate()
	if err != nil {
		return err
	}
	s.versionRE = re
	s = s.Clone()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.specs[s.Engine]; dup {
		return fmt.Errorf("%w: engine %q is registered already", ErrInvalidEngineSpec, s.Engine)
	}
	r.specs[s.Engine] = s
	return nil
}

// Spec returns the declaration of a registered engine.
func (r *RuntimeRegistry) Spec(e Engine) (EngineSpec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.specs[e]
	return s.Clone(), ok
}

// Engines lists the registered engines in name order.
func (r *RuntimeRegistry) Engines() []Engine {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Engine, 0, len(r.specs))
	for e := range r.specs {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Parse parses "engine@version" for a registered engine.
func (r *RuntimeRegistry) Parse(s string) (RuntimeRef, error) {
	engine, version, ok := strings.Cut(s, "@")
	spec, known := r.Spec(Engine(engine))
	if !ok || !known || !spec.versionRE.MatchString(version) {
		return RuntimeRef{}, fmt.Errorf("%w %q: want engine@version, e.g. mysql@8.4.13 or postgres@17.2", ErrInvalidRuntime, s)
	}
	return RuntimeRef{Engine: Engine(engine), Version: version}, nil
}

// ParseStored parses "engine@version" from persisted state. If engine is
// registered in r, its VersionPattern is enforced; otherwise engine and version
// syntax are validated safely so nodes without a loaded module can still read
// cluster state without failing JSON decoding.
func (r *RuntimeRegistry) ParseStored(s string) (RuntimeRef, error) {
	engine, version, ok := strings.Cut(s, "@")
	if !ok || !enginePattern.MatchString(engine) {
		return RuntimeRef{}, fmt.Errorf("%w %q: want engine@version", ErrInvalidRuntime, s)
	}
	if spec, known := r.Spec(Engine(engine)); known {
		if !spec.versionRE.MatchString(version) {
			return RuntimeRef{}, fmt.Errorf("%w %q: want engine@version, e.g. mysql@8.4.13 or postgres@17.2", ErrInvalidRuntime, s)
		}
		return RuntimeRef{Engine: Engine(engine), Version: version}, nil
	}
	if !safeStoredVersion(version) {
		return RuntimeRef{}, fmt.Errorf("%w %q: invalid version", ErrInvalidRuntime, s)
	}
	return RuntimeRef{Engine: Engine(engine), Version: version}, nil
}

func safeStoredVersion(v string) bool {
	if !printableToken(v, 64) || strings.HasPrefix(v, "-") || strings.Contains(v, "..") || !strings.ContainsAny(v, "0123456789") {
		return false
	}
	return !strings.ContainsAny(v, `/\;%$"'`)
}

// DSN is the URL a client uses to reach an instance of the engine.
func (e EngineSpec) DSN(host string, port int, user, password string) string {
	if e.FormatDSN != nil {
		return e.FormatDSN(host, port, user, password)
	}
	return formatDSN(e.Engine, host, port, user, password, "/")
}

// CheckUpgradePath decides whether a branch on from may move to to: the
// rules every engine shares, then the engine's own (EngineSpec.CheckUpgradePath).
func (r *RuntimeRegistry) CheckUpgradePath(from, to RuntimeRef) error {
	if err := checkUpgradeDirection(from, to); err != nil {
		return err
	}
	if spec, ok := r.Spec(to.Engine); ok && spec.CheckUpgradePath != nil {
		return spec.CheckUpgradePath(from, to)
	}
	return nil
}

// A version becomes part of paths and unit names, so a custom pattern must
// anchor the whole string (not one alternative of it) and must not let a path
// separator, whitespace or a dot-dot through.
var unsafeVersions = unsafeProbes()

func unsafeProbes() []string {
	probes := []string{"", ".", "..", "a..b", "1.2/../x", "-x", "a\x00b"}
	// each character a path or unit name cannot take, alone and between letters and digits
	for _, c := range []string{"/", "\\", " ", "\t", "\n", "\r", "%", ";", "$", "\"", "'"} {
		probes = append(probes, c, "a"+c+"b", "1"+c+"2")
	}
	return probes
}

func compileVersionPattern(pattern string) (*regexp.Regexp, error) {
	tree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, err
	}
	n := len(tree.Sub)
	if tree.Op != syntax.OpConcat || n < 2 || tree.Sub[0].Op != syntax.OpBeginText || tree.Sub[n-1].Op != syntax.OpEndText {
		return nil, errors.New("must start with ^ and end with $ around the whole expression")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	for _, v := range unsafeVersions {
		if re.MatchString(v) {
			return nil, fmt.Errorf("accepts %q, which is not safe in a path", v)
		}
	}
	return re, nil
}
