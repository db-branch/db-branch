package upstream

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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
	DefaultMySQLDownloads = "https://dev.mysql.com/downloads/mysql"
	DefaultMySQLArchives  = "https://downloads.mysql.com/archives/community"
	DefaultMySQLWebBase   = "https://dev.mysql.com"
	DefaultMySQLArchWeb   = "https://downloads.mysql.com"
	DefaultMySQLCDN       = "https://cdn.mysql.com"
)

// SupportsMySQLVersion reports whether version belongs to a supported MySQL
// major/minor series (5.6, 5.7, 8.0, 8.4, 9.x).
func SupportsMySQLVersion(ver string) bool {
	major, minor, ok := parseMajorMinor(ver)
	if !ok {
		return false
	}
	if major == 9 {
		return true
	}
	switch fmt.Sprintf("%d.%d", major, minor) {
	case "5.6", "5.7", "8.0", "8.4":
		return true
	default:
		return false
	}
}

// MySQLSeriesMatch reports whether version matches a user-provided filter
// ("8.0", "9", "9.x", "9.6", etc.).
func MySQLSeriesMatch(ver, filter string) bool {
	if filter == "" {
		return true
	}
	filter = strings.TrimSuffix(strings.TrimSpace(filter), ".x")
	if !strings.Contains(filter, ".") {
		maj, _, ok := parseMajorMinor(ver)
		want, err := strconv.Atoi(filter)
		return ok && err == nil && maj == want
	}
	return ver == filter || strings.HasPrefix(ver, filter+".")
}

// SupportedMySQLSeriesMatch reports whether a series filter is supported.
func SupportedMySQLSeriesMatch(filter string) bool {
	if filter == "" {
		return true
	}
	f := strings.TrimSuffix(strings.TrimSpace(filter), ".x")
	if !strings.Contains(f, ".") {
		return f == "5" || f == "8" || f == "9"
	}
	return SupportsMySQLVersion(f + ".0")
}

