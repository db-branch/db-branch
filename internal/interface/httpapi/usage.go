package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext"
)

// UsageService is optionally implemented by Branches to provide cached disk
// usage reports and preflight disk quota checks.
type UsageService interface {
	UsageReport(ctx context.Context) (domain.UsageReport, error)
	CheckDiskQuota(ctx context.Context, owner, team, branch string) ([]domain.QuotaWarning, error)
}

func (s *Server) touchBranchAccess(name string) {
	if s.TouchBranchAccess != nil && name != "" {
		s.TouchBranchAccess(name)
	}
}

func (s *Server) getUsage(w http.ResponseWriter, r *http.Request, svc Branches) {
	us, ok := svc.(UsageService)
	if !ok {
		writeError(w, http.StatusNotImplemented, "not_implemented", "usage reporting is not enabled on this node")
		return
	}
	rep, err := us.UsageReport(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	q := r.URL.Query()
	if staleDays, err := strconv.Atoi(q.Get("stale_days")); err == nil && staleDays > 0 {
		rep = filterStaleCandidates(rep, staleDays)
	}
	p := principalOf(r)
	if !isAdmin(p) {
		rep = s.scopeUsageReport(r.Context(), svc, p, rep)
	}
	rep = filterUsageByQuery(rep, q.Get("user"), q.Get("team"))
	sortBy := q.Get("sort")
	if sortBy == "" {
		sortBy = "size"
	}
	order := q.Get("order")
	if order == "" {
		order = "desc"
	}
	domain.SortUsageReport(&rep, sortBy, order)
	setQuotaWarningHeader(w, rep.Warnings)

	by := q.Get("by")
	if by == "" {
		by = "all"
	}
	out := struct {
		domain.UsageReport
		By string `json:"by"`
	}{UsageReport: rep, By: by}
	writeJSON(w, http.StatusOK, out)
}

func filterStaleCandidates(rep domain.UsageReport, staleDays int) domain.UsageReport {
	var out []domain.CleanupCandidate
	for _, b := range rep.Branches {
		if b.TotalBytes == 0 || b.LastAccessedAt.IsZero() {
			continue
		}
		idleDays := int(rep.CollectedAt.Sub(b.LastAccessedAt).Hours() / 24)
		if idleDays >= staleDays {
			out = append(out, domain.CleanupCandidate{
				Name: b.Name, Base: b.Base, Node: b.Node,
				Owner: b.Owner, OwnerName: b.OwnerName, Team: b.Team,
				TotalBytes: b.TotalBytes, LastAccessedAt: b.LastAccessedAt, IdleDays: idleDays,
			})
		}
	}
	if out == nil {
		out = []domain.CleanupCandidate{}
	}
	rep.CleanupCandidates = out
	return rep
}

func (s *Server) scopeUsageReport(ctx context.Context, svc Branches, p ext.Principal, rep domain.UsageReport) domain.UsageReport {
	callerTeam := s.resolvePrincipalTeam(ctx, p, p.ID)
	allowedBranches := map[string]bool{}
	if list, err := svc.ListBranches(ctx); err == nil {
		for _, b := range list {
			if s.canManageBranch(ctx, p, b) {
				allowedBranches[b.Name.String()] = true
			}
		}
	}
	rep.Branches = filterSlice(rep.Branches, func(item domain.BranchDiskUsage) bool {
		return item.Owner == p.ID || allowedBranches[item.Name]
	})
	rep.Users = filterSlice(rep.Users, func(item domain.UserDiskUsage) bool {
		return item.User == p.ID
	})
	rep.Teams = filterSlice(rep.Teams, func(item domain.TeamDiskUsage) bool {
		return callerTeam != "" && item.Team == callerTeam
	})
	rep.Bases = []domain.BaseDiskUsage{}
	rep.CleanupCandidates = filterSlice(rep.CleanupCandidates, func(item domain.CleanupCandidate) bool {
		return item.Owner == p.ID || allowedBranches[item.Name]
	})
	rep.Warnings = filterSlice(rep.Warnings, func(w domain.QuotaWarning) bool {
		switch w.Scope {
		case "branch":
			return allowedBranches[w.Subject]
		case "user":
			return w.Subject == p.ID
		case "team":
			return callerTeam != "" && w.Subject == callerTeam
		default:
			return false
		}
	})
	return rep
}

func filterUsageByQuery(rep domain.UsageReport, userFilter, teamFilter string) domain.UsageReport {
	if userFilter != "" {
		rep.Branches = filterSlice(rep.Branches, func(b domain.BranchDiskUsage) bool { return b.Owner == userFilter || b.OwnerName == userFilter })
		rep.Users = filterSlice(rep.Users, func(u domain.UserDiskUsage) bool { return u.User == userFilter || u.DisplayName == userFilter })
	}
	if teamFilter != "" {
		rep.Branches = filterSlice(rep.Branches, func(b domain.BranchDiskUsage) bool { return b.Team == teamFilter })
		rep.Users = filterSlice(rep.Users, func(u domain.UserDiskUsage) bool { return u.Team == teamFilter })
		rep.Teams = filterSlice(rep.Teams, func(tm domain.TeamDiskUsage) bool { return tm.Team == teamFilter })
	}
	return rep
}

func filterSlice[T any](in []T, keep func(T) bool) []T {
	out := make([]T, 0, len(in))
	for _, x := range in {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

func (s *Server) effectiveRequestTeam(r *http.Request, owner, requestedTeam string) string {
	p := principalOf(r)
	if isAdmin(p) && requestedTeam != "" {
		return requestedTeam
	}
	return s.resolvePrincipalTeam(r.Context(), p, owner)
}

func (s *Server) resolvePrincipalTeam(ctx context.Context, p ext.Principal, owner string) string {
	if owner == "" || owner == p.ID {
		if t := ext.TokenTeam(p); t != "" {
			return t
		}
	}
	target := owner
	if target == "" {
		target = p.ID
	}
	if strings.HasPrefix(target, "token:") {
		if teams, err := s.serviceTokenTeams(ctx); err == nil {
			if t := teams[target]; t != "" {
				return t
			}
		}
	}
	return ""
}

func (s *Server) auditQuotaExceeded(r *http.Request, owner, team, branch string, err error) {
	if !errors.Is(err, domain.ErrDiskQuotaExceeded) {
		return
	}
	res := ext.Resource{Kind: "branch", Name: branch}
	if res.Name == "" {
		res.Name = owner
	}
	s.auditMeta(r, principalOf(r), "quota.exceeded", res, ext.OutcomeFailed, http.StatusConflict, map[string]string{
		"owner": owner,
		"team":  team,
		"error": err.Error(),
	})
}

func (s *Server) checkAndWarnQuota(ctx context.Context, w http.ResponseWriter, r *http.Request, svc Branches, owner, team, branch string) ([]domain.QuotaWarning, bool) {
	us, ok := svc.(UsageService)
	if !ok {
		return nil, true
	}
	warnings, err := us.CheckDiskQuota(ctx, owner, team, branch)
	if err != nil {
		s.auditQuotaExceeded(r, owner, team, branch, err)
		fail(w, err)
		return nil, false
	}
	if len(warnings) > 0 {
		setQuotaWarningHeader(w, warnings)
		s.recordQuotaWarningsAudit(r, principalOf(r), branch, warnings)
	}
	return warnings, true
}

func setQuotaWarningHeader(w http.ResponseWriter, warnings []domain.QuotaWarning) {
	if len(warnings) == 0 {
		return
	}
	parts := make([]string, 0, len(warnings))
	for _, warn := range warnings {
		parts = append(parts, fmt.Sprintf("%s=%s (%.1f%%)", warn.Scope, warn.Subject, warn.UsagePercent))
	}
	w.Header().Set("X-Db-Branch-Quota-Warning", strings.Join(parts, "; "))
}

func combineCheckpointWarnings(spaceWarn string, quotaWarnings []domain.QuotaWarning) string {
	if len(quotaWarnings) == 0 {
		return spaceWarn
	}
	parts := make([]string, 0, len(quotaWarnings)+1)
	if spaceWarn != "" {
		parts = append(parts, spaceWarn)
	}
	for _, warn := range quotaWarnings {
		parts = append(parts, fmt.Sprintf("disk quota warning: %s %s at %.1f%%", warn.Scope, warn.Subject, warn.UsagePercent))
	}
	return strings.Join(parts, "; ")
}

func (s *Server) recordQuotaWarningsAudit(r *http.Request, p ext.Principal, branch string, warnings []domain.QuotaWarning) {
	for _, warn := range warnings {
		res := ext.Resource{Kind: warn.Scope, Name: warn.Subject}
		if warn.Scope == "branch" && branch != "" {
			res.Name = branch
		}
		s.auditMeta(r, p, "quota.warning", res, ext.OutcomeOK, http.StatusOK, map[string]string{
			"scope":   warn.Scope,
			"subject": warn.Subject,
			"status":  string(warn.Status),
			"percent": fmt.Sprintf("%.1f", warn.UsagePercent),
		})
	}
}
