package domain

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ProtocolDBConfigOverride is the cluster protocol from which Base.ConfigOverride
// and set_base_config are understood by every cluster node.
const ProtocolDBConfigOverride = 39

// ErrInvalidConfigOverride is returned when a config override fragment fails
// syntax, forbidden-key, duplicate-key, or runtime validation.
var ErrInvalidConfigOverride = errors.New("invalid config override")

// Config layer names reported in EffectiveConfig and error attribution.
const (
	ConfigLayerFixed   = "fixed"
	ConfigLayerProfile = "profile"
	ConfigLayerEngine  = "engine"
	ConfigLayerBase    = "base"
	ConfigLayerModule  = "module"
)

// ConfigOverrideRestartNotice tells API and console callers when saved overrides take effect.
const ConfigOverrideRestartNotice = "Changes apply from the next server start (restarted, resumed, restored, forked, or upgraded branches and bases)."

const maxConfigOverrideBytes = 64 * 1024

// ConfigEntry represents one parsed or effective configuration line and its origin layer.
type ConfigEntry struct {
	Key          string `json:"key"`
	Value        string `json:"value"`
	Line         string `json:"line"`
	Layer        string `json:"layer"`
	LineNum      int    `json:"line_num,omitempty"`
	RenderedLine int    `json:"-"`
}

// EffectiveConfig describes the layered server configuration and any non-fatal warnings.
type EffectiveConfig struct {
	Entries  []ConfigEntry `json:"effective"`
	Warnings []string      `json:"warnings,omitempty"`
}

// ConfigValidator is an optional DBServer capability that validates a Server's
// configuration against its runtime binary without starting the server.
type ConfigValidator interface {
	ValidateConfig(ctx context.Context, s Server) error
}

// ConfigInspector is an optional DBServer capability that renders the full
// effective configuration (fixed, profile, engine, base, module) with layer tags.
type ConfigInspector interface {
	InspectConfig(ctx context.Context, s Server) EffectiveConfig
}

// SupportsConfigOverride reports whether engine supports config overrides.
func SupportsConfigOverride(engine Engine) bool {
	return engine == MySQL || engine == MariaDB || engine == Postgres
}

// ConfigSettingKey returns the core settings key holding engine-wide defaults for engine.
func ConfigSettingKey(engine Engine) (string, bool) {
	switch engine {
	case MySQL:
		return "config.mysql", true
	case MariaDB:
		return "config.mariadb", true
	case Postgres:
		return "config.postgres", true
	default:
		return "", false
	}
}

var forbiddenMySQLKeySet = map[string]bool{
	// Managed by db-branch / systemd / ProxySQL / ZFS layout:
	"datadir":                      true,
	"basedir":                      true,
	"port":                         true,
	"bind_address":                 true,
	"admin_address":                true,
	"admin_port":                   true,
	"create_admin_listener_thread": true,
	"extra_port":                   true,
	"extra_max_connections":        true,
	"socket":                       true,
	"pid_file":                     true,
	"log_error":                    true,
	"log_basename":                 true,
	"log_bin":                      true,
	"log_bin_index":                true,
	"log_bin_basename":             true,
	"relay_log":                    true,
	"relay_log_index":              true,
	"relay_log_info_file":          true,
	"master_info_file":             true,
	"secure_file_priv":             true,
	"secure_backup_file_priv":      true,
	"local_infile":                 true,
	"skip_networking":              true,
	"networking":                   true,
	"user":                         true,
	"partial_revokes":              true,
	"mysqlx":                       true,
	"innodb_buffer_pool_size":      true,
	"innodb_doublewrite":           true,
	"performance_schema":           true,
	// Arbitrary code / plugins / SQL hooks / auth bypass / debug:
	"plugin_load":       true,
	"plugin_load_add":   true,
	"plugin_dir":        true,
	"early_plugin_load": true,
	"keyring_file_data": true,
	"audit_log_file":    true,
	"server_audit_file_path": true,
	"init_file":         true,
	"init_connect":      true,
	"init_slave":        true,
	"init_replica":      true,
	"skip_grant_tables": true,
	"grant_tables":      true,
	"debug":             true,
	"core_file":         true,
	// Filesystem / ZFS dataset boundary / TLS key paths:
	"chroot":                      true,
	"innodb_directories":          true,
	"innodb_data_home_dir":        true,
	"innodb_data_file_path":       true,
	"innodb_temp_data_file_path":  true,
	"innodb_temp_tablespaces_dir": true,
	"innodb_doublewrite_dir":      true,
	"innodb_redo_log_archive_dirs": true,
	"innodb_log_group_home_dir":   true,
	"innodb_undo_directory":       true,
	"innodb_tmpdir":               true,
	"aria_log_dir_path":           true,
	"character_sets_dir":          true,
	"lc_messages_dir":             true,
	"tmpdir":                      true,
	"slave_load_tmpdir":           true,
	"replica_load_tmpdir":         true,
	"general_log_file":            true,
	"slow_query_log_file":         true,
	"log_slow_query_file":         true,
	"ssl_ca":                      true,
	"ssl_capath":                  true,
	"ssl_cert":                    true,
	"ssl_key":                     true,
	"ssl_crl":                     true,
	"ssl_crlpath":                 true,
	"tls_version":                 true,
}

