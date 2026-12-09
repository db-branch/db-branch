package upstream

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/catalog"
)

// Catalog combines the offline embedded catalog, cluster-replicated Raft
// artifacts, and upstream repositories (PGDG / MySQL) into one RuntimeCatalog.
type Catalog struct {
	Embedded                  domain.RuntimeCatalog
	ClusterArtifacts          func(ref domain.RuntimeRef, platform string) ([]domain.Artifact, bool)
	ClusterExtensionArtifacts func(ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, bool)
	IsLeader                  func() bool
	PeerResolve               func(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error)
	PeerResolveExtension      func(ctx context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error)
	PGDG                      *PGDGClient
	MySQL                     *MySQLClient
	MariaDB                   *MariaDBClient
	HostGLIBC                 func() string
}

var (
	_ domain.ContextualCatalog = (*Catalog)(nil)
	_ domain.ExtensionResolver = (*Catalog)(nil)
)

// Lookup checks the offline embedded catalog and cluster-replicated Raft
// artifacts without hitting the network.
func (c *Catalog) Lookup(ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
	var embErr error
	if c.Embedded != nil {
		arts, err := c.Embedded.Lookup(ref, platform)
		if err == nil {
			return arts, nil
		}
		embErr = err
	}
	if c.ClusterArtifacts != nil {
		if arts, ok := c.ClusterArtifacts(ref, platform); ok && len(arts) > 0 {
			return arts, nil
		}
	}
	if embErr != nil {
		return nil, embErr
	}
	return nil, domain.ErrRuntimeNotFound
}

// Resolve returns the verified artifacts for ref on platform, checking the
// embedded catalog first (air-gap safe), then Raft artifacts, then PeerResolve
// (on followers), and finally upstream repositories (on leader / single node).
func (c *Catalog) Resolve(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
	if c.Embedded != nil {
		if arts, err := c.Embedded.Lookup(ref, platform); err == nil {
			return arts, nil
		}
	}
	if c.ClusterArtifacts != nil {
		if arts, ok := c.ClusterArtifacts(ref, platform); ok && len(arts) > 0 {
			return arts, nil
		}
	}
	if c.PeerResolve != nil && (c.IsLeader == nil || !c.IsLeader()) {
		return c.PeerResolve(ctx, ref, platform)
	}
	switch ref.Engine {
	case domain.MySQL:
		if c.MySQL == nil {
			return nil, domain.ErrRuntimeNotFound
		}
		arch, _ := domain.SplitPlatform(platform)
		hostGLIBC := ""
		if c.HostGLIBC != nil {
			hostGLIBC = c.HostGLIBC()
		}
		return c.MySQL.Resolve(ctx, ref, arch, hostGLIBC)
	case domain.MariaDB:
		if c.MariaDB == nil {
			return nil, domain.ErrRuntimeNotFound
		}
		arch, _ := domain.SplitPlatform(platform)
		return c.MariaDB.Resolve(ctx, ref, arch)
	case domain.Postgres:
		if c.PGDG == nil {
			return nil, domain.ErrRuntimeNotFound
		}
		return c.PGDG.Resolve(ctx, ref, platform)
	default:
		return nil, domain.ErrRuntimeNotFound
	}
}

// ResolveRuntime implements domain.ContextualCatalog.
func (c *Catalog) ResolveRuntime(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
	return c.Resolve(ctx, ref, platform)
}

// ResolveExtension implements domain.ExtensionResolver, checking Raft-shared
// extension artifacts, then PeerResolveExtension on followers, and PGDG on the leader.
func (c *Catalog) ResolveExtension(ctx context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error) {
	if c.ClusterExtensionArtifacts != nil {
		if arts, ok := c.ClusterExtensionArtifacts(ref, extName, platform); ok && len(arts) > 0 {
			return arts, "", nil
		}
	}
	if c.PeerResolveExtension != nil && (c.IsLeader == nil || !c.IsLeader()) {
		return c.PeerResolveExtension(ctx, ref, extName, platform)
	}
	if c.PGDG == nil {
		return nil, "", domain.ErrExtensionNotFound
	}
	return c.PGDG.ResolveExtension(ctx, ref, extName, platform)
}

