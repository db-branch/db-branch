package fsutil

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrUnsafeTree is returned for a module directory that cannot be handed to
// another account without risk: its name is not one path element, it is a link,
// it crosses into another file system, or it holds a file that is also reachable
// from somewhere else (a hard link).
var ErrUnsafeTree = errors.New("module directory is not safe to re-own")

// EnsureModuleDir makes root/name the private directory of a module on this
// node (/var/lib/db-branch/modules/<name>): mode 0700, owned by uid:gid, with
// everything inside it too. root only holds such directories and is made
// traversable (0755), so a module running as an unprivileged account can reach
// its own.
//
// It runs before the module's process starts, so that a module moved between
// root, the database service user and its own account finds its files owned by
// the account it will run as. The old owner may still be running (the database
// servers share the service user's uid) and can race the walk, so nothing is
// resolved by path: every step is relative to a directory it has open, links
// are never followed (a link is re-owned itself), the directory itself is
// handed over and locked to 0700 first, a file with another name elsewhere (a
// hard link planted to make root change someone else's file) is refused, and so
// is a directory on another file system.
func EnsureModuleDir(root, name string, uid, gid int) error {
	return ensureModuleDir(root, name, uid, gid, fdChowner{uid: uid, gid: gid}, realSys)
}

// sysCalls are the system calls of the walk, replaced in tests to fail any of them.
type sysCalls struct {
	open    func(path string, flags int, mode uint32) (int, error)
	mkdirat func(dirfd int, path string, mode uint32) error
	openat  func(dirfd int, path string, flags int, mode uint32) (int, error)
	fstat   func(fd int, st *unix.Stat_t) error
	fstatat func(dirfd int, path string, st *unix.Stat_t, flags int) error
	fchmod  func(fd int, mode uint32) error
	// names lists the directory open as fd and closes fd.
	names func(fd int) ([]string, error)
}

var realSys = sysCalls{
	open: unix.Open, mkdirat: unix.Mkdirat, openat: unix.Openat, fstat: unix.Fstat,
	fstatat: unix.Fstatat, fchmod: unix.Fchmod,
	names: func(fd int) ([]string, error) {
		f := os.NewFile(uintptr(fd), "") // owns fd now
		defer f.Close()
		return f.Readdirnames(-1)
	},
}

// chowner hands over what the walk has open (rel is the path inside the module
// directory, for messages and tests).
type chowner interface {
	Dir(rel string, fd int) error
	File(rel string, fd int) error
	// Link re-owns the entry name of the open directory dirfd itself, never what
	// it points to (a link, a socket, a device).
	Link(rel string, dirfd int, name string) error
}

type fdChowner struct{ uid, gid int }

func (c fdChowner) Dir(_ string, fd int) error  { return unix.Fchown(fd, c.uid, c.gid) }
func (c fdChowner) File(_ string, fd int) error { return unix.Fchown(fd, c.uid, c.gid) }
func (c fdChowner) Link(_ string, dirfd int, name string) error {
	return unix.Fchownat(dirfd, name, c.uid, c.gid, unix.AT_SYMLINK_NOFOLLOW)
}

func validModuleDirName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// ensureDir creates dir if needed and sets its mode, whatever the umask.
func ensureDir(dir string, mode os.FileMode) error {
	if err := os.MkdirAll(dir, mode); err != nil {
		return err
	}
	return os.Chmod(dir, mode)
}

func crossesMount(dev, rootDev uint64) bool { return dev != rootDev }

func ensureModuleDir(root, name string, uid, gid int, c chowner, sys sysCalls) error {
	if !validModuleDirName(name) {
		return fmt.Errorf("%w: %q is not a single directory name", ErrUnsafeTree, name)
	}
	if err := ensureDir(root, 0o755); err != nil {
		return err
	}
	rootFd, err := sys.open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: root, Err: err}
	}
	defer unix.Close(rootFd)
	if err := sys.mkdirat(rootFd, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return &os.PathError{Op: "mkdir", Path: root + "/" + name, Err: err}
	}
	fd, err := openDirAt(sys, rootFd, name)
	if err != nil {
		return fmt.Errorf("%w: %s/%s: %w", ErrUnsafeTree, root, name, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := sys.fstat(fd, &st); err != nil {
		return err
	}
	// Locked to its new owner before anything inside is looked at.
	if err := sys.fchmod(fd, 0o700); err != nil {
		return err
	}
	if err := reown(".", fd, &st, uid, gid, c.Dir); err != nil {
		return err
	}
	return walk(sys, fd, "", uint64(st.Dev), uid, gid, c)
}

// openDirAt opens the directory name of dirfd, refusing a link.
func openDirAt(sys sysCalls, dirfd int, name string) (int, error) {
	return sys.openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// reown hands the open fd to uid:gid unless it is theirs already.
func reown(rel string, fd int, st *unix.Stat_t, uid, gid int, hand func(rel string, fd int) error) error {
	if int(st.Uid) == uid && int(st.Gid) == gid {
		return nil
	}
	return hand(rel, fd)
}

// walk re-owns the entries of the open directory fd (rel is its path inside
// the module directory, "" for the top).
func walk(sys sysCalls, fd int, rel string, rootDev uint64, uid, gid int, c chowner) error {
	listing, err := sys.openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	names, err := sys.names(listing)
	if err != nil {
		return err
	}
	for _, name := range names {
		child := name
		if rel != "" {
			child = rel + "/" + name
		}
		var st unix.Stat_t
		if err := sys.fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) { // gone since the listing
				continue
			}
			return err
		}
		var err error
		switch uint32(st.Mode) & unix.S_IFMT {
		case unix.S_IFDIR:
			err = walkDir(sys, fd, name, child, &st, rootDev, uid, gid, c)
		case unix.S_IFREG:
			err = reownFile(sys, fd, name, child, &st, uid, gid, c)
		default: // a link, a socket, a device: the entry itself, never its target
			if int(st.Uid) != uid || int(st.Gid) != gid {
				err = c.Link(child, fd, name)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func walkDir(sys sysCalls, parent int, name, rel string, lst *unix.Stat_t, rootDev uint64, uid, gid int, c chowner) error {
	fd, err := openDirAt(sys, parent, name)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("%w: %s: %w", ErrUnsafeTree, rel, err) // swapped for a link, or not a directory any more
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := sys.fstat(fd, &st); err != nil {
		return err
	}
	if st.Ino != lst.Ino || st.Dev != lst.Dev {
		return fmt.Errorf("%w: %s was replaced while it was being re-owned", ErrUnsafeTree, rel)
	}
	if crossesMount(uint64(st.Dev), rootDev) {
		return fmt.Errorf("%w: %s is on another file system", ErrUnsafeTree, rel)
	}
	if err := reown(rel, fd, &st, uid, gid, c.Dir); err != nil {
		return err
	}
	return walk(sys, fd, rel, rootDev, uid, gid, c)
}

func reownFile(sys sysCalls, dirfd int, name, rel string, lst *unix.Stat_t, uid, gid int, c chowner) error {
	fd, err := sys.openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("%w: %s: %w", ErrUnsafeTree, rel, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := sys.fstat(fd, &st); err != nil {
		return err
	}
	if st.Ino != lst.Ino || st.Dev != lst.Dev || uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%w: %s was replaced while it was being re-owned", ErrUnsafeTree, rel)
	}
	if uint64(st.Nlink) > 1 {
		return fmt.Errorf("%w: %s has %d links", ErrUnsafeTree, rel, st.Nlink)
	}
	return reown(rel, fd, &st, uid, gid, c.File)
}
