package upstream

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
)

type debConstraint struct {
	Name string
	Op   string
	Ver  string
}

func parseDebDepends(raw string) [][]debConstraint {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var groups [][]debConstraint
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var alts []debConstraint
		for _, alt := range strings.Split(part, "|") {
			alt = strings.TrimSpace(alt)
			if alt == "" {
				continue
			}
			c := debConstraint{}
			if idx := strings.IndexByte(alt, '('); idx >= 0 {
				c.Name = strings.TrimSpace(alt[:idx])
				rest := strings.TrimSpace(strings.TrimSuffix(alt[idx+1:], ")"))
				fields := strings.Fields(rest)
				if len(fields) == 2 {
					c.Op, c.Ver = fields[0], fields[1]
				}
			} else {
				c.Name = strings.Fields(alt)[0]
			}
			// Strip Debian :any/:native multiarch qualifier.
			c.Name, _, _ = strings.Cut(c.Name, ":")
			if c.Name != "" {
				alts = append(alts, c)
			}
		}
		if len(alts) > 0 {
			groups = append(groups, alts)
		}
	}
	return groups
}

func (c debConstraint) satisfiedBy(ver string) bool {
	if c.Op == "" || c.Ver == "" {
		return true
	}
	cmp := CompareDebVersions(ver, c.Ver)
	switch c.Op {
	case ">>":
		return cmp > 0
	case ">=":
		return cmp >= 0
	case "=":
		return cmp == 0
	case "<=":
		return cmp <= 0
	case "<<":
		return cmp < 0
	default:
		return true
	}
}

func satisfiesPackageConstraint(depends, pkgName, targetDebVer string) (bool, string) {
	for _, alts := range parseDebDepends(depends) {
		hasPkg := false
		anyNonPkg := false
		okAlt := false
		var firstReq string
		for _, a := range alts {
			if a.Name != pkgName {
				anyNonPkg = true
				continue
			}
			hasPkg = true
			if a.Op == "" || a.satisfiedBy(targetDebVer) {
				okAlt = true
			} else if firstReq == "" {
				firstReq = fmt.Sprintf("%s (%s %s)", a.Name, a.Op, a.Ver)
			}
		}
		if hasPkg && !okAlt && !anyNonPkg {
			return false, firstReq
		}
	}
	return true, ""
}

func isBundledGISDep(name string) bool {
	return name == "proj-data" || strings.HasPrefix(name, "libgeos") || strings.HasPrefix(name, "libproj")
}

func newestCompatibleExtDeb(pkgs []debPkg, srvPkg, targetDebVer string) (debPkg, string, bool) {
	var sorted []debPkg
	for _, p := range pkgs {
		if !strings.Contains(p.Upstream, "~") {
			sorted = append(sorted, p)
		}
	}
	sort.Slice(sorted, func(i, j int) bool {
		return CompareDebVersions(sorted[i].Version, sorted[j].Version) > 0
	})
	var mismatch string
	for _, p := range sorted {
		ok, req := satisfiesPackageConstraint(p.Depends, srvPkg, targetDebVer)
		if ok {
			return p, "", true
		}
		if mismatch == "" {
			mismatch = req
		}
	}
	return debPkg{}, mismatch, false
}

func newestMatchingDepDeb(pkgs []debPkg, c debConstraint) (debPkg, bool) {
	var best debPkg
	found := false
	for _, p := range pkgs {
		if strings.Contains(p.Upstream, "~") || !c.satisfiedBy(p.Version) {
			continue
		}
		if !found || CompareDebVersions(p.Version, best.Version) > 0 {
			best = p
			found = true
		}
	}
	return best, found
}

