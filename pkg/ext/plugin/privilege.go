package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/db-branch/db-branch/pkg/ext"
)

const (
	// ServiceUser is the account of a module declared ext.PrivilegeService: the
	// database service user, which the database servers run as. A branch login
	// can reach it, so a module with a say in who may log in or what is audited
	// must not run as it (ptrace, a swapped socket): it is root or isolated.
	ServiceUser = "db-branch"

	// ServiceUserPrefix starts the account of a module declared as
	// ext.PrivilegeIsolated: prefix + the binary's name. It is not shared with
	// another module: one that handles what an administrator wrote must not be
	// a way into the others.
	ServiceUserPrefix = "db-branch-mod-"

	// ManifestSuffix is added to a module binary's name to get its manifest:
	// /usr/lib/db-branch/modules/proxysql.module.json for .../modules/proxysql.
	ManifestSuffix = ".module.json"

	maxModuleManifestBytes = 4 << 10
)

// moduleManifest is what the package installing a module writes next to its
// binary. The agent must know the account before it starts the process, and
// it does not run what the module says before then, so the choice cannot come
// from the handshake; the handshake (Info.Privilege) only checks it.
type moduleManifest struct {
	Privilege ext.Privilege `json:"privilege"`
}

// readPrivilege reads the manifest of the module name in the directory df, with
// the same trust checks as the binary. declared is false when there is no
// manifest: a module from before the manifest existed.
func (l loader) readPrivilege(df *os.File, dirPath, name string) (priv ext.Privilege, declared bool, err error) {
	file := name + ManifestSuffix
	path := dirPath + string(os.PathSeparator) + file
	fd, err := unix.Openat(int(df.Fd()), file, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return "", false, nil
	}
	if err != nil {
		return "", false, classifyOpenErr(path, &os.PathError{Op: "open", Path: path, Err: err})
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if err := l.checkTrustFile(path, fi, false, false); err != nil {
		return "", false, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxModuleManifestBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(data) > maxModuleManifestBytes {
		return "", false, fmt.Errorf("%s is larger than %d bytes", path, maxModuleManifestBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m moduleManifest
	if err := dec.Decode(&m); err != nil {
		return "", false, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", false, fmt.Errorf("%s: unexpected data after the manifest", path)
	}
	if !m.Privilege.Valid() {
		return "", false, fmt.Errorf("%s: privilege %q must be %q, %q or %q", path, m.Privilege, ext.PrivilegeRoot, ext.PrivilegeService, ext.PrivilegeIsolated)
	}
	return m.Privilege, true, nil
}

// credentialFor resolves the account a module of privilege priv runs as (not
// root). There is no fallback to root: a module that cannot get its account
// does not start.
func (l loader) credentialFor(priv ext.Privilege, name string, binaryPerm os.FileMode) (*syscall.Credential, error) {
	if binaryPerm&0o005 != 0o005 {
		return nil, fmt.Errorf("module %s runs as an unprivileged account, so its binary must be readable and executable by others (is %04o)", name, binaryPerm)
	}
	account := ServiceUser
	if priv == ext.PrivilegeIsolated {
		var err error
		if account, err = ServiceUserFor(name); err != nil {
			return nil, err
		}
	}
	cred, err := l.serviceCredential(account)
	if err != nil {
		return nil, fmt.Errorf("module %s is declared privilege %s, but it cannot be started as %s (it is not started as root instead): %w", name, priv, account, err)
	}
	return cred, nil
}

// serviceCredential resolves the account named user.
func (l loader) serviceCredential(user string) (*syscall.Credential, error) {
	if l.serviceCred != nil {
		return l.serviceCred(user)
	}
	return lookupCredential(user)
}

var serviceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,17}$`)

// ServiceUserFor is the account of the module whose binary is named module.
// The name is limited so the account name fits a Linux user name (32
// characters) and holds nothing that could be taken for another account.
func ServiceUserFor(module string) (string, error) {
	if !serviceNamePattern.MatchString(module) {
		return "", fmt.Errorf("a module run as a service account needs a binary name of 1 to 18 lower-case letters, digits or '-' (got %q)", module)
	}
	return ServiceUserPrefix + module, nil
}

// LookupCredential resolves the account name to the credential a module runs
// with: its uid and primary group, and no supplementary groups. Root is refused.
func LookupCredential(name string) (*syscall.Credential, error) { return lookupCredential(name) }

func lookupCredential(name string) (*syscall.Credential, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return nil, fmt.Errorf("account %s: %w", name, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("account %s: uid %q: %w", name, u.Uid, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("account %s: gid %q: %w", name, u.Gid, err)
	}
	if uid == 0 || gid == 0 {
		return nil, fmt.Errorf("account %s: refusing uid %d gid %d (root)", name, uid, gid)
	}
	// No Groups and NoSetGroups false: the process starts with no supplementary
	// groups, so it does not inherit the agent's (db-branch-admin, for one).
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
}
