package proxysql_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/infrastructure/proxysql"
	"github.com/db-branch/db-branch/pkg/ext"
)

// fakeAPI answers a module's calls to its own API on other nodes.
type fakeAPI struct {
	stats map[string]proxysql.Stats // by node
	fail  map[string]error
	raw   map[string]ext.Response // answers sent as they are
	mu    sync.Mutex
	calls []ext.Request
}

func (f *fakeAPI) Call(_ context.Context, r ext.Request) (ext.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, r)
	f.mu.Unlock()
	q, _ := url.ParseQuery(r.RawQuery)
	node := q.Get("node")
	if err := f.fail[node]; err != nil {
		return ext.Response{}, err
	}
	st, ok := f.stats[node]
	if raw, ok := f.raw[node]; ok {
		return raw, nil
	}
	if !ok {
		return ext.Response{Status: 503, Body: []byte(`{"error":{"message":"no proxy"}}`)}, nil
	}
	b, _ := json.Marshal(st)
	return ext.Response{Status: 200, ContentType: "application/json", Body: b}, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func get(m *proxysql.Module, path, query string) (ext.Response, error) {
	return m.Serve(ctx, ext.Request{Method: "GET", Path: path, RawQuery: query})
}

func newConsole(t *testing.T, api ext.ModuleAPI) (*proxysql.Module, *clock) {
	a, _ := statsProxy(t)
	m := proxysql.NewModule(a)
	c := &clock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	m.Now = c.now
	if err := m.Start(ctx, ext.Host{Node: "n1", API: api}); err != nil {
		t.Fatal(err)
	}
	if err := m.Route(ctx, cfgWithNames); err != nil {
		t.Fatal(err)
	}
	return m, c
}

func remoteStats(branch string, questions uint64, conns int64) proxysql.Stats {
	return proxysql.Stats{
		Questions: questions, ClientConnections: conns, SlowQueries: 1,
		Backends: []proxysql.Backend{{Protocol: "mysql", Hostgroup: 1001, Branch: branch, Host: "192.0.2.12", Port: 40001, Status: "ONLINE", ConnUsed: 2, ConnFree: 1, ConnErr: 3, Queries: 100, LatencyUS: 900}},
		Rules:    []proxysql.RuleHit{{Protocol: "mysql", ID: 1001, Branch: branch, Hits: 8}},
		Digests:  []proxysql.Digest{{Protocol: "mysql", Hostgroup: 1001, Branch: branch, User: "app", Text: "SELECT ?", Count: 10, TotalUS: 5000}},
	}
}

func decodeReport(t *testing.T, r ext.Response) proxysql.Report {
	t.Helper()
	if r.Status != 200 {
		t.Fatalf("status %d: %s", r.Status, r.Body)
	}
	var rep proxysql.Report
	if err := json.Unmarshal(r.Body, &rep); err != nil {
		t.Fatal(err)
	}
	return rep
}

func TestServe_statsはこのノードの統計をブランチ名つきで返す(t *testing.T) {
	m, _ := newConsole(t, nil)

	r, err := get(m, "/stats", "")

	if err != nil || r.Status != 200 || r.ContentType != "application/json" {
		t.Fatalf("%v %+v", err, r)
	}
	var st proxysql.Stats
	_ = json.Unmarshal(r.Body, &st)
	if st.Questions != 1234 || len(st.Backends) == 0 || st.Backends[0].Branch != "feature-x" {
		t.Errorf("stats: %+v", st)
	}
}

