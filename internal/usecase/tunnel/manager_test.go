package tunnel_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/pkg/ext"
)

func TestManager_セッション作成と使い捨てチケット消費と上限管理が動作する(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	m := tunnel.NewManager(tunnel.Config{
		LocalHost:        "127.0.0.1",
		HandshakeTimeout: 30 * time.Second,
		IdleTimeout:      10 * time.Minute,
		MaxTTL:           8 * time.Hour,
		MaxPerNode:       3,
		MaxPerUser:       2,
		MaxStreams:       64,
		Clock:            func() time.Time { return now },
	})
	defer m.CloseAll()

	alice := ext.Principal{ID: "user:alice", Name: "alice", Roles: []string{"developer"}}
	bob := ext.Principal{ID: "user:bob", Name: "bob", Roles: []string{"developer"}}
	featName, _ := domain.ParseName("feat-1")
	pausedName, _ := domain.ParseName("p1")
	br := domain.Branch{
		Name: featName, Node: "n1", Status: domain.BranchReady, Port: 3307,
		Runtime: domain.RuntimeRef{Engine: "mysql"}, User: "root", Password: "pw",
	}

	// Non-running branch rejected.
	if _, err := m.Create(context.Background(), tunnel.CreateInput{
		Branch: domain.Branch{Name: pausedName, Status: domain.BranchPaused, Port: 3307}, Principal: alice,
	}); !errors.Is(err, tunnel.ErrBranchNotRunning) {
		t.Fatalf("paused branch = %v, want ErrBranchNotRunning", err)
	}

	// Create 2 sessions for alice (hits MaxPerUser=2).
	s1, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
	if err != nil {
		t.Fatalf("Create s1 = %v", err)
	}
	if !strings.HasPrefix(s1.ID, "tun_") || s1.Ticket == "" || s1.TargetAddr() != "127.0.0.1:3307" {
		t.Fatalf("unexpected s1 = %+v", s1)
	}
	s2, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
	if err != nil {
		t.Fatalf("Create s2 = %v", err)
	}
	if _, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); !errors.Is(err, tunnel.ErrLimitExceeded) {
		t.Fatalf("3rd user session = %v, want ErrLimitExceeded", err)
	}

	// Bob can create 1 session (hits MaxPerNode=3 total).
	s3, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: bob})
	if err != nil {
		t.Fatalf("Create s3 = %v", err)
	}
	if _, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: bob}); !errors.Is(err, tunnel.ErrLimitExceeded) {
		t.Fatalf("4th node session = %v, want ErrLimitExceeded", err)
	}

	// Wrong owner, branch, ticket, or unknown ID rejected.
	if _, _, err := m.Consume(tunnel.ConsumeInput{ID: s1.ID, BranchName: "feat-1", Ticket: s1.Ticket, Principal: bob}); !errors.Is(err, ext.ErrForbidden) {
		t.Errorf("wrong owner = %v, want ErrForbidden", err)
	}
	if _, _, err := m.Consume(tunnel.ConsumeInput{ID: s1.ID, BranchName: "other", Ticket: s1.Ticket, Principal: alice}); !errors.Is(err, ext.ErrForbidden) {
		t.Errorf("wrong branch = %v, want ErrForbidden", err)
	}
	if _, _, err := m.Consume(tunnel.ConsumeInput{ID: s1.ID, BranchName: "feat-1", Ticket: "wrong", Principal: alice}); !errors.Is(err, tunnel.ErrInvalidTicket) {
		t.Errorf("wrong ticket = %v, want ErrInvalidTicket", err)
	}
	if _, _, err := m.Consume(tunnel.ConsumeInput{ID: "tun_missing", BranchName: "feat-1", Ticket: s1.Ticket, Principal: alice}); !errors.Is(err, tunnel.ErrSessionNotFound) {
		t.Errorf("missing id = %v, want ErrSessionNotFound", err)
	}

	// Valid consume works ONCE; second consume fails.
	got, rel1, err := m.Consume(tunnel.ConsumeInput{ID: s1.ID, BranchName: "feat-1", Ticket: s1.Ticket, Principal: alice})
	if err != nil || got.ID != s1.ID {
		t.Fatalf("Consume s1 = (%+v, %v)", got, err)
	}
	if _, _, err := m.Consume(tunnel.ConsumeInput{ID: s1.ID, BranchName: "feat-1", Ticket: s1.Ticket, Principal: alice}); !errors.Is(err, tunnel.ErrTicketUsed) {
		t.Errorf("replay ticket = %v, want ErrTicketUsed", err)
	}

	// Release decrements active count so alice can create another tunnel.
	rel1()
	if _, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); err != nil {
		t.Fatalf("Create after release = %v", err)
	}

	// Handshake timeout expires pending s2.
	now = now.Add(31 * time.Second)
	if _, _, err := m.Consume(tunnel.ConsumeInput{ID: s2.ID, BranchName: "feat-1", Ticket: s2.Ticket, Principal: alice}); !errors.Is(err, tunnel.ErrHandshakeExpired) && !errors.Is(err, tunnel.ErrSessionNotFound) {
		t.Errorf("expired pending consume = %v", err)
	}

	// CloseBranch removes remaining sessions on feat-1.
	m.CloseBranch("feat-1")
	if act, pend := m.Stats(); act != 0 || pend != 0 {
		t.Errorf("stats after CloseBranch = (%d, %d), want (0, 0)", act, pend)
	}
	_ = s3
}

