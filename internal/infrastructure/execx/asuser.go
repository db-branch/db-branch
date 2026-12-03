package execx

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/user"
	"strconv"
	"syscall"
)

// AsUser runs commands as the OS user User (and its primary group), with the
// supplementary groups of the calling process dropped. It is for clients that
// carry text an administrator or an outside source wrote (psql and mysql run
// SQL meta-commands that start programs): they must not run as root.
//
// The user is looked up on every call. If it cannot be found, or is root (or
// in group 0), the command is not run: there is no fallback to the calling
// user.
type AsUser struct {
	User string
	// Lookup resolves User (default: user.Lookup).
	Lookup func(name string) (*user.User, error)

	// noSetGroups leaves the supplementary groups alone. Only tests set it, to
	// run as the caller's own ids without privilege.
	noSetGroups bool
}

// Run executes name with args and returns its standard output.
func (a AsUser) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return a.RunInputEnv(ctx, nil, nil, name, args...)
}

// RunInput is Run with stdin connected to in.
func (a AsUser) RunInput(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	return a.RunInputEnv(ctx, nil, in, name, args...)
}

// RunInputEnv is RunInput with extra environment variables (NAME=value).
func (a AsUser) RunInputEnv(ctx context.Context, env []string, in io.Reader, name string, args ...string) ([]byte, error) {
	cred, err := a.credential()
	if err != nil {
		return nil, err
	}
	var stdout bytes.Buffer
	if err := (Runner{}).runDir(ctx, "", env, in, &stdout, cred, name, args...); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func (a AsUser) credential() (*syscall.Credential, error) {
	lookup := a.Lookup
	if lookup == nil {
		lookup = user.Lookup
	}
	u, err := lookup(a.User)
	if err != nil {
		return nil, fmt.Errorf("run as %s: %w", a.User, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("run as %s: uid %q: %w", a.User, u.Uid, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("run as %s: gid %q: %w", a.User, u.Gid, err)
	}
	if uid == 0 || gid == 0 {
		return nil, fmt.Errorf("run as %s: refusing to run as root (uid %d, gid %d)", a.User, uid, gid)
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), NoSetGroups: a.noSetGroups}, nil
}
