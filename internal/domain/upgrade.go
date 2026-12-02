package domain

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ProtocolBranchRuntime is the cluster protocol from which a branch may run
// another runtime than its base (branch upgrade). Older nodes would rebuild or
// reset such a branch on the base runtime's binaries without noticing.
const ProtocolBranchRuntime = 16

// ProtocolBranchPause is the cluster protocol from which a branch may be
// paused. A paused branch is a status inside put_branch (no new command), but a
// node that does not know it would not start or reap it correctly.
const ProtocolBranchPause = 18

// ProtocolPGMajorUpgrade is the cluster protocol from which a branch may carry
// background statistics update fields (StatsUpdating, StatsWarning) inside
// insert_branch / put_branch after a PostgreSQL major upgrade.
const ProtocolPGMajorUpgrade = 31

// ErrUpgradeRefused is returned for an upgrade db-branch does not do.
var ErrUpgradeRefused = errors.New("upgrade not allowed")

// FindingLevel says how serious a pre-check or log finding is.
type FindingLevel string

const (
	LevelError   FindingLevel = "error"
	LevelWarning FindingLevel = "warning"
	LevelInfo    FindingLevel = "info"
)

// Finding is one line of an upgrade pre-check or of the server log read
// during the upgrade.
type Finding struct {
	Level   FindingLevel `json:"level"`
	Code    string       `json:"code"`
	Message string       `json:"message"`
}

// Finding codes.
const (
	CodeUpgradePath        = "upgrade_path"
	CodeRuntimeMissing     = "runtime_not_installed"
	CodeDiskSpace          = "disk_space"
	CodeInsufficientSpace  = "insufficient_space"
	CodeNativePassword     = "native_password_users"
	CodeNativePasswordGone = "native_password_removed"
	CodeBranchUser         = "branch_user_converted"
	CodeOldPassword        = "old_password_users"
	CodePartitionEngine    = "partitions_not_innodb"
	CodeConfigInvalid      = "config_invalid"
	CodeConfigAdapted      = "config_adapted"
	CodeManyRelations      = "many_relations"
	CodeManyLargeObjects   = "many_large_objects"
	CodeLargeDatabase      = "large_database"
	CodeExtensionMissing   = "extension_missing"
	CodeExtensionUpdate    = "extension_update"
	CodeLogicalReplication = "logical_replication"
	CodePGCheckError       = "pg_upgrade_check_error"
	CodePGCheckWarning     = "pg_upgrade_check_warning"
	CodeStatsUpdate        = "stats_update"
	CodeLogWarning         = "log_warning"
	CodeLogError           = "log_error"
	CodeLogProgress        = "log_upgrade"
)

// HasErrors reports whether any finding is an error.
func HasErrors(fs []Finding) bool {
	for _, f := range fs {
		if f.Level == LevelError {
			return true
		}
	}
	return false
}

// UpgradeStatus is how an upgrade request ended.
type UpgradeStatus string

const (
	UpgradeChecked    UpgradeStatus = "checked"     // check only: nothing changed
	UpgradeUpgraded   UpgradeStatus = "upgraded"    // the branch runs the new runtime
	UpgradeRolledBack UpgradeStatus = "rolled_back" // failed; the branch is back on the old runtime
	UpgradeFailed     UpgradeStatus = "failed"      // failed; kept as it is (no rollback)
	UpgradeRefused    UpgradeStatus = "refused"     // the pre-check found errors; nothing changed
	UpgradeAborted    UpgradeStatus = "aborted"     // failed before anything changed; the branch is as it was
)

// UpgradeResult is the result of a branch upgrade operation.
type UpgradeResult struct {
	Branch     string        `json:"branch"`
	From       RuntimeRef    `json:"from"`
	To         RuntimeRef    `json:"to"`
	Status     UpgradeStatus `json:"status"`
	CheckOnly  bool          `json:"check_only"`
	Checkpoint string        `json:"checkpoint,omitempty"`
	PreCheck   []Finding     `json:"pre_check"`
	Log        []Finding     `json:"log"`
	Error      string        `json:"error,omitempty"`
	LogExcerpt string        `json:"log_excerpt,omitempty"`
}

// UpgradeFailedPrefix starts Branch.Error of a branch left failed by an
// upgrade that was not rolled back.
const UpgradeFailedPrefix = "upgrade failed: "

