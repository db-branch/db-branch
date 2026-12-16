package domain

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// QuotaStatus describes how close disk usage is to a configured limit.
type QuotaStatus string

const (
	QuotaStatusOK       QuotaStatus = "ok"
	QuotaStatusWarning  QuotaStatus = "warning"
	QuotaStatusExceeded QuotaStatus = "exceeded"
)

const (
	// DefaultQuotaWarnPercent is the default usage percentage at which warnings trigger.
	DefaultQuotaWarnPercent = 80
	// DefaultStaleBranchAfter is the default idle age before a branch becomes a cleanup candidate.
	DefaultStaleBranchAfter = 7 * 24 * time.Hour
)

// DiskLimits holds configured disk space quotas (in bytes) and warning policy.
// Zero limits mean unlimited.
type DiskLimits struct {
	BranchBytes   uint64
	UserBytes     uint64
	TeamBytes     uint64
	UserOverrides map[string]uint64
	TeamOverrides map[string]uint64
	WarnPercent   int
	HardLimit     bool
}

// EffectiveWarnPercent returns the configured warning threshold in [1, 100],
// defaulting to DefaultQuotaWarnPercent (80).
func (l DiskLimits) EffectiveWarnPercent() int {
	if l.WarnPercent <= 0 || l.WarnPercent > 100 {
		return DefaultQuotaWarnPercent
	}
	return l.WarnPercent
}

// UserLimitBytes returns the effective byte limit for user (override if set, else UserBytes).
func (l DiskLimits) UserLimitBytes(user string) uint64 {
	if user != "" {
		if v, ok := l.UserOverrides[user]; ok {
			return v
		}
	}
	return l.UserBytes
}

// TeamLimitBytes returns the effective byte limit for team (override if set, else TeamBytes).
func (l DiskLimits) TeamLimitBytes(team string) uint64 {
	if team != "" {
		if v, ok := l.TeamOverrides[team]; ok {
			return v
		}
	}
	return l.TeamBytes
}

// Evaluate compares used against limit and returns the quota status and usage percentage.
func (l DiskLimits) Evaluate(used, limit uint64) (QuotaStatus, float64) {
	if limit == 0 {
		return QuotaStatusOK, 0
	}
	pct := (float64(used) / float64(limit)) * 100
	if used >= limit {
		return QuotaStatusExceeded, pct
	}
	if pct >= float64(l.EffectiveWarnPercent()) {
		return QuotaStatusWarning, pct
	}
	return QuotaStatusOK, pct
}

// ParseQuotaOverrides parses "id=gb" entries separated by commas or newlines into bytes.
// Blank lines and "#" comments are ignored.
func ParseQuotaOverrides(raw string) (map[string]uint64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	out := map[string]uint64{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, part := range strings.Split(line, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			k, v, ok := strings.Cut(part, "=")
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			if !ok || k == "" || v == "" {
				return nil, fmt.Errorf("%w: entry %q must be key=gb", ErrInvalidQuota, part)
			}
			gb, err := strconv.ParseUint(v, 10, 64)
			if err != nil || gb == 0 || gb > math.MaxUint64>>30 {
				return nil, fmt.Errorf("%w: quota for %q must be a positive integer (GiB) within uint64 range", ErrInvalidQuota, k)
			}
			out[k] = gb << 30
		}
	}
	return out, nil
}

// BranchDiskUsage is the API/domain representation of one branch's usage.
type BranchDiskUsage struct {
	Name           string       `json:"name"`
	Base           string       `json:"base"`
	Node           string       `json:"node"`
	BranchStatus   BranchStatus `json:"branch_status"`
	Owner          string       `json:"owner,omitempty"`
	OwnerName      string       `json:"owner_name,omitempty"`
	Team           string       `json:"team,omitempty"`
	WrittenBytes   uint64       `json:"written_bytes"`
	SnapshotsBytes uint64       `json:"snapshots_bytes"`
	TotalBytes     uint64       `json:"total_bytes"`
	LimitBytes     uint64       `json:"limit_bytes"`
	UsagePercent   float64      `json:"usage_percent"`
	Status         QuotaStatus  `json:"status"`
	CreatedAt      time.Time    `json:"created_at"`
	LastAccessedAt time.Time    `json:"last_accessed_at"`
}

