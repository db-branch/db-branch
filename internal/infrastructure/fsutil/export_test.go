package fsutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// SetWrite replaces the write of WriteFresh and returns a function that restores it.
func SetWrite(w func(*os.File, []byte) (int, error)) (restore func()) {
	old := write
	write = w
	return func() { write = old }
}

// Test seams of EnsureModuleDir.
var (
	EnsureDirForTest    = ensureDir
	CrossesMountForTest = crossesMount
	EnsureModuleDirWith = func(root, name string, uid, gid int, c chowner) error {
		return ensureModuleDir(root, name, uid, gid, c, realSys)
	}
	ChownerForTest = func(uid, gid int) chowner { return fdChowner{uid: uid, gid: gid} }
)

// Chowner is what EnsureModuleDirWith hands entries to.
type Chowner = chowner

// SysCalls and its pieces let a test fail the Nth call of one system call.
type SysCalls = sysCalls

// FailingSys returns the real system calls, except that the nth (from 1) call
// of kind fails with err. calls counts every call of kind.
func FailingSys(kind string, nth int, err error, calls *int) SysCalls {
	s := realSys
	hit := func() bool { *calls++; return *calls == nth }
	switch kind {
	case "open":
		s.open = func(p string, f int, m uint32) (int, error) {
			if hit() {
				return -1, err
			}
			return realSys.open(p, f, m)
		}
	case "mkdirat":
		s.mkdirat = func(d int, p string, m uint32) error {
			if hit() {
				return err
			}
			return realSys.mkdirat(d, p, m)
		}
	case "openat":
		s.openat = func(d int, p string, f int, m uint32) (int, error) {
			if hit() {
				return -1, err
			}
			return realSys.openat(d, p, f, m)
		}
	case "fstat":
		s.fstat = func(fd int, st *unix.Stat_t) error {
			if hit() {
				return err
			}
			return realSys.fstat(fd, st)
		}
	case "fstatat":
		s.fstatat = func(d int, p string, st *unix.Stat_t, f int) error {
			if hit() {
				return err
			}
			return realSys.fstatat(d, p, st, f)
		}
	case "fchmod":
		s.fchmod = func(fd int, m uint32) error {
			if hit() {
				return err
			}
			return realSys.fchmod(fd, m)
		}
	case "names":
		s.names = func(fd int) ([]string, error) {
			if hit() {
				_ = unix.Close(fd) // names owns fd
				return nil, err
			}
			return realSys.names(fd)
		}
	}
	return s
}

// EnsureModuleDirSys is EnsureModuleDirWith with the given system calls.
func EnsureModuleDirSys(root, name string, uid, gid int, c chowner, s SysCalls) error {
	return ensureModuleDir(root, name, uid, gid, c, s)
}

// WrapFstatat runs before runs after each lstat of name, to act between the
// lstat and the open that follows it.
func WrapFstatat(s SysCalls, after func(name string)) SysCalls {
	inner := s.fstatat
	s.fstatat = func(d int, p string, st *unix.Stat_t, f int) error {
		err := inner(d, p, st, f)
		after(p)
		return err
	}
	return s
}

// RealSysForTest is the real system calls, to be wrapped.
func RealSysForTest() SysCalls { return realSys }

// MaxDepthForTest is the deepest tree EnsureModuleDir accepts.
const MaxDepthForTest = maxDepth