var (
	mysqlForbiddenPrefixes = []string{
		"admin_", "plugin", "keyring", "audit_log", "server_audit",
		"ssl_", "tls_", "log_bin", "relay_log", "debug", "mysqlx",
	}
	mysqlForbiddenSuffixes = []string{
		"_file", "_dir", "_directory", "_path", "_basename", "_index", "_tmpdir", "_dirs",
	}
	// Exact safe keys that match a forbidden prefix/suffix pattern safely:
	safeMySQLExactKeys = map[string]bool{
		"general_log":                true,
		"slow_query_log":             true,
		"innodb_adaptive_hash_index": true,
		"lc_messages":                true,
		"log_slow_query":             true,
	}
	safePostgresExactKeys = map[string]bool{
		"search_path": true,
	}
	mysqlSlashValueAllowlist = map[string]bool{
		"default_time_zone": true,
		"time_zone":         true,
	}
	pgSlashValueAllowlist = map[string]bool{
		"timezone":     true,
		"log_timezone": true,
	}
)

var forbiddenPostgresKeySet = map[string]bool{
	// Managed by db-branch / systemd / ZFS layout:
	"data_directory":          true,
	"hba_file":                true,
	"ident_file":              true,
	"port":                    true,
	"listen_addresses":        true,
	"unix_socket_directories": true,
	"unix_socket_group":       true,
	"unix_socket_permissions": true,
	"shared_buffers":          true,
	"log_directory":           true,
	"log_filename":            true,
	"external_pid_file":       true,
	"config_file":             true,
	"stats_temp_directory":    true,
	"jit":                     true, // fixed to off in db-branch-postgres@.service (-c jit=off)
	// Extensions / shared libraries / arbitrary code:
	"shared_preload_libraries":  true,
	"local_preload_libraries":   true,
	"session_preload_libraries": true,
	"dynamic_library_path":      true,
	"extension_control_path":    true,
	"extension_destdir":         true,
	"archive_library":           true,
	// Replication / recovery / command execution:
	"primary_conninfo":         true,
	"primary_slot_name":        true,
	"recovery_min_apply_delay": true,
	"archive_command":          true,
	"restore_command":          true,
	"archive_cleanup_command":  true,
	"recovery_end_command":     true,
	// Config file inclusion:
	"include":           true,
	"include_dir":       true,
	"include_if_exists": true,
	// Key / TLS file paths & passphrase commands:
	"krb_server_keyfile":                     true,
	"ssl_ca_file":                            true,
	"ssl_cert_file":                          true,
	"ssl_crl_file":                           true,
	"ssl_crl_dir":                            true,
	"ssl_key_file":                           true,
	"ssl_dh_params_file":                     true,
	"ssl_passphrase_command":                 true,
	"ssl_passphrase_command_supports_reload": true,
}

// ForbiddenMySQLKeys returns a sorted copy of the forbidden MySQL/MariaDB option keys.
func ForbiddenMySQLKeys() []string {
	return sortedMapKeys(forbiddenMySQLKeySet)
}