func TestServe_clusterは全ノードの統計を集めて合計とブランチ別にまとめる(t *testing.T) {
	api := &fakeAPI{stats: map[string]proxysql.Stats{"n2": remoteStats("feature-x", 5000, 4)}}
	m, _ := newConsole(t, api)

	r, err := get(m, "/cluster", "nodes=n1,n2")

	if err != nil {
		t.Fatal(err)
	}
	rep := decodeReport(t, r)
	if len(rep.Nodes) != 2 || rep.Nodes[0].Node != "n1" || rep.Nodes[1].Node != "n2" {
		t.Fatalf("nodes: %+v", rep.Nodes)
	}
	if len(api.calls) != 1 || api.calls[0].RawQuery != "node=n2" || api.calls[0].Path != "/stats" || api.calls[0].Method != "GET" {
		t.Errorf("the local node is read directly, the others through the API: %+v", api.calls)
	}
	tot := rep.Totals
	if tot.NodesUp != 2 || tot.NodesDown != 0 || tot.Questions != 1234+5000 || tot.ClientConnections != 7+4 || tot.SlowQueries != 3 {
		t.Errorf("totals: %+v", tot)
	}
	if tot.ConnUsed != 3+0+1+2 || tot.ConnFree != 4+0+0+1 || tot.BackendsDown != 1 {
		t.Errorf("connections: %+v", tot)
	}
	var fx *proxysql.BranchRow
	for i := range rep.Branches {
		if rep.Branches[i].Branch == "feature-x" {
			fx = &rep.Branches[i]
		}
	}
	if fx == nil || fx.Backends != 2 || fx.ConnUsed != 5 || fx.ConnFree != 5 || fx.ConnErr != 4 || fx.Queries != 5100 || fx.RuleHits != 50 || fx.LatencyUS != 900 || fx.Status != "ONLINE" {
		t.Errorf("feature-x: %+v", fx)
	}
	if len(rep.Digests) == 0 || rep.Digests[0].Text != "SELECT ?" || rep.Digests[0].Count != 510 || rep.Digests[0].TotalUS != 85000 {
		t.Errorf("the same statement of the same branch is added up across nodes: %+v", rep.Digests)
	}
}

func TestServe_cluster落ちたノードは理由つきで数えブランチの状態は最も悪いものを出す(t *testing.T) {
	down := remoteStats("feature-x", 10, 1)
	down.Backends[0].Status = "SHUNNED"
	api := &fakeAPI{
		stats: map[string]proxysql.Stats{"n2": down},
		fail:  map[string]error{"n3": errors.New("node unreachable")},
	}
	m, _ := newConsole(t, api)

	rep := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2,n3,n4"))

	if rep.Totals.NodesUp != 2 || rep.Totals.NodesDown != 2 {
		t.Errorf("totals: %+v", rep.Totals)
	}
	if rep.Nodes[2].Error != "node unreachable" || rep.Nodes[2].Stats != nil {
		t.Errorf("n3: %+v", rep.Nodes[2])
	}
	if !strings.Contains(rep.Nodes[3].Error, "503") || !strings.Contains(rep.Nodes[3].Error, "no proxy") {
		t.Errorf("an error answer is told with its status and message: %+v", rep.Nodes[3])
	}
	for _, b := range rep.Branches {
		if b.Branch == "feature-x" && b.Status != "SHUNNED" {
			t.Errorf("worst status wins: %+v", b)
		}
	}
	if rep.Totals.BackendsDown != 2 {
		t.Errorf("backends not ONLINE (n1's pr-1 and n2's feature-x): %+v", rep.Totals)
	}
}

func mustGet(t *testing.T, m *proxysql.Module, path, query string) ext.Response {
	t.Helper()
	r, err := get(m, path, query)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestServe_clusterは前回との差から毎秒のクエリ数を出す(t *testing.T) {
	api := &fakeAPI{stats: map[string]proxysql.Stats{"n2": remoteStats("feature-x", 1000, 1)}}
	m, clk := newConsole(t, api)

	first := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))
	if first.Totals.QPS != 0 {
		t.Errorf("one sample gives no rate: %+v", first.Totals)
	}
	api.stats["n2"] = remoteStats("feature-x", 1500, 1)
	clk.t = clk.t.Add(5 * time.Second)
	second := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))
	if second.Nodes[1].QPS != 100 || second.Totals.QPS != 100 {
		t.Errorf("(1500-1000)/5s on n2, n1 unchanged: %+v", second.Totals)
	}
	// Asked again at once (another viewer): the rate stays, it is not recomputed over a tiny interval.
	api.stats["n2"] = remoteStats("feature-x", 1600, 1)
	clk.t = clk.t.Add(200 * time.Millisecond)
	again := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))
	if again.Nodes[1].QPS != 100 {
		t.Errorf("rate within a second: %+v", again.Nodes[1])
	}
	// A restarted proxy counts from zero again.
	api.stats["n2"] = remoteStats("feature-x", 10, 1)
	clk.t = clk.t.Add(5 * time.Second)
	reset := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))
	if reset.Nodes[1].QPS != 0 {
		t.Errorf("counter went back: %+v", reset.Nodes[1])
	}
}

