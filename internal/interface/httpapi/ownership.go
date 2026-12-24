package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"github.com/db-branch/db-branch/pkg/ext"
)

// Anonymous acts for requests without credentials, which may only make
// branches from public snapshots and use open branches.
var errInvalidAccess = fmt.Errorf("%w: invalid access", domain.ErrInvalidName)

var Anonymous = ext.Principal{ID: "anonymous", Name: "anonymous", Roles: []string{"anonymous"}}

// The paths that answer an anonymous caller (everything else needs a login).
var anonymousPaths = []struct {
	method string
	path   *regexp.Regexp
}{
	{http.MethodPost, regexp.MustCompile(`^/v1/branches$`)},
	{http.MethodGet, regexp.MustCompile(`^/v1/branches/[^/]+(/dsn)?$`)},
	{http.MethodGet, regexp.MustCompile(`^/v1/operations/[^/]+$`)},
	{http.MethodGet, regexp.MustCompile(`^/v1/public/bases$`)},
}

// publicExt reports whether r is for a module's public path.
func (s *Server) publicExt(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/ext/")
	if !ok {
		return false
	}
	module, path, _ := strings.Cut(rest, "/")
	return s.isPublic(module, "/"+path)
}

func anonymousAllowed(r *http.Request) bool {
	for _, p := range anonymousPaths {
		if r.Method == p.method && p.path.MatchString(r.URL.Path) {
			return true
		}
	}
	return false
}

// isAdmin: the admin password, the node's socket, a full-scope token, or a
// module's admin role.
func isAdmin(p ext.Principal) bool {
	return slices.Contains(p.Roles, "admin") || slices.Contains(p.Roles, "scope:"+domain.ScopeFull)
}

// ownerID is the immutable identifier of a principal as a branch owner.
func ownerID(p ext.Principal) string {
	return p.ID
}

// ownerDisplayName is how a principal is shown for display and branch name prefixes.
func ownerDisplayName(p ext.Principal) string {
	if p.Name != "" {
		return p.Name
	}
	return p.ID
}

// ownership lets people other than admins change and use only their own
// branches (and connect to open ones), and anonymous callers only make
// branches and use open ones.
type ownership struct{ s *Server }

func (o ownership) branch(ctx context.Context, name string) (domain.Branch, bool) {
	n, err := domain.ParseName(name)
	if err != nil || o.s.Branches == nil {
		return domain.Branch{}, false
	}
	svc, err := o.s.Branches()
	if err != nil {
		return domain.Branch{}, false
	}
	b, err := svc.GetBranch(ctx, n)
	return b, err == nil
}

// allowsTokenBase reports whether p (if a base-restricted service token) may
// access base. Unrestricted tokens, users, and admins always pass.
func allowsTokenBase(p ext.Principal, base string) bool {
	if isAdmin(p) {
		return true
	}
	bases := ext.TokenBases(p)
	return len(bases) == 0 || slices.Contains(bases, base)
}

