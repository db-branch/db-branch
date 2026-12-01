package proxysql

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/usecase/routing"
	"github.com/db-branch/db-branch/pkg/ext"
)

// Settings are the proxysql module's settings in the console.
var Settings = []ext.Setting{
	{Key: "comment_routing", Label: "Route by query comment", Type: "bool", Default: "true",
		Help:         "/*db_branch='name'*/ in a query picks the branch. Off: connections reach their user's branch only.",
		Translations: ja("クエリのコメントで振り分ける", "クエリ中の /*db_branch='name'*/ で接続先のブランチを選びます。オフにすると、接続はそのユーザーのブランチだけに届きます。")},
	{Key: "server_version", Label: "Reported MySQL version", Type: "string", Default: "8.4.0",
		Help:         "What clients see as the server version.",
		Translations: ja("通知する MySQL のバージョン", "クライアントから見えるサーバーのバージョンです。")},
}

func ja(label, help string) map[string]ext.SettingText {
	return map[string]ext.SettingText{"ja": {Label: label, Help: help}}
}

// Module is the proxysql module: a Router whose behaviour the settings change.
// A settings change re-applies the last routing so it takes effect at once.
type Module struct {
	// Now is the clock (default time.Now); the console's rates use it.
	Now func() time.Time

	admin *Admin
	// applyMu keeps one apply at a time; it is held for as long as ProxySQL
	// takes. mu guards only the fields below and is never held across it, so
	// the console stays readable meanwhile.
	applyMu sync.Mutex
	mu      sync.Mutex
	last    *ext.RouteConfig
	host    ext.Host

	lookMu sync.Mutex
	looked map[string]look
}

// NewModule wraps an Admin.
func NewModule(a *Admin) *Module { return &Module{admin: a, Now: time.Now} }

var _ ext.Starter = (*Module)(nil)

// Start keeps the agent's Host: the console reads the other nodes through it.
func (m *Module) Start(_ context.Context, h ext.Host) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.host = h
	return nil
}

// branchNames maps hostgroups to the branches of the last routing.
func (m *Module) branchNames() map[int]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		return nil
	}
	names := routing.BranchNames(*m.last)
	if names == nil {
		names = map[int]string{} // known routing with no branch: not "unknown"
	}
	return names
}

// Route applies c and remembers it.
func (m *Module) Route(ctx context.Context, c ext.RouteConfig) error {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	m.mu.Lock()
	m.last = &c
	m.mu.Unlock()
	return m.admin.Apply(ctx, c)
}

// Configure takes the settings and re-applies the last routing.
func (m *Module) Configure(ctx context.Context, values map[string]string) error {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	routing, err := strconv.ParseBool(orDefault(values["comment_routing"], "true"))
	if err != nil {
		return err
	}
	m.admin.Options = Options{NoCommentRouting: !routing, ServerVersion: orDefault(values["server_version"], "8.4.0")}
	m.mu.Lock()
	last := m.last
	m.mu.Unlock()
	if last == nil {
		return nil
	}
	return m.admin.Apply(ctx, *last)
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
