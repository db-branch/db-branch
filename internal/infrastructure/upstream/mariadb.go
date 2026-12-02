package upstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"errors"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/catalog"
)

const (
	DefaultMariaDBAPIBase     = "https://downloads.mariadb.org/rest-api/mariadb"
	DefaultMariaDBArchiveBase = "https://archive.mariadb.org"
)

// MariaDBSupportedLTS lists the currently maintained MariaDB LTS series (non-EOL).
var MariaDBSupportedLTS = []string{"10.11", "11.4", "11.8", "12.3"}

// SupportsMariaDBVersion reports whether ver belongs to an active MariaDB LTS series.
func SupportsMariaDBVersion(ver string) bool {
	maj, min, ok := parseMajorMinor(ver)
	if !ok {
		return false
	}
	return slices.Contains(MariaDBSupportedLTS, fmt.Sprintf("%d.%d", maj, min))
}

// MariaDBSeriesMatch reports whether ver matches a user-provided filter ("11.4", "11", "11.x", etc.).
func MariaDBSeriesMatch(ver, filter string) bool {
	if filter == "" {
		return true
	}
	f := strings.TrimSuffix(strings.TrimSpace(filter), ".x")
	if !strings.Contains(f, ".") {
		maj, _, ok := parseMajorMinor(ver)
		want, err := strconv.Atoi(f)
		return ok && err == nil && maj == want
	}
	return ver == f || strings.HasPrefix(ver, f+".")
}

// SupportedMariaDBSeriesMatch reports whether filter can match at least one active MariaDB LTS series.
func SupportedMariaDBSeriesMatch(filter string) bool {
	if filter == "" {
		return true
	}
	f := strings.TrimSuffix(strings.TrimSpace(filter), ".x")
	if !strings.Contains(f, ".") {
		for _, s := range MariaDBSupportedLTS {
			if strings.HasPrefix(s, f+".") {
				return true
			}
		}
		return false
	}
	return slices.Contains(MariaDBSupportedLTS, f)
}

func isPreGAMariaDBRelease(ver, releaseName string) bool {
	if strings.Contains(ver, "-") {
		return true
	}
	for _, tok := range strings.Fields(strings.ToLower(releaseName)) {
		switch tok {
		case "alpha", "beta", "preview", "rc":
			return true
		}
	}
	return false
}

// MariaDBClient queries MariaDB release metadata, verifies detached PGP
// signatures against archive.mariadb.org, and caches verified tarballs.
type MariaDBClient struct {
	APIBase         string
	ArchiveBase     string
	HTTP            *http.Client
	Keyring         openpgp.EntityList
	Fingerprints    []string
	SupportedSeries []string
	CacheDir        string
	TTL             time.Duration
	Now             func() time.Time

	mu    sync.Mutex
	cache map[string]mariadbSeriesCache
}

type mariadbSeriesCache struct {
	at       time.Time
	releases map[string]mariadbRelease
	versions []string
}

type mariadbRelease struct {
	Version  string
	Filename string
	SHA256   string
}

// NewMariaDBClient creates a MariaDBClient pinned to MariaDB's official release signing key.
func NewMariaDBClient(httpClient *http.Client, cacheDir string) (*MariaDBClient, error) {
	kr, err := MariaDBKeyring()
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = defaultMariaDBHTTPClient
	}
	return &MariaDBClient{
		APIBase:         DefaultMariaDBAPIBase,
		ArchiveBase:     DefaultMariaDBArchiveBase,
		HTTP:            httpClient,
		Keyring:         kr,
		Fingerprints:    []string{MariaDBFingerprint},
		SupportedSeries: append([]string(nil), MariaDBSupportedLTS...),
		CacheDir:        cacheDir,
		TTL:             15 * time.Minute,
	}, nil
}

func (c *MariaDBClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

var defaultMariaDBHTTPClient = &http.Client{
	Timeout: 2 * time.Hour,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("refusing non-https redirect")
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	},
}

func (c *MariaDBClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultMariaDBHTTPClient
}

func (c *MariaDBClient) apiBase() string {
	return strings.TrimRight(orDefault(c.APIBase, DefaultMariaDBAPIBase), "/")
}

func (c *MariaDBClient) archiveBase() string {
	return strings.TrimRight(orDefault(c.ArchiveBase, DefaultMariaDBArchiveBase), "/")
}

func (c *MariaDBClient) supportedSeries() []string {
	if len(c.SupportedSeries) > 0 {
		return c.SupportedSeries
	}
	return MariaDBSupportedLTS
}

