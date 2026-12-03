package fsutil_test

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/db-branch/db-branch/internal/infrastructure/fsutil"
)

// rec stands for the chown calls: it records which entries would be handed over
// (relative to the module directory), and can act in the middle of a walk.
type rec struct {
	calls []string
	// after runs after each recorded call (a module that is quick enough).
	after func(rel string)
	err   error
}

func (r *rec) add(kind, rel string) error {
	r.calls = append(r.calls, kind+":"+rel)
	if r.after != nil {
		r.after(rel)
	}
	return r.err
}
func (r *rec) Dir(rel string, _ int) error  { return r.add("dir", rel) }
func (r *rec) File(rel string, _ int) error { return r.add("file", rel) }

func (r *rec) sorted() []string {
	out := append([]string(nil), r.calls...)
	sort.Strings(out)
	return out
}

func ensure(t *testing.T, root, name string, uid int, c *rec) error {
	t.Helper()
	return fsutil.EnsureModuleDirWith(root, name, uid, os.Getgid(), c)
}

func TestEnsureModuleDir_ディレクトリを0700で作り_親は他のアカウントが辿れる(t *testing.T) {
	root := filepath.Join(t.TempDir(), "modules")
	if err := os.Mkdir(root, 0o700); err != nil { // as an older agent left it
		t.Fatal(err)
	}
	if err := fsutil.EnsureModuleDir(root, "audit", os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{root: 0o755, filepath.Join(root, "audit"): 0o700} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s = %v, %v; want %04o", path, fi, err, want)
		}
	}
}

func TestEnsureModuleDir_所有者の違うものだけを付け替え_最上位を先に締め出す(t *testing.T) {
	root := filepath.Join(t.TempDir(), "modules")
	dir := filepath.Join(root, "diff")
	if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "jobs", "a.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	var same rec
	if err := ensure(t, root, "diff", os.Getuid(), &same); err != nil || len(same.calls) != 0 {
		t.Errorf("already owned: err = %v, chowned %v", err, same.calls)
	}

	var other rec
	if err := ensure(t, root, "diff", os.Getuid()+1, &other); err != nil {
		t.Fatal(err)
	}
	want := []string{"dir:.", "dir:jobs", "file:jobs/a.json"}
	if got := other.calls; len(got) != 3 || got[0] != want[0] {
		t.Errorf("chowned %v, want %v with the directory itself first", got, want)
	}
	if got := other.sorted(); strings.Join(got, " ") != strings.Join([]string{"dir:.", "dir:jobs", "file:jobs/a.json"}, " ") {
		t.Errorf("chowned %v, want %v", got, want)
	}
}

func TestEnsureModuleDir_シンボリックリンクは辿らず付け替えもしない(t *testing.T) {
	// 攻撃: モジュールが DataDir の中に、root の持ち物を指すリンクを置く。
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "shadow"), []byte("root:x"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "modules")
	dir := filepath.Join(root, "x")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "shadow"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}

	var c rec
	if err := ensure(t, root, "x", os.Getuid()+1, &c); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.sorted(), " "); got != "dir:." {
		t.Errorf("chowned %q, want only the directory: links are left alone and never followed", got)
	}
}

func TestEnsureModuleDir_走査の途中でディレクトリをリンクにすり替えられても外へ出ない(t *testing.T) {
	// 攻撃: 付け替え中に、まだ見ていない兄弟のディレクトリを、外を指すリンクに替える。
	// (一覧の順序は決まっていないので、最初に処理したほうの兄弟を残し、もう一方を替える。)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "shadow"), []byte("root:x"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "modules")
	dir := filepath.Join(root, "x")
	for _, d := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, d, "inner"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	swapped := false
	c := &rec{after: func(rel string) {
		if swapped || rel == "." || strings.Contains(rel, "/") {
			return
		}
		swapped = true
		other := "a"
		if rel == "a" {
			other = "b"
		}
		_ = os.RemoveAll(filepath.Join(dir, other))
		_ = os.Symlink(outside, filepath.Join(dir, other))
	}}
	if err := ensure(t, root, "x", os.Getuid()+1, c); err != nil {
		t.Fatal(err)
	}
	if !swapped {
		t.Fatal("the swap did not happen")
	}
	for _, call := range c.calls {
		if strings.HasSuffix(call, "shadow") {
			t.Errorf("reached the outside file through the swapped link: %v", c.calls)
		}
	}
}

func TestEnsureModuleDir_外のファイルへのハードリンクがあれば付け替えず拒否する(t *testing.T) {
	// 攻撃: 他のアカウントのファイルへのハードリンクを置き、付け替えでその所有者を変えさせる。
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "modules")
	if err := os.MkdirAll(filepath.Join(root, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(root, "x", "hard")); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	var c rec
	if err := ensure(t, root, "x", os.Getuid()+1, &c); !errors.Is(err, fsutil.ErrUnsafeTree) {
		t.Fatalf("err = %v, want ErrUnsafeTree", err)
	}
	for _, call := range c.calls {
		if strings.Contains(call, "hard") {
			t.Errorf("the hard-linked file was chowned: %v", c.calls)
		}
	}
}