func TestServe_clusterはAPIがなければこのノードだけ見る(t *testing.T) {
	m, _ := newConsole(t, nil)

	rep := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))

	if len(rep.Nodes) != 2 || rep.Nodes[0].Stats == nil || rep.Nodes[1].Error == "" {
		t.Errorf("nodes: %+v", rep.Nodes)
	}
}

func TestServe_clusterはノード指定がなければこのノードを見る(t *testing.T) {
	m, _ := newConsole(t, &fakeAPI{})

	rep := decodeReport(t, mustGet(t, m, "/cluster", ""))

	if len(rep.Nodes) != 1 || rep.Nodes[0].Node != "n1" {
		t.Errorf("nodes: %+v", rep.Nodes)
	}
}

func TestServe_自ノードのProxySQLが読めなければ503(t *testing.T) {
	a, p := statsProxy(t)
	p.failRead = "stats_mysql_global"
	m := proxysql.NewModule(a)

	r := mustGet(t, m, "/stats", "")

	if r.Status != 503 || !strings.Contains(string(r.Body), "stats_mysql_global") {
		t.Errorf("%d %s", r.Status, r.Body)
	}
}

func TestServe_ページとスクリプトとスタイルを配る(t *testing.T) {
	m, _ := newConsole(t, nil)

	page := mustGet(t, m, "/console", "lang=ja")
	js := mustGet(t, m, "/console.js", "")
	css := mustGet(t, m, "/console.css", "")

	if page.Status != 200 || !strings.HasPrefix(page.ContentType, "text/html") ||
		!strings.Contains(string(page.Body), `src="/v1/ext/proxysql/console.js"`) || !strings.Contains(string(page.Body), `href="/v1/ext/proxysql/console.css"`) {
		t.Errorf("page: %d %s %s", page.Status, page.ContentType, page.Body)
	}
	if strings.Contains(string(page.Body), "<script>") {
		t.Error("the console allows no inline script")
	}
	if js.Status != 200 || !strings.Contains(js.ContentType, "javascript") || len(js.Body) == 0 {
		t.Errorf("js: %d %s", js.Status, js.ContentType)
	}
	if css.Status != 200 || css.ContentType != "text/css; charset=utf-8" || len(css.Body) == 0 {
		t.Errorf("css: %d %s", css.Status, css.ContentType)
	}
	if len(proxysql.Pages) != 1 || proxysql.Pages[0].Path != "/console" {
		t.Errorf("pages: %+v", proxysql.Pages)
	}
}

func TestServe_知らないパスは404で読み取り以外は405(t *testing.T) {
	m, _ := newConsole(t, nil)

	if r := mustGet(t, m, "/nope", ""); r.Status != 404 {
		t.Errorf("unknown path: %d", r.Status)
	}
	r, _ := m.Serve(ctx, ext.Request{Method: "POST", Path: "/stats"})
	if r.Status != 405 {
		t.Errorf("POST: %d", r.Status)
	}
}

func TestServe_cluster読めない応答は理由として残す(t *testing.T) {
	api := &fakeAPI{raw: map[string]ext.Response{
		"n2": {Status: 200, Body: []byte("{")},
		"n3": {Status: 502, Body: []byte("bad gateway\n")},
	}}
	m, _ := newConsole(t, api)

	rep := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2,n3"))

	if rep.Nodes[1].Error == "" || rep.Nodes[1].Stats != nil {
		t.Errorf("broken JSON: %+v", rep.Nodes[1])
	}
	if rep.Nodes[2].Error != "502 bad gateway" {
		t.Errorf("plain-text error: %q", rep.Nodes[2].Error)
	}
}

func TestServe_自ノードが読めなければクラスタ表示でもそのノードの理由になる(t *testing.T) {
	a, p := statsProxy(t)
	p.failRead = "stats_mysql_query_rules"
	m := proxysql.NewModule(a)
	_ = m.Start(ctx, ext.Host{Node: "n1"})

	rep := decodeReport(t, mustGet(t, m, "/cluster", ""))

	if rep.Totals.NodesDown != 1 || !strings.Contains(rep.Nodes[0].Error, "stats_mysql_query_rules") {
		t.Errorf("%+v", rep)
	}
}