// ResolveExtension resolves the PGDG .deb artifacts (plus PGDG-hosted GIS
// dependency libraries for PostGIS) for extName on PostgreSQL runtime ref and platform.
func (c *PGDGClient) ResolveExtension(ctx context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error) {
	if ref.Engine != domain.Postgres {
		return nil, "", fmt.Errorf("%s: %w", ref, domain.ErrRuntimeNotFound)
	}
	spec, ok := domain.LookupPGExtension(extName)
	if !ok {
		return nil, "", fmt.Errorf("%s: %w", extName, domain.ErrExtensionNotFound)
	}
	major := pgMajorOf(ref.Version)
	if !c.supportsMajor(major) {
		return nil, "", &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s is outside supported PostgreSQL major versions (%s)", ref, strings.Join(c.SupportedMajors, ", ")),
			Suggestion: fmt.Sprintf("Choose a supported PostgreSQL major version (%s).", strings.Join(c.SupportedMajors, ", ")),
			Err:        domain.ErrRuntimeNotFound,
		}
	}
	arch, distro := domain.SplitPlatform(platform)
	if distro == "" {
		return nil, "", &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s: the operating system could not be detected (/etc/os-release)", ref),
			Suggestion: "PostgreSQL extension packages require a supported Ubuntu or Debian distribution.",
			Err:        domain.ErrUnsupportedDistro,
		}
	}
	codename, ok := PGDGCodename(distro)
	if !ok {
		return nil, "", &domain.RuntimeInstallError{
			Runtime:    ref,
			Distro:     distro,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s: %s is not mapped to a PGDG repository", ref, distro),
			Suggestion: "Run PostgreSQL on a supported Ubuntu/Debian release (e.g. ubuntu-24.04 or ubuntu-26.04).",
			Err:        domain.ErrUnsupportedDistro,
		}
	}

	primary, err := c.loadRepo(ctx, c.primaryBase(), codename+"-pgdg", arch, false)
	if err != nil {
		return nil, "", attachRef(err, ref, distro)
	}
	archive, err := c.loadRepo(ctx, c.archiveBase(), codename+"-pgdg-archive", arch, true)
	if err != nil {
		return nil, "", attachRef(err, ref, distro)
	}

	combined := func(pkg string) []debPkg {
		out := make([]debPkg, 0, len(primary[pkg])+len(archive[pkg]))
		out = append(out, primary[pkg]...)
		out = append(out, archive[pkg]...)
		return out
	}

	srvPkg := "postgresql-" + major
	targetDebVer := ""
	if ref.Version == major {
		if newest, ok := newestNonPrerelease(combined(srvPkg)); ok {
			targetDebVer = newest.Version
		} else {
			targetDebVer = major + ".999-1"
		}
	} else {
		if srvDeb, ok := newestMatchingMinor(combined(srvPkg), ref.Version); ok {
			targetDebVer = srvDeb.Version
		} else {
			// Default to the initial "-1" Debian revision when the exact minor server package is absent.
			targetDebVer = ref.Version + "-1"
		}
	}

	var chosen []debPkg
	seenPkg := map[string]bool{}
	var extVer string
	for i, pkgName := range spec.PackageNames(major) {
		cands := combined(pkgName)
		if len(cands) == 0 {
			return nil, "", &domain.RuntimeInstallError{
				Runtime:    ref,
				Distro:     distro,
				Code:       "runtime_unavailable",
				Message:    fmt.Sprintf("extension %s is not published in PGDG for PostgreSQL %s (%s/%s)", spec.Name, major, arch, distro),
				Suggestion: "Choose a supported PostgreSQL major version for this extension.",
				Err:        domain.ErrExtensionNotFound,
			}
		}
		picked, mismatch, found := newestCompatibleExtDeb(cands, srvPkg, targetDebVer)
		if !found {
			return nil, "", &domain.RuntimeInstallError{
				Runtime:    ref,
				Distro:     distro,
				Code:       "runtime_unavailable",
				Message:    fmt.Sprintf("extension %s for PostgreSQL %s requires %s, which does not match %s (%s/%s)", spec.Name, major, mismatch, ref, arch, distro),
				Suggestion: fmt.Sprintf("Upgrade the runtime to a newer PostgreSQL %s minor version.", major),
				Err:        domain.ErrExtensionNotFound,
			}
		}
		if i == 0 {
			extVer = picked.Version
		}
		if !seenPkg[picked.Package] {
			seenPkg[picked.Package] = true
			chosen = append(chosen, picked)
		}
	}

	if spec.Name == "postgis" {
		queue := append([]debPkg(nil), chosen...)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, alts := range parseDebDepends(cur.Depends) {
				if slices.ContainsFunc(alts, func(d debConstraint) bool { return isBundledGISDep(d.Name) && seenPkg[d.Name] }) {
					continue
				}
				var missingDep string
				pickedAlt := false
				for _, dep := range alts {
					if !isBundledGISDep(dep.Name) {
						continue
					}
					depDeb, ok := newestMatchingDepDeb(combined(dep.Name), dep)
					if !ok {
						if missingDep == "" {
							missingDep = dep.Name
						}
						continue
					}
					seenPkg[dep.Name] = true
					chosen = append(chosen, depDeb)
					queue = append(queue, depDeb)
					pickedAlt = true
					break
				}
				if !pickedAlt && missingDep != "" {
					return nil, "", &domain.RuntimeInstallError{
						Runtime:    ref,
						Distro:     distro,
						Code:       "runtime_unavailable",
						Message:    fmt.Sprintf("dependency %s required by %s was not found in PGDG for %s/%s", missingDep, spec.Name, arch, distro),
						Suggestion: "Check PGDG repository availability or try again later.",
						Err:        domain.ErrExtensionNotFound,
					}
				}
			}
		}
	}

	arts := make([]domain.Artifact, 0, len(chosen))
	for i, p := range chosen {
		arts = append(arts, domain.Artifact{
			URL:       p.RepoBase + "/" + strings.TrimLeft(p.Filename, "/"),
			SHA256:    p.SHA256,
			Size:      p.Size,
			Ref:       ref,
			Arch:      platform,
			Part:      i,
			Extension: spec.Name,
		})
	}
	return arts, extVer, nil
}