// ForbiddenPostgresKeys returns a sorted copy of the forbidden PostgreSQL GUC keys.
func ForbiddenPostgresKeys() []string {
	return sortedMapKeys(forbiddenPostgresKeySet)
}

func sortedMapKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var (
	mysqlKeyPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]*$`)
	pgKeyPattern    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?$`)
	pgIdentPrefixRE = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_.]*)`)
	pgNumEscapeRE   = regexp.MustCompile(`\\(?:[0-7]|[xXuU])`)
)

// NormalizeConfigOverrideText normalizes CRLF line endings and rejects NUL bytes,
// bare CR, invalid control characters, and oversized fragments.
func NormalizeConfigOverrideText(raw string) (string, error) {
	if len(raw) > maxConfigOverrideBytes {
		return "", fmt.Errorf("%w: config override exceeds %d bytes", ErrInvalidConfigOverride, maxConfigOverrideBytes)
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: NUL byte is not allowed", ErrInvalidConfigOverride)
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.ContainsRune(norm, '\r') {
		return "", fmt.Errorf("%w: carriage return is not allowed", ErrInvalidConfigOverride)
	}
	for i := 0; i < len(norm); i++ {
		b := norm[i]
		if (b < 0x20 && b != '\n' && b != '\t') || b == 0x7f {
			return "", fmt.Errorf("%w: control character 0x%02x is not allowed", ErrInvalidConfigOverride, b)
		}
	}
	return norm, nil
}

// ParseAndValidateConfigOverride parses raw according to engine's config format
// and rejects syntax errors, forbidden keys, and duplicate keys.
func ParseAndValidateConfigOverride(engine Engine, raw string) ([]ConfigEntry, error) {
	if !SupportsConfigOverride(engine) {
		return nil, fmt.Errorf("%w: unsupported engine %q", ErrFeatureNotSupported, engine)
	}
	norm, err := NormalizeConfigOverrideText(raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(norm) == "" {
		return nil, nil
	}
	if engine == Postgres {
		return parsePostgresOverride(norm)
	}
	return parseMySQLOverride(norm)
}

func parseMySQLOverride(norm string) ([]ConfigEntry, error) {
	lines := strings.Split(norm, "\n")
	entries := make([]ConfigEntry, 0, len(lines))
	seen := map[string]int{}
	seenToggle := map[string]int{}
	for idx, line := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasSuffix(trimmed, `\`) {
			return nil, fmt.Errorf("%w: line %d: trailing backslash line continuation is not allowed", ErrInvalidConfigOverride, lineNum)
		}
		if strings.HasPrefix(trimmed, "!") {
			return nil, fmt.Errorf("%w: line %d: include directives (%q) are not allowed", ErrInvalidConfigOverride, lineNum, trimmed)
		}
		if strings.HasPrefix(trimmed, "[") {
			return nil, fmt.Errorf("%w: line %d: section header %q is not allowed (options go under [mysqld])", ErrInvalidConfigOverride, lineNum, trimmed)
		}
		entry, err := parseMySQLLine(trimmed, lineNum)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[entry.Key]; dup {
			return nil, fmt.Errorf("%w: line %d: duplicate option %q (already set on line %d)", ErrInvalidConfigOverride, lineNum, entry.Key, prev)
		}
		baseKey := stripMySQLTogglePrefix(entry.Key)
		if prev, dup := seenToggle[baseKey]; dup {
			return nil, fmt.Errorf("%w: line %d: option %q conflicts with %q on line %d", ErrInvalidConfigOverride, lineNum, entry.Key, baseKey, prev)
		}
		seen[entry.Key] = lineNum
		seenToggle[baseKey] = lineNum
		entries = append(entries, entry)
	}
	return entries, nil
}

func parseMySQLLine(trimmed string, lineNum int) (ConfigEntry, error) {
	rawKey, rawVal, hasEq := strings.Cut(trimmed, "=")
	rawKey = strings.TrimSpace(rawKey)
	if !mysqlKeyPattern.MatchString(rawKey) {
		return ConfigEntry{}, fmt.Errorf("%w: line %d: invalid option name %q", ErrInvalidConfigOverride, lineNum, rawKey)
	}
	canon := CanonicalMySQLKey(rawKey)
	if forbidden, reason := isForbiddenMySQLKey(canon); forbidden {
		return ConfigEntry{}, fmt.Errorf("%w: line %d: %s is forbidden (%s)", ErrInvalidConfigOverride, lineNum, rawKey, reason)
	}
	val := ""
	rendered := rawKey
	if hasEq {
		val = strings.TrimSpace(rawVal)
		if err := validateConfigValuePaths(lineNum, stripMySQLTogglePrefix(canon), val, mysqlSlashValueAllowlist, false); err != nil {
			return ConfigEntry{}, err
		}
		rendered = rawKey + "=" + val
	}
	return ConfigEntry{Key: canon, Value: val, Line: rendered, LineNum: lineNum}, nil
}

func validateConfigValuePaths(lineNum int, canonKey, val string, slashAllow map[string]bool, checkNumEscapes bool) error {
	if checkNumEscapes && pgNumEscapeRE.MatchString(val) {
		return fmt.Errorf("%w: line %d: octal/hex/unicode backslash escape is not allowed in %s value", ErrInvalidConfigOverride, lineNum, canonKey)
	}
	cleanVal := strings.ReplaceAll(val, `\`, "")
	if strings.Contains(cleanVal, "..") {
		return fmt.Errorf("%w: line %d: '..' is not allowed in %s value", ErrInvalidConfigOverride, lineNum, canonKey)
	}
	if strings.ContainsRune(cleanVal, '/') && !slashAllow[canonKey] {
		return fmt.Errorf("%w: line %d: '/' is not allowed in %s value", ErrInvalidConfigOverride, lineNum, canonKey)
	}
	return nil
}

// CanonicalMySQLKey normalizes a MySQL/MariaDB option name: lowercase, '-' -> '_',
// and leading loose_/maximum_ prefixes stripped.
func CanonicalMySQLKey(k string) string {
	norm := strings.ToLower(strings.TrimSpace(k))
	norm = strings.ReplaceAll(norm, "-", "_")
	for {
		switch {
		case strings.HasPrefix(norm, "loose_"):
			norm = strings.TrimPrefix(norm, "loose_")
		case strings.HasPrefix(norm, "maximum_"):
			norm = strings.TrimPrefix(norm, "maximum_")
		default:
			return norm
		}
	}
}

func stripMySQLTogglePrefix(canon string) string {
	for _, p := range []string{"skip_", "disable_", "enable_"} {
		if strings.HasPrefix(canon, p) {
			return strings.TrimPrefix(canon, p)
		}
	}
	return canon
}

func isForbiddenMySQLKey(canon string) (bool, string) {
	base := stripMySQLTogglePrefix(canon)
	for _, k := range []string{canon, base} {
		if forbiddenMySQLKeySet[k] {
			if k != canon {
				return true, fmt.Sprintf("toggles forbidden option %q", k)
			}
			return true, "managed by db-branch or disallowed"
		}
	}
	if safeMySQLExactKeys[base] || safeMySQLExactKeys[canon] {
		return false, ""
	}
	for _, k := range []string{canon, base} {
		if reason := matchMySQLForbiddenPattern(k); reason != "" {
			return true, reason
		}
	}
	for fk := range forbiddenMySQLKeySet {
		if strings.HasPrefix(fk, base) {
			return true, fmt.Sprintf("abbreviates forbidden option %q", fk)
		}
	}
	return false, ""
}

func matchMySQLForbiddenPattern(k string) string {
	for _, p := range mysqlForbiddenPrefixes {
		if strings.HasPrefix(k, p) {
			return fmt.Sprintf("matches forbidden %q option group", p)
		}
	}
	for _, s := range mysqlForbiddenSuffixes {
		if strings.HasSuffix(k, s) {
			return fmt.Sprintf("path/file option (%q) is not allowed", s)
		}
	}
	return ""
}

func parsePostgresOverride(norm string) ([]ConfigEntry, error) {
	lines := strings.Split(norm, "\n")
	entries := make([]ConfigEntry, 0, len(lines))
	seen := map[string]int{}
	for idx, line := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if m := pgIdentPrefixRE.FindStringSubmatch(trimmed); len(m) == 2 {
			first := strings.ToLower(m[1])
			if isForbiddenPostgresKey(first) {
				return nil, fmt.Errorf("%w: line %d: %s is forbidden", ErrInvalidConfigOverride, lineNum, first)
			}
		}
		entry, err := parsePostgresLine(trimmed, lineNum)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[entry.Key]; dup {
			return nil, fmt.Errorf("%w: line %d: duplicate parameter %q (already set on line %d)", ErrInvalidConfigOverride, lineNum, entry.Key, prev)
		}
		seen[entry.Key] = lineNum
		entries = append(entries, entry)
	}
	return entries, nil
}

func parsePostgresLine(trimmed string, lineNum int) (ConfigEntry, error) {
	rawKey, rest, hasEq := strings.Cut(trimmed, "=")
	if !hasEq {
		return ConfigEntry{}, fmt.Errorf("%w: line %d: expected 'key = value'", ErrInvalidConfigOverride, lineNum)
	}
	rawKey = strings.TrimSpace(rawKey)
	if !pgKeyPattern.MatchString(rawKey) {
		return ConfigEntry{}, fmt.Errorf("%w: line %d: invalid parameter name %q", ErrInvalidConfigOverride, lineNum, rawKey)
	}
	canon := strings.ToLower(rawKey)
	if isForbiddenPostgresKey(canon) {
		return ConfigEntry{}, fmt.Errorf("%w: line %d: %s is forbidden", ErrInvalidConfigOverride, lineNum, rawKey)
	}
	val, err := parsePostgresValue(strings.TrimSpace(rest), lineNum)
	if err != nil {
		return ConfigEntry{}, err
	}
	if err := validateConfigValuePaths(lineNum, canon, val, pgSlashValueAllowlist, true); err != nil {
		return ConfigEntry{}, err
	}
	return ConfigEntry{
		Key:     canon,
		Value:   val,
		Line:    canon + " = " + val,
		LineNum: lineNum,
	}, nil
}

func parsePostgresValue(rest string, lineNum int) (string, error) {
	if rest == "" || strings.HasPrefix(rest, "#") {
		return "", fmt.Errorf("%w: line %d: missing value", ErrInvalidConfigOverride, lineNum)
	}
	if strings.HasPrefix(rest, "'") {
		return parsePostgresQuotedValue(rest, lineNum)
	}
	val, _, _ := strings.Cut(rest, "#")
	val = strings.TrimSpace(val)
	if val == "" {
		return "", fmt.Errorf("%w: line %d: missing value", ErrInvalidConfigOverride, lineNum)
	}
	if strings.ContainsAny(val, " \t'\"\\;") {
		return "", fmt.Errorf("%w: line %d: unquoted value %q contains whitespace or special characters (wrap in single quotes)", ErrInvalidConfigOverride, lineNum, val)
	}
	return val, nil
}

func parsePostgresQuotedValue(rest string, lineNum int) (string, error) {
	i := 1
	closed := false
	for i < len(rest) {
		ch := rest[i]
		if ch == '\\' {
			if i+1 >= len(rest) {
				return "", fmt.Errorf("%w: line %d: trailing escape in quoted value", ErrInvalidConfigOverride, lineNum)
			}
			i += 2
			continue
		}
		if ch == '\'' {
			if i+1 < len(rest) && rest[i+1] == '\'' {
				i += 2
				continue
			}
			closed = true
			i++
			break
		}
		i++
	}
	if !closed {
		return "", fmt.Errorf("%w: line %d: unclosed single-quoted value", ErrInvalidConfigOverride, lineNum)
	}
	trailing := strings.TrimSpace(rest[i:])
	if trailing != "" && !strings.HasPrefix(trailing, "#") {
		return "", fmt.Errorf("%w: line %d: unexpected trailing tokens after quoted value", ErrInvalidConfigOverride, lineNum)
	}
	return rest[:i], nil
}

func isForbiddenPostgresKey(canon string) bool {
	if forbiddenPostgresKeySet[canon] {
		return true
	}
	if safePostgresExactKeys[canon] {
		return false
	}
	if strings.HasPrefix(canon, "recovery_") {
		return true
	}
	for _, s := range []string{"_file", "_dir", "_directory", "_path", "_command", "_keyfile"} {
		if strings.HasSuffix(canon, s) {
			return true
		}
	}
	return false
}

// LayeredConfig holds resolved override entries in precedence order (engine -> base -> module)
// along with warnings for any engine/base entry shadowed by a module line.
type LayeredConfig struct {
	Entries  []ConfigEntry
	Warnings []string
}

// LayerConfigOverrides parses engineRaw, baseRaw, and module extraLines and combines
// them in precedence order: engine -> base -> module (later layer wins).
// If a module line sets the same option as engine or base, the module line wins and
// the overridden engine/base entry is omitted with a warning.
func LayerConfigOverrides(engine Engine, engineRaw, baseRaw string, extraLines []string) LayeredConfig {
	engEntries, _ := ParseAndValidateConfigOverride(engine, engineRaw)
	for i := range engEntries {
		engEntries[i].Layer = ConfigLayerEngine
	}
	baseEntries, _ := ParseAndValidateConfigOverride(engine, baseRaw)
	for i := range baseEntries {
		baseEntries[i].Layer = ConfigLayerBase
	}
	modEntries := parseExtraEntries(engine, extraLines)

	baseKeys := make(map[string]bool, len(baseEntries))
	for _, e := range baseEntries {
		baseKeys[canonicalCompareKey(engine, e.Key)] = true
	}
	modKeys := make(map[string]string, len(modEntries))
	for _, e := range modEntries {
		modKeys[canonicalCompareKey(engine, e.Key)] = e.Line
	}

	var out LayeredConfig
	appendUser := func(entries []ConfigEntry, checkBaseShadow bool) {
		for _, e := range entries {
			ck := canonicalCompareKey(engine, e.Key)
			if modLine, shadowed := modKeys[ck]; shadowed {
				out.Warnings = append(out.Warnings,
					fmt.Sprintf("config override from %s (%q, line %d) was ignored because a module sets %q",
						e.Layer, e.Line, e.LineNum, modLine))
				continue
			}
			if checkBaseShadow && baseKeys[ck] {
				continue
			}
			out.Entries = append(out.Entries, e)
		}
	}
	appendUser(engEntries, true)
	appendUser(baseEntries, false)
	out.Entries = append(out.Entries, modEntries...)
	return out
}

func canonicalCompareKey(engine Engine, key string) string {
	if engine == Postgres {
		return strings.ToLower(key)
	}
	return stripMySQLTogglePrefix(CanonicalMySQLKey(key))
}

func parseExtraEntries(engine Engine, lines []string) []ConfigEntry {
	var out []ConfigEntry
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		k, v, hasEq := strings.Cut(trimmed, "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		var key string
		if engine == Postgres {
			key = strings.ToLower(k)
		} else {
			key = CanonicalMySQLKey(k)
		}
		line := trimmed
		if !hasEq {
			v = ""
		}
		out = append(out, ConfigEntry{Key: key, Value: v, Line: line, Layer: ConfigLayerModule})
	}
	return out
}

var (
	pgLineErrRE    = regexp.MustCompile(`db-branch\.override\.conf"\s+line\s+(\d+)`)
	pgParamErrRE   = regexp.MustCompile(`(?:unrecognized configuration parameter|invalid value for parameter)\s+"([^"]+)"`)
	mysqlUnknownRE = regexp.MustCompile(`unknown variable\s+'([^'=]+)`)
	mysqlOptionRE  = regexp.MustCompile(`(?:for option|option)\s+'([^']+)'`)
)

