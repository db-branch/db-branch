package plugin

import (
	"io/fs"
	"log/slog"
	"syscall"
)

// LoadForTest runs Load with a custom trust root and file ownership check so
// tests can run as non-root inside temporary directories without mutating
// package-level state.
func LoadForTest(dir, trustRoot string, ownerOf func(fs.FileInfo) (uint32, bool), log *slog.Logger) ([]*Loaded, error) {
	return (loader{trustRoot: trustRoot, ownerOf: ownerOf}).load(dir, log)
}

// LoadForTestAs is LoadForTest with the service account's credential supplied
// by the test (a test cannot become another user without privilege).
func LoadForTestAs(dir, trustRoot string, ownerOf func(fs.FileInfo) (uint32, bool), serviceCred func(user string) (*syscall.Credential, error), log *slog.Logger) ([]*Loaded, error) {
	return (loader{trustRoot: trustRoot, ownerOf: ownerOf, serviceCred: serviceCred}).load(dir, log)
}

// LoadForTestWith is LoadForTestAs with the hook that prepares a module's
// directory before its process starts.
func LoadForTestWith(dir, trustRoot string, ownerOf func(fs.FileInfo) (uint32, bool), serviceCred func(user string) (*syscall.Credential, error), prepare func(name string, cred *syscall.Credential) error, log *slog.Logger) ([]*Loaded, error) {
	return (loader{trustRoot: trustRoot, ownerOf: ownerOf, serviceCred: serviceCred, prepareDir: prepare}).load(dir, log)
}