func TestSummarize_名前のないホストグループと不明な状態も数える(t *testing.T) {
	st := proxysql.Stats{
		Backends: []proxysql.Backend{{Protocol: "mysql", Hostgroup: 1009, Status: "OFFLINE_HARD", Host: "h", Port: 1}, {Protocol: "mysql", Hostgroup: 1009, Status: "ONLINE", Host: "h2", Port: 1}},
		Rules:    []proxysql.RuleHit{{ID: 1, Hits: 5}},
		Digests:  []proxysql.Digest{{Hostgroup: 1009, User: "u", Text: "A", Count: 1, TotalUS: 1}, {Hostgroup: 1009, User: "u", Text: "B", Count: 1, TotalUS: 1}},
	}

	rep := proxysql.Summarize(time.Time{}, []proxysql.NodeReport{{Node: "n1", Stats: &st}})

	if len(rep.Branches) != 1 || rep.Branches[0].Branch != "hostgroup 1009" || rep.Branches[0].Status != "OFFLINE_HARD" || rep.Branches[0].RuleHits != 0 {
		t.Errorf("branches: %+v", rep.Branches)
	}
	if len(rep.Digests) != 2 || rep.Digests[0].Text != "A" {
		t.Errorf("equal cost: ordered by text: %+v", rep.Digests)
	}
	many := proxysql.Stats{}
	for i := 0; i < 15; i++ {
		many.Digests = append(many.Digests, proxysql.Digest{Text: fmt.Sprint("q", i), TotalUS: uint64(i)})
	}
	if got := proxysql.Summarize(time.Time{}, []proxysql.NodeReport{{Stats: &many}}).Digests; len(got) != 10 || got[0].TotalUS != 14 {
		t.Errorf("top 10: %+v", got)
	}
}

func TestServe_cluster読めなかった統計のあるサンプルは毎秒のクエリ数の基準にしない(t *testing.T) {
	api := &fakeAPI{stats: map[string]proxysql.Stats{"n2": remoteStats("feature-x", 1000, 1)}}
	m, clk := newConsole(t, api)
	mustGet(t, m, "/cluster", "nodes=n1,n2")
	partial := remoteStats("feature-x", 400, 1) // PostgreSQL's share is missing
	partial.Problems = []string{"postgres: stats_pgsql_global: boom"}
	api.stats["n2"] = partial
	clk.t = clk.t.Add(5 * time.Second)
	got := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))
	if got.Nodes[1].QPS != 0 {
		t.Errorf("a partial sample is no reset: %+v", got.Nodes[1])
	}
	api.stats["n2"] = remoteStats("feature-x", 1500, 1)
	clk.t = clk.t.Add(5 * time.Second)
	back := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))
	if back.Nodes[1].QPS != 50 {
		t.Errorf("(1500-1000)/10s, from the last complete sample: %+v", back.Nodes[1])
	}
}

func TestServe_clusterは時計が戻っても基準を取り直す(t *testing.T) {
	api := &fakeAPI{stats: map[string]proxysql.Stats{"n2": remoteStats("feature-x", 1000, 1)}}
	m, clk := newConsole(t, api)
	mustGet(t, m, "/cluster", "nodes=n1,n2")
	api.stats["n2"] = remoteStats("feature-x", 1500, 1)
	clk.t = clk.t.Add(-time.Hour)
	back := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))
	if back.Nodes[1].QPS != 0 {
		t.Errorf("clock went back: %+v", back.Nodes[1])
	}
	api.stats["n2"] = remoteStats("feature-x", 2000, 1)
	clk.t = clk.t.Add(5 * time.Second)
	if next := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2")); next.Nodes[1].QPS != 100 {
		t.Errorf("measured again from the new base: %+v", next.Nodes[1])
	}
}

