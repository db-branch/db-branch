package upstream_test

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
)

func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func TestMySQL_サポート対象外メジャーや存在しない版や非対応アーキを止める(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "mysql", now.Add(-time.Hour), 0)

	tarMin := []byte("fake-mysql-8.0.39-minimal-tarball")
	tarFull := []byte("fake-mysql-8.0.39-full-tarball")
	sigMin := detachSignArmoredTest(t, ent, tarMin, now)
	sigFull := detachSignArmoredTest(t, ent, tarFull, now)

	tar8046 := []byte("fake-mysql-8.0.46-minimal-tarball")
	sig8046 := detachSignArmoredTest(t, ent, tar8046, now)

	archivesIndexHTML := `<select id="version">
		<option value="26.10.0">26.10.0</option>
		<option value="9.7.0">9.7.0</option>
		<option value="8.4.11">8.4.11</option>
		<option value="8.2.0">8.2.0</option>
		<option value="8.0.39">8.0.39</option>
		<option value="5.7.44">5.7.44</option>
		<option value="5.6.51">5.6.51</option>
		<option value="5.5.62">5.5.62</option>
	</select>`

	downloadsIndexHTML := `<select id="version">
		<option value="9.7">9.7.4.1 LTS</option>
		<option value="8.4">8.4.13.1 LTS</option>
		<option value="8.0">8.0.46</option>
	</select>`

	downloads80HTML := fmt.Sprintf(`<table>
		<tr><td class="sub-text">(mysql-8.0.46-linux-glibc2.17-x86_64-minimal.tar.xz)</td>
		<td>MD5: <code class="md5">%s</code> | <a class="signature" href="/downloads/gpg/?file=mysql-8.0.46-linux-glibc2.17-x86_64-minimal.tar.xz&p=23">Signature</a></td></tr>
	</table>`, md5Hex(tar8046))

	archives8039HTML := fmt.Sprintf(`<table>
		<tr><td class="sub-text">(mysql-8.0.39-linux-glibc2.17-x86_64-minimal.tar.xz)</td>
		<td>MD5: <code class="md5">%s</code> | <a class="signature" href="/archives/gpg/?file=mysql-8.0.39-linux-glibc2.17-x86_64-minimal.tar.xz&p=23">Signature</a></td></tr>
		<tr><td class="sub-text">(mysql-8.0.39-linux-glibc2.28-x86_64.tar.xz)</td>
		<td>MD5: <code class="md5">%s</code> | <a class="signature" href="/archives/gpg/?file=mysql-8.0.39-linux-glibc2.28-x86_64.tar.xz&p=23">Signature</a></td></tr>
		<tr><td class="sub-text">(mysql-test-8.0.39-linux-glibc2.17-x86_64-minimal.tar.xz)</td></tr>
	</table>`, md5Hex(tarMin), md5Hex(tarFull))

	archives5744HTML := `<table>
		<tr><td class="sub-text">(mysql-5.7.44-linux-glibc2.12-x86_64.tar.gz)</td></tr>
	</table>`

	badSigMode := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/mysql/":
			_, _ = w.Write([]byte(downloadsIndexHTML))
		case "/downloads/mysql/8.0.html":
			_, _ = w.Write([]byte(downloads80HTML))
		case "/downloads/mysql/8.4.html", "/downloads/mysql/9.7.html":
			_, _ = w.Write([]byte(`<html></html>`))
		case "/downloads/gpg/":
			_, _ = w.Write(sig8046)
		case "/archives/community/":
			switch r.URL.Query().Get("version") {
			case "":
				_, _ = w.Write([]byte(archivesIndexHTML))
			case "8.0.39":
				_, _ = w.Write([]byte(archives8039HTML))
			case "5.7.44":
				_, _ = w.Write([]byte(archives5744HTML))
			default:
				_, _ = w.Write([]byte(`<html>no packages</html>`))
			}
		case "/archives/gpg/":
			if badSigMode {
				_, _ = w.Write(sigFull) // wrong signature for minimal tarball
				return
			}
			if strings.Contains(r.URL.Query().Get("file"), "minimal") {
				_, _ = w.Write(sigMin)
			} else {
				_, _ = w.Write(sigFull)
			}
		case "/Downloads/MySQL-8.0/mysql-8.0.46-linux-glibc2.17-x86_64-minimal.tar.xz":
			_, _ = w.Write(tar8046)
		case "/archives/mysql-8.0/mysql-8.0.39-linux-glibc2.17-x86_64-minimal.tar.xz":
			_, _ = w.Write(tarMin)
		case "/archives/mysql-8.0/mysql-8.0.39-linux-glibc2.28-x86_64.tar.xz":
			_, _ = w.Write(tarFull)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	client := &upstream.MySQLClient{
		DownloadsBase: srv.URL + "/downloads/mysql",
		ArchivesBase:  srv.URL + "/archives/community",
		WebBase:       srv.URL,
		CDNBase:       srv.URL,
		HTTP:          srv.Client(),
		Keyring:       openpgp.EntityList{ent},
		Fingerprints:  []string{fpr},
		CacheDir:      cacheDir,
		TTL:           10 * time.Minute,
		Now:           time.Now,
	}

	ctx := context.Background()

	// 1. AvailableVersions filters out 26.10.0, 8.2.0, 5.5.62
	vers, err := client.AvailableVersions(ctx, "")
	if err != nil {
		t.Fatalf("AvailableVersions: %v", err)
	}
	joined := strings.Join(vers, ",")
	for _, want := range []string{"9.7.4.1", "9.7.0", "8.4.13.1", "8.4.11", "8.0.46", "8.0.39", "5.7.44", "5.6.51"} {
		if !strings.Contains(joined, want) {
			t.Errorf("AvailableVersions = %v, missing %s", vers, want)
		}
	}
	for _, unwanted := range []string{"26.10.0", "8.2.0", "5.5.62"} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("AvailableVersions = %v, must exclude %s", vers, unwanted)
		}
	}

	// Filter by series 8.0
	v80, err := client.AvailableVersions(ctx, "8.0")
	if err != nil || len(v80) != 2 || v80[0] != "8.0.46" || v80[1] != "8.0.39" {
		t.Errorf("AvailableVersions(8.0) = %v %v", v80, err)
	}

	// 2. Resolve 8.0.39 on amd64 -> prefers -minimal and verifies .asc and caches into CacheDir/<sha256>
	arts, err := client.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64", "2.39")
	if err != nil {
		t.Fatalf("Resolve 8.0.39: %v", err)
	}
	if len(arts) != 1 || !strings.HasSuffix(arts[0].URL, "mysql-8.0.39-linux-glibc2.17-x86_64-minimal.tar.xz") {
		t.Fatalf("arts = %+v", arts)
	}
	if arts[0].SHA256 != sha256Hex(tarMin) || arts[0].Size != int64(len(tarMin)) {
		t.Errorf("sha/size mismatch: %+v", arts[0])
	}
	if _, err := os.Stat(filepath.Join(cacheDir, arts[0].SHA256)); err != nil {
		t.Errorf("expected cached verified file: %v", err)
	}

	// 3. Resolve active release 8.0.46 from Downloads
	arts46, err := client.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.46"}, "amd64", "2.39")
	if err != nil || len(arts46) != 1 || !strings.Contains(arts46[0].URL, "/Downloads/MySQL-8.0/") {
		t.Fatalf("Resolve 8.0.46 = %+v err=%v", arts46, err)
	}

	// 4. Unsupported arch (5.7.44 on arm64)
	_, err = client.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "5.7.44"}, "arm64", "2.39")
	if !errors.Is(err, domain.ErrUnsupportedArch) {
		t.Errorf("arm64 5.7.44 err = %v, want ErrUnsupportedArch", err)
	}

	// 5. Non-existent minor version
	_, err = client.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.99"}, "amd64", "2.39")
	if !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("8.0.99 err = %v, want ErrRuntimeNotFound", err)
	}

	// 6. Unsupported series (8.2.0 / 26.10.0)
	_, err = client.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.2.0"}, "amd64", "2.39")
	if !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("8.2.0 err = %v, want ErrRuntimeNotFound", err)
	}

	// 7. Signature mismatch stops before caching
	badSigMode = true
	_, err = client.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64", "2.39")
	if !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("bad sig err = %v, want ErrSignatureInvalid", err)
	}
	badSigMode = false

	// 8. Unreachable upstream
	srv.Close()
	_, err = client.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64", "2.39")
	if !errors.Is(err, domain.ErrUpstreamUnreachable) {
		t.Errorf("unreachable err = %v, want ErrUpstreamUnreachable", err)
	}
}

func TestMySQLSeries_メジャー単独フィルタも許容する(t *testing.T) {
	for _, s := range []string{"5", "8", "9", "9.x", "8.0", "8.4", "5.7"} {
		if !upstream.SupportedMySQLSeriesMatch(s) {
			t.Errorf("SupportedMySQLSeriesMatch(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"4", "6", "10", "8.2"} {
		if upstream.SupportedMySQLSeriesMatch(s) {
			t.Errorf("SupportedMySQLSeriesMatch(%q) = true, want false", s)
		}
	}
}
