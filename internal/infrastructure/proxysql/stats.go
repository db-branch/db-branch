package proxysql

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Stats is what one node's ProxySQL reports, read through its admin
// interface (the stats_* tables). Counters only grow; the console turns two
// samples into rates.
type Stats struct {
	// Questions is every query the proxy has answered, MySQL protocol.
	Questions         uint64    `json:"questions"`
	ClientConnections int64     `json:"client_connections"`
	SlowQueries       uint64    `json:"slow_queries"`
	Backends          []Backend `json:"backends"`
	Rules             []RuleHit `json:"rules"`
	// Digests are the statements that took the most time in total.
	Digests []Digest `json:"digests"`
	// Problems are statistics that could not be read (the rest is valid).
	Problems []string `json:"problems,omitempty"`
}

// Backend is one server of a hostgroup, a branch's database.
type Backend struct {
	Protocol  string `json:"protocol"` // "mysql" or "postgres"
	Hostgroup int    `json:"hostgroup"`
	// Branch is the branch behind the hostgroup ("" when unknown).
	Branch string `json:"branch"`
	// Deleted: the routing names no branch for the hostgroup (ProxySQL keeps
	// a removed server, OFFLINE_HARD, until it restarts).
	Deleted   bool   `json:"deleted,omitempty"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Status    string `json:"status"` // ONLINE, SHUNNED, OFFLINE_SOFT, ...
	ConnUsed  int64  `json:"conn_used"`
	ConnFree  int64  `json:"conn_free"`
	ConnOK    int64  `json:"conn_ok"`
	ConnErr   int64  `json:"conn_err"`
	Queries   uint64 `json:"queries"`
	LatencyUS int64  `json:"latency_us"`
}

// RuleHit is how often a query rule matched.
type RuleHit struct {
	Protocol string `json:"protocol"`
	ID       int    `json:"id"`
	// Branch is set for a branch's comment rule (its ID is the hostgroup).
	Branch string `json:"branch"`
	Hits   uint64 `json:"hits"`
}

// Digest is one normalized statement and what it cost.
type Digest struct {
	Protocol  string `json:"protocol"`
	Hostgroup int    `json:"hostgroup"`
	Branch    string `json:"branch"`
	// Deleted: the routing names no branch for the hostgroup, so the branch
	// is gone (ProxySQL keeps its statistics until it restarts).
	Deleted bool   `json:"deleted,omitempty"`
	User    string `json:"user"`
	Text    string `json:"text"`
	Count   uint64 `json:"count"`
	TotalUS uint64 `json:"total_us"`
}

// digestLimit is how many statements Stats keeps.
const digestLimit = 10

// protocolTables are the stats tables of one protocol.
type protocolTables struct {
	name, prefix string
}

var protocols = []protocolTables{{"mysql", "stats_mysql"}, {"postgres", "stats_pgsql"}}

// Stats reads the node's statistics. names maps hostgroups to branch names
// (see routing.BranchNames). A MySQL failure is an error; PostgreSQL
// statistics that cannot be read are reported in Problems.
func (a *Admin) Stats(ctx context.Context, names map[int]string) (Stats, error) {
	var st Stats
	db, err := a.connectRead()
	if err != nil {
		return st, fmt.Errorf("proxysql admin %s: %w", a.Addr, err)
	}
	defer db.Close()
	for i, p := range protocols {
		before := st
		if err := readProtocol(ctx, db, p, names, &st); err != nil {
			if i == 0 {
				return Stats{}, err
			}
			st = before
			// A ProxySQL without PostgreSQL statistics is no problem.
			if !strings.Contains(err.Error(), "no such table") {
				st.Problems = append(st.Problems, fmt.Sprintf("%s: %v", p.name, err))
			}
		}
	}
	return st, nil
}

func readProtocol(ctx context.Context, db DB, p protocolTables, names map[int]string, st *Stats) error {
	if err := readEach(ctx, db, p.prefix+"_global",
		"SELECT Variable_Name, Variable_Value FROM "+p.prefix+"_global WHERE Variable_Name IN ('Questions', 'Client_Connections_connected', 'Slow_queries')",
		func(rows Rows) error {
			var name, value string
			if err := rows.Scan(&name, &value); err != nil {
				return err
			}
			switch name {
			case "Client_Connections_connected":
				n, err := strconv.ParseInt(value, 10, 64)
				st.ClientConnections += n
				return err
			case "Questions":
				n, err := strconv.ParseUint(value, 10, 64)
				st.Questions += n
				return err
			default: // Slow_queries
				n, err := strconv.ParseUint(value, 10, 64)
				st.SlowQueries += n
				return err
			}
		}); err != nil {
		return err
	}
	if err := readEach(ctx, db, p.prefix+"_connection_pool",
		"SELECT hostgroup, srv_host, srv_port, status, ConnUsed, ConnFree, ConnOK, ConnERR, Queries, Latency_us FROM "+p.prefix+"_connection_pool ORDER BY hostgroup, srv_host, srv_port",
		func(rows Rows) error {
			b := Backend{Protocol: p.name}
			if err := rows.Scan(&b.Hostgroup, &b.Host, &b.Port, &b.Status, &b.ConnUsed, &b.ConnFree, &b.ConnOK, &b.ConnErr, &b.Queries, &b.LatencyUS); err != nil {
				return err
			}
			b.Branch = names[b.Hostgroup]
			st.Backends = append(st.Backends, b)
			return nil
		}); err != nil {
		return err
	}
	if err := readEach(ctx, db, p.prefix+"_query_rules",
		"SELECT rule_id, hits FROM "+p.prefix+"_query_rules ORDER BY rule_id",
		func(rows Rows) error {
			r := RuleHit{Protocol: p.name}
			if err := rows.Scan(&r.ID, &r.Hits); err != nil {
				return err
			}
			r.Branch = names[r.ID]
			st.Rules = append(st.Rules, r)
			return nil
		}); err != nil {
		return err
	}
	return readEach(ctx, db, p.prefix+"_query_digest",
		fmt.Sprintf("SELECT hostgroup, username, digest_text, count_star, sum_time FROM %s_query_digest ORDER BY sum_time DESC LIMIT %d", p.prefix, digestLimit),
		func(rows Rows) error {
			d := Digest{Protocol: p.name}
			if err := rows.Scan(&d.Hostgroup, &d.User, &d.Text, &d.Count, &d.TotalUS); err != nil {
				return err
			}
			d.Branch = names[d.Hostgroup]
			st.Digests = append(st.Digests, d)
			return nil
		})
}

// readEach runs query and calls each for every row; errors name the table.
func readEach(ctx context.Context, db DB, table, query string, each func(Rows) error) error {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("%s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", table, err)
	}
	return nil
}