// AvailableExtensions lists all supported extensions for ref across platforms,
// recording per-platform compatibility reasons and upstream errors.
func (c *PGDGClient) AvailableExtensions(ctx context.Context, ref domain.RuntimeRef, platforms []string) domain.AvailableExtensionReport {
	var rep domain.AvailableExtensionReport
	if len(platforms) == 0 {
		return rep
	}
	seenPlat := map[string]bool{}
	var uniqPlats []string
	for _, p := range platforms {
		if p != "" && !seenPlat[p] {
			seenPlat[p] = true
			uniqPlats = append(uniqPlats, p)
		}
	}
	if len(uniqPlats) == 0 {
		return rep
	}

	// Preload or capture per-platform upstream failures cleanly once.
	platErrs := map[string]error{}
	for _, spec := range domain.SupportedPGExtensions() {
		item := domain.AvailableExtension{
			Name:        spec.Name,
			Runtime:     ref.String(),
			Description: spec.Description,
			License:     spec.License,
			Preload:     len(spec.PreloadLibs) > 0,
			Compatible:  true,
		}
		var failedNodes []string
		for _, p := range uniqPlats {
			if prevErr, bad := platErrs[p]; bad {
				code := domain.ErrorCodeForInstall(prevErr)
				item.Compatible = false
				if item.ReasonCode == "" {
					item.ReasonCode = code
					item.Reason = prevErr.Error()
				}
				failedNodes = append(failedNodes, p)
				continue
			}
			_, ver, err := c.ResolveExtension(ctx, ref, spec.Name, p)
			if err != nil {
				code := domain.ErrorCodeForInstall(err)
				if code == "upstream_unreachable" || code == "signature_invalid" || code == "download_failed" {
					platErrs[p] = err
					rep.UpstreamErrors = append(rep.UpstreamErrors, domain.UpstreamError{
						Engine:  string(domain.Postgres),
						Code:    code,
						Message: err.Error(),
					})
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("postgres upstream (%s): %v", p, err))
				}
				item.Compatible = false
				if item.ReasonCode == "" {
					item.ReasonCode = code
					item.Reason = err.Error()
				}
				failedNodes = append(failedNodes, p)
				continue
			}
			if item.Version == "" {
				item.Version = ver
			}
		}
		if len(failedNodes) > 0 {
			item.Nodes = failedNodes
		}
		rep.Items = append(rep.Items, item)
	}
	return rep
}
