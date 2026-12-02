package upstream

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/catalog"
)

const (
	DefaultPGDGPrimary = "https://apt.postgresql.org/pub/repos/apt"
	DefaultPGDGArchive = "https://apt-archive.postgresql.org/pub/repos/apt"
)

var distroToCodename = map[string]string{
	"ubuntu-20.04": "focal",
	"ubuntu-22.04": "jammy",
	"ubuntu-24.04": "noble",
	"ubuntu-26.04": "resolute",
	"debian-11":    "bullseye",
	"debian-12":    "bookworm",
	"debian-13":    "trixie",
	"debian-14":    "forky",
}

// PGDGCodename maps a db-branch distro key ("ubuntu-24.04") to its PGDG suite codename ("noble").
func PGDGCodename(distro string) (string, bool) {
	c, ok := distroToCodename[distro]
	return c, ok
}

type debPkg struct {
	Package  string
	Version  string
	Depends  string
	Upstream string
	Filename string
	Size     int64
	SHA256   string
	RepoBase string
}

type cachedIndex struct {
	at   time.Time
	pkgs map[string][]debPkg
}

// PGDGClient resolves PostgreSQL runtime packages from PGDG APT repositories
// after verifying the signed InRelease and Packages index hashes.
type PGDGClient struct {
	PrimaryBase     string
	ArchiveBase     string
	HTTP            *http.Client
	Keyring         openpgp.EntityList
	Fingerprints    []string
	SupportedMajors []string
	TTL             time.Duration
	Now             func() time.Time

	mu    sync.Mutex
	cache map[string]cachedIndex
}

// NewPGDGClient returns a PGDGClient configured with the embedded PGDG key.
func NewPGDGClient(httpClient *http.Client, supportedMajors []string) (*PGDGClient, error) {
	kr, err := PGDGKeyring()
	if err != nil {
		return nil, err
	}
	return &PGDGClient{
		PrimaryBase:     DefaultPGDGPrimary,
		ArchiveBase:     DefaultPGDGArchive,
		HTTP:            httpClient,
		Keyring:         kr,
		Fingerprints:    []string{PGDGFingerprint},
		SupportedMajors: append([]string(nil), supportedMajors...),
		TTL:             10 * time.Minute,
		Now:             time.Now,
	}, nil
}