// MatchConfigFailureLine attempts to map a server startup or validation error back
// to the originating ConfigEntry (engine or base override).
func MatchConfigFailureLine(entries []ConfigEntry, errText string) (ConfigEntry, bool) {
	if e, ok := matchByRenderedLine(entries, errText); ok {
		return e, true
	}
	if e, ok := matchByCandidateKey(entries, errText); ok {
		return e, true
	}
	return matchByKeySubstring(entries, errText)
}

func matchByRenderedLine(entries []ConfigEntry, errText string) (ConfigEntry, bool) {
	m := pgLineErrRE.FindStringSubmatch(errText)
	if len(m) != 2 {
		return ConfigEntry{}, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return ConfigEntry{}, false
	}
	for _, e := range entries {
		if !isUserOverrideLayer(e.Layer) {
			continue
		}
		if e.RenderedLine == n || (e.RenderedLine == 0 && e.LineNum == n) {
			return e, true
		}
	}
	return ConfigEntry{}, false
}

func matchByCandidateKey(entries []ConfigEntry, errText string) (ConfigEntry, bool) {
	for _, re := range []*regexp.Regexp{pgParamErrRE, mysqlUnknownRE, mysqlOptionRE} {
		m := re.FindStringSubmatch(errText)
		if len(m) != 2 {
			continue
		}
		canonPG := strings.ToLower(strings.TrimSpace(m[1]))
		canonMySQL := CanonicalMySQLKey(m[1])
		stripped := stripMySQLTogglePrefix(canonMySQL)
		for _, e := range entries {
			if !isUserOverrideLayer(e.Layer) {
				continue
			}
			if e.Key == canonPG || e.Key == canonMySQL || canonicalCompareKey(MySQL, e.Key) == stripped {
				return e, true
			}
		}
	}
	return ConfigEntry{}, false
}

