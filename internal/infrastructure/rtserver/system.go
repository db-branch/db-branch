package rtserver

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/execx"
	"github.com/db-branch/db-branch/internal/infrastructure/rtunit"
)

// NewSystem is a Server for this node: real systemctl, drop-ins in systemd's
// runtime directory, directories made and handed over on the file system.
// dataDir is the agent's data directory (state under instances/, unpacked
// runtimes under runtimes/).
func NewSystem(engine domain.EngineSpec, p domain.RuntimeProvider, osUser, dataDir, bind string) *Server {
	return &Server{
		Engine: engine, Provider: p, Run: execx.Runner{}, Units: rtunit.Writer{}, User: osUser,
		Mkdir:       MakeDir,
		MkdirParent: MakeParentDir,
		Chown:       chownTo,
		OwnedBy:     ownedBy,
		StateRoot:   filepath.Join(dataDir, "instances"), RuntimeRoot: filepath.Join(dataDir, "runtimes"), RunRoot: rtunit.RunRoot,
		Bind: bind, StartTimeout: 2 * time.Minute, PollInterval: 200 * time.Millisecond,
	}
}

// chownTo gives path to the user and its primary group.
func chownTo(name, path string) error {
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return os.Chown(path, uid, gid)
}

// ownedBy reports whether path and its directory are both owned by the user.
func ownedBy(name, path string) bool {
	u, err := user.Lookup(name)
	if err != nil {
		return false
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return false
	}
	for _, p := range []string{path, filepath.Dir(path)} {
		fi, err := os.Stat(p)
		if err != nil {
			return false
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || uint64(st.Uid) != uid {
			return false
		}
	}
	return true
}

// MakeParentDir ensures a shared parent directory exists and is traversable
// (0755) without following symlinks, even under a restrictive umask or if
// previously created with 0750. Existing directories above path are left intact
// unless newly created.
func MakeParentDir(path string) error {
	path = filepath.Clean(path)
	if st, err := os.Lstat(path); err == nil {
		return chmodDirNoFollowStat(path, st, 0o755)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(path)
	if parent != path {
		if _, err := os.Lstat(parent); errors.Is(err, fs.ErrNotExist) {
			if err := MakeParentDir(parent); err != nil {
				return err
			}
		}
	}
	if err := os.Mkdir(path, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return chmodDirNoFollow(path, 0o755)
}

// MakeDir makes path with parents anyone can enter (the module runs as its own
// user and walks down to its directory) and the directory itself closed to others.
func MakeDir(path string) error {
	if err := MakeParentDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return chmodDirNoFollow(path, 0o750)
}

func chmodDirNoFollow(path string, mode fs.FileMode) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	return chmodDirNoFollowStat(path, st, mode)
}

func chmodDirNoFollowStat(path string, st fs.FileInfo, mode fs.FileMode) error {
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("%s is not a real directory", path)
	}
	return os.Chmod(path, mode)
}
