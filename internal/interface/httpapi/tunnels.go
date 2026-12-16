package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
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

func (s *Server) auditTunnelDenied(r *http.Request, p ext.Principal, branchName, tunnelID, reason string, status int) {
	meta := map[string]string{"reason": reason}
	if branchName != "" {
		meta["branch"] = branchName
	}
	if tunnelID != "" {
		meta["tunnel_id"] = tunnelID
	}
	res := ext.Resource{Kind: "branch", Name: branchName}
	if res.Name == "" && tunnelID != "" {
		res = ext.Resource{Kind: "tunnel", Name: tunnelID}
	}
	s.auditMeta(r, p, "tunnel.denied", res, ext.OutcomeDenied, status, meta)
}

func tunnelEventMeta(id, jitUser, node, branch string) map[string]string {
	meta := map[string]string{
		"tunnel_id": id,
		"node":      node,
	}
	if branch != "" {
		meta["branch"] = branch
	}
	if jitUser != "" {
		meta["jit_user"] = jitUser
	}
	return meta
}

func (s *Server) recordTunnelLifecycle(r *http.Request, p ext.Principal, action, branch string, status int, meta map[string]string) bool {
	res := ext.Resource{Kind: "branch", Name: branch}
	err := s.recordMeta(r, p, action, res, ext.OutcomeOK, status, meta)
	if err != nil && p.ID != LocalPrincipal.ID && s.auditFailClosed(r.Context()) {
		return false
	}
	return true
}

func (s *Server) createTunnel(w http.ResponseWriter, r *http.Request, svc Branches, n domain.Name) {
	wake, timeout, err := parseWakeQuery(r)
	if err != nil {
		fail(w, err)
		return
	}
	p := principalOf(r)
	b, err := svc.GetBranch(r.Context(), n)
	if err != nil {
		fail(w, err)
		return
	}
	if !s.requireTunnelAvailable(w) {
		s.auditTunnelDenied(r, p, n.String(), "", "feature_not_supported", http.StatusConflict)
		return
	}
	if s.Cluster != nil && b.Node != "" && b.Node != s.Node {
		_ = s.forward(w, r, b.Node)
		return
	}
	if s.Seats != nil && p.ID != LocalPrincipal.ID {
		if err := s.Seats.AdmitLogin(r.Context(), p.ID); err != nil {
			s.auditTunnelDenied(r, p, n.String(), "", "seat_limit", http.StatusForbidden)
			fail(w, err)
			return
		}
	}
	if wake && b.Status != domain.BranchReady {
		b, err = s.wakeBranch(r.Context(), r, svc, n, "tunnel", timeout)
		if err != nil {
			s.auditTunnelDenied(r, p, n.String(), "", err.Error(), tunnelErrorStatus(err))
			fail(w, err)
			return
		}
	}
	sess, err := s.Tunnels.Create(r.Context(), tunnel.CreateInput{
		Branch:    b,
		Principal: p,
		AuthID:    authIDOf(r),
		ClientIP:  s.ClientIP(r),
	})
	if err != nil {
		s.auditTunnelDenied(r, p, n.String(), "", err.Error(), tunnelErrorStatus(err))
		writeTunnelError(w, err)
		return
	}
	jitUser := ""
	if sess.JIT {
		jitUser = sess.User
	}
	if !s.recordTunnelLifecycle(r, p, "tunnel.open", n.String(), http.StatusCreated, tunnelEventMeta(sess.ID, jitUser, b.Node, n.String())) {
		_, _ = s.Tunnels.Revoke(sess.ID, "audit_unavailable")
		writeError(w, http.StatusServiceUnavailable, "audit_unavailable", "the change cannot be recorded in the audit log, so it was not made")
		return
	}
	s.touchBranchAccess(n.String())
	s.notifyBranchActivity(n)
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
	p := principalOf(r)
	id := r.PathValue("id")
	if r.Header.Get("Origin") != "" {
		s.auditTunnelDenied(r, p, n.String(), id, "origin_rejected", http.StatusForbidden)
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
		s.auditTunnelDenied(r, p, n.String(), id, "feature_not_supported", http.StatusConflict)
		return
	}
	ticket := r.Header.Get(tunnelws.TicketHeader)
	if ticket == "" {
		s.auditTunnelDenied(r, p, n.String(), id, "missing_ticket", http.StatusUnauthorized)
		writeError(w, http.StatusUnauthorized, "unauthenticated", "missing tunnel ticket header")
		return
	}
	if s.Cluster != nil && b.Node != "" && b.Node != s.Node {
		s.forwardTunnelUpgrade(w, r, b.Node)
		return
	}

	sess, release, err := s.Tunnels.Consume(tunnel.ConsumeInput{
		ID:         id,
		BranchName: n.String(),
		Ticket:     ticket,
		Principal:  p,
	})
	if err != nil {
		s.auditTunnelDenied(r, p, n.String(), id, err.Error(), tunnelErrorStatus(err))
		writeTunnelError(w, err)
		return
	}
	defer release()

	jitUser := ""
	if sess.JIT {
		jitUser = sess.User
	}
	if !s.recordTunnelLifecycle(r, p, "tunnel.connect", n.String(), http.StatusSwitchingProtocols, tunnelEventMeta(sess.ID, jitUser, sess.Node, n.String())) {
		s.Tunnels.Release(sess.ID, "audit_unavailable")
		writeError(w, http.StatusServiceUnavailable, "audit_unavailable", "the change cannot be recorded in the audit log, so it was not made")
		return
	}
	s.notifyBranchActivity(n)

	var closeReason string
	_ = tunnelws.ServeHTTP(sess.Context, w, r, tunnelws.ServerOptions{
		TargetAddr:  sess.TargetAddr(),
		IdleTimeout: sess.IdleTimeout,
		MaxStreams:  sess.MaxStreams,
		BytesTX:     sess.BytesTX,
		BytesRX:     sess.BytesRX,
		OnClose:     func(reason string) { closeReason = reason },
	})
	s.Tunnels.Release(sess.ID, closeReason)
	s.notifyBranchActivity(n)
}

