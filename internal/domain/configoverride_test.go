package domain

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestProtocolDBConfigOverride_プロトコル39が予約されている(t *testing.T) {
	if ProtocolDBConfigOverride != 39 {
		t.Fatalf("ProtocolDBConfigOverride = %d, want 39", ProtocolDBConfigOverride)
	}
}

func TestConfigSettingKeyとSupportsConfigOverride_組み込み3エンジンのみ対応(t *testing.T) {
	cases := []struct {
		engine Engine
		want   string
		ok     bool
	}{
		{MySQL, "config.mysql", true},
		{MariaDB, "config.mariadb", true},
		{Postgres, "config.postgres", true},
		{Engine("clickhouse"), "", false},
		{Engine(""), "", false},
	}
	for _, tc := range cases {
		if got := SupportsConfigOverride(tc.engine); got != tc.ok {
			t.Errorf("SupportsConfigOverride(%q) = %v, want %v", tc.engine, got, tc.ok)
		}
		key, ok := ConfigSettingKey(tc.engine)
		if key != tc.want || ok != tc.ok {
			t.Errorf("ConfigSettingKey(%q) = (%q, %v), want (%q, %v)", tc.engine, key, ok, tc.want, tc.ok)
		}
	}
}

func TestForbiddenKeys_仕様の必須拒否キー一覧が網羅されている(t *testing.T) {
	wantMySQL := []string{
		"datadir", "basedir", "port", "bind_address", "socket", "pid_file", "log_error",
		"secure_file_priv", "local_infile", "skip_networking", "networking", "user",
		"plugin_load", "plugin_load_add", "plugin_dir", "early_plugin_load",
		"init_file", "init_connect", "init_slave", "init_replica",
		"partial_revokes", "mysqlx", "innodb_buffer_pool_size", "performance_schema",
		"skip_grant_tables", "grant_tables", "chroot",
		"innodb_data_home_dir", "innodb_log_group_home_dir", "innodb_undo_directory",
		"tmpdir", "slave_load_tmpdir", "replica_load_tmpdir",
		"general_log_file", "slow_query_log_file",
		"ssl_ca", "ssl_capath", "ssl_cert", "ssl_key", "ssl_crl", "ssl_crlpath",
	}
	gotMySQL := ForbiddenMySQLKeys()
	for _, k := range wantMySQL {
		if !slices.Contains(gotMySQL, k) {
			t.Errorf("ForbiddenMySQLKeys() missing %q", k)
		}
	}

	wantPG := []string{
		"data_directory", "hba_file", "ident_file", "port", "listen_addresses",
		"unix_socket_directories", "shared_buffers",
		"shared_preload_libraries", "local_preload_libraries", "session_preload_libraries", "dynamic_library_path",
		"archive_command", "restore_command", "archive_cleanup_command", "recovery_end_command", "archive_library",
		"include", "include_dir", "include_if_exists", "log_directory",
		"external_pid_file", "config_file", "stats_temp_directory", "krb_server_keyfile", "jit",
	}
	gotPG := ForbiddenPostgresKeys()
	for _, k := range wantPG {
		if !slices.Contains(gotPG, k) {
			t.Errorf("ForbiddenPostgresKeys() missing %q", k)
		}
	}
}

