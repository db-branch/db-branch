package dbbranch

import (
	"context"
	"fmt"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

// Limits are the resource limits an operator sets (settings). The zero value
// limits nothing.
type Limits struct {
	// RefQuotaBytes caps what one branch's dataset may reference (ZFS
	// refquota), so a runaway branch cannot fill the pool. 0: no cap.
	RefQuotaBytes uint64
	// MaxBranchesPerUser is the most branches one owner may have. 0: no limit.
	MaxBranchesPerUser int
	// MaxTTL is the longest life a branch may be given; a branch created
	// without a TTL gets it. 0: no limit.
	MaxTTL time.Duration
	// Disk configures branch, user, and team disk quotas (soft by default).
	Disk domain.DiskLimits
}

// Pool space kept free: new data is refused below the larger of MinFreeBytes
// and MinFreePercent of the pool, because a full ZFS pool fails every branch.
const (
	MinFreeBytes   = 1 << 30
	MinFreePercent = 10
)

func (s *Service) resourceLimits() Limits {
	if s.ResourceLimits == nil {
		return Limits{}
	}
	return s.ResourceLimits()
}

// checkPoolRoom refuses work that adds data while the pool is nearly full. A
// pool whose size is not known (PoolSpace nil or reporting 0) is not guarded.
func (s *Service) checkPoolRoom(ctx context.Context) error {
	if s.PoolSpace == nil {
		return nil
	}
	size, free, err := s.PoolSpace(ctx)
	if err != nil {
		return err
	}
	if size == 0 {
		return nil
	}
	if min := max(uint64(MinFreeBytes), size/100*MinFreePercent); free < min {
		return fmt.Errorf("%w: pool %s has %d MiB free of %d MiB; at least %d MiB (%d%%, and 1 GiB) must stay free, delete branches or add disk space",
			domain.ErrNoSpace, s.Pool, free>>20, size>>20, min>>20, MinFreePercent)
	}
	return nil
}

// checkTTL applies MaxTTL to a requested TTL and returns the TTL to use.
func (l Limits) checkTTL(ttl time.Duration) (time.Duration, error) {
	if l.MaxTTL <= 0 {
		return ttl, nil
	}
	if ttl == 0 {
		return l.MaxTTL, nil
	}
	if ttl > l.MaxTTL {
		return 0, fmt.Errorf("%w: %s is longer than the maximum %s (setting branch.max_ttl)", domain.ErrInvalidTTL, ttl, l.MaxTTL)
	}
	return ttl, nil
}

// checkBranchCount refuses another branch for an owner at the limit. Caller
// holds s.mu.
func (s *Service) checkBranchCount(ctx context.Context, owner string, l Limits) error {
	if owner == "" || l.MaxBranchesPerUser <= 0 {
		return nil
	}
	branches, err := s.Store.ListBranches(ctx)
	if err != nil {
		return err
	}
	n := 0
	for _, b := range branches {
		if b.Owner == owner {
			n++
		}
	}
	if n >= l.MaxBranchesPerUser {
		return fmt.Errorf("%w: %s already has %d branches (limit %d, setting branch.max_per_user)", domain.ErrQuotaExceeded, owner, n, l.MaxBranchesPerUser)
	}
	return nil
}

// applyQuota sets the refquota on a branch's dataset (a clone does not
// inherit it). Without a limit or without ZFS properties it does nothing.
func (s *Service) applyQuota(ctx context.Context, dataset string) error {
	l := s.resourceLimits()
	q := l.RefQuotaBytes
	if l.Disk.HardLimit && l.Disk.BranchBytes > 0 && (q == 0 || l.Disk.BranchBytes < q) {
		q = l.Disk.BranchBytes
	}
	if q == 0 || s.Lineage == nil {
		return nil
	}
	return s.Lineage.SetProps(ctx, dataset, map[string]string{"refquota": fmt.Sprint(q)})
}

// UsageReport builds the current disk usage and quota report from cached node data.
func (s *Service) UsageReport(ctx context.Context) (domain.UsageReport, error) {
	bases, err := s.Store.ListBases(ctx)
	if err != nil {
		return domain.UsageReport{}, err
	}
	branches, err := s.Store.ListBranches(ctx)
	if err != nil {
		return domain.UsageReport{}, err
	}
	var nodes []domain.Node
	if s.Nodes != nil {
		if nodes, err = s.Nodes.ListNodes(ctx); err != nil {
			return domain.UsageReport{}, err
		}
	}
	var localBr, localBase map[string]domain.Usage
	var localAcc map[string]time.Time
	now := s.Clock()
	if s.CachedUsage != nil {
		var ts time.Time
		localBr, localBase, localAcc, ts = s.CachedUsage()
		if !ts.IsZero() {
			now = ts
		}
	}
	var tokenTeams map[string]string
	if s.TokenTeams != nil {
		tokenTeams = s.TokenTeams(ctx)
	}
	return domain.BuildUsageReport(domain.UsageInput{
		Now:            now,
		Bases:          bases,
		Branches:       branches,
		Nodes:          nodes,
		LocalNode:      s.Node,
		LocalUsage:     localBr,
		LocalBaseUsage: localBase,
		LocalAccess:    localAcc,
		TokenTeams:     tokenTeams,
		Limits:         s.resourceLimits().Disk,
	}), nil
}

// CheckDiskQuota verifies whether branch, owner, or team has reached its disk quota
// (returning domain.ErrDiskQuotaExceeded) and collects any >= warn_percent warnings.
func (s *Service) CheckDiskQuota(ctx context.Context, owner, team, branch string) ([]domain.QuotaWarning, error) {
	lim := s.resourceLimits().Disk
	if !hasDiskQuotas(lim) {
		return nil, nil
	}
	rep, err := s.UsageReport(ctx)
	if err != nil {
		return nil, err
	}
	var warnings []domain.QuotaWarning
	if branch != "" {
		w, err := checkBranchQuota(rep, lim, branch)
		if err != nil {
			return nil, err
		}
		if w != nil {
			warnings = append(warnings, *w)
		}
	}
	if owner != "" {
		w, err := checkUserQuota(rep, lim, owner)
		if err != nil {
			return nil, err
		}
		if w != nil {
			warnings = append(warnings, *w)
		}
	}
	if team != "" {
		w, err := checkTeamQuota(rep, lim, team)
		if err != nil {
			return nil, err
		}
		if w != nil {
			warnings = append(warnings, *w)
		}
	}
	return warnings, nil
}

func (s *Service) effectiveTeam(ctx context.Context, owner, team string) string {
	if team != "" {
		return team
	}
	if owner != "" && s.TokenTeams != nil {
		return s.TokenTeams(ctx)[owner]
	}
	return ""
}

func hasDiskQuotas(l domain.DiskLimits) bool {
	return l.BranchBytes > 0 || l.UserBytes > 0 || l.TeamBytes > 0 || len(l.UserOverrides) > 0 || len(l.TeamOverrides) > 0
}

func checkBranchQuota(rep domain.UsageReport, lim domain.DiskLimits, branch string) (*domain.QuotaWarning, error) {
	if lim.BranchBytes == 0 {
		return nil, nil
	}
	for _, b := range rep.Branches {
		if b.Name != branch {
			continue
		}
		return evalQuotaEntry("branch", branch, b.TotalBytes, lim.BranchBytes, lim, "quota.branch_gb")
	}
	return nil, nil
}

func checkUserQuota(rep domain.UsageReport, lim domain.DiskLimits, owner string) (*domain.QuotaWarning, error) {
	limit := lim.UserLimitBytes(owner)
	if limit == 0 {
		return nil, nil
	}
	for _, u := range rep.Users {
		if u.User != owner {
			continue
		}
		return evalQuotaEntry("user", owner, u.TotalBytes, limit, lim, "quota.user_gb")
	}
	return nil, nil
}

func checkTeamQuota(rep domain.UsageReport, lim domain.DiskLimits, team string) (*domain.QuotaWarning, error) {
	limit := lim.TeamLimitBytes(team)
	if limit == 0 {
		return nil, nil
	}
	for _, tm := range rep.Teams {
		if tm.Team != team {
			continue
		}
		return evalQuotaEntry("team", team, tm.TotalBytes, limit, lim, "quota.team_gb")
	}
	return nil, nil
}

func evalQuotaEntry(scope, subject string, used, limit uint64, lim domain.DiskLimits, settingKey string) (*domain.QuotaWarning, error) {
	st, pct := lim.Evaluate(used, limit)
	if st == domain.QuotaStatusExceeded {
		return nil, fmt.Errorf("%w: %s %s uses %s of %s limit (setting %s)",
			domain.ErrDiskQuotaExceeded, scope, subject, formatMiBOrGiB(used), formatMiBOrGiB(limit), settingKey)
	}
	if st == domain.QuotaStatusWarning {
		return &domain.QuotaWarning{
			Scope: scope, Subject: subject, Status: st,
			UsedBytes: used, LimitBytes: limit, UsagePercent: pct,
		}, nil
	}
	return nil, nil
}

func formatMiBOrGiB(b uint64) string {
	if b >= 1<<30 && b%(1<<30) == 0 {
		return fmt.Sprintf("%d GiB", b>>30)
	}
	return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
}
