package fsutil_test

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/infrastructure/fsutil"
)

func TestWriteFresh_既存のシンボリックリンクを辿らず置き換える(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "victim")
	_ = os.WriteFile(target, []byte("keep"), 0o600)
	path := filepath.Join(dir, "env")
	_ = os.Symlink(target, path)

	if err := fsutil.WriteFresh(path, []byte("new"), 0o640); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "keep" {
		t.Errorf("link target was written: %q", got)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o640 {
		t.Errorf("path = %v, %v", info, err)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Errorf("content = %q", got)
	}
}

func TestWriteFresh_既存のファイルを作り直す(t *testing.T) {
	path := filepath.Join(t.TempDir(), "my.cnf")
	_ = os.WriteFile(path, []byte("old"), 0o600)
	if err := fsutil.WriteFresh(path, []byte("new"), 0o640); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Errorf("content = %q", got)
	}
}

func TestWriteFresh_書けなければ失敗する(t *testing.T) {
	if err := fsutil.WriteFresh(filepath.Join(t.TempDir(), "no", "dir", "f"), nil, 0o640); err == nil {
		t.Error("want error")
	}
	dir := filepath.Join(t.TempDir(), "d")
	_ = os.MkdirAll(filepath.Join(dir, "x"), 0o755)
	if err := fsutil.WriteFresh(dir, nil, 0o640); err == nil {
		t.Error("non-empty directory in the way: want error")
	}
}

func TestWriteFresh_残った一時ファイルは消せなければ失敗する(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	_ = os.MkdirAll(filepath.Join(path+".new", "x"), 0o755)
	if err := fsutil.WriteFresh(path, nil, 0o640); err == nil {
		t.Error("want error")
	}
}

func TestWriteFresh_書き込みに失敗したら一時ファイルを残さない(t *testing.T) {
	defer fsutil.SetWrite(func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") })()
	path := filepath.Join(t.TempDir(), "env")
	if err := fsutil.WriteFresh(path, []byte("x"), 0o640); err == nil {
		t.Fatal("want error")
	}
	for _, p := range []string{path, path + ".new"} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s remains", p)
		}
	}
}

func TestWithDumpReader_平文とgzipの両方を読みエラー時は失敗する(t *testing.T) {
	dir := t.TempDir()

	plain := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(plain, []byte("SELECT 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotPlain string
	if err := fsutil.WithDumpReader(plain, func(r io.Reader) error {
		b, err := io.ReadAll(r)
		gotPlain = string(b)
		return err
	}); err != nil || gotPlain != "SELECT 1;\n" {
		t.Fatalf("plain = (%q, %v)", gotPlain, err)
	}

	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	_, _ = zw.Write([]byte("SELECT 2;\n"))
	_ = zw.Close()
	gzPath := filepath.Join(dir, "dump.sql.gz")
	if err := os.WriteFile(gzPath, gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotGz string
	if err := fsutil.WithDumpReader(gzPath, func(r io.Reader) error {
		b, err := io.ReadAll(r)
		gotGz = string(b)
		return err
	}); err != nil || gotGz != "SELECT 2;\n" {
		t.Fatalf("gz = (%q, %v)", gotGz, err)
	}

	if err := fsutil.WithDumpReader(filepath.Join(dir, "missing.sql"), func(io.Reader) error { return nil }); err == nil {
		t.Error("missing file: want error")
	}

	badGz := filepath.Join(dir, "bad.sql.gz")
	if err := os.WriteFile(badGz, []byte("not-gzip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.WithDumpReader(badGz, func(io.Reader) error { return nil }); err == nil || !strings.Contains(err.Error(), badGz) {
		t.Errorf("bad gz = %v, want error wrapping path", err)
	}

	wantErr := errors.New("callback failed")
	for _, p := range []string{plain, gzPath} {
		if err := fsutil.WithDumpReader(p, func(io.Reader) error { return wantErr }); !errors.Is(err, wantErr) {
			t.Errorf("%s callback error = %v, want %v", p, err, wantErr)
		}
	}
}
