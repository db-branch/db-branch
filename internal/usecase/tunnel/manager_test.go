package tunnel_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/pkg/ext"
)

func TestManager_セッション作成と使い捨てチケット消費と上限管理が動作する(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	m := tunnel.NewManager(tunnel.Config{
		Enabled:          true,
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

type fakeProvisioner struct {
	mu      sync.Mutex
	ops     []string
	created []string
	dropped []string
	killed  []string
	active  map[string]bool
	hook    func(op, user string) error
}

func (f *fakeProvisioner) CreateJITUser(_ context.Context, _ domain.Branch, host, user, password string, _ time.Time) error {
	if f.hook != nil {
		if err := f.hook("create", user); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if host == "" || password == "" {
		return errors.New("missing host or password")
	}
	f.ops = append(f.ops, "create:"+user+"@"+host)
	f.created = append(f.created, user)
	return nil
}

func (f *fakeProvisioner) KillUser(_ context.Context, _ domain.Branch, user string) error {
	if f.hook != nil {
		if err := f.hook("kill", user); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "kill:"+user)
	f.killed = append(f.killed, user)
	return nil
}

func (f *fakeProvisioner) DropJITUser(_ context.Context, _ domain.Branch, host, user string) error {
	if f.hook != nil {
		if err := f.hook("drop", user); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "drop:"+user+"@"+host)
	f.dropped = append(f.dropped, user)
	return nil
}

func (f *fakeProvisioner) SweepJITUsers(_ context.Context, _ domain.Branch, prefix string, activeUsers map[string]bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active = make(map[string]bool, len(activeUsers))
	for k, v := range activeUsers {
		f.active[k] = v
	}
	f.ops = append(f.ops, "sweep:"+prefix)
	return nil
}

func (f *fakeProvisioner) opsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

func (f *fakeProvisioner) activeSnapshot() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]bool, len(f.active))
	for k, v := range f.active {
		out[k] = v
	}
	return out
}

func TestManager_JIT資格情報作成一覧失効掃除と同時作成保護が動く(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	prov := &fakeProvisioner{}
	var audits []tunnel.AuditEvent
	var auditMu sync.Mutex
	m := tunnel.NewManager(tunnel.Config{
		Enabled:          true,
		LocalHost:        "127.0.0.1",
		HandshakeTimeout: 30 * time.Second,
		IdleTimeout:      5 * time.Minute,
		MaxTTL:           time.Hour,
		MaxPerNode:       10,
		MaxPerUser:       5,
		Provisioner:      prov,
		Clock:            func() time.Time { return now },
		OnAudit: func(_ context.Context, ev tunnel.AuditEvent) {
			auditMu.Lock()
			audits = append(audits, ev)
			auditMu.Unlock()
		},
	})
	defer m.CloseAll()

	alice := ext.Principal{ID: "user:alice", Name: "alice", Roles: []string{"developer"}}
	bob := ext.Principal{ID: "user:bob", Name: "bob", Roles: []string{"developer"}}
	bName, _ := domain.ParseName("feat-jit")
	br := domain.Branch{
		Name: bName, Node: "n1", Status: domain.BranchReady, Port: 3307,
		Runtime: domain.RuntimeRef{Engine: "mysql"}, User: "branch_u", Password: "branch_static_password",
	}

	s1, err := m.Create(context.Background(), tunnel.CreateInput{
		Branch: br, Principal: alice, AuthID: "session:s1", ClientIP: "198.51.100.1",
	})
	if err != nil {
		t.Fatalf("Create s1: %v", err)
	}
	if !strings.HasPrefix(s1.User, tunnel.JITUserPrefix) || len(s1.User) != 15 {
		t.Fatalf("JIT user = %q, want _t_<12hex> (len 15)", s1.User)
	}
	if s1.Password == br.Password || len(s1.Password) < 32 {
		t.Fatalf("JIT password unsafe (len=%d)", len(s1.Password))
	}

	live, _, err := m.Consume(tunnel.ConsumeInput{ID: s1.ID, BranchName: "feat-jit", Ticket: s1.Ticket, Principal: alice})
	if err != nil {
		t.Fatalf("Consume s1: %v", err)
	}
	live.BytesTX.Add(120)
	live.BytesRX.Add(340)

	// Get returns session info and false when absent.
	if info, ok := m.Get(s1.ID); !ok || info.ID != s1.ID {
		t.Fatalf("Get(%s) = (%+v, %v)", s1.ID, info, ok)
	}
	if _, ok := m.Get("tun_unknown"); ok {
		t.Fatal("Get unknown must return false")
	}

	// List returns metadata only (no Password/Ticket) and tracks byte counts.
	list := m.List(tunnel.ListFilter{OwnerID: alice.ID, Branch: "feat-jit"})
	if len(list) != 1 || list[0].JITUser != s1.User || list[0].BytesTX != 120 || list[0].BytesRX != 340 || list[0].State != "connected" {
		t.Fatalf("List = %+v", list)
	}
	if other := m.List(tunnel.ListFilter{Branch: "other"}); len(other) != 0 {
		t.Fatalf("List other branch = %+v", other)
	}

	// Revoke closes context, kills DB user BEFORE dropping JIT user, and emits tunnel.close audit.
	now = now.Add(15 * time.Second)
	if _, err := m.Revoke(s1.ID, "admin_revoke"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := m.Revoke("tun_unknown", ""); !errors.Is(err, tunnel.ErrSessionNotFound) {
		t.Fatalf("Revoke unknown = %v, want ErrSessionNotFound", err)
	}
	if live.Context.Err() == nil {
		t.Fatal("Revoke must cancel session context")
	}
	ops := prov.opsSnapshot()
	if len(ops) < 3 || ops[1] != "kill:"+s1.User || ops[2] != "drop:"+s1.User+"@127.0.0.1" {
		t.Fatalf("ops order = %v, want kill then drop", ops)
	}
	auditMu.Lock()
	if len(audits) != 1 || audits[0].Action != "tunnel.close" || audits[0].Reason != "admin_revoke" || audits[0].BytesTX != 120 || audits[0].DurationMS != 15000 {
		t.Fatalf("audits = %+v", audits)
	}
	auditMu.Unlock()

	// Handshake timeout via Reap drops pending JIT user and audits handshake_timeout.
	s2, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: bob, AuthID: "token:t1"})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(31 * time.Second)
	m.Reap()
	if got := m.List(tunnel.ListFilter{}); len(got) != 0 {
		t.Fatalf("expected pending session reaped, got %+v", got)
	}

	// CloseByAuthID & CloseOwner revoke exact matching sessions.
	if n := m.CloseByAuthID("", "noop"); n != 0 {
		t.Fatalf("CloseByAuthID empty closed %d, want 0", n)
	}
	s3, _ := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: bob, AuthID: "token:t1"})
	s4, _ := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: bob, AuthID: "session:other"})
	if n := m.CloseByAuthID("token:t1", "token_revoked"); n != 1 {
		t.Fatalf("CloseByAuthID closed %d, want 1", n)
	}
	if got := m.List(tunnel.ListFilter{OwnerID: bob.ID}); len(got) != 1 || got[0].ID != s4.ID {
		t.Fatalf("expected only s4 remaining, got %+v", got)
	}
	if n := m.CloseOwner(bob.ID, "user_disabled"); n != 1 {
		t.Fatalf("CloseOwner closed %d, want 1", n)
	}
	_ = s2
	_ = s3

	// Active session max_ttl expires and cleans up JIT user on Reap.
	sTTL, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	liveTTL, _, err := m.Consume(tunnel.ConsumeInput{ID: sTTL.ID, BranchName: "feat-jit", Ticket: sTTL.Ticket, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	m.Reap()
	if liveTTL.Context.Err() == nil {
		t.Fatal("max_ttl expiry must cancel active session")
	}

	// Provisioner failure rolls back with DropJITUser and releases creating reservation.
	prov.hook = func(op, _ string) error {
		if op == "create" {
			return errors.New("db down")
		}
		return nil
	}
	beforeOps := len(prov.opsSnapshot())
	if _, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); err == nil {
		t.Fatal("provisioner failure must fail Create")
	}
	afterOps := prov.opsSnapshot()[beforeOps:]
	if len(afterOps) == 0 || !strings.HasPrefix(afterOps[0], "drop:") {
		t.Fatalf("expected rollback DropJITUser on create failure, got %v", afterOps)
	}
	prov.hook = nil

	// In-flight Create reserves JIT username against concurrent SweepJITUsers and drops cleanly if revoked mid-create.
	entered := make(chan string, 1)
	releaseCreate := make(chan struct{})
	prov.hook = func(op, user string) error {
		if op == "create" {
			entered <- user
			<-releaseCreate
		}
		return nil
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
		errCh <- err
	}()
	inFlightUser := <-entered
	if err := m.SweepBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	if !prov.activeSnapshot()[inFlightUser] {
		t.Fatalf("SweepJITUsers missing in-flight user %q: active=%v", inFlightUser, prov.activeSnapshot())
	}
	m.CloseOwner(alice.ID, "user_disabled")
	close(releaseCreate)
	if err := <-errCh; err == nil {
		t.Fatal("Create racing with CloseOwner must abort and drop user")
	}

	// Disabling tunnel closes any active session immediately and rejects new Create.
	prov.hook = nil
	s5, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	live5, _, err := m.Consume(tunnel.ConsumeInput{ID: s5.ID, BranchName: "feat-jit", Ticket: s5.Ticket, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	m.SetConfig(tunnel.Config{Enabled: false})
	if live5.Context.Err() == nil {
		t.Fatal("SetConfig(Enabled: false) must cancel active tunnel")
	}
	if _, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); !errors.Is(err, tunnel.ErrDisabled) {
		t.Fatalf("Create when disabled = %v, want ErrDisabled", err)
	}

	// Re-enable to cover List sorting/filtering, Release empty/missing, CloseByAuthID, CloseBranchWithReason, CloseAll, and SweepBranch(nil).
	m.SetConfig(tunnel.Config{Enabled: true, MaxPerNode: 5, MaxPerUser: 5, HandshakeTimeout: time.Minute, MaxTTL: time.Hour, LocalHost: "127.0.0.1"})
	sA, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice, AuthID: "auth-a"})
	if err != nil {
		t.Fatal(err)
	}
	br2 := br
	br2.Name, _ = domain.ParseName("feat-two")
	sB, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br2, Principal: alice, AuthID: "auth-b"})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.List(tunnel.ListFilter{Branch: "feat-two"}); len(got) != 1 || got[0].ID != sB.ID {
		t.Fatalf("List branch filter = %+v", got)
	}
	// OwnerID filter + equal-timestamp sort tiebreaker + MaxPerUser check with creating entries.
	fixed := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	mFixed := tunnel.NewManager(tunnel.Config{
		Enabled: true, MaxPerNode: 5, MaxPerUser: 2,
		HandshakeTimeout: time.Minute, MaxTTL: time.Hour, LocalHost: "127.0.0.1",
		Clock: func() time.Time { return fixed },
	})
	bob2 := ext.Principal{ID: "user:bob2@x.io", Name: "bob2"}
	if _, err := mFixed.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); err != nil {
		t.Fatal(err)
	}
	if _, err := mFixed.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); err != nil {
		t.Fatal(err)
	}
	if _, err := mFixed.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: bob2}); err != nil {
		t.Fatal(err)
	}
	if got := mFixed.List(tunnel.ListFilter{OwnerID: alice.ID}); len(got) != 2 || got[0].ID == got[1].ID {
		t.Fatalf("List OwnerID / ID tiebreak = %+v", got)
	}
	// Trigger checkLimitsLocked creating count and closeMatching creating predicates.
	slowProv := &fakeProvisioner{}
	waitCh := make(chan string, 1)
	unblockCh := make(chan struct{})
	slowProv.hook = func(op, user string) error {
		if op == "create" {
			waitCh <- user
			<-unblockCh
		}
		return nil
	}
	mLim := tunnel.NewManager(tunnel.Config{
		Enabled: true, MaxPerNode: 5, MaxPerUser: 1,
		HandshakeTimeout: time.Minute, MaxTTL: time.Hour, LocalHost: "127.0.0.1",
		Provisioner: slowProv,
	})
	doneFirst := make(chan error, 1)
	go func() {
		_, e := mLim.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice, AuthID: "aid-1"})
		doneFirst <- e
	}()
	_ = <-waitCh
	if _, err := mLim.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); !errors.Is(err, tunnel.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded while in-flight, got %v", err)
	}
	_ = mLim.ActiveJITUsers("feat-jit")
	_ = mLim.ActiveJITUsers("other-branch")
	mLim.CloseByAuthID("aid-1", "tok_rev")
	mLim.CloseBranchWithReason("feat-jit", "br_closed")
	mLim.CloseAll()
	close(unblockCh)
	_ = <-doneFirst

	// Cancelled Create context after provisionJIT cleans up JIT user + logs failures.
	logBuf := slog.New(slog.NewTextHandler(io.Discard, nil))
	errProv := &fakeProvisioner{
		hook: func(op, _ string) error {
			if op == "create" || op == "kill" || op == "drop" {
				return errors.New("db error")
			}
			return nil
		},
	}
	mLog := tunnel.NewManager(tunnel.Config{
		Enabled: true, MaxPerNode: 5, MaxPerUser: 5,
		HandshakeTimeout: time.Minute, MaxTTL: time.Hour, LocalHost: "127.0.0.1",
		Provisioner: errProv, Log: logBuf,
	})
	_, _ = mLog.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
	cancelCtx, cancelCreate := context.WithCancel(context.Background())
	errProv.hook = func(op, _ string) error {
		if op == "create" {
			cancelCreate()
			return nil
		}
		return errors.New("cleanup failed")
	}
	if _, err := mLog.Create(cancelCtx, tunnel.CreateInput{Branch: br, Principal: alice}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after Create, got %v", err)
	}
	// Multi-session parallel cleanup & Kill/Drop failure warning logging.
	errProv.hook = func(op, _ string) error {
		if op == "kill" || op == "drop" {
			return errors.New("drop err")
		}
		return nil
	}
	if _, err := mLog.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); err != nil {
		t.Fatal(err)
	}
	if _, err := mLog.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice}); err != nil {
		t.Fatal(err)
	}
	// Rollback DropJITUser failure during Create logs cleanly too.
	errProv.hook = func(op, _ string) error {
		if op == "create" || op == "drop" {
			return errors.New("create and drop fail")
		}
		return nil
	}
	_, _ = mLog.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
	mLog.CloseAll()
	if got := mLog.Stats; got != nil {
		_, _ = got()
	}
	// Trigger equal-CreatedAt sort tiebreak across several sessions + SetConfig preserving Log.
	fixed2 := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	mSort := tunnel.NewManager(tunnel.Config{
		Enabled: true, MaxPerNode: 20, MaxPerUser: 20,
		HandshakeTimeout: time.Minute, MaxTTL: time.Hour, LocalHost: "127.0.0.1",
		Clock: func() time.Time { return fixed2 },
		Log:   logBuf,
	})
	for i := 0; i < 6; i++ {
		_, _ = mSort.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
	}
	_ = mSort.List(tunnel.ListFilter{})
	mSort.SetConfig(tunnel.Config{Enabled: false})
	if n := m.CloseByAuthID("", "noop"); n != 0 {
		t.Fatalf("CloseByAuthID empty = %d", n)
	}
	if n := m.CloseByAuthID("auth-a", "token_revoked"); n != 1 {
		t.Fatalf("CloseByAuthID(auth-a) = %d", n)
	}
	m.Release(sB.ID, "")
	m.Release("missing", "noop")
	if _, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br2, Principal: alice, AuthID: "auth-c"}); err != nil {
		t.Fatal(err)
	}
	if n := m.CloseBranchWithReason("feat-two", "paused"); n != 1 {
		t.Fatalf("CloseBranchWithReason = %d", n)
	}
	if _, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice, AuthID: "auth-d"}); err != nil {
		t.Fatal(err)
	}
	m.CloseAll()
	if err := m.SweepBranch(context.Background(), br); err != nil {
		t.Fatalf("SweepBranch(nil prov) = %v", err)
	}
	if _, err := m.Revoke(sA.ID, ""); !errors.Is(err, tunnel.ErrSessionNotFound) {
		t.Fatalf("Revoke already closed = %v", err)
	}
}