func parseMajorMinor(ver string) (int, int, bool) {
	core, _, _ := strings.Cut(ver, "-")
	parts := strings.Split(core, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return maj, min, true
}

func mysqlSeriesOf(ver string) string {
	maj, min, ok := parseMajorMinor(ver)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d.%d", maj, min)
}

type mysqlIndexCache struct {
	at       time.Time
	versions []string
	active   map[string]string // full version -> series (on dev.mysql.com/downloads)
}

// MySQLClient discovers MySQL Community Server tarballs from dev.mysql.com and
// downloads.mysql.com/archives, verifies their .asc OpenPGP signatures against
// pinned Oracle MySQL Release Engineering keys, and caches verified tarballs.
type MySQLClient struct {
	DownloadsBase string
	ArchivesBase  string
	WebBase       string
	ArchivesWeb   string
	CDNBase       string
	HTTP          *http.Client
	Keyring       openpgp.EntityList
	Fingerprints  []string
	CacheDir      string
	TTL           time.Duration
	Now           func() time.Time

	mu    sync.Mutex
	cache mysqlIndexCache
}

// NewMySQLClient returns a MySQLClient using the pinned Oracle MySQL keys.
func NewMySQLClient(httpClient *http.Client, cacheDir string) (*MySQLClient, error) {
	kr, err := MySQLKeyring()
	if err != nil {
		return nil, err
	}
	return &MySQLClient{
		DownloadsBase: DefaultMySQLDownloads,
		ArchivesBase:  DefaultMySQLArchives,
		WebBase:       DefaultMySQLWebBase,
		ArchivesWeb:   DefaultMySQLArchWeb,
		CDNBase:       DefaultMySQLCDN,
		HTTP:          httpClient,
		Keyring:       kr,
		Fingerprints:  append([]string(nil), MySQLFingerprints...),
		CacheDir:      cacheDir,
		TTL:           10 * time.Minute,
		Now:           time.Now,
	}, nil
}

func (c *MySQLClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *MySQLClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *MySQLClient) downloadsBase() string { return strings.TrimRight(orDefault(c.DownloadsBase, DefaultMySQLDownloads), "/") }
func (c *MySQLClient) archivesBase() string  { return strings.TrimRight(orDefault(c.ArchivesBase, DefaultMySQLArchives), "/") }
func (c *MySQLClient) webBase() string       { return strings.TrimRight(orDefault(c.WebBase, DefaultMySQLWebBase), "/") }
func (c *MySQLClient) archivesWeb() string   { return strings.TrimRight(orDefault(orDefault(c.ArchivesWeb, c.WebBase), DefaultMySQLArchWeb), "/") }
func (c *MySQLClient) cdnBase() string       { return strings.TrimRight(orDefault(c.CDNBase, DefaultMySQLCDN), "/") }

var (
	reDownloadsSeries = regexp.MustCompile(`<option[^>]+value="([0-9]+\.[0-9]+)"[^>]*>\s*([0-9]+(?:\.[0-9]+){1,3})`)
	reArchiveOption   = regexp.MustCompile(`<option[^>]+value="([0-9]+(?:\.[0-9]+){1,3})"`)
	reTarballName     = regexp.MustCompile(`mysql-([0-9]+(?:\.[0-9]+){1,3})-linux-glibc([0-9]+\.[0-9]+)-(x86_64|aarch64|i686)(-minimal)?\.(tar\.xz|tar\.gz)`)
	reMD5             = regexp.MustCompile(`MD5:\s*<code[^>]*>([0-9a-fA-F]{32})</code>`)
	reSigHref         = regexp.MustCompile(`class="signature"[^>]*href="([^"]+)"|href="([^"]*(?:/downloads/gpg/|/archives/gpg/)[^"]*)"`)
)

// AvailableVersions lists supported MySQL versions from Downloads + Archives, newest first.
func (c *MySQLClient) AvailableVersions(ctx context.Context, seriesFilter string) ([]string, error) {
	if seriesFilter != "" && !SupportedMySQLSeriesMatch(seriesFilter) {
		return nil, &domain.RuntimeInstallError{
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("MySQL %s is outside supported series (5.6, 5.7, 8.0, 8.4, 9.x)", seriesFilter),
			Suggestion: "Choose one of the supported MySQL series: 5.6, 5.7, 8.0, 8.4, or 9.x.",
			Err:        domain.ErrRuntimeNotFound,
		}
	}
	idx, err := c.loadVersionIndex(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, v := range idx.versions {
		if MySQLSeriesMatch(v, seriesFilter) {
			out = append(out, v)
		}
	}
	return out, nil
}

func (c *MySQLClient) loadVersionIndex(ctx context.Context) (mysqlIndexCache, error) {
	c.mu.Lock()
	if len(c.cache.versions) > 0 && c.TTL > 0 && c.now().Sub(c.cache.at) < c.TTL {
		hit := c.cache
		c.mu.Unlock()
		return hit, nil
	}
	c.mu.Unlock()

	active := map[string]string{}
	seen := map[string]bool{}

	dlHTML, errDL := c.fetchHTML(ctx, c.downloadsBase()+"/?os=2")
	if errDL == nil {
		for _, m := range reDownloadsSeries.FindAllStringSubmatch(dlHTML, -1) {
			series, ver := m[1], m[2]
			if SupportsMySQLVersion(ver) {
				if _, err := domain.ParseRuntimeRef("mysql@" + ver); err == nil {
					active[ver] = series
					seen[ver] = true
				}
			}
		}
	}

	archHTML, errArch := c.fetchHTML(ctx, c.archivesBase()+"/")
	if errArch == nil {
		for _, m := range reArchiveOption.FindAllStringSubmatch(archHTML, -1) {
			ver := m[1]
			if SupportsMySQLVersion(ver) {
				if _, err := domain.ParseRuntimeRef("mysql@" + ver); err == nil {
					seen[ver] = true
				}
			}
		}
	}

	if errDL != nil && errArch != nil {
		return mysqlIndexCache{}, &domain.RuntimeInstallError{
			Code:       "upstream_unreachable",
			Message:    fmt.Sprintf("cannot reach MySQL upstream repositories: %v", errDL),
			Suggestion: "Check outbound HTTPS access from the leader node to dev.mysql.com and downloads.mysql.com, or use a built-in runtime.",
			Err:        domain.ErrUpstreamUnreachable,
		}
	}

	versions := make([]string, 0, len(seen))
	for v := range seen {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return catalog.NewerVersion(versions[i], versions[j]) })

	res := mysqlIndexCache{at: c.now(), versions: versions, active: active}
	c.mu.Lock()
	c.cache = res
	c.mu.Unlock()
	return res, nil
}

type mysqlCandidate struct {
	Filename string
	Version  string
	GLIBC    string
	ArchTag  string
	Minimal  bool
	Ext      string
	URL      string
	SigURL   string
	MD5      string
}

// Resolve selects the best Linux Generic tarball for ref on arch, downloads
// and verifies its .asc signature against Oracle's pinned MySQL keys, stores
// the verified file in CacheDir/<sha256>, and returns the pinned Artifact.
func (c *MySQLClient) Resolve(ctx context.Context, ref domain.RuntimeRef, arch, hostMaxGLIBC string) ([]domain.Artifact, error) {
	if ref.Engine != domain.MySQL {
		return nil, fmt.Errorf("%s: %w", ref, domain.ErrRuntimeNotFound)
	}
	if !SupportsMySQLVersion(ref.Version) {
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s is outside supported MySQL series (5.6, 5.7, 8.0, 8.4, 9.x)", ref),
			Suggestion: "Choose a version in MySQL 5.6, 5.7, 8.0, 8.4, or 9.x, or run `db-branch runtime available mysql`.",
			Err:        domain.ErrRuntimeNotFound,
		}
	}
	wantTag, ok := mysqlArchTag(arch)
	if !ok {
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s: architecture %q is not supported by MySQL generic Linux builds", ref, arch),
			Suggestion: "Use an amd64 or arm64 node.",
			Err:        domain.ErrUnsupportedArch,
		}
	}

	idx, err := c.loadVersionIndex(ctx)
	if err != nil {
		return nil, attachRef(err, ref, "")
	}

	var candidates []mysqlCandidate
	series := mysqlSeriesOf(ref.Version)
	if activeSeries, isActive := idx.active[ref.Version]; isActive {
		pageURL := fmt.Sprintf("%s/%s.html?os=2", c.downloadsBase(), activeSeries)
		pageHTML, err := c.fetchHTML(ctx, pageURL)
		if err != nil {
			return nil, attachRef(err, ref, "")
		}
		candidates = parseMySQLCandidates(pageHTML, ref.Version, c.cdnBase()+"/Downloads/MySQL-"+series, c.webBase())
	}
	if len(candidates) == 0 {
		pageURL := fmt.Sprintf("%s/?version=%s&os=2", c.archivesBase(), ref.Version)
		pageHTML, err := c.fetchHTML(ctx, pageURL)
		if err != nil {
			return nil, attachRef(err, ref, "")
		}
		candidates = parseMySQLCandidates(pageHTML, ref.Version, c.cdnBase()+"/archives/mysql-"+series, c.archivesWeb())
	}
	if len(candidates) == 0 {
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s was not found in MySQL upstream releases (Downloads or Archives)", ref),
			Suggestion: fmt.Sprintf("Run `db-branch runtime available mysql %s` to see available versions.", series),
			Err:        domain.ErrRuntimeNotFound,
		}
	}

	var matching []mysqlCandidate
	otherArchs := map[string]bool{}
	for _, cand := range candidates {
		if cand.ArchTag == wantTag {
			matching = append(matching, cand)
		} else if cand.ArchTag != "i686" {
			otherArchs[cand.ArchTag] = true
		}
	}
	if len(matching) == 0 {
		avail := make([]string, 0, len(otherArchs))
		for a := range otherArchs {
			avail = append(avail, a)
		}
		sort.Strings(avail)
		if len(avail) == 0 {
			avail = []string{"x86_64"}
		}
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s is not published for %s (upstream provides %s only)", ref, arch, strings.Join(avail, ", ")),
			Suggestion: "Choose a version that offers a build for " + arch + " (e.g. MySQL 8.0.31+, 8.4, or 9.x).",
			Err:        domain.ErrUnsupportedArch,
		}
	}

	rankMySQLCandidates(matching, hostMaxGLIBC)
	best := matching[0]

	shaHex, size, err := c.downloadAndVerify(ctx, ref, best)
	if err != nil {
		return nil, err
	}
	return []domain.Artifact{{
		URL:    best.URL,
		SHA256: shaHex,
		Size:   size,
		Ref:    ref,
		Arch:   arch,
		Part:   0,
	}}, nil
}