func orDefault(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

func (c *PGDGClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *PGDGClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *PGDGClient) primaryBase() string { return strings.TrimRight(orDefault(c.PrimaryBase, DefaultPGDGPrimary), "/") }
func (c *PGDGClient) archiveBase() string { return strings.TrimRight(orDefault(c.ArchiveBase, DefaultPGDGArchive), "/") }

func (c *PGDGClient) supportsMajor(major string) bool {
	if len(c.SupportedMajors) == 0 {
		return true
	}
	return slices.Contains(c.SupportedMajors, major)
}

func pgMajorOf(ver string) string {
	core, _, _ := strings.Cut(ver, "-")
	major, rest, ok := strings.Cut(core, ".")
	if n, err := strconv.Atoi(major); err == nil && n < 10 && ok {
		minor, _, _ := strings.Cut(rest, ".")
		if minor != "" {
			return major + "." + minor
		}
	}
	return major
}

// Resolve returns the 3 PGDG .deb artifacts (server, client, libpq5) for ref on platform.
func (c *PGDGClient) Resolve(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
	if ref.Engine != domain.Postgres {
		return nil, fmt.Errorf("%s: %w", ref, domain.ErrRuntimeNotFound)
	}
	major := pgMajorOf(ref.Version)
	if !c.supportsMajor(major) {
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s is outside supported PostgreSQL major versions (%s)", ref, strings.Join(c.SupportedMajors, ", ")),
			Suggestion: "Choose a version in a supported PostgreSQL major release, or run `db-branch runtime available postgres`.",
			Err:        domain.ErrRuntimeNotFound,
		}
	}
	arch, distro := domain.SplitPlatform(platform)
	if distro == "" {
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s: the operating system could not be detected (/etc/os-release)", ref),
			Suggestion: "PostgreSQL packages require a supported Ubuntu or Debian distribution.",
			Err:        domain.ErrUnsupportedDistro,
		}
	}
	codename, ok := PGDGCodename(distro)
	if !ok {
		return nil, &domain.RuntimeInstallError{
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
		return nil, attachRef(err, ref, distro)
	}
	archive, err := c.loadRepo(ctx, c.archiveBase(), codename+"-pgdg-archive", arch, true)
	if err != nil {
		return nil, attachRef(err, ref, distro)
	}

	srvPkg := "postgresql-" + major
	cliPkg := "postgresql-client-" + major
	combined := append(append([]debPkg(nil), primary[srvPkg]...), archive[srvPkg]...)
	combinedCli := append(append([]debPkg(nil), primary[cliPkg]...), archive[cliPkg]...)

	srv, foundSrv := newestMatchingMinor(combined, ref.Version)
	cli, foundCli := newestMatchingMinor(combinedCli, ref.Version)
	if !foundSrv || !foundCli {
		if minVer := minMajorUpstream(combined, major); minVer != "" && CompareDebVersions(ref.Version, minVer) < 0 {
			return nil, &domain.RuntimeInstallError{
				Runtime:    ref,
				Distro:     distro,
				Code:       "runtime_unavailable",
				Message:    fmt.Sprintf("%s is not published for %s (PGDG provides %s and newer for %s)", ref, distro, minVer, distro),
				Suggestion: fmt.Sprintf("Choose %s or newer, or run `db-branch runtime available postgres %s`.", minVer, major),
				Err:        domain.ErrUnsupportedDistro,
			}
		}
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Distro:     distro,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s was not found in PGDG repositories for %s/%s", ref, arch, distro),
			Suggestion: fmt.Sprintf("Run `db-branch runtime available postgres %s` to see available versions.", major),
			Err:        domain.ErrRuntimeNotFound,
		}
	}

	libpq, foundLibpq := newestNonPrerelease(primary["libpq5"])
	if !foundLibpq {
		libpq, foundLibpq = newestNonPrerelease(archive["libpq5"])
	}
	if !foundLibpq {
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Distro:     distro,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("libpq5 required by %s was not found in PGDG repositories for %s/%s", ref, arch, distro),
			Suggestion: "Check PGDG repository availability or try again later.",
			Err:        domain.ErrRuntimeNotFound,
		}
	}

	parts := []debPkg{srv, cli, libpq}
	out := make([]domain.Artifact, 0, len(parts))
	for i, p := range parts {
		out = append(out, domain.Artifact{
			URL:    p.RepoBase + "/" + strings.TrimLeft(p.Filename, "/"),
			SHA256: p.SHA256,
			Size:   p.Size,
			Ref:    ref,
			Arch:   platform,
			Part:   i,
		})
	}
	return out, nil
}