// UserDiskUsage aggregates branch disk consumption per owner across all nodes.
type UserDiskUsage struct {
	User           string      `json:"user"`
	DisplayName    string      `json:"display_name,omitempty"`
	Team           string      `json:"team,omitempty"`
	BranchCount    int         `json:"branch_count"`
	WrittenBytes   uint64      `json:"written_bytes"`
	SnapshotsBytes uint64      `json:"snapshots_bytes"`
	TotalBytes     uint64      `json:"total_bytes"`
	LimitBytes     uint64      `json:"limit_bytes"`
	UsagePercent   float64     `json:"usage_percent"`
	Status         QuotaStatus `json:"status"`
}

// TeamDiskUsage aggregates branch disk consumption per team across all nodes.
type TeamDiskUsage struct {
	Team           string      `json:"team"`
	BranchCount    int         `json:"branch_count"`
	WrittenBytes   uint64      `json:"written_bytes"`
	SnapshotsBytes uint64      `json:"snapshots_bytes"`
	TotalBytes     uint64      `json:"total_bytes"`
	LimitBytes     uint64      `json:"limit_bytes"`
	UsagePercent   float64     `json:"usage_percent"`
	Status         QuotaStatus `json:"status"`
}

// BaseDiskUsage reports disk space held by a base (and its snapshots/replicas)
// separately from branch quotas.
type BaseDiskUsage struct {
	Name           string    `json:"name"`
	NodeCount      int       `json:"node_count"`
	WrittenBytes   uint64    `json:"written_bytes"`
	SnapshotsBytes uint64    `json:"snapshots_bytes"`
	TotalBytes     uint64    `json:"total_bytes"`
	CreatedAt      time.Time `json:"created_at"`
}

// QuotaWarning identifies a branch, user, or team at or above the warning/limit threshold.
type QuotaWarning struct {
	Scope        string      `json:"scope"` // "branch", "user", "team"
	Subject      string      `json:"subject"`
	Status       QuotaStatus `json:"status"`
	UsedBytes    uint64      `json:"used_bytes"`
	LimitBytes   uint64      `json:"limit_bytes"`
	UsagePercent float64     `json:"usage_percent"`
}

// CleanupCandidate highlights a large branch that has not been accessed recently.
type CleanupCandidate struct {
	Name           string    `json:"name"`
	Base           string    `json:"base"`
	Node           string    `json:"node"`
	Owner          string    `json:"owner,omitempty"`
	OwnerName      string    `json:"owner_name,omitempty"`
	Team           string    `json:"team,omitempty"`
	TotalBytes     uint64    `json:"total_bytes"`
	LastAccessedAt time.Time `json:"last_accessed_at"`
	IdleDays       int       `json:"idle_days"`
}

// UsageReport is the complete cached disk usage and quota report.
type UsageReport struct {
	CollectedAt       time.Time          `json:"collected_at"`
	WarnPercent       int                `json:"warn_percent"`
	HardLimit         bool               `json:"hard_limit"`
	Branches          []BranchDiskUsage  `json:"branches"`
	Users             []UserDiskUsage    `json:"users"`
	Teams             []TeamDiskUsage    `json:"teams"`
	Bases             []BaseDiskUsage    `json:"bases"`
	Warnings          []QuotaWarning     `json:"warnings"`
	CleanupCandidates []CleanupCandidate `json:"cleanup_candidates"`
}

// UsageInput provides cluster/node state to BuildUsageReport.
type UsageInput struct {
	Now            time.Time
	Bases          []Base
	Branches       []Branch
	Nodes          []Node
	LocalNode      string
	LocalUsage     map[string]Usage
	LocalBaseUsage map[string]Usage
	LocalAccess    map[string]time.Time
	TokenTeams     map[string]string
	Limits         DiskLimits
	StaleAfter     time.Duration
}