func TestServe_clusterは同じノードを一度だけ見て多すぎる指定は断る(t *testing.T) {
	api := &fakeAPI{stats: map[string]proxysql.Stats{"n2": remoteStats("feature-x", 5000, 4)}}
	m, _ := newConsole(t, api)

	rep := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2,n2,%20n1"))

	if len(rep.Nodes) != 2 || len(api.calls) != 1 || rep.Totals.NodesUp != 2 {
		t.Errorf("nodes %+v calls %d totals %+v", rep.Nodes, len(api.calls), rep.Totals)
	}
	var names []string
	for i := 0; i < proxysql.MaxNodes+1; i++ {
		names = append(names, fmt.Sprint("n", i))
	}
	if r := mustGet(t, m, "/cluster", "nodes="+strings.Join(names, ",")); r.Status != 400 || len(api.calls) != 1 {
		t.Errorf("too many nodes: %d, calls %d", r.Status, len(api.calls))
	}
}

func TestServe_古いモジュールのノードは版が古いと伝える(t *testing.T) {
	api := &fakeAPI{raw: map[string]ext.Response{"n2": {Status: 404, Body: []byte(`{"error":{"message":"no such path"}}`)}}}
	m, _ := newConsole(t, api)

	rep := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))

	if !strings.Contains(rep.Nodes[1].Error, "older") {
		t.Errorf("%q", rep.Nodes[1].Error)
	}
}

func TestModule_振り分けの反映が長引いても画面は読める(t *testing.T) {
	a, p := statsProxy(t)
	m := proxysql.NewModule(a)
	_ = m.Start(ctx, ext.Host{Node: "n1"})
	if err := m.Route(ctx, cfgWithNames); err != nil {
		t.Fatal(err)
	}
	hold, entered := make(chan struct{}), make(chan struct{}, 1)
	p.onExec = func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-hold
	}
	routed := make(chan error, 1)
	go func() { routed <- m.Route(ctx, cfgWithNames) }()
	<-entered

	done := make(chan ext.Response, 1)
	go func() { r, _ := get(m, "/cluster", ""); done <- r }()
	select {
	case r := <-done:
		if r.Status != 200 {
			t.Errorf("status %d", r.Status)
		}
	case <-time.After(3 * time.Second):
		t.Error("the console waits for a slow apply")
	}
	p.onExec = nil
	close(hold)
	if err := <-routed; err != nil {
		t.Error(err)
	}
}

func TestServe_clusterは最初のサンプルが不完全でもその後に跳ねない(t *testing.T) {
	partial := remoteStats("feature-x", 400, 1)
	partial.Problems = []string{"postgres: boom"}
	api := &fakeAPI{stats: map[string]proxysql.Stats{"n2": partial}}
	m, clk := newConsole(t, api)
	mustGet(t, m, "/cluster", "nodes=n1,n2")

	api.stats["n2"] = remoteStats("feature-x", 1000, 1) // PostgreSQL's queries are counted again
	clk.t = clk.t.Add(5 * time.Second)
	if got := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2")); got.Nodes[1].QPS != 0 {
		t.Errorf("the first complete sample is only a base: %+v", got.Nodes[1])
	}
	api.stats["n2"] = remoteStats("feature-x", 1500, 1)
	clk.t = clk.t.Add(5 * time.Second)
	if got := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2")); got.Nodes[1].QPS != 100 {
		t.Errorf("rate from the base: %+v", got.Nodes[1])
	}
}

func TestServe_clusterは追い越された古いサンプルを捨てる(t *testing.T) {
	api := &fakeAPI{stats: map[string]proxysql.Stats{"n2": remoteStats("feature-x", 1000, 1)}}
	m, clk := newConsole(t, api)
	mustGet(t, m, "/cluster", "nodes=n1,n2")
	api.stats["n2"] = remoteStats("feature-x", 1500, 1)
	clk.t = clk.t.Add(5 * time.Second)
	mustGet(t, m, "/cluster", "nodes=n1,n2") // 100 q/s

	// A slow request that took its sample before that one finishes now.
	api.stats["n2"] = remoteStats("feature-x", 1200, 1)
	clk.t = clk.t.Add(-2 * time.Second)
	late := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2"))

	if late.Nodes[1].QPS != 100 {
		t.Errorf("an older sample changes nothing: %+v", late.Nodes[1])
	}
	api.stats["n2"] = remoteStats("feature-x", 2000, 1)
	clk.t = clk.t.Add(7 * time.Second) // 5s after the base
	if next := decodeReport(t, mustGet(t, m, "/cluster", "nodes=n1,n2")); next.Nodes[1].QPS != 100 {
		t.Errorf("(2000-1500)/5s from the kept base: %+v", next.Nodes[1])
	}
}