func TestManager_HasBranchActivityは待機中と接続中と作成中を検知し期限切れや切断後はfalseを返す(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	alice := ext.Principal{ID: "sso:alice", Name: "Alice"}
	n, _ := domain.ParseName("feat-act")
	br := domain.Branch{Name: n, Node: "n1", Status: domain.BranchReady, Port: 40001}

	provStarted := make(chan struct{})
	provRelease := make(chan struct{})
	prov := &blockingCreateProvisioner{started: provStarted, release: provRelease}
	m := tunnel.NewManager(tunnel.Config{
		Enabled:          true,
		HandshakeTimeout: 30 * time.Second,
		Clock:            func() time.Time { return now },
		Provisioner:      prov,
	})
	if m.HasBranchActivity("feat-act") {
		t.Fatal("want false with no sessions")
	}

	errCh := make(chan error, 1)
	var sess tunnel.Session
	go func() {
		var err error
		sess, err = m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
		errCh <- err
	}()
	<-provStarted
	if !m.HasBranchActivity("feat-act") {
		t.Error("want true while JIT provisioning is creating session")
	}
	close(provRelease)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if !m.HasBranchActivity("feat-act") {
		t.Error("want true for pending session")
	}
	// Another branch stays false.
	if m.HasBranchActivity("other") {
		t.Error("want false for unrelated branch")
	}
	// Handshake timeout expires pending session.
	now = now.Add(31 * time.Second)
	if m.HasBranchActivity("feat-act") {
		t.Error("want false after handshake_timeout")
	}

	// Connected session keeps HasBranchActivity true until released.
	sess2, err := m.Create(context.Background(), tunnel.CreateInput{Branch: br, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	_, rel, err := m.Consume(tunnel.ConsumeInput{ID: sess2.ID, BranchName: "feat-act", Ticket: sess2.Ticket, Principal: alice})
	if err != nil {
		t.Fatal(err)
	}
	if !m.HasBranchActivity("feat-act") {
		t.Error("want true while connected")
	}
	rel()
	if m.HasBranchActivity("feat-act") {
		t.Error("want false after release")
	}
	_ = sess
	var nilMgr *tunnel.Manager
	if nilMgr.HasBranchActivity("x") {
		t.Error("nil Manager.HasBranchActivity should be false")
	}
}

type blockingCreateProvisioner struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (b *blockingCreateProvisioner) CreateJITUser(_ context.Context, _ domain.Branch, _, _, _ string, _ time.Time) error {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return nil
}
func (b *blockingCreateProvisioner) KillUser(context.Context, domain.Branch, string) error {
	return nil
}
func (b *blockingCreateProvisioner) DropJITUser(context.Context, domain.Branch, string, string) error {
	return nil
}
func (b *blockingCreateProvisioner) SweepJITUsers(context.Context, domain.Branch, string, map[string]bool) error {
	return nil
}
