package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/tunnelws"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/pkg/ext"
)

type errCluster struct {
	noopCluster
}

func (errCluster) Status(context.Context) (ClusterStatus, error) {
	return ClusterStatus{}, errors.New("cluster down")
}
func (errCluster) Forward(string) (http.Handler, error) { return nil, errors.New("down") }

type badBranches struct {
	Branches
	listErr error
	getErr  error
}

func (b badBranches) ListBranches(context.Context) ([]domain.Branch, error) {
	return nil, b.listErr
}
func (b badBranches) GetBranch(context.Context, domain.Name) (domain.Branch, error) {
	return domain.Branch{}, b.getErr
}

type singleBranch struct {
	Branches
	branch domain.Branch
}

func (b singleBranch) ListBranches(context.Context) ([]domain.Branch, error) {
	return []domain.Branch{b.branch}, nil
}

func (b singleBranch) GetBranch(_ context.Context, name domain.Name) (domain.Branch, error) {
	if name != b.branch.Name {
		return domain.Branch{}, domain.ErrNotFound
	}
	return b.branch, nil
}

type errAuditSink struct {
	err    error
	mu     sync.Mutex
	events []ext.Event
}

func (e *errAuditSink) Record(_ context.Context, ev ext.Event) error {
	ev.Meta = maps.Clone(ev.Meta)
	e.mu.Lock()
	e.events = append(e.events, ev)
	e.mu.Unlock()
	return e.err
}

func (e *errAuditSink) snapshot() []ext.Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]ext.Event, len(e.events))
	for i, ev := range e.events {
		ev.Meta = maps.Clone(ev.Meta)
		out[i] = ev
	}
	return out
}