// PGClusterMeta records the old PostgreSQL cluster's locale settings read
// while it was running, so initdb for the new cluster can match them.
type PGClusterMeta struct {
	Encoding       string
	LCCollate      string
	LCCtype        string
	LocaleProvider string
	Locale         string
}

// UpgradePlan is what an engine found out about moving a running server to
// another runtime.
type UpgradePlan struct {
	Findings []Finding
	// LegacyAuth: accounts use MySQL's mysql_native_password, so the new
	// server must keep that plugin loaded (8.4 disables it by default).
	LegacyAuth bool
	// Timeout scales the upgrade operation deadline (0: engine default).
	Timeout time.Duration
	// PGMeta holds PostgreSQL cluster locale metadata captured during pre-check.
	PGMeta *PGClusterMeta
}

// Login is a database account of a branch.
type Login struct{ User, Password string }

// UpgradeLog is what the server logged while it started on the new runtime.
type UpgradeLog struct {
	Findings []Finding
	// Excerpt is the end of the error log (also when the start failed).
	Excerpt string
	// NeedsStats indicates that optimizer statistics should be refreshed in
	// the background once the branch is ready (PostgreSQL major upgrade).
	NeedsStats bool
}

// UpgradeContext passes the old runtime, pre-check plan, and progress reporter
// to an engine that replaces on-disk files during an upgrade (e.g. pg_upgrade).
type UpgradeContext struct {
	From   RuntimeRef
	Plan   UpgradePlan
	Report func(phase string)
}

// Upgrader is implemented by a DBServer that can move an instance to another
// runtime of its engine.
type Upgrader interface {
	// CheckUpgrade inspects the running server s (still on its old runtime).
	CheckUpgrade(ctx context.Context, s Server, to RuntimeRef, own Login) (UpgradePlan, error)
	// StartUpgraded starts s, whose Runtime is the new one, over data a
	// clean shutdown of the old runtime left, and reads its log. login is the
	// branch's own account.
	StartUpgraded(ctx context.Context, s Server, login Login) (UpgradeLog, error)
}

// MajorUpgrader is an optional extension of Upgrader for engines that need the
// old runtime and progress reporting when running the upgrade (pg_upgrade).
type MajorUpgrader interface {
	Upgrader
	StartMajorUpgraded(ctx context.Context, s Server, login Login, up UpgradeContext) (UpgradeLog, error)
}

// MissingStatsUpdater is a DBServer that can populate missing optimizer
// statistics asynchronously after a major upgrade.
type MissingStatsUpdater interface {
	UpdateMissingStats(ctx context.Context, s Server) error
}

type version struct{ major, minor, patch, build int }

func (v version) less(o version) bool {
	if v.major != o.major {
		return v.major < o.major
	}
	if v.minor != o.minor {
		return v.minor < o.minor
	}
	if v.patch != o.patch {
		return v.patch < o.patch
	}
	return v.build < o.build
}

func parseVersion(s string) version {
	s, _, _ = strings.Cut(s, "-")
	var n [4]int
	for i, p := range strings.SplitN(s, ".", 4) {
		n[i], _ = strconv.Atoi(p)
	}
	return version{major: n[0], minor: n[1], patch: n[2], build: n[3]}
}

// mysqlLTS are the long-term-support series; an upgrade may not jump over one.
var mysqlLTS = []version{{major: 5, minor: 7}, {major: 8, minor: 0}, {major: 8, minor: 4}, {major: 9, minor: 7}}

// CheckUpgradePath decides whether a branch on from may move to to, by the
// rules of the engines in DefaultRuntimes.
func CheckUpgradePath(from, to RuntimeRef) error { return DefaultRuntimes.CheckUpgradePath(from, to) }

func checkUpgradeDirection(from, to RuntimeRef) error {
	if from.Engine != to.Engine {
		return fmt.Errorf("%w: %s cannot become %s: an upgrade stays within one engine", ErrUpgradeRefused, from, to)
	}
	switch compareVersions(from.Version, to.Version) {
	case 0:
		return fmt.Errorf("%w: the branch already runs %s", ErrUpgradeRefused, from)
	case 1:
		return fmt.Errorf("%w: %s to %s is a downgrade, and downgrades are not supported; restore a checkpoint taken on the older version instead", ErrUpgradeRefused, from, to)
	}
	return nil
}