func TestServe_statsは設定を受け取った後で名前を引けない文を削除済みとする(t *testing.T) {
	a, p := statsProxy(t)
	p.tables["stats_mysql_query_digest"] = [][]any{
		{1001, "app", "SELECT ?", 5, 50},
		{999, "old", "SELECT ? FROM gone", 3, 30},
	}
	fresh := proxysql.NewModule(a) // no routing received yet

	var st proxysql.Stats
	_ = json.Unmarshal(mustGet(t, fresh, "/stats", "").Body, &st)
	for _, d := range st.Digests {
		if d.Deleted {
			t.Errorf("before the first routing every name is unknown, not deleted: %+v", d)
		}
	}
	if err := fresh.Route(ctx, cfgWithNames); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(mustGet(t, fresh, "/stats", "").Body, &st)
	if len(st.Digests) != 2 || st.Digests[0].Deleted || st.Digests[0].Branch != "feature-x" || !st.Digests[1].Deleted || st.Digests[1].Branch != "" {
		t.Errorf("digests: %+v", st.Digests)
	}
}

func TestSummarize_削除済みの印は合算しても残る(t *testing.T) {
	d := proxysql.Digest{Hostgroup: 999, User: "u", Text: "A", Count: 1, TotalUS: 1, Deleted: true}
	a, b := proxysql.Stats{Digests: []proxysql.Digest{d}}, proxysql.Stats{Digests: []proxysql.Digest{d}}

	rep := proxysql.Summarize(time.Time{}, []proxysql.NodeReport{{Node: "n1", Stats: &a}, {Node: "n2", Stats: &b}})

	if len(rep.Digests) != 1 || !rep.Digests[0].Deleted || rep.Digests[0].Count != 2 {
		t.Errorf("%+v", rep.Digests)
	}
}

func TestServe_statsは設定にないブランチのサーバーも削除済みとする(t *testing.T) {
	a, p := statsProxy(t)
	p.tables["stats_mysql_connection_pool"] = [][]any{
		{1001, "192.0.2.10", 40001, "ONLINE", 3, 4, 90, 1, 5000, 250},
		{999, "192.0.2.11", 40002, "OFFLINE_HARD", 0, 0, 5, 9, 10, 0},
	}
	m := proxysql.NewModule(a)
	var st proxysql.Stats
	_ = json.Unmarshal(mustGet(t, m, "/stats", "").Body, &st)
	if st.Backends[1].Deleted {
		t.Errorf("before the first routing the name is unknown, not deleted: %+v", st.Backends[1])
	}
	if err := m.Route(ctx, cfgWithNames); err != nil {
		t.Fatal(err)
	}

	_ = json.Unmarshal(mustGet(t, m, "/stats", "").Body, &st)

	if st.Backends[0].Deleted || st.Backends[0].Branch != "feature-x" || !st.Backends[1].Deleted {
		t.Errorf("backends: %+v", st.Backends)
	}
}

func TestSummarize_削除済みのサーバーは落ちたものとして数えない(t *testing.T) {
	st := proxysql.Stats{Backends: []proxysql.Backend{
		{Protocol: "mysql", Hostgroup: 1001, Branch: "feature-x", Status: "ONLINE"},
		{Protocol: "mysql", Hostgroup: 999, Status: "OFFLINE_HARD", Deleted: true},
		{Protocol: "mysql", Hostgroup: 1002, Branch: "pr-1", Status: "SHUNNED"},
	}}

	rep := proxysql.Summarize(time.Time{}, []proxysql.NodeReport{{Node: "n1", Stats: &st}})

	if rep.Totals.BackendsDown != 1 {
		t.Errorf("only pr-1 is down: %+v", rep.Totals)
	}
	var gone *proxysql.BranchRow
	for i := range rep.Branches {
		if rep.Branches[i].Hostgroup == 999 {
			gone = &rep.Branches[i]
		}
	}
	if gone == nil || !gone.Deleted || gone.Branch != "hostgroup 999" {
		t.Errorf("the deleted branch keeps a row, marked: %+v", rep.Branches)
	}
}
