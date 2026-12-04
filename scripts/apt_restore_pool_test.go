package scripts_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func runAptRestorePool(t *testing.T, url, outdir string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", filepath.Join(".", "apt-restore-pool.sh"), url, outdir)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestAptRestorePool_404のみ空として継続しUAを付与する(t *testing.T) {
	var seenUA atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA.Store(r.Header.Get("User-Agent"))
		http.NotFound(w, r)
	}))
	defer srv.Close()

	outDir := t.TempDir()
	out, err := runAptRestorePool(t, srv.URL, outDir, "APT_RESTORE_RETRY=0")
	if err != nil {
		t.Fatalf("expected 404 to succeed, got err=%v\n%s", err, out)
	}
	if !strings.Contains(out, "restored 0 files") {
		t.Errorf("unexpected output: %s", out)
	}
	ua, _ := seenUA.Load().(string)
	if !strings.Contains(ua, "db-branch-publish/") {
		t.Errorf("User-Agent = %q, want db-branch-publish/*", ua)
	}
}

func TestAptRestorePool_5xxや403や接続不可は非0終了する(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"500", http.StatusInternalServerError},
		{"503", http.StatusServiceUnavailable},
		{"403", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "binary-amd64/Packages") {
					w.WriteHeader(tc.status)
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			out, err := runAptRestorePool(t, srv.URL, t.TempDir(), "APT_RESTORE_RETRY=0")
			if err == nil {
				t.Fatalf("status %d: expected non-zero exit, got 0\n%s", tc.status, out)
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NewServeMux())
		url := srv.URL
		srv.Close()

		out, err := runAptRestorePool(t, url, t.TempDir(), "APT_RESTORE_RETRY=0")
		if err == nil {
			t.Fatalf("unreachable server: expected non-zero exit, got 0\n%s", out)
		}
	})
}

func TestAptRestorePool_200でプール取得とリトライとSHA256検証をする(t *testing.T) {
	payload := []byte("fake-deb-payload-v1\n")
	sumBytes := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sumBytes[:])
	pkgRel := "pool/main/d/db-branch/db-branch_1.0.0_amd64.deb"

	var idxHits atomic.Int32
	var pkgHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dists/stable/main/binary-amd64/Packages":
			if idxHits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, "Package: db-branch\nVersion: 1.0.0\nSHA256: %s\nFilename: %s\n\n", sumHex, pkgRel)
		case "/dists/stable/main/binary-arm64/Packages":
			http.NotFound(w, r)
		case "/" + pkgRel:
			if pkgHits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	outDir := t.TempDir()
	out, err := runAptRestorePool(t, srv.URL+"/", outDir, "APT_RESTORE_RETRY=1", "APT_RESTORE_RETRY_DELAY=0")
	if err != nil {
		t.Fatalf("restore failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "restored 1 files") {
		t.Errorf("output = %q, want restored 1 files", out)
	}
	got, err := os.ReadFile(filepath.Join(outDir, pkgRel))
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if string(got) != string(payload) {
		t.Errorf("payload mismatch: %q", got)
	}

	// Second run skips already-verified files.
	out2, err := runAptRestorePool(t, srv.URL, outDir, "APT_RESTORE_RETRY=0")
	if err != nil {
		t.Fatalf("second restore failed: %v\n%s", err, out2)
	}
	if !strings.Contains(out2, "restored 0 files") {
		t.Errorf("second output = %q, want restored 0 files", out2)
	}

	// Corrupt SHA256 fails without leaving destination file.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dists/stable/main/binary-amd64/Packages":
			fmt.Fprintf(w, "Package: db-branch\nVersion: 1.0.0\nFilename: %s\nSHA256: %s\n\n", pkgRel, strings.Repeat("0", 64))
		case "/dists/stable/main/binary-arm64/Packages":
			http.NotFound(w, r)
		case "/" + pkgRel:
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer badSrv.Close()

	badDir := t.TempDir()
	if out3, err := runAptRestorePool(t, badSrv.URL, badDir, "APT_RESTORE_RETRY=0"); err == nil {
		t.Fatalf("corrupt sha256: expected failure, got 0\n%s", out3)
	}
	if _, err := os.Stat(filepath.Join(badDir, pkgRel)); !os.IsNotExist(err) {
		t.Errorf("corrupt file should not be placed at destination: %v", err)
	}

	// Path traversal filename in index is rejected.
	travSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dists/stable/main/binary-amd64/Packages" {
			fmt.Fprintf(w, "Package: evil\nVersion: 1.0.0\nFilename: ../evil.deb\nSHA256: %s\n\n", sumHex)
			return
		}
		http.NotFound(w, r)
	}))
	defer travSrv.Close()

	if out4, err := runAptRestorePool(t, travSrv.URL, t.TempDir(), "APT_RESTORE_RETRY=0"); err == nil {
		t.Fatalf("path traversal filename: expected failure, got 0\n%s", out4)
	}
}