func TestParseAndValidateConfigOverride_MySQL正常系(t *testing.T) {
	raw := strings.Join([]string{
		"# comment line",
		"; semicolon comment",
		"",
		"  sql_mode = STRICT_TRANS_TABLES,NO_ZERO_DATE  ",
		"max_connections=250",
		"innodb-lock-wait-timeout=10",
		"general_log=OFF",
		"skip-innodb_adaptive_hash_index",
		"sql_mode_empty=",
	}, "\r\n")
	entries, err := ParseAndValidateConfigOverride(MySQL, raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(entries) != 6 {
		t.Fatalf("len(entries) = %d, want 6 (%+v)", len(entries), entries)
	}
	if entries[0].Key != "sql_mode" || entries[0].Value != "STRICT_TRANS_TABLES,NO_ZERO_DATE" || entries[0].LineNum != 4 {
		t.Errorf("entries[0] = %+v", entries[0])
	}
	if entries[2].Key != "innodb_lock_wait_timeout" {
		t.Errorf("entries[2].Key = %q, want innodb_lock_wait_timeout", entries[2].Key)
	}
	if entries[4].Key != "skip_innodb_adaptive_hash_index" || entries[4].Line != "skip-innodb_adaptive_hash_index" {
		t.Errorf("entries[4] = %+v", entries[4])
	}
	if entries[5].Key != "sql_mode_empty" || entries[5].Value != "" {
		t.Errorf("entries[5] = %+v", entries[5])
	}
}

func TestParseAndValidateConfigOverride_MySQL拒否キーとすり抜けをすべて拒否する(t *testing.T) {
	badInputs := []struct {
		name string
		raw  string
	}{
		{"datadir", "datadir=/tmp/x"},
		{"case datadir", "DataDir=/tmp/x"},
		{"whitespace datadir", "  datadir  =  /tmp/x"},
		{"hyphen underscore", "bind-address=0.0.0.0"},
		{"loose prefix", "loose-datadir=/tmp/x"},
		{"loose underscore", "loose_init_file=/tmp/sql"},
		{"double loose", "loose-loose-local-infile=ON"},
		{"maximum prefix", "maximum-innodb-buffer-pool-size=1G"},
		{"skip local infile", "skip-local-infile"},
		{"enable local infile", "enable-local-infile=1"},
		{"disable partial revokes", "disable-partial-revokes"},
		{"skip partial revokes", "skip_partial_revokes"},
		{"loose skip partial revokes", "loose-skip-partial-revokes"},
		{"skip performance schema", "skip-performance-schema"},
		{"enable performance schema", "enable-performance-schema=1"},
		{"performance schema", "performance_schema=ON"},
		{"skip mysqlx", "skip-mysqlx"},
		{"mysqlx subopt", "mysqlx_port=33060"},
		{"skip networking", "skip-networking"},
		{"disable networking", "disable-networking"},
		{"skip grant tables", "skip-grant-tables"},
		{"grant tables", "grant_tables=OFF"},
		{"plugin load", "plugin-load-add=auth_socket.so"},
		{"plugin dir", "plugin_dir=/tmp"},
		{"early plugin load", "early-plugin-load=keyring.so"},
		{"init connect", "init_connect=SELECT 1"},
		{"ssl key", "ssl-key=/etc/ssl/private/key.pem"},
		{"tmpdir", "tmpdir=/tmp"},
		{"include directive", "!include /etc/my.cnf"},
		{"includedir directive", "  !INCLUDEDIR /tmp/conf.d"},
		{"section client", "[client]\nmax_connections=100"},
		{"section mysqld", "[mysqld]\nmax_connections=100"},
		{"section mariadb", "[mariadb]"},
		{"nul byte", "max_connections=100\x00"},
		{"bare cr", "max_connections=100\rgeneral_log=ON"},
		{"control char", "max_connections=100\x07"},
		{"trailing backslash", "sql_mode=STRICT\\"},
		{"leading dashes", "--max_connections=100"},
		{"space in key", "max connections=100"},
		{"duplicate normalized", "max_connections=100\nMAX-CONNECTIONS=200"},
		{"duplicate loose", "loose-sql_mode=TRADITIONAL\nsql_mode=STRICT_ALL_TABLES"},
		{"duplicate toggle", "general_log=ON\nskip-general-log"},
	}
	for _, tc := range badInputs {
		for _, eng := range []Engine{MySQL, MariaDB} {
			if _, err := ParseAndValidateConfigOverride(eng, tc.raw); !errors.Is(err, ErrInvalidConfigOverride) {
				t.Errorf("%s (%s): expected ErrInvalidConfigOverride, got %v", tc.name, eng, err)
			}
		}
	}
}

func TestParseAndValidateConfigOverride_Postgres正常系(t *testing.T) {
	raw := strings.Join([]string{
		"# PostgreSQL tuning",
		"",
		"work_mem = 64MB # inline comment",
		"log_statement = 'all'",
		"search_path = '\"$user\", public' # comment after quote",
		"custom.note = 'it''s # not a comment \\'ok\\''",
		"cron.max_running_jobs = 4",
	}, "\n")
	entries, err := ParseAndValidateConfigOverride(Postgres, raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(entries) != 5 {
		t.Fatalf("len(entries) = %d, want 5 (%+v)", len(entries), entries)
	}
	if entries[0].Key != "work_mem" || entries[0].Value != "64MB" || entries[0].LineNum != 3 {
		t.Errorf("entries[0] = %+v", entries[0])
	}
	if entries[3].Key != "custom.note" {
		t.Errorf("entries[3].Key = %q", entries[3].Key)
	}
}

func TestParseAndValidateConfigOverride_Postgres拒否キーと引用符すり抜けを拒否する(t *testing.T) {
	badInputs := []struct {
		name string
		raw  string
	}{
		{"data_directory", "data_directory = '/tmp/pg'"},
		{"case archive_command", "ARCHIVE_COMMAND = 'id'"},
		{"restore_command", "restore_command = 'cp %f %p'"},
		{"archive_cleanup_command", "archive_cleanup_command = 'true'"},
		{"recovery_end_command", "recovery_end_command = 'true'"},
		{"archive_library", "archive_library = 'evil'"},
		{"shared_preload_libraries", "shared_preload_libraries = 'evil'"},
		{"local_preload_libraries", "local_preload_libraries = 'evil'"},
		{"session_preload_libraries", "session_preload_libraries = 'evil'"},
		{"dynamic_library_path", "dynamic_library_path = '/tmp'"},
		{"hba_file", "hba_file = '/tmp/hba'"},
		{"ident_file", "ident_file = '/tmp/ident'"},
		{"port", "port = 5433"},
		{"listen_addresses", "listen_addresses = '*'"},
		{"unix_socket_directories", "unix_socket_directories = '/tmp'"},
		{"shared_buffers", "shared_buffers = 512MB"},
		{"log_directory", "log_directory = '/tmp'"},
		{"ssl_key_file", "ssl_key_file = '/etc/ssl/key'"},
		{"ssl_ca_file", "ssl_ca_file = '/etc/ssl/ca'"},
		{"ssl_passphrase_command", "ssl_passphrase_command = 'echo pw'"},
		{"external_pid_file", "external_pid_file = '/tmp/pg.pid'"},
		{"config_file", "config_file = '/tmp/pg.conf'"},
		{"jit", "jit = on"},
		{"include bare", "include '/etc/passwd'"},
		{"include eq", "include = '/etc/passwd'"},
		{"include_dir", "include_dir = '/tmp'"},
		{"include_if_exists", "include_if_exists '/tmp/x'"},
		{"missing equals", "work_mem 64MB"},
		{"unclosed quote", "work_mem = '64MB"},
		{"trailing after quote", "work_mem = '64MB' archive_command = 'id'"},
		{"semicolon unquoted", "work_mem = 64MB;"},
		{"space unquoted", "work_mem = 64 MB"},
		{"empty value", "work_mem = # comment"},
		{"nul byte", "work_mem = 64MB\x00"},
		{"bare cr", "work_mem = 64MB\rlog_min_duration_statement = 0"},
		{"control char", "work_mem = '64\x07MB'"},
		{"hyphen in key", "work-mem = 64MB"},
		{"quoted key", "'work_mem' = 64MB"},
		{"duplicate case", "work_mem = 32MB\nWORK_MEM = 64MB"},
	}
	for _, tc := range badInputs {
		if _, err := ParseAndValidateConfigOverride(Postgres, tc.raw); !errors.Is(err, ErrInvalidConfigOverride) {
			t.Errorf("%s: expected ErrInvalidConfigOverride, got %v", tc.name, err)
		}
	}
}

func TestLayerConfigOverrides_層の優先順位とモジュール衝突警告(t *testing.T) {
	engineCfg := "max_connections=200\nsql_mode=TRADITIONAL\nbinlog_format=STATEMENT\nbinlog_row_image=MINIMAL\n"
	baseCfg := "max_connections=500\nwait_timeout=120\n"
	extra := []string{"binlog_row_image=FULL", "binlog_format=ROW"}

	res := LayerConfigOverrides(MySQL, engineCfg, baseCfg, extra)
	if len(res.Warnings) != 2 {
		t.Fatalf("len(Warnings) = %d, want 2: %v", len(res.Warnings), res.Warnings)
	}
	got := map[string]ConfigEntry{}
	for _, e := range res.Entries {
		got[e.Key] = e
	}
	if got["max_connections"].Value != "500" || got["max_connections"].Layer != ConfigLayerBase {
		t.Errorf("max_connections = %+v, want 500 from base", got["max_connections"])
	}
	if got["sql_mode"].Value != "TRADITIONAL" || got["sql_mode"].Layer != ConfigLayerEngine {
		t.Errorf("sql_mode = %+v, want TRADITIONAL from engine", got["sql_mode"])
	}
	if got["wait_timeout"].Value != "120" || got["wait_timeout"].Layer != ConfigLayerBase {
		t.Errorf("wait_timeout = %+v, want 120 from base", got["wait_timeout"])
	}
	if got["binlog_format"].Value != "ROW" || got["binlog_format"].Layer != ConfigLayerModule {
		t.Errorf("binlog_format = %+v, want ROW from module", got["binlog_format"])
	}
	if got["binlog_row_image"].Value != "FULL" || got["binlog_row_image"].Layer != ConfigLayerModule {
		t.Errorf("binlog_row_image = %+v, want FULL from module", got["binlog_row_image"])
	}
}

func TestMatchConfigFailureLine_エラー出力から原因の層と行を特定する(t *testing.T) {
	entries := []ConfigEntry{
		{Key: "work_mem", Value: "64MB", Line: "work_mem = 64MB", Layer: ConfigLayerEngine, LineNum: 1},
		{Key: "bad_guc", Value: "1", Line: "bad_guc = 1", Layer: ConfigLayerBase, LineNum: 2},
	}
	e, ok := MatchConfigFailureLine(entries, `FATAL: unrecognized configuration parameter "bad_guc" in file "/data/db-branch.override.conf" line 2`)
	if !ok || e.Layer != ConfigLayerBase || e.LineNum != 2 || e.Key != "bad_guc" {
		t.Fatalf("got (%+v, %v), want base line 2 bad_guc", e, ok)
	}

	mysqlEntries := []ConfigEntry{
		{Key: "no_such_var", Value: "1", Line: "no_such_var=1", Layer: ConfigLayerEngine, LineNum: 3},
	}
	me, ok := MatchConfigFailureLine(mysqlEntries, `[ERROR] [MY-000067] [Server] unknown variable 'no_such_var=1'.`)
	if !ok || me.Layer != ConfigLayerEngine || me.LineNum != 3 {
		t.Fatalf("got (%+v, %v), want engine line 3 no_such_var", me, ok)
	}
	if _, ok := MatchConfigFailureLine(mysqlEntries, "unrelated error"); ok {
		t.Fatal("unexpected match for unrelated error")
	}
	// Fallback substring match via hyphenated key.
	hyphenEntries := []ConfigEntry{{Key: "max_connections", Value: "bad", Line: "max-connections=bad", Layer: ConfigLayerBase, LineNum: 4}}
	if he, ok := MatchConfigFailureLine(hyphenEntries, "invalid max-connections value"); !ok || he.Layer != ConfigLayerBase {
		t.Fatalf("expected fallback hyphenated match, got (%+v, %v)", he, ok)
	}
}

func TestConfigOverrideHelpers_正規化とマージとエラー整形(t *testing.T) {
	if _, err := NormalizeConfigOverrideText(strings.Repeat("a=1\n", 20000)); !errors.Is(err, ErrInvalidConfigOverride) {
		t.Fatalf("expected oversized error, got %v", err)
	}
	if err := MustSupportConfigOverride(Engine("clickhouse")); !errors.Is(err, ErrFeatureNotSupported) {
		t.Fatalf("expected ErrFeatureNotSupported, got %v", err)
	}
	if err := MustSupportConfigOverride(Postgres); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ValidateConfigOverride(Postgres, "work_mem = 32MB\n"); err != nil {
		t.Fatalf("ValidateConfigOverride: %v", err)
	}
	keys := CollectOverrideKeys(MySQL, "sql_mode=STRICT_ALL_TABLES\nmax-connections=100")
	if !slices.Equal(keys, []string{"sql_mode", "max_connections"}) {
		t.Fatalf("CollectOverrideKeys = %v", keys)
	}
	merged := MergeEffectiveEntries(MySQL, []ConfigEntry{
		{Key: "table_open_cache", Value: "400", Line: "table_open_cache=400", Layer: ConfigLayerProfile},
		{Key: "sql_mode", Value: "A", Line: "sql_mode=A", Layer: ConfigLayerEngine},
		{Key: "table-open-cache", Value: "2000", Line: "table-open-cache=2000", Layer: ConfigLayerBase},
	})
	if len(merged) != 2 || merged[0].Value != "2000" || merged[0].Layer != ConfigLayerBase {
		t.Fatalf("MergeEffectiveEntries = %+v", merged)
	}
	if FormatConfigFailureError(nil, nil) != nil {
		t.Fatal("expected nil for nil err")
	}
	origErr := errors.New(`unrecognized configuration parameter "bad_guc"`)
	wrapped := FormatConfigFailureError([]ConfigEntry{{Key: "bad_guc", Line: "bad_guc = 1", Layer: ConfigLayerEngine, LineNum: 2}}, origErr)
	if !strings.Contains(wrapped.Error(), "engine layer (line 2: bad_guc = 1)") || !errors.Is(wrapped, origErr) {
		t.Fatalf("FormatConfigFailureError = %v", wrapped)
	}
	if got := FormatConfigFailureError(nil, origErr); got != origErr {
		t.Fatalf("expected unwrapped error when no match, got %v", got)
	}
	pgLayered := LayerConfigOverrides(Postgres, "work_mem = 16MB\nlog_statement = 'all'", "work_mem = 64MB", []string{"log_statement = 'none'"})
	if len(pgLayered.Warnings) != 1 || len(pgLayered.Entries) != 2 {
		t.Fatalf("pgLayered = %+v", pgLayered)
	}
}

func TestParseAndValidateConfigOverride_PR195レビューの省略形と漏れキーと値制限をすべて拒否する(t *testing.T) {
	mysqlBad := []struct {
		name string
		raw  string
	}{
		// Abbreviations of forbidden options (MySQL 5.7 / MariaDB)
		{"abbrev init-fil", "init-fil=foo.sql"},
		{"abbrev init_fi", "init_fi=foo.sql"},
		{"abbrev plugin-d", "plugin-d=evil"},
		{"abbrev datad", "datad=x"},
		{"abbrev loose init-fil", "loose-init-fil=foo.sql"},
		{"abbrev skip grant_tab", "skip-grant-tab"},
		{"abbrev disable local_inf", "disable-local-inf"},
		{"abbrev enable plugin_l", "enable-plugin-l=1"},
		{"abbrev adm", "adm=0.0.0.0"},
		{"abbrev extra_p", "extra_p=3308"},
		// Newly banned listeners & files/directories
		{"admin_address", "admin_address=127.0.0.1"},
		{"admin_port", "admin_port=33062"},
		{"admin_custom", "admin_ssl_cipher=AES256-SHA"},
		{"create_admin_listener_thread", "create_admin_listener_thread=ON"},
		{"extra_port", "extra_port=3307"},
		{"extra_max_connections", "extra_max_connections=10"},
		{"log_bin", "log_bin=mybinlog"},
		{"log_bin_index", "log_bin_index=myidx"},
		{"log_bin_basename", "log_bin_basename=mybase"},
		{"relay_log", "relay_log=relay"},
		{"relay_log_index", "relay_log_index=ridx"},
		{"relay_log_info_file", "relay_log_info_file=rinfo"},
		{"relay_log_recovery", "relay_log_recovery=ON"},
		{"master_info_file", "master_info_file=minfo"},
		{"log_basename", "log_basename=node1"},
		{"log_slow_query_file", "log_slow_query_file=slow.log"},
		{"innodb_data_file_path", "innodb_data_file_path=ibdata1:12M:autoextend"},
		{"innodb_temp_data_file_path", "innodb_temp_data_file_path=ibtmp1:12M:autoextend"},
		{"innodb_temp_tablespaces_dir", "innodb_temp_tablespaces_dir=tmp"},
		{"innodb_doublewrite_dir", "innodb_doublewrite_dir=dw"},
		{"innodb_redo_log_archive_dirs", "innodb_redo_log_archive_dirs=lbl:dir"},
		{"aria_log_dir_path", "aria_log_dir_path=aria"},
		{"character_sets_dir", "character_sets_dir=charsets"},
		{"lc_messages_dir", "lc_messages_dir=msgs"},
		{"keyring prefix", "keyring_file_data=keyring"},
		{"audit_log prefix", "audit_log_file=audit.log"},
		{"server_audit prefix", "server_audit_file_path=sa.log"},
		{"plugin prefix", "plugin_custom=foo"},
		{"ssl prefix", "ssl_cipher=HIGH"},
		{"tls prefix", "tls_version=TLSv1.3"},
		{"debug option", "debug=d:t:o,trace"},
		{"debug prefix", "debug_sync=wait"},
		{"core_file", "core_file=ON"},
		{"secure_backup_file_priv", "secure_backup_file_priv=backup"},
		// Generic suffix blocks
		{"custom _file suffix", "my_custom_file=abc"},
		{"custom _dir suffix", "my_custom_dir=abc"},
		{"custom _directory suffix", "my_custom_directory=abc"},
		{"custom _path suffix", "my_custom_path=abc"},
		{"custom _basename suffix", "my_custom_basename=abc"},
		{"custom _index suffix", "my_custom_index=abc"},
		// Value slash & dot-dot restrictions
		{"slash in non-tz value", "sql_mode=/tmp/evil"},
		{"dotdot in non-tz value", "wait_timeout=../etc"},
		{"dotdot in time_zone", "default_time_zone=../UTC"},
		{"slash in init-fil value", "init-fil=/var/lib/db-branch/x.sql"},
	}
	for _, tc := range mysqlBad {
		for _, eng := range []Engine{MySQL, MariaDB} {
			if _, err := ParseAndValidateConfigOverride(eng, tc.raw); !errors.Is(err, ErrInvalidConfigOverride) {
				t.Errorf("%s (%s %q): expected ErrInvalidConfigOverride, got %v", tc.name, eng, tc.raw, err)
			}
		}
	}

	// Safe allowlisted MySQL keys & slash values:
	for _, good := range []string{
		"general_log=ON",
		"slow_query_log=ON",
		"default_time_zone='Asia/Tokyo'",
		"time_zone=America/New_York",
		"log_error_verbosity=2",
		"performance_schema_max_table_instances=500",
	} {
		for _, eng := range []Engine{MySQL, MariaDB} {
			if _, err := ParseAndValidateConfigOverride(eng, good); err != nil {
				t.Errorf("valid %s %q rejected: %v", eng, good, err)
			}
		}
	}

	pgBad := []struct {
		name string
		raw  string
	}{
		{"extension_control_path", "extension_control_path = '$libdir'"},
		{"extension_destdir", "extension_destdir = 'dest'"},
		{"primary_conninfo", "primary_conninfo = 'host=1.2.3.4'"},
		{"primary_slot_name", "primary_slot_name = 'slot1'"},
		{"recovery_target", "recovery_target = 'immediate'"},
		{"recovery_target_time", "recovery_target_time = '2026-01-01'"},
		{"recovery_min_apply_delay", "recovery_min_apply_delay = '1s'"},
		{"unix_socket_group", "unix_socket_group = 'wheel'"},
		{"unix_socket_permissions", "unix_socket_permissions = '0777'"},
		{"log_filename", "log_filename = 'pg.log'"},
		{"custom _file", "custom_file = 'x'"},
		{"custom _dir", "custom_dir = 'x'"},
		{"custom _directory", "custom_directory = 'x'"},
		{"custom _path", "custom_path = 'x'"},
		{"custom _command", "custom_command = 'x'"},
		{"slash in pg value", "application_name = '/tmp/x'"},
		{"dotdot in pg value", "log_line_prefix = '../x'"},
		{"backslash octal in pg value", `application_name = '\057tmp'`},
		{"backslash hex in pg value", `application_name = '\x2ftmp'`},
		{"backslash escaped slash in pg value", `application_name = '\/tmp'`},
		{"backslash escaped dotdot in pg value", `application_name = '.\.x'`},
		{"dotdot in TimeZone", "TimeZone = '../UTC'"},
	}
	for _, tc := range pgBad {
		if _, err := ParseAndValidateConfigOverride(Postgres, tc.raw); !errors.Is(err, ErrInvalidConfigOverride) {
			t.Errorf("%s (%q): expected ErrInvalidConfigOverride, got %v", tc.name, tc.raw, err)
		}
	}

	// Safe PostgreSQL settings including syslog_* and TimeZone/log_timezone:
	for _, good := range []string{
		"syslog_facility = 'LOCAL0'\nsyslog_ident = 'dbbranch'\n",
		"TimeZone = 'Asia/Tokyo'\nlog_timezone = 'America/New_York'\n",
		"lc_messages = 'en_US.UTF-8'\nwork_mem = '32MB'\n",
	} {
		if _, err := ParseAndValidateConfigOverride(Postgres, good); err != nil {
			t.Errorf("valid pg %q rejected: %v", good, err)
		}
	}
}