// AvailableExtensions implements domain.ExtensionResolver.
func (c *Catalog) AvailableExtensions(ctx context.Context, ref domain.RuntimeRef, platforms []string) domain.AvailableExtensionReport {
	if c.PGDG == nil {
		return domain.AvailableExtensionReport{}
	}
	return c.PGDG.AvailableExtensions(ctx, ref, platforms)
}

// Available returns installable compatible versions of engine for platform, newest first.
func (c *Catalog) Available(engine domain.Engine, platform string) []domain.RuntimeRef {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rep := c.AvailableReport(ctx, engine, "", []string{platform})
	out := make([]domain.RuntimeRef, 0, len(rep.Items))
	for _, it := range rep.Items {
		if it.Compatible {
			out = append(out, it.Ref)
		}
	}
	return out
}

// AvailableReport returns all versions offered for engine (optionally filtered
// by series/major) across platforms, marking incompatible items with concrete reasons.
func (c *Catalog) AvailableReport(ctx context.Context, engine domain.Engine, series string, platforms []string) domain.AvailableReport {
	switch engine {
	case "":
		var rep domain.AvailableReport
		if series == "" || SupportedMySQLSeriesMatch(series) {
			my := c.mysqlReport(ctx, series, platforms)
			rep.Items = append(rep.Items, my.Items...)
			rep.Warnings = append(rep.Warnings, my.Warnings...)
			rep.UpstreamErrors = append(rep.UpstreamErrors, my.UpstreamErrors...)
		}
		if series == "" || SupportedMariaDBSeriesMatch(series) {
			mdb := c.mariadbReport(ctx, series, platforms)
			rep.Items = append(rep.Items, mdb.Items...)
			rep.Warnings = append(rep.Warnings, mdb.Warnings...)
			rep.UpstreamErrors = append(rep.UpstreamErrors, mdb.UpstreamErrors...)
		}
		if c.matchesPostgresSeries(series) {
			pg := c.postgresReport(ctx, series, platforms)
			rep.Items = append(rep.Items, pg.Items...)
			rep.Warnings = append(rep.Warnings, pg.Warnings...)
			rep.UpstreamErrors = append(rep.UpstreamErrors, pg.UpstreamErrors...)
		}
		sortAvailable(rep.Items)
		return rep
	case domain.MySQL:
		return c.mysqlReport(ctx, series, platforms)
	case domain.MariaDB:
		return c.mariadbReport(ctx, series, platforms)
	case domain.Postgres:
		return c.postgresReport(ctx, series, platforms)
	default:
		return c.embeddedOnlyReport(engine, series, platforms)
	}
}

func (c *Catalog) matchesPostgresSeries(series string) bool {
	if series == "" {
		return true
	}
	if c.PGDG != nil {
		return c.PGDG.supportsMajor(series)
	}
	return !SupportedMySQLSeriesMatch(series) && !SupportedMariaDBSeriesMatch(series)
}

func (c *Catalog) embeddedOnlyReport(engine domain.Engine, series string, platforms []string) domain.AvailableReport {
	if c.Embedded == nil || len(platforms) == 0 {
		return domain.AvailableReport{}
	}
	seen := map[domain.RuntimeRef]bool{}
	var out []domain.AvailableRuntime
	for _, p := range platforms {
		for _, ref := range c.Embedded.Available(engine, p) {
			if seen[ref] || (series != "" && !matchesSeries(engine, ref.Version, series)) {
				continue
			}
			seen[ref] = true
			out = append(out, availableItem(ref, true, true, "", "", nil))
		}
	}
	sortAvailable(out)
	return domain.AvailableReport{Items: out}
}