// BuildUsageReport aggregates branch, user, team, and base disk usage from cached node snapshots.
// Base datasets are kept separate and never counted against user or team quotas.
func BuildUsageReport(in UsageInput) UsageReport {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	staleAfter := in.StaleAfter
	if staleAfter <= 0 {
		staleAfter = DefaultStaleBranchAfter
	}

	branchUsage, baseUsage, accessMap := collectNodeMaps(in)
	rep := UsageReport{
		CollectedAt:       now,
		WarnPercent:       in.Limits.EffectiveWarnPercent(),
		HardLimit:         in.Limits.HardLimit,
		Branches:          []BranchDiskUsage{},
		Users:             []UserDiskUsage{},
		Teams:             []TeamDiskUsage{},
		Bases:             []BaseDiskUsage{},
		Warnings:          []QuotaWarning{},
		CleanupCandidates: []CleanupCandidate{},
	}

	users := map[string]*UserDiskUsage{}
	teams := map[string]*TeamDiskUsage{}

	for _, br := range in.Branches {
		item := buildBranchUsageItem(br, branchUsage[br.Name.String()], accessMap[br.Name.String()], in.TokenTeams, in.Limits)
		rep.Branches = append(rep.Branches, item)
		accumulateUser(users, item)
		accumulateTeam(teams, item)
		if item.Status != QuotaStatusOK {
			rep.Warnings = append(rep.Warnings, QuotaWarning{
				Scope: "branch", Subject: item.Name, Status: item.Status,
				UsedBytes: item.TotalBytes, LimitBytes: item.LimitBytes, UsagePercent: item.UsagePercent,
			})
		}
		if item.TotalBytes > 0 && !item.LastAccessedAt.IsZero() && now.Sub(item.LastAccessedAt) >= staleAfter {
			rep.CleanupCandidates = append(rep.CleanupCandidates, CleanupCandidate{
				Name: item.Name, Base: item.Base, Node: item.Node,
				Owner: item.Owner, OwnerName: item.OwnerName, Team: item.Team,
				TotalBytes: item.TotalBytes, LastAccessedAt: item.LastAccessedAt,
				IdleDays: int(now.Sub(item.LastAccessedAt) / (24 * time.Hour)),
			})
		}
	}

	finalizeUsers(&rep, users, in.Limits)
	finalizeTeams(&rep, teams, in.Limits)
	finalizeBases(&rep, in.Bases, baseUsage)
	SortUsageReport(&rep, "size", "desc")
	return rep
}

func collectNodeMaps(in UsageInput) (map[string]Usage, map[string][]Usage, map[string]time.Time) {
	branchUsage := map[string]Usage{}
	baseUsage := map[string][]Usage{}
	accessMap := map[string]time.Time{}

	for _, n := range in.Nodes {
		isLocal := in.LocalNode != "" && n.Name == in.LocalNode
		if !isLocal || in.LocalUsage == nil {
			mergeUsageMap(branchUsage, n.Usage)
		}
		if !isLocal || in.LocalBaseUsage == nil {
			appendBaseUsage(baseUsage, n.BaseUsage)
		}
		mergeAccessMap(accessMap, n.BranchAccess)
	}
	mergeUsageMap(branchUsage, in.LocalUsage)
	appendBaseUsage(baseUsage, in.LocalBaseUsage)
	mergeAccessMap(accessMap, in.LocalAccess)
	return branchUsage, baseUsage, accessMap
}

func mergeUsageMap(dst, src map[string]Usage) {
	for k, u := range src {
		dst[k] = u
	}
}

func appendBaseUsage(dst map[string][]Usage, src map[string]Usage) {
	for k, u := range src {
		dst[k] = append(dst[k], u)
	}
}

func mergeAccessMap(dst, src map[string]time.Time) {
	for k, ts := range src {
		if cur, ok := dst[k]; !ok || ts.After(cur) {
			dst[k] = ts
		}
	}
}

func resolveBranchTeam(br Branch, tokenTeams map[string]string) string {
	if br.OwnerTeam != "" {
		return br.OwnerTeam
	}
	if t := tokenTeams[br.Owner]; t != "" {
		return t
	}
	return ""
}

