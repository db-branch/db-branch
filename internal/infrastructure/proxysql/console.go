package proxysql

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/db-branch/db-branch/pkg/ext"
)

// Pages is the module's page in the console: the cluster-wide view of the
// proxies.
var Pages = []ext.Page{{Path: "/console", Title: "ProxySQL"}}

//go:embed assets
var assets embed.FS

var _ ext.Handler = (*Module)(nil)

// look is the last sample of a node's counter and the rate it gave.
type look struct {
	at        time.Time
	questions uint64
	qps       float64
}

// MaxNodes is how many nodes one /cluster call reads.
const MaxNodes = 64

// minRateWindow is the shortest interval a rate is computed over: several
// people watching must not turn the rate into noise.
const minRateWindow = time.Second

// staleWindow is how far behind the last sample a sample may be and still be
// taken as overtaken; further back, the clock itself was set back.
const staleWindow = time.Minute

// Serve is the module's API: /stats (this node), /cluster?nodes=a,b (every
// node, summed up) and the console page and its files.
func (m *Module) Serve(ctx context.Context, r ext.Request) (ext.Response, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return jsonError(http.StatusMethodNotAllowed, "the console only reads"), nil
	}
	switch r.Path {
	case "/stats":
		st, err := m.stats(ctx)
		if err != nil {
			return jsonError(http.StatusServiceUnavailable, err.Error()), nil
		}
		return jsonResponse(st)
	case "/cluster":
		return m.cluster(ctx, r)
	case "/console":
		return asset("assets/console.html", "text/html; charset=utf-8")
	case "/console.js":
		return asset("assets/console.js", "text/javascript; charset=utf-8")
	case "/console.css":
		return asset("assets/console.css", "text/css; charset=utf-8")
	}
	return jsonError(http.StatusNotFound, "no such path"), nil
}

// stats reads this node's statistics. Once the routing is known, a server or
// statement of a hostgroup it names no branch for belongs to a deleted branch.
func (m *Module) stats(ctx context.Context) (Stats, error) {
	names := m.branchNames()
	st, err := m.admin.Stats(ctx, names)
	if err != nil || names == nil {
		return st, err
	}
	for i, b := range st.Backends {
		st.Backends[i].Deleted = b.Branch == "" && b.Hostgroup != 0
	}
	for i, d := range st.Digests {
		st.Digests[i].Deleted = d.Branch == "" && d.Hostgroup != 0
	}
	return st, nil
}

func asset(name, contentType string) (ext.Response, error) {
	b, err := assets.ReadFile(name)
	if err != nil {
		return ext.Response{}, err
	}
	return ext.Response{Status: http.StatusOK, ContentType: contentType, Body: b, Headers: map[string]string{"Cache-Control": "no-cache"}}, nil
}

func jsonResponse(v any) (ext.Response, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return ext.Response{}, err
	}
	return ext.Response{Status: http.StatusOK, ContentType: "application/json", Body: b}, nil
}

func jsonError(status int, message string) ext.Response {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": message}})
	return ext.Response{Status: status, ContentType: "application/json", Body: b}
}

// cluster reads every node named in ?nodes= (this node directly, the others
// through the agent) at once and sums them up.
func (m *Module) cluster(ctx context.Context, r ext.Request) (ext.Response, error) {
	m.mu.Lock()
	host := m.host
	m.mu.Unlock()
	q, _ := url.ParseQuery(r.RawQuery)
	var names []string
	seen := map[string]bool{}
	for _, n := range strings.Split(q.Get("nodes"), ",") {
		if n = strings.TrimSpace(n); n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	if len(names) > MaxNodes {
		return jsonError(http.StatusBadRequest, fmt.Sprintf("at most %d nodes", MaxNodes)), nil
	}
	if len(names) == 0 {
		names = []string{host.Node}
	}
	// The time of the samples is taken before they are, so a slow request
	// does not make its older numbers look newer than another's.
	sampled := m.Now()
	reports := make([]NodeReport, len(names))
	done := make(chan struct{})
	for i, n := range names {
		go func() {
			defer func() { done <- struct{}{} }()
			reports[i] = m.nodeReport(ctx, host, n, r.Principal)
		}()
	}
	for range names {
		<-done
	}
	for i := range reports {
		if reports[i].Stats != nil {
			st := reports[i].Stats
			reports[i].QPS = m.rate(sampled, reports[i].Node, st.Questions, len(st.Problems) == 0)
		}
	}
	return jsonResponse(Summarize(sampled, reports))
}

func (m *Module) nodeReport(ctx context.Context, host ext.Host, node string, who ext.Principal) NodeReport {
	rep := NodeReport{Node: node}
	var st Stats
	if node == host.Node {
		var err error
		if st, err = m.stats(ctx); err != nil {
			rep.Error = err.Error()
			return rep
		}
		rep.Stats = &st
		return rep
	}
	if host.API == nil {
		rep.Error = "this node cannot reach other nodes"
		return rep
	}
	resp, err := host.API.Call(ctx, ext.Request{Method: http.MethodGet, Path: "/stats", RawQuery: "node=" + url.QueryEscape(node), Principal: who})
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	if resp.Status == http.StatusNotFound {
		rep.Error = "this node runs an older db-branch-proxysql without the console"
		return rep
	}
	if resp.Status != http.StatusOK {
		rep.Error = fmt.Sprintf("%d %s", resp.Status, errorMessage(resp.Body))
		return rep
	}
	if err := json.Unmarshal(resp.Body, &st); err != nil {
		rep.Error = err.Error()
		return rep
	}
	rep.Stats = &st
	return rep
}

func errorMessage(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return strings.TrimSpace(string(body))
}

// rate is the node's queries per second since its last sample. A sample
// with unreadable parts (complete false) counts fewer queries than there
// were, so it neither gives a rate nor becomes the base.
func (m *Module) rate(now time.Time, node string, questions uint64, complete bool) float64 {
	m.lookMu.Lock()
	defer m.lookMu.Unlock()
	if m.looked == nil {
		m.looked = map[string]look{}
	}
	prev, ok := m.looked[node]
	if !complete {
		return prev.qps
	}
	elapsed := now.Sub(prev.at)
	if ok && elapsed < 0 && elapsed > -staleWindow {
		// Overtaken by a newer sample of another request: nothing to learn.
		return prev.qps
	}
	switch {
	case !ok || questions < prev.questions || elapsed <= 0:
		m.looked[node] = look{at: now, questions: questions}
		return 0
	case elapsed < minRateWindow:
		return prev.qps
	}
	qps := float64(questions-prev.questions) / elapsed.Seconds()
	m.looked[node] = look{at: now, questions: questions, qps: qps}
	return qps
}