// compareVersions orders two versions of one engine: -1 if a is older, 0 if
// they are the same, 1 if a is newer. Versions of the form major.minor.patch
// ("8.4.13", "17.2-custom": a suffix after "-" does not count) compare by those
// numbers; all others ("v10", "2026a", "25.3.1.2703") compare naturally: runs of
// digits by value.
func compareVersions(a, b string) int {
	if isPlainVersion(a) && isPlainVersion(b) {
		pa, pb := parseVersion(a), parseVersion(b)
		switch {
		case pa == pb:
			return 0
		case pa.less(pb):
			return -1
		}
		return 1
	}
	return naturalCompare(a, b)
}

// isPlainVersion: one to four numbers (at most 9 digits each, avoiding
// strconv.Atoi overflow) separated by dots, then maybe "-suffix".
func isPlainVersion(s string) bool {
	s, _, _ = strings.Cut(s, "-")
	parts := strings.Split(s, ".")
	if len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 9 || strings.TrimLeft(p, "0123456789") != "" {
			return false
		}
	}
	return true
}

// naturalCompare compares strings with runs of digits taken by value.
func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		if isDigitByte(a[0]) && isDigitByte(b[0]) {
			na, ra := digitRun(a)
			nb, rb := digitRun(b)
			if c := cmpDigits(na, nb); c != 0 {
				return c
			}
			a, b = ra, rb
			continue
		}
		if a[0] != b[0] {
			if a[0] < b[0] {
				return -1
			}
			return 1
		}
		a, b = a[1:], b[1:]
	}
	switch {
	case a == "" && b == "":
		return 0
	case a == "":
		return -1
	}
	return 1
}

func isDigitByte(c byte) bool { return c >= '0' && c <= '9' }

func digitRun(s string) (run, rest string) {
	i := 0
	for i < len(s) && isDigitByte(s[i]) {
		i++
	}
	return s[:i], s[i:]
}

// cmpDigits compares two digit strings by value without converting them.
func cmpDigits(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	switch {
	case len(a) != len(b):
		if len(a) < len(b) {
			return -1
		}
		return 1
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func pgMajor(v version) version {
	if v.major >= 10 {
		return version{major: v.major}
	}
	return version{major: v.major, minor: v.minor}
}

func checkPostgresPath(_, _ RuntimeRef) error {
	return nil
}

// MariaDB supports in-series upgrades as well as direct upgrades across LTS
// series without requiring intermediate stops.
func checkMariaDBPath(_, _ RuntimeRef) error {
	return nil
}

// IsPGMajorUpgrade reports whether moving from from to to crosses a
// PostgreSQL major version boundary.
func IsPGMajorUpgrade(from, to RuntimeRef) bool {
	if from.Engine != Postgres || to.Engine != Postgres {
		return false
	}
	return pgMajor(parseVersion(from.Version)) != pgMajor(parseVersion(to.Version))
}

func checkMySQLPath(from, to RuntimeRef) error {
	a, b := parseVersion(from.Version), parseVersion(to.Version)
	if a.major < 5 || (a.major == 5 && a.minor < 6) {
		return fmt.Errorf("%w: %s is too old; upgrades start from MySQL 5.6", ErrUpgradeRefused, from)
	}
	sa, sb := version{major: a.major, minor: a.minor}, version{major: b.major, minor: b.minor}
	for _, l := range mysqlLTS {
		if sa.less(l) && l.less(sb) {
			return fmt.Errorf("%w: %s to %s would skip the long-term-support series %d.%d; upgrade to mysql@%d.%d.x first", ErrUpgradeRefused, from, to, l.major, l.minor, l.major, l.minor)
		}
	}
	return nil
}

// MySQLSeries returns the "8.4" of a MySQL version.
func MySQLSeries(v string) string {
	p := parseVersion(v)
	return fmt.Sprintf("%d.%d", p.major, p.minor)
}

// RuntimeProp writes a runtime as a ZFS property value (which cannot hold "@").
func RuntimeProp(r RuntimeRef) string {
	if r == (RuntimeRef{}) {
		return ""
	}
	return string(r.Engine) + ":" + r.Version
}

// ParseRuntimeProp is the inverse of RuntimeProp; ok is false for "" and anything unreadable.
func ParseRuntimeProp(s string) (RuntimeRef, bool) {
	e, v, found := strings.Cut(s, ":")
	if !found {
		return RuntimeRef{}, false
	}
	r, err := ParseRuntimeRef(e + "@" + v)
	return r, err == nil
}