func (s *Server) serviceTokenTeams(ctx context.Context) (map[string]string, error) {
	if s.Tokens == nil {
		return nil, nil
	}
	list, err := s.Tokens.ListService(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, t := range list {
		if t.Team != "" {
			out["token:"+t.ID] = t.Team
		}
	}
	return out, nil
}

func (s *Server) sharesBranchesWithOwner(ctx context.Context, p ext.Principal, owner string) bool {
	if s.Ext.BranchPolicy == nil || owner == "" || strings.HasPrefix(owner, ext.TeamRolePrefix) {
		return false
	}
	if s.Ext.BranchPolicy.SharesBranches(ctx, p, owner) {
		return true
	}
	if _, ok := strings.CutPrefix(owner, "token:"); ok {
		teams, err := s.serviceTokenTeams(ctx)
		if err != nil {
			return false
		}
		if team := teams[owner]; team != "" {
			tp := ext.Principal{ID: owner, Roles: []string{"scope:" + domain.ScopeBranches, ext.TeamRolePrefix + team}}
			if s.Ext.BranchPolicy.SharesBranches(ctx, tp, p.ID) {
				return true
			}
			// Two service tokens linked to the same team share branches through the
			// synthetic team: owner key so policy modules can verify the team exists.
			if strings.HasPrefix(p.ID, "token:") && ext.TokenTeam(p) == team {
				return s.Ext.BranchPolicy.SharesBranches(ctx, p, ext.TeamRolePrefix+team)
			}
		}
	}
	return false
}

// canManageBranch reports whether p owns b or shares branches with b's owner
// (or is an admin). Legacy branches without an owner are admin-only.
func (s *Server) canManageBranch(ctx context.Context, p ext.Principal, b domain.Branch) bool {
	if isAdmin(p) {
		return true
	}
	if p.ID == Anonymous.ID || b.Owner == "" {
		return false
	}
	if !allowsTokenBase(p, b.Base.String()) {
		return false
	}
	if ownsBranch(p, b) {
		return true
	}
	return s.sharesBranchesWithOwner(ctx, p, b.Owner)
}

// ownsBranch reports whether p is the owner of b. Owners are immutable IDs;
// unmigrated legacy branches whose owner could not be resolved to an ID are
// never matched by display name (only admins can manage them).
func ownsBranch(p ext.Principal, b domain.Branch) bool {
	return b.Owner != "" && b.Owner == ownerID(p)
}

func (s *Server) allowsOperationBase(ctx context.Context, p ext.Principal, op operation.Operation) bool {
	if len(ext.TokenBases(p)) == 0 {
		return true
	}
	switch op.Target.Resource {
	case "base":
		return op.Target.Name != "" && allowsTokenBase(p, op.Target.Name)
	case "branch":
		if b, ok := (ownership{s}).branch(ctx, op.Target.Name); ok {
			return allowsTokenBase(p, b.Base.String())
		}
		// Once a branch is deleted, its base is no longer resolvable; keep the
		// token's own operations visible and fail closed for teammate branches.
		return op.Owner == p.ID
	default:
		return true
	}
}

// canSeeOperation reports whether p may read op: admins, the principal that
// started it and whoever shares that principal's branches. Operations nobody
// owns (started by the system) are admin-only. Anonymous callers see only
// operations anonymous callers started.
func (s *Server) canSeeOperation(ctx context.Context, p ext.Principal, op operation.Operation) bool {
	if isAdmin(p) {
		return true
	}
	if !s.allowsOperationBase(ctx, p, op) {
		return false
	}
	switch {
	case op.Owner == "":
		return false
	case op.Owner == p.ID:
		return true
	case p.ID == Anonymous.ID || op.Owner == Anonymous.ID:
		return false
	}
	return s.sharesBranchesWithOwner(ctx, p, op.Owner)
}

// canReceive reports whether p may receive an event meant for aud. Admins
// receive everything; an event with no audience is for them alone.
func (s *Server) canReceive(ctx context.Context, p ext.Principal, aud operation.Audience) bool {
	if isAdmin(p) {
		return true
	}
	if p.ID == Anonymous.ID {
		return false
	}
	if aud.Base != "" && !allowsTokenBase(p, aud.Base) {
		return false
	}
	switch {
	case aud.Open:
		return true
	case aud.Owner != "" && (aud.Owner == p.ID || (aud.Owner != Anonymous.ID && s.sharesBranchesWithOwner(ctx, p, aud.Owner))):
		return true
	case aud.Action != "":
		kind, _, _ := strings.Cut(aud.Action, ".")
		return s.authorizer().Authorize(ctx, p, aud.Action, ext.Resource{Kind: kind}) == nil
	}
	return false
}

// canReadBranch reports whether p may read, connect to, or query b: managers
// of b plus anyone for open branches (subject to token base restrictions).
func (s *Server) canReadBranch(ctx context.Context, p ext.Principal, b domain.Branch) bool {
	return allowsTokenBase(p, b.Base.String()) && (b.Open() || s.canManageBranch(ctx, p, b))
}

func (o ownership) Authorize(ctx context.Context, p ext.Principal, action string, r ext.Resource) error {
	if p.ID == Anonymous.ID {
		switch action {
		case "branch.create", "operation.read", "base.public":
			return nil
		case "branch.read", "branch.connect":
			if b, ok := o.branch(ctx, r.Name); ok && r.Name != "" && b.Open() {
				return nil
			}
		}
		return fmt.Errorf("%w: log in for %s (without a login: branches from public snapshots, and open branches)", ext.ErrForbidden, action)
	}
	if isAdmin(p) {
		return nil
	}
	if r.Kind == "base" && r.Name != "" && !allowsTokenBase(p, r.Name) {
		return fmt.Errorf("%w: token is not allowed to access base %s", ext.ErrForbidden, r.Name)
	}
	if r.Kind != "branch" || r.Name == "" || action == "branch.create" {
		return nil
	}
	b, ok := o.branch(ctx, r.Name)
	if !ok {
		return nil // unknown branches answer 404 in the handler
	}
	if !allowsTokenBase(p, b.Base.String()) {
		return fmt.Errorf("%w: token is not allowed to access branches from base %s", ext.ErrForbidden, b.Base)
	}
	switch action {
	case "branch.read", "branch.connect", "branch.query":
		if o.s.canReadBranch(ctx, p, b) {
			return nil
		}
	default:
		if o.s.canManageBranch(ctx, p, b) {
			return nil
		}
	}
	if b.Owner == "" {
		return fmt.Errorf("%w: branch %s has no owner (only an admin may manage it)", ext.ErrForbidden, b.Name)
	}
	return fmt.Errorf("%w: branch %s belongs to another user", ext.ErrForbidden, b.Name)
}

// resolveNamedOwner sets owner/ownerName for an authenticated caller and
// rejects invalid access or non-admins attempting to name another owner.
func resolveNamedOwner(p ext.Principal, owner, ownerName *string, access string) error {
	if !domain.ValidAccess(access) {
		return fmt.Errorf("%w: access must be %q or %q", errInvalidAccess, domain.AccessPrivate, domain.AccessOpen)
	}
	if p.ID == Anonymous.ID {
		return fmt.Errorf("%w: log in first", ext.ErrForbidden)
	}
	id, display := ownerID(p), ownerDisplayName(p)
	switch {
	case *owner == "":
		*owner = id
		*ownerName = display
	case *owner == id:
		if !isAdmin(p) || *ownerName == "" {
			*ownerName = display
		}
	case !isAdmin(p):
		return fmt.Errorf("%w: only an admin may make a branch for %s", ext.ErrForbidden, *owner)
	default:
		if *ownerName == "" {
			*ownerName = *owner
		}
	}
	return nil
}

// branchOwner decides the owner and access of a new branch for p: people
// may name another owner only as an admin; anonymous callers get an open
// branch from a public snapshot, within the anonymous limits.
func (s *Server) branchOwner(ctx context.Context, svc Branches, p ext.Principal, in *createBranchJSON, ttl *time.Duration) (unreserve func(), err error) {
	unreserve = func() {}
	if p.ID != Anonymous.ID {
		return unreserve, resolveNamedOwner(p, &in.Owner, &in.OwnerName, in.Access)
	}
	if !domain.ValidAccess(in.Access) {
		return unreserve, fmt.Errorf("%w: access must be %q or %q", errInvalidAccess, domain.AccessPrivate, domain.AccessOpen)
	}
	if strings.TrimSpace(in.InitSQL) != "" {
		return unreserve, fmt.Errorf("%w: log in to run SQL after the copy (init_sql); branches made without a login take none", ext.ErrForbidden)
	}
	base, err := domain.ParseName(in.Base)
	if err != nil {
		return unreserve, err
	}
	b, err := s.publicSnapshot(ctx, svc, base, in.Snapshot)
	if err != nil {
		return unreserve, err
	}
	if b.Anonymous.Disabled() {
		return unreserve, fmt.Errorf("%w: log in to branch from base %s (it allows no branches without a login)", ext.ErrForbidden, base)
	}
	maxTTL, maxCount := s.anonymousLimits()
	// Checking and reserving are one step: branches still being made are not
	// in the list yet, and requests in flight would all pass the check.
	s.anonMu.Lock()
	defer s.anonMu.Unlock()
	list, err := svc.ListBranches(ctx)
	if err != nil {
		return unreserve, err
	}
	total, perBase := anonymousCounts(list)
	listed := map[string]bool{}
	for _, x := range list {
		listed[x.Name.String()] = true
	}
	for n, res := range s.anonPending {
		if listed[n] {
			continue
		}
		total++
		perBase[res.base]++
	}
	if total >= maxCount {
		return unreserve, fmt.Errorf("%w: %d branches without a login exist already (the most allowed); try later or log in", domain.ErrConflict, total)
	}
	if most := b.Anonymous.MaxBranches; most != nil && perBase[base.String()] >= *most {
		return unreserve, fmt.Errorf("%w: %d branches without a login exist from base %s already (the most it allows); try later or log in", domain.ErrConflict, perBase[base.String()], base)
	}
	if s.anonPending == nil {
		s.anonPending = map[string]*anonReservation{}
	}
	if n, err := domain.ParseName(in.Name); err == nil { // a bad name fails later, as before
		res := &anonReservation{base: base.String()}
		s.anonPending[n.String()] = res
		unreserve = func() {
			s.anonMu.Lock()
			defer s.anonMu.Unlock()
			if s.anonPending[n.String()] == res { // not a later request's of the same name
				delete(s.anonPending, n.String())
			}
		}
	}
	in.Owner, in.OwnerName, in.Access = Anonymous.ID, Anonymous.Name, domain.AccessOpen
	if eff := b.Anonymous.EffectiveTTL(maxTTL); eff > 0 && (*ttl == 0 || *ttl > eff) {
		*ttl = eff
	}
	return unreserve, nil
}

// anonReservation is a branch an anonymous caller asked for that the list
// does not show yet.
type anonReservation struct{ base string }

// anonForwardHold is how long the node that forwarded a creation keeps
// counting it: the node that makes it holds its own reservation only.
var anonForwardHold = 2 * time.Minute

// anonymousCounts counts the branches made without a login: all of them, and
// by the base they were made from.
func anonymousCounts(list []domain.Branch) (int, map[string]int) {
	total, perBase := 0, map[string]int{}
	for _, x := range list {
		if x.Owner == Anonymous.ID {
			total++
			perBase[x.Base.String()]++
		}
	}
	return total, perBase
}

// userBranchName puts the owner's prefix in front of the name a signed-in
// non-admin typed on the user page (see domain.PrefixedName), so people can
// each have a branch called "test" without taking the name from one
// another. The user page works through a login session; API tokens (the
// CLI, MCP, CI), admins and anonymous callers name branches exactly, so
// scripts keep using the names they chose.
func (s *Server) userBranchName(p ext.Principal, r *http.Request, in *createBranchJSON) error {
	return s.prefixUserBranchName(p, r, &in.Name)
}

func (s *Server) prefixUserBranchName(p ext.Principal, r *http.Request, name *string) error {
	if _, session := s.current(r); !session || p.ID == Anonymous.ID || isAdmin(p) {
		return nil
	}
	full, err := domain.PrefixedName(ownerDisplayName(p), *name)
	if err != nil {
		return err
	}
	*name = full
	return nil
}

// branchPrefix is the prefix userBranchName adds for p ("" when none).
func branchPrefix(p ext.Principal) string {
	if p.ID == Anonymous.ID || isAdmin(p) {
		return ""
	}
	return domain.OwnerPrefix(ownerDisplayName(p)) + "-"
}

// PublicSettle is how long an anonymous request waits for a snapshot to be
// public: publishing is replicated, so this node may learn of it a moment
// after the node that handled it.
var PublicSettle = 2 * time.Second

// publicSnapshot returns the base once the snapshot a branch would start from
// is public.
func (s *Server) publicSnapshot(ctx context.Context, svc Branches, base domain.Name, snapshot *string) (domain.Base, error) {
	deadline := time.Now().Add(PublicSettle)
	for {
		b, err := svc.GetBase(ctx, base)
		if err != nil {
			return b, err
		}
		snap, ok := b.LatestSnapshot()
		if snapshot != nil {
			snap, ok = b.Snapshot(*snapshot)
		}
		if ok && snap.Public {
			return b, nil
		}
		if time.Now().After(deadline) {
			return b, fmt.Errorf("%w: log in to branch from base %s (that snapshot is not public)", ext.ErrForbidden, base)
		}
		select {
		case <-ctx.Done():
			return b, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (s *Server) anonymousLimits() (time.Duration, int) {
	if s.Anonymous != nil {
		return s.Anonymous()
	}
	return 24 * time.Hour, 10
}

// anonymousRate is the most branches one client may create without a login
// per hour (0: unlimited).
func (s *Server) anonymousRate() int {
	if s.AnonymousRate != nil {
		return s.AnonymousRate()
	}
	return 5
}

// anonymousWindow is the period anonymousRate counts over.
const anonymousWindow = time.Hour

// tooManyCreations is the error of a client over its hourly allowance.
type tooManyCreations struct {
	limit      int
	retryAfter time.Duration
}

func (e *tooManyCreations) Error() string {
	return fmt.Sprintf("at most %d branches per hour may be created without a login from one address; try again in %s or log in",
		e.limit, e.retryAfter.Round(time.Second))
}

// chargeAnonymous counts one creation against the client of r. The returned
// function gives it back (call it when the request is refused after all).
func (s *Server) chargeAnonymous(r *http.Request) (refund func(), err error) {
	limit, key := s.anonymousRate(), ClientKey(s.ClientIP(r))
	if ok, retry := s.anonLimiter.Allow(key, limit, anonymousWindow); !ok {
		return nil, &tooManyCreations{limit: limit, retryAfter: retry}
	}
	return func() { s.anonLimiter.Refund(key) }, nil
}

type anonymousBaseOut struct {
	MaxBranches int    `json:"max_branches"`
	MaxTTL      string `json:"max_ttl"`
	Branches    int    `json:"branches"`
	Remaining   int    `json:"remaining"`
}

// publicBases lists, for anyone, the ready bases with public snapshots
// (only those snapshots), what may be done with each without logging in
// (its limits and how many branches are left), and the cluster-wide limits.
func (s *Server) publicBases(w http.ResponseWriter, r *http.Request, svc Branches) {
	bases, err := svc.ListBases(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	list, err := svc.ListBranches(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	maxTTL, maxCount := s.anonymousLimits()
	total, perBase := anonymousCounts(list)
	type baseOut struct {
		Name        string           `json:"name"`
		Runtime     string           `json:"runtime"`
		Description string           `json:"description"`
		Snapshots   []snapshotJSON   `json:"snapshots"`
		Anonymous   anonymousBaseOut `json:"anonymous"`
	}
	items := []baseOut{}
	for _, b := range bases {
		used := perBase[b.Name.String()]
		out := baseOut{Name: b.Name.String(), Runtime: b.Runtime.String(), Description: b.Description, Anonymous: anonymousBaseOut{
			MaxBranches: maxCount, MaxTTL: b.Anonymous.EffectiveTTL(maxTTL).String(), Branches: used,
			Remaining: b.Anonymous.Remaining(maxCount, total, used)}}
		if b.Anonymous.MaxBranches != nil {
			out.Anonymous.MaxBranches = min(maxCount, *b.Anonymous.MaxBranches)
		}
		for _, snap := range b.Snapshots {
			if snap.Public {
				out.Snapshots = append(out.Snapshots, snapshotJSON{Name: snap.Name, CreatedAt: ts(snap.CreatedAt), Public: true})
			}
		}
		if b.Status == domain.BaseReady && len(out.Snapshots) > 0 && !b.Anonymous.Disabled() {
			items = append(items, out)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": nil,
		"anonymous": map[string]any{"max_ttl": maxTTL.String(), "max_branches": maxCount, "branches": total, "rate_per_hour": s.anonymousRate()}})
}

// checkBranchPolicy asks the modules' branch policy (e.g. team limits,
// masked snapshots only) about a branch anyone is creating.
type policyReservation struct{ owner, ownerTeam, base string }

func effectivePolicyTeam(team, owner string, tokenTeams map[string]string) string {
	if team != "" {
		return team
	}
	return tokenTeams[owner]
}

// clampBranchTTL returns ttl clamped to any module BranchTTLCap when ttl was omitted.
func (s *Server) clampBranchTTL(ctx context.Context, p ext.Principal, base string, ttl time.Duration) time.Duration {
	tc, ok := s.Ext.BranchPolicy.(ext.BranchTTLCap)
	if !ok {
		return ttl
	}
	if cap, capped := tc.MaxBranchTTL(ctx, p, base); capped && cap > 0 && (ttl == 0 || ttl > cap) {
		return cap
	}
	return ttl
}

// reserveBranchPolicy checks BranchPolicy under policyMu and reserves the branch
// name until async creation makes it visible in ListBranches (or fails).
func (s *Server) reserveBranchPolicy(ctx context.Context, svc Branches, p ext.Principal, in createBranchJSON, ttl time.Duration) (func(), error) {
	if !allowsTokenBase(p, in.Base) {
		return func() {}, fmt.Errorf("%w: token is not allowed to branch from base %s", ext.ErrForbidden, in.Base)
	}
	pol := s.Ext.BranchPolicy
	if pol == nil {
		return func() {}, nil // every policy decides whom it limits (the team limits skip admins)
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	list, err := svc.ListBranches(ctx)
	if err != nil {
		return func() {}, err
	}
	req := ext.BranchRequest{Name: in.Name, Owner: in.Owner, Base: in.Base, TTL: ttl, Access: in.Access, Existing: []ext.BranchInfo{}}
	if in.Snapshot != nil {
		req.Snapshot = *in.Snapshot
	} else if n, err := domain.ParseName(in.Base); err == nil {
		// The policy learns which snapshot "the latest" is now.
		if b, err := svc.GetBase(ctx, n); err == nil {
			if latest, ok := b.LatestSnapshot(); ok {
				req.Snapshot = latest.Name
			}
		}
	}
	tokenTeams, err := s.serviceTokenTeams(ctx)
	if err != nil {
		return func() {}, err
	}
	listed := map[string]bool{}
	for _, b := range list {
		listed[b.Name.String()] = true
		req.Existing = append(req.Existing, ext.BranchInfo{
			Name: b.Name.String(), Owner: b.Owner, Base: b.Base.String(),
			OwnerTeam: effectivePolicyTeam(b.OwnerTeam, b.Owner, tokenTeams),
		})
	}
	for name, res := range s.policyPending {
		if listed[name] {
			continue
		}
		req.Existing = append(req.Existing, ext.BranchInfo{
			Name: name, Owner: res.owner, Base: res.base,
			OwnerTeam: effectivePolicyTeam(res.ownerTeam, res.owner, tokenTeams),
		})
	}
	if err := pol.CheckBranch(ctx, p, req); err != nil {
		return func() {}, err
	}
	if in.Name == "" {
		return func() {}, nil
	}
	if s.policyPending == nil {
		s.policyPending = map[string]*policyReservation{}
	}
	res := &policyReservation{owner: in.Owner, ownerTeam: in.OwnerTeam, base: in.Base}
	s.policyPending[in.Name] = res
	return func() {
		s.policyMu.Lock()
		defer s.policyMu.Unlock()
		if s.policyPending[in.Name] == res {
			delete(s.policyPending, in.Name)
		}
	}, nil
}

// checkExtendPolicy asks the modules' branch policy about extending a branch's
// TTL when it implements BranchExtendPolicy.
func (s *Server) checkExtendPolicy(ctx context.Context, svc Branches, p ext.Principal, n domain.Name, ttl time.Duration) error {
	ep, ok := s.Ext.BranchPolicy.(ext.BranchExtendPolicy)
	if !ok {
		return nil
	}
	b, err := svc.GetBranch(ctx, n)
	if err != nil {
		return err
	}
	return ep.CheckExtend(ctx, p, ext.BranchRequest{
		Name:   b.Name.String(),
		Owner:  b.Owner,
		Base:   b.Base.String(),
		TTL:    ttl,
		Access: string(b.Access),
	})
}