// AvailableVersions returns all non-prerelease versions for major (or all
// supported majors when major == "") published for arch/distro, newest first.
func (c *PGDGClient) AvailableVersions(ctx context.Context, majorFilter, arch, distro string) ([]string, error) {
	majors := c.SupportedMajors
	if majorFilter != "" {
		if !c.supportsMajor(majorFilter) {
			return nil, &domain.RuntimeInstallError{
				Code:       "runtime_unavailable",
				Message:    fmt.Sprintf("PostgreSQL %s is outside supported major versions (%s)", majorFilter, strings.Join(c.SupportedMajors, ", ")),
				Suggestion: "Choose one of the supported PostgreSQL majors.",
				Err:        domain.ErrRuntimeNotFound,
			}
		}
		majors = []string{majorFilter}
	}
	codename, ok := PGDGCodename(distro)
	if !ok {
		return nil, &domain.RuntimeInstallError{
			Distro:     distro,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s is not mapped to a PGDG repository", distro),
			Suggestion: "Use a supported Ubuntu or Debian distribution.",
			Err:        domain.ErrUnsupportedDistro,
		}
	}
	primary, err := c.loadRepo(ctx, c.primaryBase(), codename+"-pgdg", arch, false)
	if err != nil {
		return nil, err
	}
	archive, err := c.loadRepo(ctx, c.archiveBase(), codename+"-pgdg-archive", arch, true)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var versions []string
	for _, m := range majors {
		srvName := "postgresql-" + m
		cliName := "postgresql-client-" + m
		cliSet := map[string]bool{}
		for _, p := range append(append([]debPkg(nil), primary[cliName]...), archive[cliName]...) {
			if !strings.Contains(p.Upstream, "~") {
				cliSet[p.Upstream] = true
			}
		}
		for _, p := range append(append([]debPkg(nil), primary[srvName]...), archive[srvName]...) {
			if strings.Contains(p.Upstream, "~") || !cliSet[p.Upstream] || seen[p.Upstream] {
				continue
			}
			if _, err := domain.ParseRuntimeRef("postgres@" + p.Upstream); err != nil {
				continue
			}
			seen[p.Upstream] = true
			versions = append(versions, p.Upstream)
		}
	}
	sort.Slice(versions, func(i, j int) bool { return catalog.NewerVersion(versions[i], versions[j]) })
	return versions, nil
}

func attachRef(err error, ref domain.RuntimeRef, distro string) error {
	var ie *domain.RuntimeInstallError
	if errors.As(err, &ie) {
		cp := *ie
		if cp.Runtime == (domain.RuntimeRef{}) {
			cp.Runtime = ref
		}
		if cp.Distro == "" {
			cp.Distro = distro
		}
		return &cp
	}
	return err
}

func newestMatchingMinor(pkgs []debPkg, target string) (debPkg, bool) {
	var best debPkg
	found := false
	for _, p := range pkgs {
		if strings.Contains(p.Upstream, "~") || p.Upstream != target {
			continue
		}
		if !found || CompareDebVersions(p.Version, best.Version) > 0 {
			best = p
			found = true
		}
	}
	return best, found
}

func newestNonPrerelease(pkgs []debPkg) (debPkg, bool) {
	var best debPkg
	found := false
	for _, p := range pkgs {
		if strings.Contains(p.Upstream, "~") {
			continue
		}
		if !found || CompareDebVersions(p.Version, best.Version) > 0 {
			best = p
			found = true
		}
	}
	return best, found
}

func minMajorUpstream(pkgs []debPkg, major string) string {
	var best string
	for _, p := range pkgs {
		if strings.Contains(p.Upstream, "~") || pgMajorOf(p.Upstream) != major {
			continue
		}
		if best == "" || CompareDebVersions(p.Upstream, best) < 0 {
			best = p.Upstream
		}
	}
	return best
}