func TestTunnelHelpers_ErrorMappingAndEdgePaths(t *testing.T) {
	for _, tc := range []struct {
		err      error
		status   int
		wantCode string
	}{
		{tunnel.ErrDisabled, http.StatusConflict, "feature_not_supported"},
		{tunnel.ErrBranchNotRunning, http.StatusConflict, "conflict"},
		{tunnel.ErrLimitExceeded, http.StatusTooManyRequests, "quota_exceeded"},
		{tunnel.ErrSessionNotFound, http.StatusNotFound, "not_found"},
		{tunnel.ErrHandshakeExpired, http.StatusUnauthorized, "unauthenticated"},
		{tunnel.ErrInvalidTicket, http.StatusUnauthorized, "unauthenticated"},
		{tunnel.ErrTicketUsed, http.StatusUnauthorized, "unauthenticated"},
		{ext.ErrForbidden, http.StatusForbidden, "forbidden"},
		{errors.New("boom"), http.StatusInternalServerError, "internal"},
	} {
		rec := httptest.NewRecorder()
		fail(rec, tc.err)
		var payload struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &payload)
		if got := errorStatus(tc.err); got != tc.status || rec.Code != tc.status || payload.Error.Code != tc.wantCode {
			t.Fatalf("err=%v: status=%d rec=%d code=%q, want %d %q", tc.err, got, rec.Code, payload.Error.Code, tc.status, tc.wantCode)
		}
	}

	s := &Server{Cluster: errCluster{}}
	if got := s.gatherRemoteTunnels(httptest.NewRequest("GET", "/v1/tunnels", nil)); len(got) != 0 {
		t.Fatalf("gatherRemoteTunnels errCluster = %v", got)
	}
	if handled := s.forwardRevokeTunnel(httptest.NewRecorder(), httptest.NewRequest("DELETE", "/v1/tunnels/x", nil), ext.Principal{}, "x"); handled {
		t.Fatal("forwardRevokeTunnel errCluster should return false")
	}
	s.auditTunnelDenied(httptest.NewRequest("POST", "/v1/tunnels", nil), ext.Principal{ID: "a"}, "", "tun_x", "denied", http.StatusForbidden)
	s.revokeTunnels(context.Background(), "", "noop")
	s.revokeTunnels(context.Background(), "auth:tok1", "revoked")
	s.handleAuthRevocationHeaders(context.Background(), http.MethodPatch, "/users/a@x.io", map[string]string{
		"X-Db-Branch-Revoke-Tunnels": "user:a@x.io",
	})
	s.handleAuthRevocationHeaders(context.Background(), http.MethodDelete, "/users/b@x.io", nil)
	s.recordTunnelLifecycle(httptest.NewRequest("POST", "/v1/tunnels", nil), ext.Principal{ID: "a"}, "tunnel.open", "b", 201, nil)
	s.AuditFailClosed = func() bool { return true }
	s.recordTunnelLifecycle(httptest.NewRequest("POST", "/v1/tunnels", nil), ext.Principal{ID: "a"}, "tunnel.open", "b", 201, nil)

	if got := tunnelEventMeta("t1", "", "n1", ""); got["tunnel_id"] != "t1" || got["node"] != "n1" {
		t.Fatalf("tunnelEventMeta = %v", got)
	}
	wantMeta := map[string]string{"tunnel_id": "t1", "node": "n1", "jit_user": "_t_1", "branch": "b1"}
	if got := tunnelEventMeta("t1", "_t_1", "n1", "b1"); !reflect.DeepEqual(got, wantMeta) {
		t.Fatalf("tunnelEventMeta jit/branch = %v, want %v", got, wantMeta)
	}
	if got := (&Server{Bind: "localhost"}).directDBAccess(); got {
		t.Fatal("localhost Bind must report directDBAccess = false")
	}
	if got := (&Server{Bind: "[::1]"}).directDBAccess(); got {
		t.Fatal("[::1] Bind must report directDBAccess = false")
	}
	if got := (&Server{Bind: "0.0.0.0"}).directDBAccess(); !got {
		t.Fatal("0.0.0.0 Bind must report directDBAccess = true")
	}
	// token-base restricted admin cannot bypass base filter.
	pBase := ext.Principal{ID: "admin", Roles: []string{"admin", "scope:full", "base:other"}}
	if got := s.filterTunnelsByTokenBase(context.Background(), pBase, []tunnel.Info{{ID: "t1", Branch: "b1"}}); len(got) != 0 {
		t.Fatalf("nil Branches with token base should filter fail-closed: %v", got)
	}
	if err := s.checkTunnelRevokeAuth(context.Background(), pBase, tunnel.Info{ID: "t1", Branch: "b1"}); err == nil {
		t.Fatal("nil Branches with token base must fail revoke auth check")
	}
	s.Branches = func() (Branches, error) {
		return badBranches{listErr: errors.New("list fail"), getErr: errors.New("get fail")}, nil
	}
	if got := s.filterTunnelsByTokenBase(context.Background(), pBase, []tunnel.Info{{ID: "t1", Branch: "b1"}}); len(got) != 0 {
		t.Fatalf("ListBranches error should return empty: %v", got)
	}
	if err := s.checkTunnelRevokeAuth(context.Background(), pBase, tunnel.Info{ID: "t1", Branch: "INVALID!!"}); err == nil {
		t.Fatal("invalid branch name must fail revoke auth check")
	}
	if err := s.checkTunnelRevokeAuth(context.Background(), pBase, tunnel.Info{ID: "t1", Branch: "b1"}); err == nil {
		t.Fatal("GetBranch error must fail revoke auth check")
	}
}

func assertAuditUnavailable(t *testing.T, rec *httptest.ResponseRecorder, label string) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("%s status = %d, want 503 (body=%s)", label, rec.Code, rec.Body.String())
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload.Error.Code != "audit_unavailable" {
		t.Fatalf("%s error payload = %q (unmarshal err=%v), want code=audit_unavailable", label, rec.Body.String(), err)
	}
}