// AvailableVersions lists supported MariaDB LTS versions published as x86_64 tarballs, newest first.
func (c *MariaDBClient) AvailableVersions(ctx context.Context, seriesFilter string) ([]string, error) {
	targetSeries, err := c.matchingSeries(seriesFilter)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var firstErr error
	for _, s := range targetSeries {
		data, err := c.loadSeries(ctx, s)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, v := range data.versions {
			if MariaDBSeriesMatch(v, seriesFilter) {
				seen[v] = true
			}
		}
	}
	if len(seen) == 0 && firstErr != nil {
		return nil, firstErr
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return catalog.NewerVersion(out[i], out[j]) })
	return out, nil
}

func (c *MariaDBClient) matchingSeries(seriesFilter string) ([]string, error) {
	seriesList := c.supportedSeries()
	if seriesFilter == "" {
		return seriesList, nil
	}
	var out []string
	for _, s := range seriesList {
		if MariaDBSeriesMatch(s+".0", seriesFilter) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, &domain.RuntimeInstallError{
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("MariaDB %s is outside supported LTS series (%s)", seriesFilter, strings.Join(seriesList, ", ")),
			Suggestion: "Choose one of the active MariaDB LTS series: " + strings.Join(seriesList, ", ") + ".",
			Err:        domain.ErrRuntimeNotFound,
		}
	}
	return out, nil
}

type mariadbAPIResponse struct {
	Releases map[string]struct {
		ReleaseName string `json:"release_name"`
		Files       []struct {
			FileName  string `json:"file_name"`
			Signature string `json:"signature"`
			Checksum  struct {
				SHA256Sum string `json:"sha256sum"`
			} `json:"checksum"`
		} `json:"files"`
	} `json:"releases"`
}

func (c *MariaDBClient) doGet(ctx context.Context, rawURL string, ref domain.RuntimeRef, errCode string, sentinel error, suggestion string) (*http.Response, error) {
	if !strings.HasPrefix(rawURL, "https://") {
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       errCode,
			Message:    fmt.Sprintf("refusing non-https URL %q", rawURL),
			Suggestion: suggestion,
			Err:        sentinel,
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "upstream_unreachable",
			Message:    fmt.Sprintf("GET %s: %v", rawURL, err),
			Suggestion: suggestion,
			Err:        domain.ErrUpstreamUnreachable,
		}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       errCode,
			Message:    fmt.Sprintf("GET %s returned HTTP %d", rawURL, resp.StatusCode),
			Suggestion: suggestion,
			Err:        sentinel,
		}
	}
	return resp, nil
}

func (c *MariaDBClient) loadSeries(ctx context.Context, series string) (mariadbSeriesCache, error) {
	c.mu.Lock()
	if c.cache != nil {
		if hit, ok := c.cache[series]; ok && c.TTL > 0 && c.now().Sub(hit.at) < c.TTL {
			c.mu.Unlock()
			return hit, nil
		}
	}
	c.mu.Unlock()

	url := c.apiBase() + "/" + series + "/"
	resp, err := c.doGet(ctx, url, domain.RuntimeRef{Engine: domain.MariaDB}, "upstream_unreachable", domain.ErrUpstreamUnreachable,
		"Check outbound HTTPS access from the leader node to downloads.mariadb.org and archive.mariadb.org, or use a built-in runtime.")
	if err != nil {
		return mariadbSeriesCache{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return mariadbSeriesCache{}, err
	}
	var parsed mariadbAPIResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return mariadbSeriesCache{}, fmt.Errorf("parse MariaDB catalog %s: %w", url, err)
	}

	releases := make(map[string]mariadbRelease)
	var versions []string
	for ver, rel := range parsed.Releases {
		if isPreGAMariaDBRelease(ver, rel.ReleaseName) {
			continue
		}
		if _, err := domain.ParseRuntimeRef("mariadb@" + ver); err != nil {
			continue
		}
		wantFile := fmt.Sprintf("mariadb-%s-linux-systemd-x86_64.tar.gz", ver)
		for _, f := range rel.Files {
			if f.FileName == wantFile && strings.TrimSpace(f.Signature) != "" {
				releases[ver] = mariadbRelease{
					Version:  ver,
					Filename: wantFile,
					SHA256:   strings.ToLower(strings.TrimSpace(f.Checksum.SHA256Sum)),
				}
				versions = append(versions, ver)
				break
			}
		}
	}
	sort.Slice(versions, func(i, j int) bool { return catalog.NewerVersion(versions[i], versions[j]) })
	entry := mariadbSeriesCache{at: c.now(), releases: releases, versions: versions}

	c.mu.Lock()
	if c.cache == nil {
		c.cache = make(map[string]mariadbSeriesCache)
	}
	c.cache[series] = entry
	c.mu.Unlock()
	return entry, nil
}