func (s *Server) listTunnels(w http.ResponseWriter, r *http.Request) {
	if !s.requireTunnelAvailable(w) {
		return
	}
	filter := tunnel.ListFilter{Branch: strings.TrimSpace(r.URL.Query().Get("branch"))}
	if filter.Branch != "" {
		if _, err := domain.ParseName(filter.Branch); err != nil {
			fail(w, err)
			return
		}
	}
	p := principalOf(r)
	if !isAdmin(p) {
		filter.OwnerID = p.ID
	}

	list := s.Tunnels.List(filter)
	if !forwardedFromNode(r) && s.Cluster != nil {
		list = append(list, s.gatherRemoteTunnels(r)...)
	}
	list = s.filterTunnelsByTokenBase(r.Context(), p, list)
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.Before(list[j].CreatedAt)
		}
		return list[i].ID < list[j].ID
	})
	writeJSON(w, http.StatusOK, items(list))
}

func (s *Server) gatherRemoteTunnels(r *http.Request) []tunnel.Info {
	st, err := s.Cluster.Status(r.Context())
	if err != nil {
		return nil
	}
	var remote []tunnel.Info
	for _, n := range st.Nodes {
		if n.Name == "" || n.Name == s.Node || n.Down {
			continue
		}
		rec, err := s.forwardTo(r, n.Name)
		if err != nil || rec.status != http.StatusOK {
			continue
		}
		var page struct {
			Items []tunnel.Info `json:"items"`
		}
		if json.Unmarshal(rec.body.Bytes(), &page) == nil {
			remote = append(remote, page.Items...)
		}
	}
	return remote
}

func (s *Server) filterTunnelsByTokenBase(ctx context.Context, p ext.Principal, in []tunnel.Info) []tunnel.Info {
	bases := ext.TokenBases(p)
	if len(bases) == 0 {
		return in
	}
	if s.Branches == nil {
		return nil
	}
	svc, err := s.Branches()
	if err != nil {
		return nil
	}
	branches, err := svc.ListBranches(ctx)
	if err != nil {
		return nil
	}
	byName := make(map[string]string, len(branches))
	for _, b := range branches {
		byName[b.Name.String()] = b.Base.String()
	}
	out := make([]tunnel.Info, 0, len(in))
	for _, t := range in {
		if allowsTokenBase(p, byName[t.Branch]) {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) checkTunnelRevokeAuth(ctx context.Context, p ext.Principal, info tunnel.Info) error {
	if !isAdmin(p) && info.OwnerID != p.ID {
		return fmt.Errorf("%w: tunnel belongs to another user", ext.ErrForbidden)
	}
	if len(ext.TokenBases(p)) == 0 {
		return nil
	}
	if s.Branches == nil {
		return errors.New("branch store unavailable for token base check")
	}
	svc, err := s.Branches()
	if err != nil {
		return err
	}
	n, err := domain.ParseName(info.Branch)
	if err != nil {
		return err
	}
	b, err := svc.GetBranch(ctx, n)
	if err != nil {
		return err
	}
	if !allowsTokenBase(p, b.Base.String()) {
		return fmt.Errorf("%w: token is not allowed to manage tunnels on base %s", ext.ErrForbidden, b.Base)
	}
	return nil
}

func (s *Server) revokeTunnel(w http.ResponseWriter, r *http.Request) {
	if !s.requireTunnelAvailable(w) {
		return
	}
	p := principalOf(r)
	id := r.PathValue("id")
	if info, ok := s.Tunnels.Get(id); ok {
		if err := s.checkTunnelRevokeAuth(r.Context(), p, info); err != nil {
			s.auditTunnelDenied(r, p, info.Branch, id, err.Error(), tunnelErrorStatus(err))
			fail(w, err)
			return
		}
		reason := "user_revoke"
		if isAdmin(p) && info.OwnerID != p.ID {
			reason = "admin_revoke"
		}
		revoked, err := s.Tunnels.Revoke(id, reason)
		if err != nil {
			writeTunnelError(w, err)
			return
		}
		if !forwardedFromNode(r) {
			meta := tunnelEventMeta(revoked.ID, revoked.JITUser, revoked.Node, revoked.Branch)
			meta["reason"] = reason
			s.auditMeta(r, p, "tunnel.revoke", ext.Resource{Kind: "tunnel", Name: id}, ext.OutcomeOK, http.StatusOK, meta)
		}
		writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "tunnel": revoked})
		return
	}
	if s.Cluster != nil && !forwardedFromNode(r) {
		if handled := s.forwardRevokeTunnel(w, r, p, id); handled {
			return
		}
	}
	writeTunnelError(w, tunnel.ErrSessionNotFound)
}