func matchByKeySubstring(entries []ConfigEntry, errText string) (ConfigEntry, bool) {
	lower := strings.ToLower(errText)
	for _, e := range entries {
		if !isUserOverrideLayer(e.Layer) || e.Key == "" {
			continue
		}
		hyphenated := strings.ReplaceAll(e.Key, "_", "-")
		if strings.Contains(lower, e.Key) || strings.Contains(lower, hyphenated) {
			return e, true
		}
	}
	return ConfigEntry{}, false
}

func isUserOverrideLayer(layer string) bool {
	return layer == ConfigLayerEngine || layer == ConfigLayerBase
}

// FormatConfigFailureError attaches the offending layer/line to err when identifiable.
func FormatConfigFailureError(entries []ConfigEntry, err error) error {
	if err == nil {
		return nil
	}
	if e, ok := MatchConfigFailureLine(entries, err.Error()); ok {
		return fmt.Errorf("config override error in %s layer (line %d: %s): %w", e.Layer, e.LineNum, e.Line, err)
	}
	return err
}

// MergeEffectiveEntries collapses entries in precedence order (earlier overridden by later)
// for display in EffectiveConfig, preserving order of first appearance or updating in place.
func MergeEffectiveEntries(engine Engine, entries []ConfigEntry) []ConfigEntry {
	index := make(map[string]int, len(entries))
	out := make([]ConfigEntry, 0, len(entries))
	for _, e := range entries {
		ck := canonicalCompareKey(engine, e.Key)
		if idx, exists := index[ck]; exists {
			out[idx] = e
			continue
		}
		index[ck] = len(out)
		out = append(out, e)
	}
	return out
}

// ValidateConfigOverride is a convenience helper checking syntax, forbidden keys, and duplicates.
func ValidateConfigOverride(engine Engine, raw string) error {
	_, err := ParseAndValidateConfigOverride(engine, raw)
	return err
}

// MustSupportConfigOverride returns ErrFeatureNotSupported if engine is not supported.
func MustSupportConfigOverride(engine Engine) error {
	if !SupportsConfigOverride(engine) {
		return fmt.Errorf("%w: config override is not supported for engine %s", ErrFeatureNotSupported, engine)
	}
	return nil
}

// CollectOverrideKeys returns canonical keys present in raw (assuming valid or ignoring invalid).
func CollectOverrideKeys(engine Engine, raw string) []string {
	entries, _ := ParseAndValidateConfigOverride(engine, raw)
	var keys []string
	for _, e := range entries {
		if !slices.Contains(keys, e.Key) {
			keys = append(keys, e.Key)
		}
	}
	return keys
}