func TestTunnelHelpers_AuditFailClosedRollback(t *testing.T) {
	b1Name, err := domain.ParseName("b1")
	if err != nil {
		t.Fatal(err)
	}
	prodName, err := domain.ParseName("prod")
	if err != nil {
		t.Fatal(err)
	}
	b1 := domain.Branch{
		Name:    b1Name,
		Base:    prodName,
		Node:    "node-a",
		Status:  domain.BranchReady,
		Owner:   "a",
		Port:    5432,
		Runtime: domain.RuntimeRef{Engine: "postgres"},
	}
	brSvc := singleBranch{branch: b1}
	newServer := func(t *testing.T) (*Server, *tunnel.Manager, *errAuditSink) {
		t.Helper()
		mgr := tunnel.NewManager(tunnel.Config{
			Enabled:          true,
			LocalHost:        "127.0.0.1",
			HandshakeTimeout: time.Minute,
			MaxTTL:           time.Hour,
		})
		t.Cleanup(mgr.CloseAll)
		sink := &errAuditSink{err: errors.New("audit down")}
		srv := &Server{
			Node:            "node-a",
			Modules:         []string{"tunnel 0.1.0"},
			Tunnels:         mgr,
			AuditFailClosed: func() bool { return true },
			Branches:        func() (Branches, error) { return brSvc, nil },
		}
		srv.Ext.AuditSink = sink
		return srv, mgr, sink
	}

	assertAuditEvent := func(t *testing.T, ev ext.Event, action string, status int, wantMeta map[string]string) {
		t.Helper()
		wantRes := ext.Resource{Kind: "branch", Name: "b1"}
		if ev.Action != action || ev.Outcome != ext.OutcomeOK || ev.Status != status ||
			ev.Principal.ID != "a" || ev.Resource != wantRes || !reflect.DeepEqual(ev.Meta, wantMeta) {
			t.Fatalf("%s audit event = %+v, want action=%s ok/%d principal=a res=%v meta=%v",
				action, ev, action, status, wantRes, wantMeta)
		}
	}

	t.Run("recordTunnelLifecycle", func(t *testing.T) {
		srv, _, sink := newServer(t)
		meta := tunnelEventMeta("t1", "_t_1", "node-a", "b1")
		if ok := srv.recordTunnelLifecycle(httptest.NewRequest("POST", "/v1/tunnels", nil), ext.Principal{ID: "a"}, "tunnel.open", "b1", http.StatusCreated, meta); ok {
			t.Fatal("recordTunnelLifecycle must return false when fail-closed and audit sink errors")
		}
		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("recorded audit events = %+v, want 1 event", evs)
		}
		assertAuditEvent(t, evs[0], "tunnel.open", http.StatusCreated, meta)
	})

	t.Run("createTunnel", func(t *testing.T) {
		srv, mgr, sink := newServer(t)
		recCreate := httptest.NewRecorder()
		reqCreate := httptest.NewRequest("POST", "/v1/branches/b1/tunnels", nil)
		reqCreate = reqCreate.WithContext(withPrincipal(reqCreate.Context(), ext.Principal{ID: "a", Roles: []string{"developer"}}))
		srv.createTunnel(recCreate, reqCreate, brSvc, b1Name)
		assertAuditUnavailable(t, recCreate, "createTunnel")
		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("createTunnel audit events = %+v, want 1 event", evs)
		}
		id := evs[0].Meta["tunnel_id"]
		if id == "" {
			t.Fatalf("createTunnel audit event missing tunnel_id: %+v", evs[0])
		}
		assertAuditEvent(t, evs[0], "tunnel.open", http.StatusCreated, tunnelEventMeta(id, "", "node-a", "b1"))
		if _, ok := mgr.Get(id); ok {
			t.Fatalf("createTunnel fail-closed left session %s active", id)
		}
		if remaining := mgr.List(tunnel.ListFilter{}); len(remaining) != 0 {
			t.Fatalf("createTunnel fail-closed leaked sessions: %v", remaining)
		}
	})

	t.Run("connectTunnel", func(t *testing.T) {
		srv, mgr, sink := newServer(t)
		sess, err := mgr.Create(context.Background(), tunnel.CreateInput{
			Branch:    b1,
			Principal: ext.Principal{ID: "a", Roles: []string{"developer"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		recConn := httptest.NewRecorder()
		reqConn := httptest.NewRequest("GET", "/v1/branches/b1/tunnels/"+sess.ID+"/connect", nil)
		reqConn.SetPathValue("id", sess.ID)
		reqConn.Header.Set(tunnelws.TicketHeader, sess.Ticket)
		reqConn = reqConn.WithContext(withPrincipal(reqConn.Context(), ext.Principal{ID: "a", Roles: []string{"developer"}}))
		srv.connectTunnel(recConn, reqConn, brSvc, b1Name)
		assertAuditUnavailable(t, recConn, "connectTunnel")
		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("connectTunnel audit events = %+v, want 1 event", evs)
		}
		assertAuditEvent(t, evs[0], "tunnel.connect", http.StatusSwitchingProtocols, tunnelEventMeta(sess.ID, "", "node-a", "b1"))
		if _, ok := mgr.Get(sess.ID); ok {
			t.Fatalf("connectTunnel fail-closed left session %s active", sess.ID)
		}
		if remaining := mgr.List(tunnel.ListFilter{}); len(remaining) != 0 {
			t.Fatalf("connectTunnel fail-closed leaked sessions: %v", remaining)
		}
	})
}