func (c *Catalog) mysqlReport(ctx context.Context, series string, platforms []string) domain.AvailableReport {
	var rep domain.AvailableReport
	builtin := map[string]bool{}
	if c.Embedded != nil {
		for _, p := range platforms {
			for _, ref := range c.Embedded.Available(domain.MySQL, p) {
				builtin[ref.Version] = true
			}
		}
		// Include amd64-only built-in 5.x versions so arm64 clusters still see them marked unsupported.
		for _, ref := range c.Embedded.Available(domain.MySQL, "amd64") {
			builtin[ref.Version] = true
		}
	}

	seen := map[string]bool{}
	for v := range builtin {
		if MySQLSeriesMatch(v, series) {
			seen[v] = true
		}
	}

	if c.MySQL != nil {
		upVers, err := c.MySQL.AvailableVersions(ctx, series)
		if err != nil {
			code := domain.ErrorCodeForInstall(err)
			rep.UpstreamErrors = append(rep.UpstreamErrors, domain.UpstreamError{
				Engine:  string(domain.MySQL),
				Code:    code,
				Message: err.Error(),
			})
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("mysql upstream: %v; showing built-in versions only", err))
		} else {
			for _, v := range upVers {
				seen[v] = true
			}
		}
	}

	var arm64Nodes []string
	seenArm64 := map[string]bool{}
	for _, p := range platforms {
		arch, _ := domain.SplitPlatform(p)
		if arch == "arm64" && !seenArm64[p] {
			seenArm64[p] = true
			arm64Nodes = append(arm64Nodes, p)
		}
	}

	for v := range seen {
		ref := domain.RuntimeRef{Engine: domain.MySQL, Version: v}
		compat := true
		var reasonCode, reason string
		var nodes []string
		if len(arm64Nodes) > 0 && !mysqlSupportsArm64(v, c.Embedded) {
			compat = false
			reasonCode = "unsupported_arch"
			reason = fmt.Sprintf("Upstream does not publish an arm64 build for %s (x86_64 only).", ref)
			nodes = arm64Nodes
		}
		rep.Items = append(rep.Items, availableItem(ref, builtin[v], compat, reasonCode, reason, nodes))
	}
	sortAvailable(rep.Items)
	return rep
}

func mysqlSupportsArm64(ver string, emb domain.RuntimeCatalog) bool {
	if emb != nil {
		if _, err := emb.Lookup(domain.RuntimeRef{Engine: domain.MySQL, Version: ver}, "arm64"); err == nil {
			return true
		}
	}
	maj, min, ok := parseMajorMinor(ver)
	if !ok {
		return false
	}
	if maj < 8 {
		return false
	}
	if maj == 8 && min == 0 {
		// Oracle began publishing linux-aarch64 tarballs in MySQL 8.0.31.
		return compareDottedNumeric(ver, "8.0.31") >= 0
	}
	return true
}

func (c *Catalog) mariadbReport(ctx context.Context, series string, platforms []string) domain.AvailableReport {
	var rep domain.AvailableReport
	builtin := map[string]bool{}
	if c.Embedded != nil {
		for _, ref := range c.Embedded.Available(domain.MariaDB, "amd64") {
			builtin[ref.Version] = true
		}
	}

	seen := map[string]bool{}
	for v := range builtin {
		if MariaDBSeriesMatch(v, series) {
			seen[v] = true
		}
	}

	if c.MariaDB != nil {
		upVers, err := c.MariaDB.AvailableVersions(ctx, series)
		if err != nil {
			rep.UpstreamErrors = append(rep.UpstreamErrors, domain.UpstreamError{
				Engine:  string(domain.MariaDB),
				Code:    domain.ErrorCodeForInstall(err),
				Message: err.Error(),
			})
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("mariadb upstream: %v; showing built-in versions only", err))
		} else {
			for _, v := range upVers {
				seen[v] = true
			}
		}
	}

	var badArchNodes []string
	seenBad := map[string]bool{}
	for _, p := range platforms {
		arch, _ := domain.SplitPlatform(p)
		if arch != "amd64" && !seenBad[p] {
			seenBad[p] = true
			badArchNodes = append(badArchNodes, p)
		}
	}

	for v := range seen {
		ref := domain.RuntimeRef{Engine: domain.MariaDB, Version: v}
		compat := len(badArchNodes) == 0
		var reasonCode, reason string
		var nodes []string
		if !compat {
			reasonCode = "unsupported_arch"
			reason = fmt.Sprintf("Upstream does not publish an arm64 build for %s (x86_64 only).", ref)
			nodes = badArchNodes
		}
		rep.Items = append(rep.Items, availableItem(ref, builtin[v], compat, reasonCode, reason, nodes))
	}
	sortAvailable(rep.Items)
	return rep
}

