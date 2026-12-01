package proxysql

import (
	"fmt"
	"sort"
	"time"
)

// NodeReport is one node's statistics in the cluster view.
type NodeReport struct {
	Node string `json:"node"`
	// Error is why the node's statistics are missing (the node or its proxy
	// is down, or has no proxy module).
	Error string `json:"error,omitempty"`
	// QPS is queries per second since the previous look (0 until there are two).
	QPS   float64 `json:"qps"`
	Stats *Stats  `json:"stats,omitempty"`
}

// Totals add up every node that answered.
type Totals struct {
	NodesUp           int     `json:"nodes_up"`
	NodesDown         int     `json:"nodes_down"`
	QPS               float64 `json:"qps"`
	Questions         uint64  `json:"questions"`
	ClientConnections int64   `json:"client_connections"`
	SlowQueries       uint64  `json:"slow_queries"`
	ConnUsed          int64   `json:"conn_used"`
	ConnFree          int64   `json:"conn_free"`
	// BackendsDown counts servers that are not ONLINE.
	BackendsDown int `json:"backends_down"`
}

// BranchRow is one branch as every node's proxy sees it.
type BranchRow struct {
	// Branch is the branch name, or "hostgroup N" when the name is unknown.
	Branch    string `json:"branch"`
	Hostgroup int    `json:"hostgroup"`
	// Deleted: the branch is gone; its servers are no outage.
	Deleted  bool   `json:"deleted,omitempty"`
	Protocol string `json:"protocol"`
	// Backends is how many proxies have it (one per node that routes to it).
	Backends int `json:"backends"`
	// Status is the worst status among them.
	Status    string `json:"status"`
	ConnUsed  int64  `json:"conn_used"`
	ConnFree  int64  `json:"conn_free"`
	ConnErr   int64  `json:"conn_err"`
	Queries   uint64 `json:"queries"`
	RuleHits  uint64 `json:"rule_hits"`
	LatencyUS int64  `json:"latency_us"` // the slowest
}

// Report is the cluster-wide view the console draws.
type Report struct {
	Time     time.Time    `json:"time"`
	Nodes    []NodeReport `json:"nodes"`
	Totals   Totals       `json:"totals"`
	Branches []BranchRow  `json:"branches"`
	// Digests are the statements that cost the most across the cluster.
	Digests []Digest `json:"digests"`
}

// severity orders backend statuses, the worst last.
var severity = map[string]int{"ONLINE": 0, "OFFLINE_SOFT": 1, "SHUNNED": 2, "OFFLINE_HARD": 3}

func worse(a, b string) string {
	if severity[b] > severity[a] {
		return b
	}
	return a
}

func branchLabel(b Backend) string {
	if b.Branch != "" {
		return b.Branch
	}
	return fmt.Sprintf("hostgroup %d", b.Hostgroup)
}

// Summarize adds up what the nodes reported.
func Summarize(now time.Time, nodes []NodeReport) Report {
	rep := Report{Time: now, Nodes: nodes}
	rows := map[string]*BranchRow{}
	digests := map[[3]string]*Digest{}
	for _, n := range nodes {
		if n.Stats == nil {
			rep.Totals.NodesDown++
			continue
		}
		st := n.Stats
		rep.Totals.NodesUp++
		rep.Totals.QPS += n.QPS
		rep.Totals.Questions += st.Questions
		rep.Totals.ClientConnections += st.ClientConnections
		rep.Totals.SlowQueries += st.SlowQueries
		for _, b := range st.Backends {
			rep.Totals.ConnUsed += b.ConnUsed
			rep.Totals.ConnFree += b.ConnFree
			if b.Status != "ONLINE" && !b.Deleted {
				rep.Totals.BackendsDown++
			}
			row := rows[branchLabel(b)]
			if row == nil {
				row = &BranchRow{Branch: branchLabel(b), Hostgroup: b.Hostgroup, Deleted: b.Deleted, Protocol: b.Protocol, Status: b.Status}
				rows[row.Branch] = row
			}
			row.Backends++
			row.Status = worse(row.Status, b.Status)
			row.ConnUsed += b.ConnUsed
			row.ConnFree += b.ConnFree
			row.ConnErr += b.ConnErr
			row.Queries += b.Queries
			row.LatencyUS = max(row.LatencyUS, b.LatencyUS)
		}
		for _, r := range st.Rules {
			if row := rows[r.Branch]; row != nil {
				row.RuleHits += r.Hits
			}
		}
		for _, d := range st.Digests {
			key := [3]string{branchLabel(Backend{Branch: d.Branch, Hostgroup: d.Hostgroup}), d.User, d.Text}
			if m := digests[key]; m != nil {
				m.Count += d.Count
				m.TotalUS += d.TotalUS
				continue
			}
			c := d
			digests[key] = &c
		}
	}
	rep.Branches = make([]BranchRow, 0, len(rows))
	for _, r := range rows {
		rep.Branches = append(rep.Branches, *r)
	}
	sort.Slice(rep.Branches, func(i, j int) bool { return rep.Branches[i].Branch < rep.Branches[j].Branch })
	rep.Digests = make([]Digest, 0, len(digests))
	for _, d := range digests {
		rep.Digests = append(rep.Digests, *d)
	}
	sort.Slice(rep.Digests, func(i, j int) bool {
		if rep.Digests[i].TotalUS != rep.Digests[j].TotalUS {
			return rep.Digests[i].TotalUS > rep.Digests[j].TotalUS
		}
		return rep.Digests[i].Text < rep.Digests[j].Text
	})
	if len(rep.Digests) > digestLimit {
		rep.Digests = rep.Digests[:digestLimit]
	}
	return rep
}
