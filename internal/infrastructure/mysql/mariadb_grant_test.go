package mysql_test

import (
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

var grantOnSchema = regexp.MustCompile("(?m)GRANT ([A-Z ,]+) ON `((?:[^`]|``)*)`\\.\\* TO ")

// likeMatch reproduces how MariaDB matches a database name against the
// pattern of a GRANT ... ON `pattern`.*: "\" escapes the next character, "_" is
// any one character, "%" is any run of characters, and the comparison is
// case-sensitive (checked on mariadb 11.4.14).
func likeMatch(pattern, name string) bool {
	p, n := []rune(pattern), []rune(name)
	var match func(pi, ni int) bool
	match = func(pi, ni int) bool {
		for pi < len(p) {
			switch p[pi] {
			case '%':
				for k := ni; k <= len(n); k++ {
					if match(pi+1, k) {
						return true
					}
				}
				return false
			case '_':
				if ni >= len(n) {
					return false
				}
				pi, ni = pi+1, ni+1
			default:
				if p[pi] == '\\' && pi+1 < len(p) {
					pi++
				}
				if ni >= len(n) || p[pi] != n[ni] {
					return false
				}
				pi, ni = pi+1, ni+1
			}
		}
		return ni == len(n)
	}
	return match(0, 0)
}

// mariaGrants runs CreateUser on MariaDB and returns the SQL it sent and the
// database patterns (as the server sees them) the login was granted data
// privileges on.
func mariaGrants(t *testing.T, f fixture) (sql string, patterns []string) {
	t.Helper()
	if err := f.srv.CreateUser(ctx, f.spec, "feature-x", "pw1"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sql = f.sys.stdin[len(f.sys.stdin)-1]
	for _, m := range grantOnSchema.FindAllStringSubmatch(sql, -1) {
		if strings.HasPrefix(m[1], "SELECT, INSERT") {
			patterns = append(patterns, strings.ReplaceAll(m[2], "``", "`"))
		}
	}
	return sql, patterns
}

func matchesAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if likeMatch(p, name) {
			return true
		}
	}
	return false
}

func TestCreateUser_MariaDBはmysqlスキーマに触れる権限をグローバルにも付けない(t *testing.T) {
	sql, patterns := mariaGrants(t, mariaFixture(t, "11.4.14"))

	if strings.Contains(sql, "SELECT, INSERT, UPDATE, DELETE, CREATE, DROP") && regexp.MustCompile(`SELECT, INSERT[^;]* ON \*\.\*`).MatchString(sql) {
		t.Errorf("data privileges are granted ON *.*:\n%s", sql)
	}
	if !strings.Contains(sql, "GRANT USAGE ON *.* TO 'feature-x'@'%'") && !strings.Contains(sql, "CREATE USER IF NOT EXISTS 'feature-x'@'%'") {
		t.Errorf("account is not created:\n%s", sql)
	}
	if !strings.Contains(sql, "REVOKE ALL PRIVILEGES, GRANT OPTION FROM 'feature-x'@'%'") {
		t.Errorf("an old branch login's global grant is not taken back:\n%s", sql)
	}
	if len(patterns) == 0 {
		t.Fatalf("no database-level grants:\n%s", sql)
	}
	if len(patterns) > 600 {
		t.Errorf("%d patterns: too many rows in mysql.db", len(patterns))
	}
	if matchesAny(patterns, "mysql") {
		t.Errorf("a pattern matches the mysql schema: %q", patterns)
	}
}

func TestCreateUser_MariaDBのパターンはmysql以外のASCII名を全て使える(t *testing.T) {
	_, patterns := mariaGrants(t, mariaFixture(t, "11.4.14"))

	for _, name := range []string{
		"app", "app2", "m", "my", "mys", "mysq", "mysqlx", "mysql_app", "mysql1", "my_app", "mysqk", "mxsql", "ysql",
		"Mysql", "MYSQL", "a", "0db", "_x", "$d", "a-b", "a b", "sys", "performance_schema", "information_schema", "mysqll",
	} {
		if !matchesAny(patterns, name) {
			t.Errorf("no pattern matches %q", name)
		}
	}
	for _, name := range []string{"mysql", ""} {
		if matchesAny(patterns, name) {
			t.Errorf("a pattern matches %q", name)
		}
	}
	// every ASCII name of up to two characters other than "mysql" and the empty name
	const chars = "abmyqsl_%$-0Z~!"
	for _, a := range chars {
		for _, b := range chars {
			if name := string(a) + string(b); !matchesAny(patterns, name) {
				t.Errorf("no pattern matches %q", name)
			}
		}
	}
}

func TestCreateUser_MariaDBは既存のデータベースへ個別にも付与し特殊文字を正しく書く(t *testing.T) {
	f := mariaFixture(t, "11.4.14")
	names := []string{"日本語db", "we`ird", "50%_off", "back\\slash"}
	var out []string
	for _, n := range names {
		out = append(out, hex.EncodeToString([]byte(n)))
	}
	f.sys.outputs = map[string]string{"FROM information_schema.SCHEMATA": strings.Join(out, "\n") + "\n"}
	sql, _ := mariaGrants(t, f)

	query := f.sys.stdin[len(f.sys.stdin)-2]
	for _, sys := range []string{"'mysql'", "'information_schema'", "'performance_schema'", "'sys'"} {
		if !strings.Contains(query, sys) {
			t.Errorf("schema list does not skip %s: %s", sys, query)
		}
	}
	for _, want := range []string{
		"ON `日本語db`.* TO 'feature-x'@'%'",
		"ON `we``ird`.* TO 'feature-x'@'%'",
		"ON `50\\%\\_off`.* TO 'feature-x'@'%'",
		"ON `back\\\\slash`.* TO 'feature-x'@'%'",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q in:\n%s", want, sql[:min(len(sql), 800)])
		}
	}
}

func TestCreateUser_MariaDBの一覧取得の失敗や不正な出力は返す(t *testing.T) {
	f := mariaFixture(t, "11.4.14")
	f.sys.failOn = "FROM information_schema.SCHEMATA"
	if err := f.srv.CreateUser(ctx, f.spec, "feature-x", "pw1"); err == nil {
		t.Error("list failure: want an error")
	}
	g := mariaFixture(t, "11.4.14")
	g.sys.outputs = map[string]string{"FROM information_schema.SCHEMATA": "zz-not-hex\n"}
	if err := g.srv.CreateUser(ctx, g.spec, "feature-x", "pw1"); err == nil {
		t.Error("bad output: want an error")
	}
	if len(g.sys.stdin) > 1 {
		t.Errorf("granted after a bad listing: %d statements", len(g.sys.stdin))
	}
}

func TestCreateUser_MySQLのグローバル付与は変えない(t *testing.T) {
	f := newFixture(t)
	f.spec.Runtime.Version = "8.4.13"
	if err := f.srv.CreateUser(ctx, f.spec, "feature-x", "pw1"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.sys.stdin, ";"); !strings.Contains(got, "GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, REFERENCES, INDEX, ALTER, CREATE TEMPORARY TABLES, LOCK TABLES, EXECUTE, CREATE VIEW, SHOW VIEW, CREATE ROUTINE, ALTER ROUTINE, EVENT, TRIGGER ON *.* TO 'feature-x'@'%'") {
		t.Errorf("MySQL grant changed: %s", got)
	}
	if strings.Contains(strings.Join(f.sys.calls, ";"), "information_schema.SCHEMATA") {
		t.Error("MySQL lists schemas")
	}
}
