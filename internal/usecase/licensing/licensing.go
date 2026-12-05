// Package licensing checks a licence key in the console and, once it is
// good, saves it and enables the paid modules it covers.
package licensing

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext/license"
)

var (
	// ErrNoRoot: this build has no licence root key to check signatures.
	ErrNoRoot = errors.New("this build cannot verify licence keys (no root key built in)")
	// ErrUnusable: the key is genuine but expired or over its node limit.
	ErrUnusable = errors.New("licence not usable")
)

// Modules is the cluster's module management.
type Modules interface {
	Available(ctx context.Context) (map[string]string, error)
	List(ctx context.Context) ([]domain.ModuleSpec, error)
	Install(ctx context.Context, name, version string) (domain.ModuleSpec, error)
}

// Settings stores cluster-wide settings.
type Settings interface {
	Values(ctx context.Context, scope string) (map[string]string, error)
	Put(ctx context.Context, scope string, values map[string]string) error
}

// KeySetting is where the licence key is kept (core scope).
const KeySetting = "license.key"

// Service verifies and applies licence keys.
type Service struct {
	Root     *ecdsa.PublicKey
	Clock    func() time.Time
	Nodes    func() int
	Modules  Modules
	Settings Settings
}

// Report is what a key says, checked.
type Report struct {
	License license.License `json:"license"`
	State   license.State   `json:"state"`
	// Free: no key is saved; this is Free (license.Free): every paid module,
	// five people, no end.
	Free bool `json:"free,omitempty"`
	// Invalid is why the saved key is not in force (it does not verify, or it
	// is expired past its grace period). The report is then Free's: nothing
	// beyond Free is granted, and nothing less.
	Invalid string `json:"invalid,omitempty"`
	// All: the key covers every module ("*").
	All bool `json:"all"`
	// Modules it covers that the package repositories offer; Unavailable
	// the ones they do not.
	Modules     []string `json:"modules"`
	Unavailable []string `json:"unavailable"`
	// Offline: the package repositories could not be asked, so Modules and
	// Unavailable are not known (every named module reads as unavailable)
	// and Apply enabled none; apply the key again once they are reachable.
	Offline bool `json:"offline,omitempty"`
	// Enabled are the modules Apply turned on.
	Enabled []string `json:"enabled"`
}

// Verify checks key without saving anything.
func (s *Service) Verify(ctx context.Context, key string) (Report, error) {
	if s.Root == nil {
		return Report{}, ErrNoRoot
	}
	l, err := license.Verify(s.Root, strings.TrimSpace(key))
	if err != nil {
		return Report{}, err
	}
	r := Report{License: l, State: l.State(s.Clock(), 0), Modules: []string{}, Unavailable: []string{}, Enabled: []string{}}
	// Offline (an air-gapped node cannot ask the package repositories): the
	// key is still valid, so report its modules as not offered rather than
	// failing the check.
	available, err := s.Modules.Available(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return r, err
		}
		available, r.Offline = nil, true
	}
	for _, m := range l.Modules {
		switch _, ok := available[m]; {
		case m == "*":
			r.All = true
		case ok && !domain.IsDiscontinuedModule(m):
			r.Modules = append(r.Modules, m)
		default:
			r.Unavailable = append(r.Unavailable, m)
		}
	}
	sort.Strings(r.Modules)
	sort.Strings(r.Unavailable)
	return r, nil
}

// Save verifies key and, if usable, saves it for the whole cluster. It
// enables no module (Apply does that for a key an admin pastes) and does
// not ask the package repositories, so a renewal needs neither.
func (s *Service) Save(ctx context.Context, key string) (license.License, error) {
	return s.save(ctx, key)
}

// SaveRenewed is Save for a key the licence service sent; only an expired one
// is refused.
func (s *Service) SaveRenewed(ctx context.Context, key string) (license.License, error) {
	return s.save(ctx, key)
}

func (s *Service) save(ctx context.Context, key string) (license.License, error) {
	if s.Root == nil {
		return license.License{}, ErrNoRoot
	}
	key = strings.TrimSpace(key)
	l, err := license.Verify(s.Root, key)
	if err != nil {
		return l, err
	}
	if st := l.State(s.Clock(), 0); !st.Usable() {
		return l, fmt.Errorf("%w: it is %s", ErrUnusable, st)
	}
	return l, s.Settings.Put(ctx, "core", map[string]string{KeySetting: key})
}