func usageBreakdown(u Usage) (written, snapshots, total uint64) {
	if u.Written == 0 && u.Snapshots == 0 {
		return u.Used, 0, u.Used
	}
	return u.Written, u.Snapshots, u.Written + u.Snapshots
}

func buildBranchUsageItem(br Branch, u Usage, access time.Time, tokenTeams map[string]string, lim DiskLimits) BranchDiskUsage {
	written, snaps, total := usageBreakdown(u)
	st, pct := lim.Evaluate(total, lim.BranchBytes)
	lastAccess := access
	if lastAccess.IsZero() {
		if br.ResetAt != nil && !br.ResetAt.IsZero() {
			lastAccess = *br.ResetAt
		} else {
			lastAccess = br.CreatedAt
		}
	}
	return BranchDiskUsage{
		Name:           br.Name.String(),
		Base:           br.Base.String(),
		Node:           br.Node,
		BranchStatus:   br.Status,
		Owner:          br.Owner,
		OwnerName:      br.DisplayOwner(),
		Team:           resolveBranchTeam(br, tokenTeams),
		WrittenBytes:   written,
		SnapshotsBytes: snaps,
		TotalBytes:     total,
		LimitBytes:     lim.BranchBytes,
		UsagePercent:   pct,
		Status:         st,
		CreatedAt:      br.CreatedAt,
		LastAccessedAt: lastAccess,
	}
}

func accumulateUser(users map[string]*UserDiskUsage, item BranchDiskUsage) {
	if item.Owner == "" {
		return
	}
	u, ok := users[item.Owner]
	if !ok {
		u = &UserDiskUsage{User: item.Owner, DisplayName: item.OwnerName, Team: item.Team}
		users[item.Owner] = u
	}
	if u.DisplayName == "" && item.OwnerName != "" {
		u.DisplayName = item.OwnerName
	}
	if u.Team == "" && item.Team != "" {
		u.Team = item.Team
	}
	u.BranchCount++
	u.WrittenBytes += item.WrittenBytes
	u.SnapshotsBytes += item.SnapshotsBytes
	u.TotalBytes += item.TotalBytes
}

func accumulateTeam(teams map[string]*TeamDiskUsage, item BranchDiskUsage) {
	if item.Team == "" {
		return
	}
	tm, ok := teams[item.Team]
	if !ok {
		tm = &TeamDiskUsage{Team: item.Team}
		teams[item.Team] = tm
	}
	tm.BranchCount++
	tm.WrittenBytes += item.WrittenBytes
	tm.SnapshotsBytes += item.SnapshotsBytes
	tm.TotalBytes += item.TotalBytes
}

func finalizeUsers(rep *UsageReport, users map[string]*UserDiskUsage, lim DiskLimits) {
	for _, u := range users {
		u.LimitBytes = lim.UserLimitBytes(u.User)
		u.Status, u.UsagePercent = lim.Evaluate(u.TotalBytes, u.LimitBytes)
		rep.Users = append(rep.Users, *u)
		if u.Status != QuotaStatusOK {
			rep.Warnings = append(rep.Warnings, QuotaWarning{
				Scope: "user", Subject: u.User, Status: u.Status,
				UsedBytes: u.TotalBytes, LimitBytes: u.LimitBytes, UsagePercent: u.UsagePercent,
			})
		}
	}
}

func finalizeTeams(rep *UsageReport, teams map[string]*TeamDiskUsage, lim DiskLimits) {
	for _, tm := range teams {
		tm.LimitBytes = lim.TeamLimitBytes(tm.Team)
		tm.Status, tm.UsagePercent = lim.Evaluate(tm.TotalBytes, tm.LimitBytes)
		rep.Teams = append(rep.Teams, *tm)
		if tm.Status != QuotaStatusOK {
			rep.Warnings = append(rep.Warnings, QuotaWarning{
				Scope: "team", Subject: tm.Team, Status: tm.Status,
				UsedBytes: tm.TotalBytes, LimitBytes: tm.LimitBytes, UsagePercent: tm.UsagePercent,
			})
		}
	}
}