func TestManager_設定更新とpostgres既定DBとCloseAllでアクティブセッションが終了する(t *testing.T) {
	def := tunnel.DefaultConfig()
	if !def.Enabled || def.LocalHost != "127.0.0.1" || def.MaxStreams != 64 {
		t.Fatalf("unexpected DefaultConfig = %+v", def)
	}

	m := tunnel.NewManager(tunnel.Config{Enabled: true, LocalHost: "0.0.0.0"})
	if cfg := m.Config(); cfg.LocalHost != "127.0.0.1" {
		t.Errorf("LocalHost 0.0.0.0 normalized to %q, want 127.0.0.1", cfg.LocalHost)
	}

	m.SetConfig(tunnel.Config{
		Enabled:          true,
		LocalHost:        "::",
		HandshakeTimeout: 5 * time.Second,
		IdleTimeout:      2 * time.Minute,
		MaxTTL:           time.Hour,
		MaxPerNode:       10,
		MaxPerUser:       3,
		MaxStreams:       16,
	})
	if cfg := m.Config(); cfg.LocalHost != "127.0.0.1" || cfg.MaxStreams != 16 {
		t.Errorf("SetConfig = %+v", cfg)
	}

	pgName, _ := domain.ParseName("pg-main")
	alice := ext.Principal{ID: "user:alice", Name: "alice", Roles: []string{"developer"}}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Create(cancelCtx, tunnel.CreateInput{Branch: domain.Branch{Name: pgName, Status: domain.BranchReady, Port: 5432}, Principal: alice}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Create = %v", err)
	}

	pgBranch := domain.Branch{
		Name: pgName, Node: "n2", Status: domain.BranchReady, Port: 5432,
		Runtime: domain.RuntimeRef{Engine: "postgres"}, User: "postgres", Password: "pw",
	}
	s1, err := m.Create(context.Background(), tunnel.CreateInput{Branch: pgBranch, Principal: alice})
	if err != nil {
		t.Fatalf("Create postgres = %v", err)
	}
	if s1.Database != "postgres" || s1.Engine != "postgres" {
		t.Errorf("postgres session fields = %+v", s1)
	}
	s2, err := m.Create(context.Background(), tunnel.CreateInput{Branch: pgBranch, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	live, _, err := m.Consume(tunnel.ConsumeInput{ID: s1.ID, BranchName: "pg-main", Ticket: s1.Ticket, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	if act, pend := m.Stats(); act != 1 || pend != 1 {
		t.Errorf("Stats = (%d, %d), want (1, 1)", act, pend)
	}
	// CloseBranch cancels active session context too.
	s3, err := m.Create(context.Background(), tunnel.CreateInput{Branch: pgBranch, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	m.CloseBranch("other")
	if live.Context.Err() != nil {
		t.Fatal("unrelated CloseBranch cancelled live session")
	}
	m.CloseBranch("pg-main")
	select {
	case <-live.Context.Done():
	default:
		t.Error("CloseBranch did not cancel live session context")
	}
	live2, _, err := m.Consume(tunnel.ConsumeInput{ID: s4ID(t, m, pgBranch, alice), BranchName: "pg-main", Ticket: "", Principal: alice})
	_ = live2
	_ = err
	s4, _ := m.Create(context.Background(), tunnel.CreateInput{Branch: pgBranch, Principal: alice})
	live4, _, err := m.Consume(tunnel.ConsumeInput{ID: s4.ID, BranchName: "pg-main", Ticket: s4.Ticket, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	m.CloseAll()
	select {
	case <-live4.Context.Done():
	default:
		t.Error("CloseAll did not cancel live session context")
	}
	if act, pend := m.Stats(); act != 0 || pend != 0 {
		t.Errorf("Stats after CloseAll = (%d, %d), want (0, 0)", act, pend)
	}
	_ = s2
	_ = s3
}

func s4ID(t *testing.T, _ *tunnel.Manager, _ domain.Branch, _ ext.Principal) string {
	t.Helper()
	return "tun_none"
}