type pgPlatformCheck struct {
	platform string
	arch     string
	distro   string
	vers     map[string]bool
	minByMaj map[string]string
	err      error
}

func (c *Catalog) postgresReport(ctx context.Context, series string, platforms []string) domain.AvailableReport {
	var rep domain.AvailableReport
	builtin := c.collectPostgresBuiltins(platforms)

	allVers := map[string]bool{}
	for v := range builtin {
		if matchesSeries(domain.Postgres, v, series) {
			allVers[v] = true
		}
	}

	checks := c.collectPGDGPlatformChecks(ctx, series, platforms, allVers, &rep)
	for v := range allVers {
		ref := domain.RuntimeRef{Engine: domain.Postgres, Version: v}
		compat, reasonCode, reason, failedNodes := c.checkPostgresVersionCompat(ref, checks)
		rep.Items = append(rep.Items, availableItem(ref, builtin[v], compat, reasonCode, reason, failedNodes))
	}
	sortAvailable(rep.Items)
	return rep
}

func (c *Catalog) collectPostgresBuiltins(platforms []string) map[string]bool {
	builtin := map[string]bool{}
	if c.Embedded == nil {
		return builtin
	}
	for _, p := range platforms {
		for _, ref := range c.Embedded.Available(domain.Postgres, p) {
			builtin[ref.Version] = true
		}
	}
	// Fallback check on amd64/ubuntu-24.04 for built-in listing when host distro differs.
	for _, ref := range c.Embedded.Available(domain.Postgres, "amd64/ubuntu-24.04") {
		builtin[ref.Version] = true
	}
	return builtin
}

func (c *Catalog) collectPGDGPlatformChecks(ctx context.Context, series string, platforms []string, allVers map[string]bool, rep *domain.AvailableReport) []pgPlatformCheck {
	if c.PGDG == nil {
		return nil
	}
	var checks []pgPlatformCheck
	seenPlat := map[string]bool{}
	for _, p := range platforms {
		if seenPlat[p] {
			continue
		}
		seenPlat[p] = true
		checks = append(checks, c.queryPGDGPlatform(ctx, series, p, allVers, rep))
	}
	// Best-effort reference lookup on noble (ubuntu-24.04) when all cluster nodes
	// run newer distros (e.g. ubuntu-26.04), so older PG minors appear with an explanation.
	if len(rep.UpstreamErrors) == 0 && !seenPlat["amd64/ubuntu-24.04"] && !seenPlat["arm64/ubuntu-24.04"] {
		refArch := "amd64"
		if len(checks) > 0 && checks[0].arch != "" {
			refArch = checks[0].arch
		}
		if refVers, err := c.PGDG.AvailableVersions(ctx, series, refArch, "ubuntu-24.04"); err == nil {
			for _, v := range refVers {
				allVers[v] = true
			}
		}
	}
	return checks
}