func (c *PGDGClient) loadRepo(ctx context.Context, base, suite, arch string, allow404 bool) (map[string][]debPkg, error) {
	key := base + "|" + suite + "|" + arch
	c.mu.Lock()
	if hit, ok := c.cache[key]; ok && c.TTL > 0 && c.now().Sub(hit.at) < c.TTL {
		c.mu.Unlock()
		return hit.pkgs, nil
	}
	c.mu.Unlock()

	inRelURL := fmt.Sprintf("%s/dists/%s/InRelease", base, suite)
	rawInRel, status, err := c.fetchBytes(ctx, inRelURL, 4<<20)
	if err != nil {
		return nil, &domain.RuntimeInstallError{
			Code:       "upstream_unreachable",
			Message:    fmt.Sprintf("cannot reach PGDG repository (%s): %v", inRelURL, err),
			Suggestion: "Check outbound HTTPS access from the leader node to apt.postgresql.org, or use a built-in runtime.",
			Err:        domain.ErrUpstreamUnreachable,
		}
	}
	if status == http.StatusNotFound && allow404 {
		return map[string][]debPkg{}, nil
	}
	if status != http.StatusOK {
		return nil, &domain.RuntimeInstallError{
			Code:       "upstream_unreachable",
			Message:    fmt.Sprintf("PGDG repository returned HTTP %d for %s", status, inRelURL),
			Suggestion: "Check PGDG repository availability or try again later.",
			Err:        domain.ErrUpstreamUnreachable,
		}
	}

	plain, _, err := VerifyClearsigned(c.Keyring, c.Fingerprints, rawInRel)
	if err != nil {
		return nil, err
	}

	relPath, wantHash, wantSize, ok := pickPackagesEntry(plain, arch)
	if !ok {
		return nil, sigError("PGDG InRelease (%s) does not list SHA256 for binary-%s/Packages", suite, arch)
	}

	pkgsURL := fmt.Sprintf("%s/dists/%s/%s", base, suite, relPath)
	compBytes, pStatus, err := c.fetchBytes(ctx, pkgsURL, 64<<20)
	if err != nil || pStatus != http.StatusOK {
		if err != nil {
			return nil, &domain.RuntimeInstallError{
				Code:       "upstream_unreachable",
				Message:    fmt.Sprintf("failed to download PGDG Packages index (%s): %v", pkgsURL, err),
				Suggestion: "Check outbound HTTPS access from the leader node.",
				Err:        domain.ErrUpstreamUnreachable,
			}
		}
		return nil, &domain.RuntimeInstallError{
			Code:       "upstream_unreachable",
			Message:    fmt.Sprintf("PGDG Packages index returned HTTP %d (%s)", pStatus, pkgsURL),
			Suggestion: "Check PGDG repository availability or try again later.",
			Err:        domain.ErrUpstreamUnreachable,
		}
	}

	if int64(len(compBytes)) != wantSize {
		return nil, sigError("PGDG %s size mismatch (%d bytes, signed InRelease expects %d)", relPath, len(compBytes), wantSize)
	}
	sum := sha256.Sum256(compBytes)
	if got := hex.EncodeToString(sum[:]); got != wantHash {
		return nil, sigError("PGDG %s SHA-256 mismatch (%s, signed InRelease expects %s)", relPath, got, wantHash)
	}

	rawPkgs, err := decompressPackages(relPath, compBytes)
	if err != nil {
		return nil, &domain.RuntimeInstallError{
			Code:       "download_failed",
			Message:    fmt.Sprintf("decompress PGDG %s: %v", relPath, err),
			Suggestion: "Retry the runtime operation.",
			Err:        domain.ErrDownloadFailed,
		}
	}
	parsed := parsePackages(rawPkgs, base)

	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[string]cachedIndex{}
	}
	c.cache[key] = cachedIndex{at: c.now(), pkgs: parsed}
	c.mu.Unlock()
	return parsed, nil
}

func (c *PGDGClient) fetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(data)) > maxBytes {
		return nil, resp.StatusCode, fmt.Errorf("response exceeds %d bytes", maxBytes)
	}
	return data, resp.StatusCode, nil
}

func pickPackagesEntry(inRelease []byte, arch string) (relPath, shaHex string, size int64, ok bool) {
	candidates := []string{
		"main/binary-" + arch + "/Packages.gz",
		"main/binary-" + arch + "/Packages.bz2",
		"main/binary-" + arch + "/Packages",
	}
	entries := map[string]struct {
		sha  string
		size int64
	}{}
	inSHA256 := false
	sc := bufio.NewScanner(bytes.NewReader(inRelease))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inSHA256 = strings.TrimSpace(line) == "SHA256:"
			continue
		}
		if !inSHA256 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		sz, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || sz < 0 {
			continue
		}
		entries[fields[2]] = struct {
			sha  string
			size int64
		}{sha: strings.ToLower(fields[0]), size: sz}
	}
	for _, cand := range candidates {
		if e, found := entries[cand]; found {
			return cand, e.sha, e.size, true
		}
	}
	return "", "", 0, false
}