func TestEnsureModuleDir_ディレクトリ名がリンクならリンク先を付け替えず拒否する(t *testing.T) {
	real := t.TempDir()
	root := filepath.Join(t.TempDir(), "modules")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(root, "x")); err != nil {
		t.Fatal(err)
	}
	var c rec
	if err := ensure(t, root, "x", os.Getuid()+1, &c); !errors.Is(err, fsutil.ErrUnsafeTree) || len(c.calls) != 0 {
		t.Fatalf("err = %v, chowned %v; want ErrUnsafeTree and no chown", err, c.calls)
	}
}

func TestEnsureModuleDir_モジュール名として使えない名前は何も作らず拒否する(t *testing.T) {
	root := filepath.Join(t.TempDir(), "modules")
	for _, name := range []string{"", ".", "..", "a/b", "../x", "../../etc", "a\x00b", "/etc"} {
		var c rec
		if err := ensure(t, root, name, os.Getuid()+1, &c); !errors.Is(err, fsutil.ErrUnsafeTree) || len(c.calls) != 0 {
			t.Errorf("name %q: err = %v, chowned %v", name, err, c.calls)
		}
	}
	if _, err := os.Stat(root); err == nil {
		t.Error("a rejected name still created the parent")
	}
}

func TestEnsureModuleDir_付け替えの失敗を返す(t *testing.T) {
	root := filepath.Join(t.TempDir(), "modules")
	boom := errors.New("operation not permitted")
	if err := ensure(t, root, "x", os.Getuid()+1, &rec{err: boom}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	// 配下のファイルの失敗も返す。
	if err := os.WriteFile(filepath.Join(root, "x", "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &rec{}
	c.after = func(rel string) {
		if rel == "f" {
			c.err = boom
		}
	}
	if err := ensure(t, root, "x", os.Getuid()+1, c); !errors.Is(err, boom) {
		t.Fatalf("file: err = %v, want %v", err, boom)
	}
}

func TestEnsureModuleDir_親を作れなければ失敗する(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.EnsureModuleDir(filepath.Join(file, "modules"), "x", os.Getuid(), os.Getgid()); err == nil {
		t.Error("a parent under a regular file was accepted")
	}
	// 同名のファイルがあるとき、ディレクトリとしては開けない。
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.EnsureModuleDir(root, "x", os.Getuid(), os.Getgid()); !errors.Is(err, fsutil.ErrUnsafeTree) {
		t.Errorf("a regular file named like the module: err = %v, want ErrUnsafeTree", err)
	}
}

func TestEnsureDir_他人のディレクトリのモードは変えられず失敗する(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may change the mode of anything")
	}
	if err := fsutil.EnsureDirForTest("/usr", 0o755); err == nil {
		t.Error("changing the mode of /usr succeeded")
	}
}

func TestEnsureModuleDir_読めないサブディレクトリは失敗する(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	root := filepath.Join(t.TempDir(), "modules")
	sub := filepath.Join(root, "x", "locked")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
	if err := fsutil.EnsureModuleDir(root, "x", os.Getuid(), os.Getgid()); err == nil {
		t.Error("a directory that cannot be read was accepted")
	}
}

func TestEnsureModuleDir_走査の途中で消えたものは無視する(t *testing.T) {
	root := filepath.Join(t.TempDir(), "modules")
	dir := filepath.Join(root, "x")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := &rec{after: func(rel string) {
		if rel == "a" {
			_ = os.Remove(filepath.Join(dir, "b")) // listed, gone before it is looked at
		}
	}}
	if err := ensure(t, root, "x", os.Getuid()+1, c); err != nil {
		t.Fatalf("a file that vanished failed the walk: %v", err)
	}
}

func TestEnsureModuleDir_ファイルシステムをまたぐものは拒否する(t *testing.T) {
	if !fsutil.CrossesMountForTest(1, 2) || fsutil.CrossesMountForTest(7, 7) {
		t.Error("a different device must be refused, the same one accepted")
	}
}

func TestFdChowner_自分の所有物を自分に付け替えられる(t *testing.T) {
	// 権限なしで実行できる範囲で、実際の fchown 系の呼び出しを通す。
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	c := fsutil.ChownerForTest(os.Getuid(), os.Getgid())

	df, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer df.Close()
	if err := c.Dir(".", int(df.Fd())); err != nil {
		t.Errorf("Dir: %v", err)
	}
	ff, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	if err := c.File("f", int(ff.Fd())); err != nil {
		t.Errorf("File: %v", err)
	}
}

func TestEnsureModuleDir_どのシステムコールが失敗しても_止まるか_見失ったものとして扱う(t *testing.T) {
	// 木: x/{a (file), d/ (dir with f), l -> a}。各システムコールの n 回目を失敗させる。
	build := func(t *testing.T) string {
		root := filepath.Join(t.TempDir(), "modules")
		dir := filepath.Join(root, "x")
		if err := os.MkdirAll(filepath.Join(dir, "d"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"a", "d/f"} {
			if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("a", filepath.Join(dir, "l")); err != nil {
			t.Fatal(err)
		}
		return root
	}
	for _, kind := range []string{"open", "mkdirat", "openat", "fstat", "fstatat", "fchmod", "names"} {
		failed := 0
		for nth := 1; nth <= 12; nth++ {
			root := build(t)
			var calls int
			sys := fsutil.FailingSys(kind, nth, unix.EIO, &calls)
			err := fsutil.EnsureModuleDirSys(root, "x", os.Getuid()+1, os.Getgid(), &rec{}, sys)
			if calls >= nth {
				if !errors.Is(err, unix.EIO) && !errors.Is(err, fsutil.ErrUnsafeTree) {
					t.Errorf("%s call %d failed but err = %v", kind, nth, err)
				}
				failed++
			} else if err != nil {
				t.Errorf("%s: no call %d happened, yet err = %v", kind, nth, err)
			}
		}
		if failed == 0 {
			t.Errorf("%s was never called", kind)
		}
	}
}

func TestEnsureModuleDir_見失ったエントリは無視する(t *testing.T) {
	// 一覧にあって、開く前に消えたもの(ENOENT)は、失敗にしない。
	build := func(t *testing.T) string {
		root := filepath.Join(t.TempDir(), "modules")
		dir := filepath.Join(root, "x")
		if err := os.MkdirAll(filepath.Join(dir, "d"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return root
	}
	for _, kind := range []string{"openat", "fstatat"} {
		ignored := 0
		for nth := 1; nth <= 8; nth++ {
			var calls int
			sys := fsutil.FailingSys(kind, nth, unix.ENOENT, &calls)
			err := fsutil.EnsureModuleDirSys(build(t), "x", os.Getuid()+1, os.Getgid(), &rec{}, sys)
			if err == nil && calls >= nth {
				ignored++
			}
		}
		if ignored == 0 {
			t.Errorf("%s: a vanished entry was never ignored", kind)
		}
	}
}

func TestEnsureModuleDir_差し替えを検出する(t *testing.T) {
	// 付け替え中に、lstat した直後のファイル・ディレクトリを別の同種のものに替えられたら、拒否する。
	for _, kind := range []string{"file", "dir"} {
		root := filepath.Join(t.TempDir(), "modules")
		dir := filepath.Join(root, "x")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		mk := func(name string) {
			if kind == "dir" {
				_ = os.Mkdir(filepath.Join(dir, name), 0o700)
			} else {
				_ = os.WriteFile(filepath.Join(dir, name), nil, 0o600)
			}
		}
		mk("a")
		mk("b")
		swapped := false
		sys := fsutil.WrapFstatat(fsutil.RealSysForTest(), func(name string) {
			if swapped {
				return
			}
			swapped = true
			// The old one stays (renamed), so the new one cannot reuse its inode number.
			_ = os.Rename(filepath.Join(dir, name), filepath.Join(dir, name+".old"))
			mk(name)
		})
		err := fsutil.EnsureModuleDirSys(root, "x", os.Getuid()+1, os.Getgid(), &rec{}, sys)
		if !swapped {
			t.Fatalf("%s: the swap did not happen", kind)
		}
		if !errors.Is(err, fsutil.ErrUnsafeTree) {
			t.Errorf("%s: a replaced entry: err = %v, want ErrUnsafeTree", kind, err)
		}
	}
}

func TestEnsureModuleDir_配下のディレクトリの付け替えの失敗を返す(t *testing.T) {
	root := filepath.Join(t.TempDir(), "modules")
	if err := os.MkdirAll(filepath.Join(root, "x", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("operation not permitted")
	c := &rec{}
	c.after = func(rel string) {
		if rel == "." {
			c.err = boom // the top directory is handed over; the next one fails
		}
	}
	c.err = nil
	if err := ensure(t, root, "x", os.Getuid()+1, c); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}

func TestEnsureModuleDir_深すぎる木は拒否する(t *testing.T) {
	// 攻撃: 旧所有者が深い木を作り、agent の fd を使い切らせる。
	root := filepath.Join(t.TempDir(), "modules")
	deep := filepath.Join(root, "x")
	for i := 0; i < fsutil.MaxDepthForTest+2; i++ {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Skipf("path too long here: %v", err)
	}
	if err := ensure(t, root, "x", os.Getuid()+1, &rec{}); !errors.Is(err, fsutil.ErrUnsafeTree) {
		t.Fatalf("err = %v, want ErrUnsafeTree", err)
	}
}