func (c *Catalog) queryPGDGPlatform(ctx context.Context, series, platform string, allVers map[string]bool, rep *domain.AvailableReport) pgPlatformCheck {
	arch, distro := domain.SplitPlatform(platform)
	pv := pgPlatformCheck{platform: platform, arch: arch, distro: distro, vers: map[string]bool{}, minByMaj: map[string]string{}}
	if distro == "" {
		pv.err = domain.ErrUnsupportedDistro
		return pv
	}
	vs, err := c.PGDG.AvailableVersions(ctx, series, arch, distro)
	if err != nil {
		pv.err = err
		rep.UpstreamErrors = append(rep.UpstreamErrors, domain.UpstreamError{
			Engine:  string(domain.Postgres),
			Code:    domain.ErrorCodeForInstall(err),
			Message: err.Error(),
		})
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("postgres upstream (%s): %v", platform, err))
		return pv
	}
	for _, v := range vs {
		pv.vers[v] = true
		allVers[v] = true
		maj := pgMajorOf(v)
		if cur := pv.minByMaj[maj]; cur == "" || CompareDebVersions(v, cur) < 0 {
			pv.minByMaj[maj] = v
		}
	}
	return pv
}

func (c *Catalog) checkPostgresVersionCompat(ref domain.RuntimeRef, checks []pgPlatformCheck) (compat bool, reasonCode, reason string, failedNodes []string) {
	compat = true
	for _, ch := range checks {
		if ch.err != nil {
			// If upstream failed but embedded has this version for this platform, keep compatible.
			if c.hasEmbedded(ref, ch.platform) {
				continue
			}
			if ch.distro == "" {
				compat = false
				reasonCode = "unsupported_distro"
				if reason == "" {
					reason = "Operating system could not be detected (/etc/os-release)."
				}
				failedNodes = append(failedNodes, ch.platform)
			}
			continue
		}
		if ch.vers[ref.Version] || c.hasEmbedded(ref, ch.platform) {
			continue
		}
		compat = false
		reasonCode = "unsupported_distro"
		if reason == "" {
			reason = pgUnsupportedDistroReason(ref.Version, ch)
		}
		failedNodes = append(failedNodes, ch.platform)
	}
	return compat, reasonCode, reason, failedNodes
}

func (c *Catalog) hasEmbedded(ref domain.RuntimeRef, platform string) bool {
	if c.Embedded == nil {
		return false
	}
	_, err := c.Embedded.Lookup(ref, platform)
	return err == nil
}

func pgUnsupportedDistroReason(ver string, ch pgPlatformCheck) string {
	maj := pgMajorOf(ver)
	if minV := ch.minByMaj[maj]; minV != "" && CompareDebVersions(ver, minV) < 0 {
		return fmt.Sprintf("Not published for %s (PGDG provides %s and newer for %s).", ch.distro, minV, ch.distro)
	}
	return fmt.Sprintf("Not published for %s/%s in PGDG.", ch.arch, ch.distro)
}

func matchesSeries(engine domain.Engine, ver, series string) bool {
	if series == "" {
		return true
	}
	if engine == domain.MySQL {
		return MySQLSeriesMatch(ver, series)
	}
	if engine == domain.MariaDB {
		return MariaDBSeriesMatch(ver, series)
	}
	if engine == domain.Postgres {
		return pgMajorOf(ver) == series
	}
	return ver == series || strings.HasPrefix(ver, series+".")
}

func availableItem(ref domain.RuntimeRef, builtin, compat bool, reasonCode, reason string, nodes []string) domain.AvailableRuntime {
	return domain.AvailableRuntime{
		Ref:        ref,
		Runtime:    ref.String(),
		Engine:     string(ref.Engine),
		Version:    ref.Version,
		Builtin:    builtin,
		Compatible: compat,
		ReasonCode: reasonCode,
		Reason:     reason,
		Nodes:      nodes,
	}
}

func sortAvailable(items []domain.AvailableRuntime) {
	sort.Slice(items, func(i, j int) bool {
		return catalog.NewerVersion(items[i].Version, items[j].Version)
	})
}