func mysqlArchTag(arch string) (string, bool) {
	switch arch {
	case "amd64":
		return "x86_64", true
	case "arm64":
		return "aarch64", true
	default:
		return "", false
	}
}

func parseMySQLCandidates(pageHTML, wantVer, cdnDir, webRoot string) []mysqlCandidate {
	locs := reTarballName.FindAllStringSubmatchIndex(pageHTML, -1)
	seen := map[string]bool{}
	var out []mysqlCandidate
	for i, loc := range locs {
		filename := pageHTML[loc[0]:loc[1]]
		if seen[filename] {
			continue
		}
		ver := pageHTML[loc[2]:loc[3]]
		if ver != wantVer {
			continue
		}
		seen[filename] = true
		// Inspect the snippet right after filename up to the next distinct tarball or 1500 bytes.
		end := min(len(pageHTML), loc[1]+1500)
		for j := i + 1; j < len(locs) && locs[j][0] < end; j++ {
			if pageHTML[locs[j][0]:locs[j][1]] != filename {
				end = locs[j][0]
				break
			}
		}
		snippet := pageHTML[loc[1]:end]

		var md5Str string
		if m := reMD5.FindStringSubmatch(snippet); m != nil {
			md5Str = strings.ToLower(m[1])
		}
		tarURL := cdnDir + "/" + filename
		sigURL := tarURL + ".asc"
		if sm := reSigHref.FindStringSubmatch(snippet); sm != nil {
			href := sm[1]
			if href == "" {
				href = sm[2]
			}
			href = html.UnescapeString(href)
			switch {
			case strings.HasPrefix(href, "https://"):
				sigURL = href
			case strings.HasPrefix(href, "/"):
				sigURL = webRoot + href
			}
		}

		out = append(out, mysqlCandidate{
			Filename: filename,
			Version:  ver,
			GLIBC:    pageHTML[loc[4]:loc[5]],
			ArchTag:  pageHTML[loc[6]:loc[7]],
			Minimal:  loc[8] != -1,
			Ext:      pageHTML[loc[10]:loc[11]],
			URL:      tarURL,
			SigURL:   sigURL,
			MD5:      md5Str,
		})
	}
	return out
}