// Apply verifies key and, if usable, saves it and enables the modules it
// names that are not on yet. A key for every module ("*") enables none:
// the admin picks them.
func (s *Service) Apply(ctx context.Context, key string) (Report, error) {
	key = strings.TrimSpace(key)
	r, err := s.Verify(ctx, key)
	if err != nil {
		return r, err
	}
	if _, err := s.Save(ctx, key); err != nil {
		return r, err
	}
	specs, err := s.Modules.List(ctx)
	if err != nil {
		return r, err
	}
	on := func(name string) bool {
		return slices.ContainsFunc(specs, func(m domain.ModuleSpec) bool { return m.Name == name && m.Wanted })
	}
	var errs []error
	for _, m := range r.Modules {
		if on(m) {
			continue
		}
		if _, err := s.Modules.Install(ctx, m, ""); err != nil {
			errs = append(errs, fmt.Errorf("enable %s: %w", m, err))
			continue
		}
		r.Enabled = append(r.Enabled, m)
	}
	return r, errors.Join(errs...)
}

// Current checks the saved key; false when no key is saved. Without a key
// the report is Free: every paid module for five people, with no end. A saved
// key that does not verify, or is expired past its grace period, is treated
// the same (Free, with Invalid saying why): it never locks anyone out.
func (s *Service) Current(ctx context.Context) (Report, bool, error) {
	v, err := s.Settings.Values(ctx, "core")
	if err != nil {
		return Report{}, false, err
	}
	key := strings.TrimSpace(v[KeySetting])
	if key != "" {
		r, err := s.Verify(ctx, key)
		switch {
		case errors.Is(err, license.ErrInvalid):
			return s.free(err.Error()), true, nil
		case err == nil && r.State == license.Expired:
			return s.free(fmt.Sprintf("licence %s expired on %s", r.License.ID, r.License.Expires.Format("2006-01-02"))), true, nil
		}
		return r, true, err
	}
	return s.free(""), false, nil
}

// free is the Free report, with invalid saying why a saved key is not used.
func (s *Service) free(invalid string) Report {
	l := license.Free()
	return Report{License: l, State: l.State(s.Clock(), 0), Free: true, Invalid: invalid, All: true, Modules: []string{}, Unavailable: []string{}, Enabled: []string{}}
}

// Seats is how many people the cluster's licence allows to use the paid
// modules (0: no limit): the saved key's, or Free's without a key or with a
// key that does not verify or is expired past its grace period. It asks no package repository, so it is cheap
// enough for a sign-in. When the settings cannot be read it is 0: a failing
// store never locks anyone out.
func (s *Service) Seats(ctx context.Context) int {
	v, err := s.Settings.Values(ctx, "core")
	if err != nil {
		return 0
	}
	key := strings.TrimSpace(v[KeySetting])
	if key == "" || s.Root == nil {
		return license.FreeUsers
	}
	l, err := license.Verify(s.Root, key)
	if err != nil || l.State(s.Clock(), 0) == license.Expired {
		return license.FreeUsers
	}
	return l.Seats()
}

// AuditLicensed says whether the audit log is in force: a saved key that
// verifies, is valid or in grace, has the audit feature (Business) and names
// the audit module. Without a key (Free), with another plan, an expired key
// or a store that cannot be read it is false: audit.fail_closed then does not
// refuse changes, because nothing is being recorded. It asks no package
// repository, so it is cheap enough for every change.
func (s *Service) AuditLicensed(ctx context.Context) bool {
	v, err := s.Settings.Values(ctx, "core")
	if err != nil {
		return false
	}
	key := strings.TrimSpace(v[KeySetting])
	if key == "" || s.Root == nil {
		return false
	}
	l, err := license.Verify(s.Root, key)
	if err != nil {
		return false
	}
	return l.State(s.Clock(), 0).Usable() && l.Has(license.FeatureAudit) && l.Covers("audit")
}