func TestAptRestorePool_提供終了のパッケージは取り込まず他は取り込む(t *testing.T) {
	keep := []byte("keep\n")
	keepSum := sha256.Sum256(keep)
	var fetchedDropped atomic.Bool
	index := ""
	for _, name := range []string{"db-branch-anon", "db-branch-greenmask", "db-branch-greenmask-mysql", "db-branch-masking", "db-branch-diff"} {
		// The checksum is wrong on purpose: a dropped package must not even be verified.
		index += fmt.Sprintf("Package: %s\nVersion: 0.2.7\nFilename: pool/main/x/%s/%s_0.2.7_amd64.deb\nSHA256: %s\n\n", name, name, name, strings.Repeat("0", 64))
	}
	index += fmt.Sprintf("Package: db-branch-audit\nVersion: 0.2.7\nFilename: pool/main/d/db-branch-audit/db-branch-audit_0.2.7_amd64.deb\nSHA256: %s\n\n", hex.EncodeToString(keepSum[:]))
	index += fmt.Sprintf("Package: db-branch-fsx\nVersion: 0.2.7\nFilename: pool/main/d/db-branch-fsx/db-branch-fsx_0.2.7_amd64.deb\nSHA256: %s\n\n", hex.EncodeToString(keepSum[:]))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/dists/stable/main/binary-amd64/Packages":
			fmt.Fprint(w, index)
		case strings.HasSuffix(r.URL.Path, "db-branch-audit_0.2.7_amd64.deb"),
			strings.HasSuffix(r.URL.Path, "db-branch-fsx_0.2.7_amd64.deb"):
			_, _ = w.Write(keep)
		case strings.HasSuffix(r.URL.Path, ".deb"):
			fetchedDropped.Store(true)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	outDir := t.TempDir()
	out, err := runAptRestorePool(t, srv.URL, outDir, "APT_RESTORE_RETRY=0")
	if err != nil {
		t.Fatalf("restore failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "restored 2 files") || fetchedDropped.Load() {
		t.Errorf("output = %q, dropped package fetched = %v", out, fetchedDropped.Load())
	}
	for _, rel := range []string{
		"pool/main/d/db-branch-audit/db-branch-audit_0.2.7_amd64.deb",
		"pool/main/d/db-branch-fsx/db-branch-fsx_0.2.7_amd64.deb",
	} {
		if _, err := os.Stat(filepath.Join(outDir, rel)); err != nil {
			t.Errorf("a package that is still offered (%s) was not restored: %v", rel, err)
		}
	}
}

func TestAptRestorePool_Package行を欠く不完全なstanzaを拒否する(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dists/stable/main/binary-amd64/Packages" {
			fmt.Fprint(w, "Version: 0.2.7\nFilename: pool/main/x/broken/broken_0.2.7_amd64.deb\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	out, err := runAptRestorePool(t, srv.URL, t.TempDir(), "APT_RESTORE_RETRY=0")
	if err == nil || !strings.Contains(out, "incomplete package stanza in index") {
		t.Fatalf("incomplete stanza without Package: got err=%v out=%q", err, out)
	}
}