func rankMySQLCandidates(cands []mysqlCandidate, hostGLIBC string) {
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if hostGLIBC != "" {
			ca := compareDottedNumeric(a.GLIBC, hostGLIBC) <= 0
			cb := compareDottedNumeric(b.GLIBC, hostGLIBC) <= 0
			if ca != cb {
				return ca
			}
		}
		if a.Minimal != b.Minimal {
			return a.Minimal
		}
		axz := a.Ext == "tar.xz"
		bxz := b.Ext == "tar.xz"
		if axz != bxz {
			return axz
		}
		return compareDottedNumeric(a.GLIBC, b.GLIBC) > 0
	})
}

func compareDottedNumeric(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var na, nb int
		if i < len(pa) {
			na, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			nb, _ = strconv.Atoi(pb[i])
		}
		if na != nb {
			if na < nb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func (c *MySQLClient) fetchHTML(ctx context.Context, rawURL string) (string, error) {
	if !strings.HasPrefix(rawURL, "https://") {
		return "", fmt.Errorf("refusing non-https url %q", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", &domain.RuntimeInstallError{
			Code:       "upstream_unreachable",
			Message:    fmt.Sprintf("cannot reach MySQL upstream (%s): %v", rawURL, err),
			Suggestion: "Check outbound HTTPS access from the leader node to dev.mysql.com and downloads.mysql.com.",
			Err:        domain.ErrUpstreamUnreachable,
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", &domain.RuntimeInstallError{
			Code:       "upstream_unreachable",
			Message:    fmt.Sprintf("MySQL upstream returned HTTP %d for %s", resp.StatusCode, rawURL),
			Suggestion: "Check version availability or try again later.",
			Err:        domain.ErrUpstreamUnreachable,
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", &domain.RuntimeInstallError{
			Code:       "upstream_unreachable",
			Message:    fmt.Sprintf("reading MySQL upstream page %s: %v", rawURL, err),
			Suggestion: "Retry the operation.",
			Err:        domain.ErrUpstreamUnreachable,
		}
	}
	return string(body), nil
}

func (c *MySQLClient) fetchSignature(ctx context.Context, cand mysqlCandidate) ([]byte, error) {
	urls := []string{cand.SigURL}
	if fallback := cand.URL + ".asc"; fallback != cand.SigURL {
		urls = append(urls, fallback)
	}
	var lastErr error
	for _, u := range urls {
		if !strings.HasPrefix(u, "https://") {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := c.httpClient().Do(req)
		if err != nil {
			lastErr = &domain.RuntimeInstallError{
				Runtime:    domain.RuntimeRef{Engine: domain.MySQL, Version: cand.Version},
				Code:       "upstream_unreachable",
				Message:    fmt.Sprintf("cannot fetch PGP signature %s: %v", u, err),
				Suggestion: "Check outbound HTTPS access from the leader node.",
				Err:        domain.ErrUpstreamUnreachable,
			}
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			lastErr = sigError("PGP signature %s returned HTTP %d", u, resp.StatusCode)
			continue
		}
		if rerr != nil {
			lastErr = rerr
			continue
		}
		return body, nil
	}
	if lastErr == nil {
		return nil, sigError("no PGP signature URL available for %s", cand.Filename)
	}
	return nil, lastErr
}

func (c *MySQLClient) downloadAndVerify(ctx context.Context, ref domain.RuntimeRef, cand mysqlCandidate) (string, int64, error) {
	if !strings.HasPrefix(cand.URL, "https://") {
		return "", 0, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "download_failed",
			Message:    fmt.Sprintf("refusing non-https download URL %q", cand.URL),
			Suggestion: "Verify upstream configuration.",
			Err:        domain.ErrDownloadFailed,
		}
	}
	sigBytes, err := c.fetchSignature(ctx, cand)
	if err != nil {
		return "", 0, attachRef(err, ref, "")
	}
	if err := os.MkdirAll(c.CacheDir, 0o750); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(c.CacheDir, ".verify-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cand.URL, nil)
	if err != nil {
		tmp.Close()
		return "", 0, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		tmp.Close()
		return "", 0, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "download_failed",
			Message:    fmt.Sprintf("download %s: %v", cand.URL, err),
			Suggestion: "Check outbound HTTPS access from the leader node and retry.",
			Err:        domain.ErrDownloadFailed,
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		tmp.Close()
		return "", 0, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "download_failed",
			Message:    fmt.Sprintf("download %s returned HTTP %d", cand.URL, resp.StatusCode),
			Suggestion: "Retry later or choose another version.",
			Err:        domain.ErrDownloadFailed,
		}
	}

	hSHA := sha256.New()
	hMD5 := md5.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hSHA, hMD5), resp.Body)
	if copyErr != nil {
		tmp.Close()
		return "", 0, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "download_failed",
			Message:    fmt.Sprintf("download %s interrupted: %v", cand.URL, copyErr),
			Suggestion: "Check network stability and retry.",
			Err:        domain.ErrDownloadFailed,
		}
	}
	if resp.ContentLength > 0 && n != resp.ContentLength {
		tmp.Close()
		return "", 0, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "download_failed",
			Message:    fmt.Sprintf("download %s truncated: got %d bytes, want %d", cand.URL, n, resp.ContentLength),
			Suggestion: "Retry the download.",
			Err:        domain.ErrDownloadFailed,
		}
	}
	if cand.MD5 != "" {
		if gotMD5 := hex.EncodeToString(hMD5.Sum(nil)); gotMD5 != cand.MD5 {
			tmp.Close()
			return "", 0, &domain.RuntimeInstallError{
				Runtime:    ref,
				Code:       "download_failed",
				Message:    fmt.Sprintf("download %s MD5 mismatch (got %s, upstream lists %s)", cand.Filename, gotMD5, cand.MD5),
				Suggestion: "Do not install corrupted archives; retry the download.",
				Err:        domain.ErrDownloadFailed,
			}
		}
	}

	if _, err := VerifyDetachedArmored(c.Keyring, c.Fingerprints, tmp, sigBytes); err != nil {
		tmp.Close()
		return "", 0, attachRef(err, ref, "")
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}

	shaHex := hex.EncodeToString(hSHA.Sum(nil))
	dst := filepath.Join(c.CacheDir, shaHex)
	if err := os.Rename(tmpName, dst); err != nil {
		return "", 0, err
	}
	return shaHex, n, nil
}