func decompressPackages(relPath string, data []byte) ([]byte, error) {
	const maxUncompressed = 128 << 20
	var r io.Reader
	switch {
	case strings.HasSuffix(relPath, ".gz"):
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer gr.Close()
		r = gr
	case strings.HasSuffix(relPath, ".bz2"):
		r = bzip2.NewReader(bytes.NewReader(data))
	default:
		return data, nil
	}
	out, err := io.ReadAll(io.LimitReader(r, maxUncompressed+1))
	if err != nil {
		return nil, err
	}
	if len(out) > maxUncompressed {
		return nil, fmt.Errorf("Packages index exceeds %d bytes", maxUncompressed)
	}
	return out, nil
}

func keepPGDGPackage(name string) bool {
	return name == "libpq5" ||
		name == "proj-data" ||
		strings.HasPrefix(name, "postgresql-") ||
		strings.HasPrefix(name, "libgeos") ||
		strings.HasPrefix(name, "libproj")
}

func parsePackages(data []byte, repoBase string) map[string][]debPkg {
	out := map[string][]debPkg{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var cur debPkg
	flush := func() {
		if cur.Package != "" && cur.Version != "" && cur.Filename != "" && len(cur.SHA256) == 64 && cur.Size > 0 {
			if keepPGDGPackage(cur.Package) {
				cur.Upstream = debUpstreamVersion(cur.Version)
				cur.RepoBase = repoBase
				out[cur.Package] = append(out[cur.Package], cur)
			}
		}
		cur = debPkg{}
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "Package":
			cur.Package = v
		case "Version":
			cur.Version = v
		case "Depends":
			cur.Depends = v
		case "Filename":
			cur.Filename = v
		case "SHA256":
			cur.SHA256 = strings.ToLower(v)
		case "Size":
			cur.Size, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	flush()
	return out
}

func debEpoch(v string) (int, string) {
	if ep, rest, ok := strings.Cut(v, ":"); ok && ep != "" {
		if n, err := strconv.Atoi(ep); err == nil {
			return n, rest
		}
	}
	return 0, v
}

func debRev(v string) (string, string) {
	if idx := strings.LastIndexByte(v, '-'); idx >= 0 {
		return v[:idx], v[idx+1:]
	}
	return v, ""
}

func debUpstreamVersion(v string) string {
	_, rest := debEpoch(v)
	up, _ := debRev(rest)
	return up
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func debCharOrder(b byte) int {
	if b == '~' {
		return -1
	}
	if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') {
		return int(b)
	}
	return int(b) + 256
}

func debPartCmp(a, b string) int {
	ia, ib := 0, 0
	for ia < len(a) || ib < len(b) {
		for (ia < len(a) && !isASCIIDigit(a[ia])) || (ib < len(b) && !isASCIIDigit(b[ib])) {
			ca, cb := 0, 0
			if ia < len(a) && !isASCIIDigit(a[ia]) {
				ca = debCharOrder(a[ia])
				ia++
			}
			if ib < len(b) && !isASCIIDigit(b[ib]) {
				cb = debCharOrder(b[ib])
				ib++
			}
			if ca != cb {
				if ca < cb {
					return -1
				}
				return 1
			}
		}
		ja, jb := ia, ib
		for ja < len(a) && isASCIIDigit(a[ja]) {
			ja++
		}
		for jb < len(b) && isASCIIDigit(b[jb]) {
			jb++
		}
		na := strings.TrimLeft(a[ia:ja], "0")
		nb := strings.TrimLeft(b[ib:jb], "0")
		if len(na) != len(nb) {
			if len(na) < len(nb) {
				return -1
			}
			return 1
		}
		if na != nb {
			if na < nb {
				return -1
			}
			return 1
		}
		ia, ib = ja, jb
	}
	return 0
}

// CompareDebVersions compares two Debian package versions per Debian Policy §5.6.12.
func CompareDebVersions(a, b string) int {
	ea, ra := debEpoch(a)
	eb, rb := debEpoch(b)
	if ea != eb {
		if ea < eb {
			return -1
		}
		return 1
	}
	ua, da := debRev(ra)
	ub, db := debRev(rb)
	if c := debPartCmp(ua, ub); c != 0 {
		return c
	}
	return debPartCmp(da, db)
}
