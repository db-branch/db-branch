package fsutil_test

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/db-branch/db-branch/internal/infrastructure/fsutil"
)

type chowns struct{ paths []string }

func (c *chowns) chown(path string, _, _ int) error {
	c.paths = append(c.paths, path)
	return nil
}

func (c *chowns) names(root string) []string {
	var out []string
	for _, p := range c.paths {
		rel, _ := filepath.Rel(root, p)
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}

func TestEnsureModuleDir_ディレクトリを0700で作り_親は他のアカウントが辿れる(t *testing.T) {
	modules := filepath.Join(t.TempDir(), "modules")
	if err := os.Mkdir(modules, 0o700); err != nil { // as an older agent left it
		t.Fatal(err)
	}
	dir := filepath.Join(modules, "audit")

	var c chowns
	if err := fsutil.EnsureModuleDir(dir, os.Getuid(), os.Getgid(), c.chown); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{modules: 0o755, dir: 0o700} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s = %v, %v; want %04o", path, fi, err, want)
		}
	}
}

func TestEnsureModuleDir_所有者の違うものだけを付け替える(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "modules", "diff")
	if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "jobs", "a.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	var same chowns
	if err := fsutil.EnsureModuleDir(dir, os.Getuid(), os.Getgid(), same.chown); err != nil || len(same.paths) != 0 {
		t.Errorf("already owned: err = %v, chowned %v", err, same.paths)
	}

	var other chowns
	if err := fsutil.EnsureModuleDir(dir, os.Getuid()+1, os.Getgid(), other.chown); err != nil {
		t.Fatal(err)
	}
	want := []string{".", "jobs", "jobs/a.json"}
	if got := other.names(dir); len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("chowned %v, want %v", got, want)
	}
}

func TestEnsureModuleDir_シンボリックリンクは辿らずリンク自体を付け替える(t *testing.T) {
	// 攻撃: モジュールが DataDir の中に、root の持ち物を指すリンクを置く。
	outside := filepath.Join(t.TempDir(), "etc-shadow")
	if err := os.WriteFile(outside, []byte("root:x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "modules", "x")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}

	var c chowns
	if err := fsutil.EnsureModuleDir(dir, os.Getuid()+1, os.Getgid(), c.chown); err != nil {
		t.Fatal(err)
	}
	for _, p := range c.paths {
		if p == outside || filepath.Dir(p) == filepath.Dir(outside) {
			t.Errorf("chowned %s outside the module directory", p)
		}
	}
	if got := c.names(dir); len(got) != 3 || got[1] != "dirlink" || got[2] != "link" {
		t.Errorf("chowned %v, want the directory and the two links themselves", got)
	}
}

func TestEnsureModuleDir_外のファイルへのハードリンクがあれば付け替えず拒否する(t *testing.T) {
	// 攻撃: 他のアカウントのファイルへのハードリンクを置き、付け替えでその所有者を変えさせる。
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "modules", "x")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(dir, "hard")); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}

	var c chowns
	err := fsutil.EnsureModuleDir(dir, os.Getuid()+1, os.Getgid(), c.chown)
	if !errors.Is(err, fsutil.ErrUnsafeTree) {
		t.Fatalf("err = %v, want ErrUnsafeTree", err)
	}
	for _, p := range c.paths {
		if p == filepath.Join(dir, "hard") {
			t.Errorf("the hard-linked file was chowned")
		}
	}
}

func TestEnsureModuleDir_ディレクトリがシンボリックリンクなら拒否する(t *testing.T) {
	// 攻撃: modules/<name> 自体を別の場所へのリンクにして、そこを付け替えさせる。
	real := t.TempDir()
	modules := filepath.Join(t.TempDir(), "modules")
	if err := os.Mkdir(modules, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(modules, "x")
	if err := os.Symlink(real, dir); err != nil {
		t.Fatal(err)
	}
	var c chowns
	if err := fsutil.EnsureModuleDir(dir, os.Getuid()+1, os.Getgid(), c.chown); !errors.Is(err, fsutil.ErrUnsafeTree) || len(c.paths) != 0 {
		t.Fatalf("err = %v, chowned %v; want ErrUnsafeTree and no chown", err, c.paths)
	}
}

func TestEnsureModuleDir_付け替えの失敗を返す(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "modules", "x")
	boom := errors.New("operation not permitted")
	err := fsutil.EnsureModuleDir(dir, os.Getuid()+1, os.Getgid(), func(string, int, int) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}
