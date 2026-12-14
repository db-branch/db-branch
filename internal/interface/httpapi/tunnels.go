package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/tunnelws"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/pkg/ext"
)

// UpgradeCluster extends Cluster with unbuffered HTTP/1.1 Upgrade forwarding over mTLS.
type UpgradeCluster interface {
	ForwardUpgrade(node string) (http.Handler, error)
}

func isTunnelConnectPath(path string) bool {
	if !strings.HasPrefix(path, "/v1/branches/") || !strings.HasSuffix(path, "/connect") {
		return false
	}
	return strings.Count(path, "/") == 6
}

func (s *Server) hasActiveModule(name string) bool {
	prefix := name + " "
	for _, entry := range s.activeModules() {
		if entry == name || strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

func (s *Server) tunnelAvailable() bool {
	if s.Tunnels == nil || !s.Tunnels.Config().Enabled {
		return false
	}
	if !s.hasActiveModule("tunnel") {
		return false
	}
	if s.ModuleProblems != nil && s.ModuleProblems()["tunnel"] != "" {
		return false
	}
	return true
}

func (s *Server) requireTunnelAvailable(w http.ResponseWriter) bool {
	if s.tunnelAvailable() {
		return true
	}
	writeError(w, http.StatusConflict, "feature_not_supported", "HTTPS tunnel requires the tunnel module to be installed, enabled, and licensed")
	return false
}

func (s *Server) createTunnel(w http.ResponseWriter, r *http.Request, svc Branches, n domain.Name) {
	b, err := svc.GetBranch(r.Context(), n)
	if err != nil {
		fail(w, err)
		return
	}
	if !s.requireTunnelAvailable(w) {
		return
	}
	if s.Cluster != nil && b.Node != "" && b.Node != s.Node {
		_ = s.forward(w, r, b.Node)
		return
	}
	p := principalOf(r)
	sess, err := s.Tunnels.Create(r.Context(), tunnel.CreateInput{Branch: b, Principal: p})
	if err != nil {
		writeTunnelError(w, err)
		return
	}
	s.audit(r, p, "branch.tunnel", ext.Resource{Kind: "branch", Name: n.String()}, ext.OutcomeOK, http.StatusCreated)
	cfg := s.Tunnels.Config()
	writeJSON(w, http.StatusCreated, map[string]any{
		"tunnel_id":  sess.ID,
		"ticket":     sess.Ticket,
		"expires_in": int(cfg.HandshakeTimeout.Seconds()),
		"max_ttl":    int(cfg.MaxTTL.Seconds()),
		"engine":     sess.Engine,
		"host":       "127.0.0.1",
		"database":   sess.Database,
		"user":       sess.User,
		"password":   sess.Password,
		"ws_path":    fmt.Sprintf("/v1/branches/%s/tunnels/%s/connect", n.String(), sess.ID),
	})
}

func (s *Server) connectTunnel(w http.ResponseWriter, r *http.Request, svc Branches, n domain.Name) {
	if r.Header.Get("Origin") != "" {
		writeError(w, http.StatusForbidden, "forbidden", "browser Origin header is not permitted on tunnel WebSocket connections")
		return
	}
	if r.ProtoMajor != 1 {
		writeError(w, http.StatusUpgradeRequired, "upgrade_required", "HTTP/1.1 is required for WebSocket tunnel upgrade")
		return
	}
	b, err := svc.GetBranch(r.Context(), n)
	if err != nil {
		fail(w, err)
		return
	}
	if !s.requireTunnelAvailable(w) {
		return
	}
	ticket := r.Header.Get(tunnelws.TicketHeader)
	if ticket == "" {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "missing tunnel ticket header")
		return
	}
	if s.Cluster != nil && b.Node != "" && b.Node != s.Node {
		s.forwardTunnelUpgrade(w, r, b.Node)
		return
	}

	p := principalOf(r)
	sess, release, err := s.Tunnels.Consume(tunnel.ConsumeInput{
		ID:         r.PathValue("id"),
		BranchName: n.String(),
		Ticket:     ticket,
		Principal:  p,
	})
	if err != nil {
		writeTunnelError(w, err)
		return
	}
	defer release()

	_ = tunnelws.ServeHTTP(sess.Context, w, r, tunnelws.ServerOptions{
		TargetAddr:  sess.TargetAddr(),
		IdleTimeout: sess.IdleTimeout,
		MaxStreams:  sess.MaxStreams,
	})
}

func (s *Server) forwardTunnelUpgrade(w http.ResponseWriter, r *http.Request, node string) {
	if s.Node == "" {
		writeError(w, http.StatusBadGateway, "node_unreachable", "cannot forward tunnel without a node name")
		return
	}
	uc, ok := s.Cluster.(UpgradeCluster)
	if !ok {
		writeError(w, http.StatusBadGateway, "node_unreachable", "cluster transport does not support HTTP/1.1 upgrade relay")
		return
	}
	h, err := uc.ForwardUpgrade(node)
	if err != nil {
		writeError(w, http.StatusBadGateway, "node_unreachable", err.Error())
		return
	}
	out := r.Clone(r.Context())
	delHeadersFold(out.Header, "Cookie", "Authorization", "Origin", forwardedHeader, principalHeader)
	out.Header.Set(forwardedHeader, s.Node)
	if b, err := json.Marshal(principalOf(r)); err == nil {
		out.Header.Set(principalHeader, string(b))
	}
	h.ServeHTTP(w, out)
}

func writeTunnelError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, tunnel.ErrBranchNotRunning):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, tunnel.ErrLimitExceeded):
		writeError(w, http.StatusTooManyRequests, "quota_exceeded", err.Error())
	case errors.Is(err, tunnel.ErrSessionNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, tunnel.ErrHandshakeExpired), errors.Is(err, tunnel.ErrInvalidTicket), errors.Is(err, tunnel.ErrTicketUsed):
		writeError(w, http.StatusUnauthorized, "unauthenticated", err.Error())
	case errors.Is(err, ext.ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
	default:
		fail(w, err)
	}
}
