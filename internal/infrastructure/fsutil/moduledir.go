package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// ErrUnsafeTree is returned for a module directory that cannot be handed to
// another account without risk: the directory is a link, or holds a file that
// is also reachable from somewhere else (a hard link).
var ErrUnsafeTree = errors.New("module directory is not safe to re-own")

// EnsureModuleDir makes dir the private directory of a module on this node
// (/var/lib/db-branch/modules/<name>): mode 0700, owned by uid:gid, with
// everything inside it too. The parent only holds such directories and is made
// traversable (0755), so a module running as an unprivileged account can reach
// its own.
//
// It is called when the agent starts the module, so that a module moved
// between root and the service account finds its files owned by the account it
// now runs as. Nothing runs as the other account then, and links are never
// followed: a link is re-owned itself, a directory that is a link is refused,
// and a file with another name elsewhere (a hard link planted to make root
// change someone else's file) is refused. chown is os.Lchown unless a test
// replaces it.
func EnsureModuleDir(dir string, uid, gid int, chown func(path string, uid, gid int) error) error {
	if chown == nil {
		chown = os.Lchown
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(parent, 0o755); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symbolic link", ErrUnsafeTree, dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info() // lstat: a link is described, not followed
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%w: cannot read the owner of %s", ErrUnsafeTree, path)
		}
		if !fi.IsDir() && uint64(st.Nlink) > 1 {
			return fmt.Errorf("%w: %s has %d links", ErrUnsafeTree, path, st.Nlink)
		}
		if int(st.Uid) == uid && int(st.Gid) == gid {
			return nil
		}
		return chown(path, uid, gid)
	})
}
