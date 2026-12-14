package app

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/pkg/ext"
)

type mysqlJITProvisioner interface {
	CreateUserForHost(ctx context.Context, s domain.Server, user, password, host string) error
	KillUser(ctx context.Context, s domain.Server, user string) error
	DropUserForHost(ctx context.Context, s domain.Server, user, host string) error
}

type postgresJITProvisioner interface {
	CreateTunnelUser(ctx context.Context, s domain.Server, user, password string, expiresAt time.Time) error
	TerminateUser(ctx context.Context, s domain.Server, user string) error
	DropUser(ctx context.Context, s domain.Server, user string) error
}

// dbTunnelProvisioner wires tunnel.CredentialProvisioner to per-engine DB servers.
type dbTunnelProvisioner struct {
	getSvc func() (*dbbranch.Service, error)
}

func (p dbTunnelProvisioner) resolve(ctx context.Context, br domain.Branch) (domain.DBServer, domain.Server, error) {
	if p.getSvc == nil {
		return nil, domain.Server{}, ErrNotInitialized
	}
	svc, err := p.getSvc()
	if err != nil {
		return nil, domain.Server{}, err
	}
	return svc.BranchServer(ctx, br)
}

func (p dbTunnelProvisioner) CreateJITUser(ctx context.Context, br domain.Branch, host, user, password string, expiresAt time.Time) error {
	srv, spec, err := p.resolve(ctx, br)
	if err != nil {
		return err
	}
	switch impl := srv.(type) {
	case mysqlJITProvisioner:
		return impl.CreateUserForHost(ctx, spec, user, password, host)
	case postgresJITProvisioner:
		return impl.CreateTunnelUser(ctx, spec, user, password, expiresAt)
	default:
		return srv.CreateUser(ctx, spec, user, password)
	}
}

func (p dbTunnelProvisioner) KillUser(ctx context.Context, br domain.Branch, user string) error {
	srv, spec, err := p.resolve(ctx, br)
	if err != nil {
		return err
	}
	switch impl := srv.(type) {
	case mysqlJITProvisioner:
		return impl.KillUser(ctx, spec, user)
	case postgresJITProvisioner:
		return impl.TerminateUser(ctx, spec, user)
	default:
		return nil
	}
}

func (p dbTunnelProvisioner) DropJITUser(ctx context.Context, br domain.Branch, host, user string) error {
	srv, spec, err := p.resolve(ctx, br)
	if err != nil {
		return err
	}
	switch impl := srv.(type) {
	case mysqlJITProvisioner:
		return impl.DropUserForHost(ctx, spec, user, host)
	case postgresJITProvisioner:
		return impl.DropUser(ctx, spec, user)
	default:
		if cleaner, ok := srv.(domain.CloneUserCleaner); ok {
			return cleaner.DropUser(ctx, spec, user)
		}
		return nil
	}
}

func (p dbTunnelProvisioner) SweepJITUsers(ctx context.Context, br domain.Branch, prefix string, activeUsers map[string]bool) error {
	srv, spec, err := p.resolve(ctx, br)
	if err != nil {
		return err
	}
	if cleaner, ok := srv.(domain.TunnelUserCleaner); ok {
		return cleaner.DropUsersByPrefix(ctx, spec, prefix, activeUsers)
	}
	return nil
}

func sweepBranchTunnels(ctx context.Context, a *App, tm *tunnel.Manager, node string, log *slog.Logger) {
	if tm == nil || a == nil {
		return
	}
	tm.Reap()
	svc, err := a.Branches()
	if err != nil {
		return
	}
	branches, err := svc.ListBranches(ctx)
	if err != nil {
		return
	}
	for _, b := range branches {
		if b.Status != domain.BranchReady || (b.Node != "" && node != "" && b.Node != node) {
			continue
		}
		if err := tm.SweepBranch(ctx, b); err != nil && log != nil {
			log.Warn("sweeping leftover tunnel JIT users", "branch", b.Name, "err", err)
		}
	}
}

func emitTunnelAudit(ctx context.Context, srv *httpapi.Server, log *slog.Logger, ev tunnel.AuditEvent) {
	meta := map[string]string{
		"tunnel_id":   ev.TunnelID,
		"node":        ev.Node,
		"duration_ms": strconv.FormatInt(ev.DurationMS, 10),
		"bytes_tx":    strconv.FormatInt(ev.BytesTX, 10),
		"bytes_rx":    strconv.FormatInt(ev.BytesRX, 10),
		"reason":      ev.Reason,
	}
	if ev.JITUser != "" {
		meta["jit_user"] = ev.JITUser
	}
	if ev.Branch != "" {
		meta["branch"] = ev.Branch
	}
	if log != nil {
		log.Info("audit", "action", ev.Action, "principal", ev.Principal.ID, "resource", "branch/"+ev.Branch,
			"outcome", ext.OutcomeOK, "status", 0, "remote", ev.Remote,
			"tunnel_id", ev.TunnelID, "jit_user", ev.JITUser, "duration_ms", ev.DurationMS,
			"bytes_tx", ev.BytesTX, "bytes_rx", ev.BytesRX, "reason", ev.Reason)
	}
	if srv != nil && srv.Ext.AuditSink != nil {
		e := ext.Event{
			Time:      time.Now().UTC(),
			Node:      srv.Node,
			Principal: ev.Principal,
			Action:    ev.Action,
			Resource:  ext.Resource{Kind: "branch", Name: ev.Branch},
			Outcome:   ext.OutcomeOK,
			Remote:    ev.Remote,
			Meta:      meta,
		}
		if err := srv.Ext.AuditSink.Record(ctx, e); err != nil && log != nil {
			log.Error("audit sink failed", "action", ev.Action, "err", err)
		}
	}
}

func tunnelReapLoop(ctx context.Context, tm *tunnel.Manager) {
	if tm == nil {
		return
	}
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tm.Reap()
		}
	}
}