// Resolve resolves ref to a PGP- and SHA-256-verified MariaDB binary tarball artifact.
func (c *MariaDBClient) Resolve(ctx context.Context, ref domain.RuntimeRef, arch string) ([]domain.Artifact, error) {
	if arch != "amd64" {
		return nil, attachRef(&domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "unsupported_arch",
			Message:    fmt.Sprintf("MariaDB %s is published for x86_64 (amd64) only; %s is not supported", ref, arch),
			Suggestion: "Run MariaDB on amd64 nodes.",
			Err:        domain.ErrUnsupportedArch,
		}, ref, arch)
	}
	series := mysqlSeriesOf(ref.Version)
	if !slices.Contains(c.supportedSeries(), series) {
		return nil, attachRef(&domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s belongs to an unsupported or EOL MariaDB series (supported LTS: %s)", ref, strings.Join(c.supportedSeries(), ", ")),
			Suggestion: "Choose one of the active MariaDB LTS series (" + strings.Join(c.supportedSeries(), ", ") + ").",
			Err:        domain.ErrRuntimeNotFound,
		}, ref, arch)
	}

	data, err := c.loadSeries(ctx, series)
	if err != nil {
		return nil, attachRef(err, ref, arch)
	}
	rel, ok := data.releases[ref.Version]
	if !ok {
		return nil, attachRef(&domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "runtime_unavailable",
			Message:    fmt.Sprintf("%s has no GA linux-systemd-x86_64 tarball in MariaDB catalog", ref),
			Suggestion: "Check available versions with db-branch runtime available mariadb.",
			Err:        domain.ErrRuntimeNotFound,
		}, ref, arch)
	}

	shaHex, size, err := c.downloadAndVerify(ctx, ref, rel)
	if err != nil {
		return nil, attachRef(err, ref, arch)
	}
	return []domain.Artifact{{
		URL:    c.apiBase() + "/" + rel.Version + "/" + rel.Filename,
		SHA256: shaHex,
		Size:   size,
		Ref:    ref,
		Arch:   arch,
		Part:   0,
	}}, nil
}

func (c *MariaDBClient) fetchSignature(ctx context.Context, ref domain.RuntimeRef, rel mariadbRelease) ([]byte, error) {
	sigURL := fmt.Sprintf("%s/mariadb-%s/bintar-linux-systemd-x86_64/%s.asc", c.archiveBase(), rel.Version, rel.Filename)
	resp, err := c.doGet(ctx, sigURL, ref, "signature_invalid", domain.ErrSignatureInvalid, "Check outbound HTTPS access to archive.mariadb.org.")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func (c *MariaDBClient) downloadAndVerify(ctx context.Context, ref domain.RuntimeRef, rel mariadbRelease) (string, int64, error) {
	if c.CacheDir == "" {
		return "", 0, fmt.Errorf("CacheDir must be set to download %s", ref)
	}
	sigBytes, err := c.fetchSignature(ctx, ref, rel)
	if err != nil {
		return "", 0, err
	}
	tarURL := c.apiBase() + "/" + rel.Version + "/" + rel.Filename
	resp, err := c.doGet(ctx, tarURL, ref, "download_failed", domain.ErrDownloadFailed, "Check outbound HTTPS access from the leader node and retry.")
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if err := os.MkdirAll(c.CacheDir, 0o750); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(c.CacheDir, ".verify-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	hSHA := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hSHA), resp.Body)
	if copyErr != nil || (resp.ContentLength > 0 && n != resp.ContentLength) {
		tmp.Close()
		return "", 0, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "download_failed",
			Message:    fmt.Sprintf("download %s incomplete (%d/%d bytes): %v", tarURL, n, resp.ContentLength, copyErr),
			Suggestion: "Check network stability and retry the download.",
			Err:        domain.ErrDownloadFailed,
		}
	}
	shaHex := hex.EncodeToString(hSHA.Sum(nil))
	if rel.SHA256 != "" && shaHex != rel.SHA256 {
		tmp.Close()
		return "", 0, &domain.RuntimeInstallError{
			Runtime:    ref,
			Code:       "download_failed",
			Message:    fmt.Sprintf("download %s SHA-256 mismatch (got %s, upstream lists %s)", rel.Filename, shaHex, rel.SHA256),
			Suggestion: "Do not install corrupted archives; retry the download.",
			Err:        domain.ErrDownloadFailed,
		}
	}

	if _, err := VerifyDetachedArmored(c.Keyring, c.Fingerprints, tmp, sigBytes); err != nil {
		tmp.Close()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	dst := filepath.Join(c.CacheDir, shaHex)
	if err := os.Rename(tmpName, dst); err != nil {
		return "", 0, err
	}
	return shaHex, n, nil
}