func (s *Server) forwardRevokeTunnel(w http.ResponseWriter, r *http.Request, p ext.Principal, id string) bool {
	st, err := s.Cluster.Status(r.Context())
	if err != nil {
		return false
	}
	for _, n := range st.Nodes {
		if n.Name == "" || n.Name == s.Node || n.Down {
			continue
		}
		rec, err := s.forwardTo(r, n.Name)
		if err != nil || rec.status == http.StatusNotFound {
			continue
		}
		if rec.status == http.StatusOK {
			var res struct {
				Revoked bool        `json:"revoked"`
				Tunnel  tunnel.Info `json:"tunnel"`
			}
			_ = json.Unmarshal(rec.body.Bytes(), &res)
			reason := "user_revoke"
			if isAdmin(p) && res.Tunnel.OwnerID != p.ID {
				reason = "admin_revoke"
			}
			meta := tunnelEventMeta(id, res.Tunnel.JITUser, res.Tunnel.Node, res.Tunnel.Branch)
			meta["reason"] = reason
			s.auditMeta(r, p, "tunnel.revoke", ext.Resource{Kind: "tunnel", Name: id}, ext.OutcomeOK, http.StatusOK, meta)
		}
		for k, v := range rec.header {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.body.Bytes())
		return true
	}
	return false
}

func (s *Server) revokeTunnels(ctx context.Context, target, reason string) {
	if target == "" {
		return
	}
	if s.OnRevokeTunnels != nil {
		s.OnRevokeTunnels(ctx, target, reason)
	}
	if s.Tunnels == nil {
		return
	}
	if authID, ok := strings.CutPrefix(target, "auth:"); ok {
		s.Tunnels.CloseByAuthID(authID, reason)
		return
	}
	s.Tunnels.CloseOwner(target, reason)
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
	delHeadersFold(out.Header, "Cookie", "Authorization", "Origin", forwardedHeader, principalHeader, authIDHeader, clientIPHeader)
	out.Header.Set(forwardedHeader, s.Node)
	if b, err := json.Marshal(principalOf(r)); err == nil {
		out.Header.Set(principalHeader, string(b))
	}
	if aid := authIDOf(r); aid != "" {
		out.Header.Set(authIDHeader, aid)
	}
	if cip := s.ClientIP(r); cip != "" && cip != "@" {
		out.Header.Set(clientIPHeader, cip)
	}
	h.ServeHTTP(w, out)
}

func tunnelErrorStatus(err error) int {
	switch {
	case errors.Is(err, tunnel.ErrDisabled), errors.Is(err, tunnel.ErrBranchNotRunning):
		return http.StatusConflict
	case errors.Is(err, tunnel.ErrLimitExceeded):
		return http.StatusTooManyRequests
	case errors.Is(err, tunnel.ErrSessionNotFound):
		return http.StatusNotFound
	case errors.Is(err, tunnel.ErrHandshakeExpired), errors.Is(err, tunnel.ErrInvalidTicket), errors.Is(err, tunnel.ErrTicketUsed):
		return http.StatusUnauthorized
	case errors.Is(err, ext.ErrForbidden):
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}

func writeTunnelError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, tunnel.ErrDisabled):
		writeError(w, http.StatusConflict, "feature_not_supported", err.Error())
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