func finalizeBases(rep *UsageReport, bases []Base, baseUsage map[string][]Usage) {
	for _, b := range bases {
		name := b.Name.String()
		item := BaseDiskUsage{Name: name, CreatedAt: b.CreatedAt}
		for _, u := range baseUsage[name] {
			w, sn, tot := usageBreakdown(u)
			item.NodeCount++
			item.WrittenBytes += w
			item.SnapshotsBytes += sn
			item.TotalBytes += tot
		}
		rep.Bases = append(rep.Bases, item)
	}
}

// SortUsageReport sorts every section of rep by sortBy ("size", "accessed", "created", "name")
// and order ("desc" or "asc").
func SortUsageReport(rep *UsageReport, sortBy, order string) {
	asc := strings.EqualFold(order, "asc")
	sort.Slice(rep.Branches, func(i, j int) bool {
		return compareBranchUsage(rep.Branches[i], rep.Branches[j], sortBy, asc)
	})
	sort.Slice(rep.Users, func(i, j int) bool {
		return compareSizeName(rep.Users[i].TotalBytes, rep.Users[j].TotalBytes, rep.Users[i].User, rep.Users[j].User, sortBy == "name", asc)
	})
	sort.Slice(rep.Teams, func(i, j int) bool {
		return compareSizeName(rep.Teams[i].TotalBytes, rep.Teams[j].TotalBytes, rep.Teams[i].Team, rep.Teams[j].Team, sortBy == "name", asc)
	})
	sort.Slice(rep.Bases, func(i, j int) bool {
		return compareBaseUsage(rep.Bases[i], rep.Bases[j], sortBy, asc)
	})
	sort.Slice(rep.CleanupCandidates, func(i, j int) bool {
		if rep.CleanupCandidates[i].TotalBytes != rep.CleanupCandidates[j].TotalBytes {
			return rep.CleanupCandidates[i].TotalBytes > rep.CleanupCandidates[j].TotalBytes
		}
		return rep.CleanupCandidates[i].LastAccessedAt.Before(rep.CleanupCandidates[j].LastAccessedAt)
	})
	sort.Slice(rep.Warnings, func(i, j int) bool {
		if rep.Warnings[i].UsagePercent != rep.Warnings[j].UsagePercent {
			return rep.Warnings[i].UsagePercent > rep.Warnings[j].UsagePercent
		}
		return rep.Warnings[i].Scope+":"+rep.Warnings[i].Subject < rep.Warnings[j].Scope+":"+rep.Warnings[j].Subject
	})
}

func compareBranchUsage(a, b BranchDiskUsage, sortBy string, asc bool) bool {
	switch sortBy {
	case "accessed":
		if !a.LastAccessedAt.Equal(b.LastAccessedAt) {
			return applyOrder(a.LastAccessedAt.After(b.LastAccessedAt), asc)
		}
	case "created":
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return applyOrder(a.CreatedAt.After(b.CreatedAt), asc)
		}
	case "name":
		if a.Name != b.Name {
			if asc {
				return a.Name < b.Name
			}
			return a.Name > b.Name
		}
	}
	return compareSizeName(a.TotalBytes, b.TotalBytes, a.Name, b.Name, false, asc)
}

func compareBaseUsage(a, b BaseDiskUsage, sortBy string, asc bool) bool {
	if sortBy == "created" && !a.CreatedAt.Equal(b.CreatedAt) {
		return applyOrder(a.CreatedAt.After(b.CreatedAt), asc)
	}
	return compareSizeName(a.TotalBytes, b.TotalBytes, a.Name, b.Name, sortBy == "name", asc)
}

func compareSizeName(aSize, bSize uint64, aName, bName string, byName, asc bool) bool {
	if byName {
		if asc {
			return aName < bName
		}
		return aName > bName
	}
	if aSize != bSize {
		return applyOrder(aSize > bSize, asc)
	}
	return aName < bName
}

func applyOrder(descLess, asc bool) bool {
	if asc {
		return !descLess
	}
	return descLess
}
