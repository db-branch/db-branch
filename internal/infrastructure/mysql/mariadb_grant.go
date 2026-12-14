package mysql

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
)

// MariaDB has no partial_revokes, so a branch login cannot hold the data
// privileges ON *.* and give up the mysql schema: with INSERT or UPDATE on
// mysql it can rewrite the grant tables (and make itself or another account
// the owner of everything). It gets the privileges per database instead.
// Databases that exist when the account is made are granted one by one;
// databases made later by the login are covered by a set of LIKE patterns
// that matches every ASCII name except "mysql".

// mariaDBSystemSchemas are never granted one by one. mysql is the one the
// patterns also leave out. The others only hold views and routines that run
// with the caller's rights (SQL SECURITY INVOKER), and the agent never calls
// them as root, so leaving them inside the patterns gives nothing away.
var mariaDBSystemSchemas = []string{"mysql", "information_schema", "performance_schema", "sys"}

// excludedSchema is the name the patterns must not match.
const excludedSchema = "mysql"

// patternChars are the characters a new database name may start with or
// continue with in the patterns: printable ASCII without the space and
// without "/", "\" and ".".
func patternChars() []rune {
	var cs []rune
	for c := rune('!'); c <= '~'; c++ {
		if c != '/' && c != '\\' && c != '.' {
			cs = append(cs, c)
		}
	}
	return cs
}

// likeLiteral escapes c for a database pattern in GRANT, where "_" and "%"
// are wildcards.
func likeLiteral(c rune) string {
	if c == '_' || c == '%' {
		return `\` + string(c)
	}
	return string(c)
}

// mariaDBSchemaPatterns returns database patterns that match every name made
// of patternChars except excludedSchema. For each proper prefix p of
// excludedSchema (including the empty one) it takes "p + a character that is
// not the next one + anything", and the bare prefix itself; and "mysql + at
// least one character".
func mariaDBSchemaPatterns() []string {
	var patterns []string
	chars := patternChars()
	name := []rune(excludedSchema)
	for i := range name {
		prefix := ""
		for _, c := range name[:i] {
			prefix += likeLiteral(c)
		}
		if i > 0 {
			patterns = append(patterns, prefix)
		}
		for _, c := range chars {
			if c != name[i] {
				patterns = append(patterns, prefix+likeLiteral(c)+"%")
			}
		}
	}
	// "_%" is "one or more of anything": the wildcards are left as they are.
	return append(patterns, excludedSchema+"_%")
}

// quoteSchemaPattern quotes a database pattern as a backtick identifier.
func quoteSchemaPattern(p string) string {
	return "`" + strings.ReplaceAll(p, "`", "``") + "`"
}

// existingSchemas lists the user databases of the server.
func (m *Server) existingSchemas(ctx context.Context, s domain.Server) ([]string, error) {
	quoted := make([]string, len(mariaDBSystemSchemas))
	for i, n := range mariaDBSystemSchemas {
		quoted[i] = "'" + n + "'"
	}
	// HEX: mysql --batch escapes backslashes, tabs and newlines in its output.
	query := "SELECT HEX(SCHEMA_NAME) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME NOT IN (" +
		strings.Join(quoted, ", ") + ")"
	out, err := m.Run.RunInput(ctx, strings.NewReader(query), m.bin(s, "mysql"),
		"--socket="+m.socket(s), "-uroot", "--batch", "--skip-column-names")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Fields(string(out)) {
		b, err := hex.DecodeString(line)
		if err != nil {
			return nil, fmt.Errorf("list databases: %w", err)
		}
		if name := string(b); name != excludedSchema {
			names = append(names, name)
		}
	}
	return names, nil
}

// mariaDBGrants is the GRANT statements that give user@host clientPrivileges on
// each of the databases and on the patterns, as one SQL text.
func mariaDBGrants(u, host string, schemas []string) string {
	var b strings.Builder
	grant := func(target string) {
		fmt.Fprintf(&b, "; GRANT %s ON %s.* TO %s@%s", clientPrivileges, quoteSchemaPattern(target), u, host)
	}
	for _, n := range schemas {
		grant(strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`).Replace(n))
	}
	for _, p := range mariaDBSchemaPatterns() {
		grant(p)
	}
	return b.String()
}
