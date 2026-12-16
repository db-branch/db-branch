// Package filestore implements domain.Store in a single JSON file for single-node use.
package filestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

// Store keeps all state in one file, rewritten atomically on every change.
// The file holds branch passwords, so it is created 0600.
type Store struct {
	Path string
	// LegacyAdminActive optionally reports whether an unmigrated admin password
	// exists outside state.json (e.g. auth.json) when guarding the last user.
	LegacyAdminActive func() bool
	mu                sync.Mutex
	changeSeq         atomic.Uint64
}

var (
	_ domain.Store               = (*Store)(nil)
	_ domain.BranchOwnerMigrator = (*Store)(nil)
	_ domain.RouteUserStore      = (*Store)(nil)
	_ domain.ModuleStore         = (*Store)(nil)
	_ domain.SettingsStore       = (*Store)(nil)
	_ domain.ClusterIDStore      = (*Store)(nil)
	_ domain.TokenStore          = (*Store)(nil)
	_ domain.UserStore           = (*Store)(nil)
	_ domain.UserStamper         = (*Store)(nil)
	_ domain.ModuleDataStore     = (*Store)(nil)
	_ domain.ModuleDataStamper   = (*Store)(nil)
	_ domain.BaseRefreshStore    = (*Store)(nil)
	_ domain.UpdateStore         = (*Store)(nil)
	_ domain.OAuthStore          = (*Store)(nil)
)

type state struct {
	Bases      map[string]domain.Base       `json:"bases"`
	Branches   map[string]domain.Branch     `json:"branches"`
	RouteUsers map[string]domain.RouteUser  `json:"route_users,omitempty"`
	Modules    map[string]domain.ModuleSpec `json:"modules,omitempty"`
	Settings   map[string]map[string]string `json:"settings,omitempty"`
	Tokens       map[string]domain.APIToken    `json:"tokens,omitempty"`
	OAuthClients map[string]domain.OAuthClient `json:"oauth_clients,omitempty"`
	OAuthCodes   map[string]domain.OAuthCode   `json:"oauth_codes,omitempty"`
	OAuthGrants  map[string]domain.OAuthGrant  `json:"oauth_grants,omitempty"`
	Users        map[string]domain.User        `json:"users,omitempty"`
	ModuleData map[string]map[string][]byte `json:"module_data,omitempty"`
	// BaseRefreshes are the base refresh schedules by base name.
	BaseRefreshes map[string]domain.BaseRefresh `json:"base_refreshes,omitempty"`
	Update        *domain.UpdateCheck           `json:"update,omitempty"`
	Rollout       *domain.Rollout               `json:"rollout,omitempty"`
	// ClusterID is the anonymous cluster identifier (domain.ClusterIDStore).
	ClusterID string `json:"cluster_id,omitempty"`
}

func (s *Store) load() (state, error) {
	st := state{Bases: map[string]domain.Base{}, Branches: map[string]domain.Branch{}, RouteUsers: map[string]domain.RouteUser{}}
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("state file %s: %w", s.Path, err)
	}
	return st, nil
}

func (s *Store) save(st state) error {
	b, _ := json.MarshalIndent(st, "", "  ") // plain structs: cannot fail
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

func (s *Store) update(f func(*state) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	if err := f(&st); err != nil {
		return err
	}
	if err := s.save(st); err != nil {
		return err
	}
	s.changeSeq.Add(1)
	return nil
}

func (s *Store) stamp() (string, error) {
	seq := s.changeSeq.Load()
	info, err := os.Stat(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("missing:%d", seq), nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%d:%d:%d", fileStampID(info), info.ModTime().UnixNano(), info.Size(), seq), nil
}

// UsersStamp returns a change stamp that updates whenever the state file changes.
func (s *Store) UsersStamp(context.Context) (string, error) {
	return s.stamp()
}

// ModuleDataStamp returns a change stamp that updates whenever the state file changes.
func (s *Store) ModuleDataStamp(_ context.Context, _ string) (string, error) {
	return s.stamp()
}

func (s *Store) read() (state, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

func notFound(kind string, n domain.Name) error {
	return fmt.Errorf("%s %s: %w", kind, n, domain.ErrNotFound)
}

// GetBase returns the base called name.
func (s *Store) GetBase(_ context.Context, name domain.Name) (domain.Base, error) {
	st, err := s.read()
	if err != nil {
		return domain.Base{}, err
	}
	b, ok := st.Bases[name.String()]
	if !ok {
		return domain.Base{}, notFound("base", name)
	}
	return b, nil
}

// ListBases returns all bases sorted by name.
func (s *Store) ListBases(context.Context) ([]domain.Base, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.Base, 0, len(st.Bases))
	for _, b := range st.Bases {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name.String() < out[j].Name.String() })
	return out, nil
}

// PutBase creates or replaces a base, keeping its replica record.
func (s *Store) PutBase(_ context.Context, b domain.Base) error {
	return s.update(func(st *state) error {
		old := st.Bases[b.Name.String()]
		b.Replicas = old.Replicas
		b.ReplicaNodes = old.ReplicaNodes
		b.Anonymous = old.Anonymous
		b.ConfigOverride = old.ConfigOverride
		b.IdlePause = domain.CloneIdlePause(old.IdlePause)
		st.Bases[b.Name.String()] = b
		return nil
	})
}

// AddReplica records that node holds a copy of the base's snapshot.
func (s *Store) AddReplica(_ context.Context, base domain.Name, snapshot, node string) error {
	return s.update(func(st *state) error {
		b, ok := st.Bases[base.String()]
		if !ok {
			return notFound("base", base)
		}
		b.AddReplica(snapshot, node)
		st.Bases[base.String()] = b
		return nil
	})
}

// RemoveReplica forgets the copies node held of the base.
func (s *Store) RemoveReplica(_ context.Context, base domain.Name, node string) error {
	return s.update(func(st *state) error {
		b, ok := st.Bases[base.String()]
		if !ok {
			return notFound("base", base)
		}
		b.RemoveReplica(node)
		st.Bases[base.String()] = b
		return nil
	})
}

// SetBaseReplicaNodes limits the nodes keeping a copy of the base (nil: all).
func (s *Store) SetBaseReplicaNodes(_ context.Context, base domain.Name, nodes *[]string) error {
	return s.update(func(st *state) error {
		b, ok := st.Bases[base.String()]
		if !ok {
			return notFound("base", base)
		}
		b.ReplicaNodes = nodes
		st.Bases[base.String()] = b
		return nil
	})
}

// SetBaseAnonymous sets what callers without credentials may do with the
// base (the zero value: inherit).
func (s *Store) SetBaseAnonymous(_ context.Context, base domain.Name, l domain.AnonymousLimits) error {
	return s.update(func(st *state) error {
		b, ok := st.Bases[base.String()]
		if !ok {
			return notFound("base", base)
		}
		b.Anonymous = l.Clone()
		st.Bases[base.String()] = b
		return nil
	})
}

// SetBaseConfig sets the per-base database config override fragment.
func (s *Store) SetBaseConfig(_ context.Context, base domain.Name, config string) error {
	return s.update(func(st *state) error {
		b, ok := st.Bases[base.String()]
		if !ok {
			return notFound("base", base)
		}
		b.ConfigOverride = config
		st.Bases[base.String()] = b
		return nil
	})
}

// SetBaseIdlePause sets the per-base auto-pause idle timeout override.
func (s *Store) SetBaseIdlePause(_ context.Context, base domain.Name, idlePause *time.Duration) error {
	return s.update(func(st *state) error {
		b, ok := st.Bases[base.String()]
		if !ok {
			return notFound("base", base)
		}
		b.IdlePause = domain.CloneIdlePause(idlePause)
		st.Bases[base.String()] = b
		return nil
	})
}

// DeleteBase removes a base.
func (s *Store) DeleteBase(_ context.Context, name domain.Name) error {
	return s.update(func(st *state) error {
		if _, ok := st.Bases[name.String()]; !ok {
			return notFound("base", name)
		}
		delete(st.Bases, name.String())
		delete(st.BaseRefreshes, name.String())
		return nil
	})
}

// GetBranch returns the branch called name.
func (s *Store) GetBranch(_ context.Context, name domain.Name) (domain.Branch, error) {
	st, err := s.read()
	if err != nil {
		return domain.Branch{}, err
	}
	b, ok := st.Branches[name.String()]
	if !ok {
		return domain.Branch{}, notFound("branch", name)
	}
	return b, nil
}

// ListBranches returns all branches sorted by name.
func (s *Store) ListBranches(context.Context) ([]domain.Branch, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.Branch, 0, len(st.Branches))
	for _, b := range st.Branches {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name.String() < out[j].Name.String() })
	return out, nil
}

// PutBranch creates or replaces a branch. Whether the branch records its
// changes is decided when it is created and never changes: a replacement
// keeps the stored value.
func (s *Store) PutBranch(_ context.Context, b domain.Branch) error {
	return s.update(func(st *state) error {
		if old, ok := st.Branches[b.Name.String()]; ok {
			b.Record = old.Record
			if b.OwnerName == "" && old.OwnerName != "" && b.Owner == old.Owner {
				b.OwnerName = old.OwnerName
			}
		}
		st.Branches[b.Name.String()] = b
		return nil
	})
}

// MigrateBranchOwner atomically updates a legacy branch's Owner and OwnerName
// when OwnerName is not yet set.
func (s *Store) MigrateBranchOwner(_ context.Context, name domain.Name, owner, ownerName string) error {
	return s.update(func(st *state) error {
		b, ok := st.Branches[name.String()]
		if !ok || b.Owner == "" || b.OwnerName != "" {
			return nil
		}
		b.Owner = owner
		b.OwnerName = ownerName
		st.Branches[name.String()] = b
		return nil
	})
}

// DeleteBranch removes a branch.
func (s *Store) DeleteBranch(_ context.Context, name domain.Name) error {
	return s.update(func(st *state) error {
		if _, ok := st.Branches[name.String()]; !ok {
			return notFound("branch", name)
		}
		delete(st.Branches, name.String())
		return nil
	})
}

// InsertBase stores a new base, or fails with ErrAlreadyExists.
func (s *Store) InsertBase(_ context.Context, b domain.Base) error {
	return s.update(func(st *state) error {
		if _, ok := st.Bases[b.Name.String()]; ok {
			return fmt.Errorf("base %s: %w", b.Name, domain.ErrAlreadyExists)
		}
		b.Replicas, b.Anonymous, b.ConfigOverride = nil, domain.AnonymousLimits{}, ""
		st.Bases[b.Name.String()] = b
		return nil
	})
}

// InsertBranch stores a new branch, or fails with ErrAlreadyExists.
func (s *Store) InsertBranch(_ context.Context, b domain.Branch) error {
	return s.update(func(st *state) error {
		if _, ok := st.Branches[b.Name.String()]; ok {
			return fmt.Errorf("branch %s: %w", b.Name, domain.ErrAlreadyExists)
		}
		st.Branches[b.Name.String()] = b
		return nil
	})
}

// ListRouteUsers returns the route users sorted by name.
func (s *Store) ListRouteUsers(context.Context) ([]domain.RouteUser, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.RouteUser, 0, len(st.RouteUsers))
	for _, u := range st.RouteUsers {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// PutRouteUser adds or replaces a route user.
func (s *Store) PutRouteUser(_ context.Context, u domain.RouteUser) error {
	return s.update(func(st *state) error {
		if st.RouteUsers == nil {
			st.RouteUsers = map[string]domain.RouteUser{}
		}
		st.RouteUsers[u.Name] = u
		return nil
	})
}

// DeleteRouteUser removes a route user.
func (s *Store) DeleteRouteUser(_ context.Context, name string) error {
	return s.update(func(st *state) error {
		if _, ok := st.RouteUsers[name]; !ok {
			return fmt.Errorf("route user %s: %w", name, domain.ErrNotFound)
		}
		delete(st.RouteUsers, name)
		return nil
	})
}

// ListModules returns the recorded modules sorted by name.
func (s *Store) ListModules(context.Context) ([]domain.ModuleSpec, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.ModuleSpec, 0, len(st.Modules))
	for _, m := range st.Modules {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// PutModule records a module.
func (s *Store) PutModule(_ context.Context, m domain.ModuleSpec) error {
	return s.update(func(st *state) error {
		if st.Modules == nil {
			st.Modules = map[string]domain.ModuleSpec{}
		}
		st.Modules[m.Name] = m
		return nil
	})
}

// DeleteModule forgets a recorded module. It is idempotent: an unknown name
// is a no-op, matching the Raft state machine.
func (s *Store) DeleteModule(_ context.Context, name string) error {
	return s.update(func(st *state) error {
		delete(st.Modules, name)
		return nil
	})
}

// GetSettings returns the settings of scope (empty when none were saved).
func (s *Store) GetSettings(_ context.Context, scope string) (map[string]string, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	v := st.Settings[scope]
	if v == nil {
		v = map[string]string{}
	}
	return v, nil
}

// PutSettings replaces the settings of scope.
func (s *Store) PutSettings(_ context.Context, scope string, values map[string]string) error {
	return s.update(func(st *state) error {
		if st.Settings == nil {
			st.Settings = map[string]map[string]string{}
		}
		st.Settings[scope] = values
		return nil
	})
}

// TouchSeat records that id signed in on the day of at (an earlier day than
// the one recorded is ignored).
func (s *Store) TouchSeat(_ context.Context, id string, at time.Time) error {
	return s.update(func(st *state) error {
		if st.Settings == nil {
			st.Settings = map[string]map[string]string{}
		}
		seats := st.Settings[domain.SeatScope]
		if seats == nil {
			seats = map[string]string{}
			st.Settings[domain.SeatScope] = seats
		}
		if day := domain.SeatDay(at); day > seats[id] {
			seats[id] = day
		}
		return nil
	})
}

// ReleaseSeat removes id from the ledger.
func (s *Store) ReleaseSeat(_ context.Context, id string) error {
	return s.update(func(st *state) error {
		delete(st.Settings[domain.SeatScope], id)
		return nil
	})
}

// Seats is every person's last sign-in day.
func (s *Store) Seats(context.Context) (map[string]time.Time, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	return domain.SeatsIn(st.Settings[domain.SeatScope]), nil
}

// ClusterID is the recorded cluster id ("" before one is, or when the file
// cannot be read).
func (s *Store) ClusterID(context.Context) string {
	st, err := s.read()
	if err != nil {
		return ""
	}
	return st.ClusterID
}

// InitClusterID records id unless one is recorded, and returns the recorded
// one.
func (s *Store) InitClusterID(_ context.Context, id string) (string, error) {
	if !domain.ValidClusterID(id) {
		return "", fmt.Errorf("cluster id %q is not 32 lowercase hex characters", id)
	}
	var recorded string
	err := s.update(func(st *state) error {
		if st.ClusterID == "" {
			st.ClusterID = id
		}
		recorded = st.ClusterID
		return nil
	})
	return recorded, err
}

// ListTokens returns the API tokens, oldest first.
func (s *Store) ListTokens(context.Context) ([]domain.APIToken, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.APIToken, 0, len(st.Tokens))
	for _, t := range st.Tokens {
		t.OwnerRoles = append([]string(nil), t.OwnerRoles...)
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// PutToken stores an API token.
func (s *Store) PutToken(_ context.Context, t domain.APIToken) error {
	return s.update(func(st *state) error {
		if st.Tokens == nil {
			st.Tokens = map[string]domain.APIToken{}
		}
		t.OwnerRoles = append([]string(nil), t.OwnerRoles...)
		st.Tokens[t.ID] = t
		return nil
	})
}

// DeleteToken removes an API token.
func (s *Store) DeleteToken(_ context.Context, id string) error {
	return s.update(func(st *state) error {
		if _, ok := st.Tokens[id]; !ok {
			return fmt.Errorf("token %s: %w", id, domain.ErrNotFound)
		}
		delete(st.Tokens, id)
		return nil
	})
}

// ListModuleData returns a module's records.
func (s *Store) ListModuleData(_ context.Context, module string) (map[string][]byte, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for k, v := range st.ModuleData[module] {
		out[k] = v
	}
	return out, nil
}

// PutModuleData stores one record of a module.
func (s *Store) PutModuleData(_ context.Context, module, key string, value []byte) error {
	return s.update(func(st *state) error {
		if st.ModuleData == nil {
			st.ModuleData = map[string]map[string][]byte{}
		}
		if st.ModuleData[module] == nil {
			st.ModuleData[module] = map[string][]byte{}
		}
		st.ModuleData[module][key] = value
		return nil
	})
}

// DeleteModuleData removes one record of a module.
func (s *Store) DeleteModuleData(_ context.Context, module, key string) error {
	return s.update(func(st *state) error {
		delete(st.ModuleData[module], key)
		if len(st.ModuleData[module]) == 0 {
			delete(st.ModuleData, module)
		}
		return nil
	})
}

// GetBaseRefresh returns the base's refresh schedule.
func (s *Store) GetBaseRefresh(_ context.Context, base domain.Name) (domain.BaseRefresh, error) {
	st, err := s.read()
	if err != nil {
		return domain.BaseRefresh{}, err
	}
	r, ok := st.BaseRefreshes[base.String()]
	if !ok {
		return r, fmt.Errorf("refresh of base %s: %w", base, domain.ErrNotFound)
	}
	return r, nil
}

// ListBaseRefreshes returns the schedules sorted by base name.
func (s *Store) ListBaseRefreshes(context.Context) ([]domain.BaseRefresh, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.BaseRefresh, 0, len(st.BaseRefreshes))
	for _, r := range st.BaseRefreshes {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Base.String() < out[j].Base.String() })
	return out, nil
}

// SetBaseRefresh stores a schedule, keeping the last run of the stored one.
func (s *Store) SetBaseRefresh(_ context.Context, r domain.BaseRefresh) error {
	return s.update(func(st *state) error {
		if st.BaseRefreshes == nil {
			st.BaseRefreshes = map[string]domain.BaseRefresh{}
		}
		r.LastRun = st.BaseRefreshes[r.Base.String()].LastRun
		st.BaseRefreshes[r.Base.String()] = r
		return nil
	})
}

// RecordBaseRefreshRun stores the outcome of a run.
func (s *Store) RecordBaseRefreshRun(_ context.Context, base domain.Name, run domain.RefreshRun) error {
	return s.update(func(st *state) error {
		r, ok := st.BaseRefreshes[base.String()]
		if !ok {
			return fmt.Errorf("refresh of base %s: %w", base, domain.ErrNotFound)
		}
		r.LastRun = &run
		st.BaseRefreshes[base.String()] = r
		return nil
	})
}

// ClearBaseRefresh removes a schedule.
func (s *Store) ClearBaseRefresh(_ context.Context, base domain.Name) error {
	return s.update(func(st *state) error {
		if _, ok := st.BaseRefreshes[base.String()]; !ok {
			return fmt.Errorf("refresh of base %s: %w", base, domain.ErrNotFound)
		}
		delete(st.BaseRefreshes, base.String())
		return nil
	})
}

// GetUpdateCheck returns the last check of the repositories (zero before any).
func (s *Store) GetUpdateCheck(context.Context) (domain.UpdateCheck, error) {
	st, err := s.read()
	if err != nil || st.Update == nil {
		return domain.UpdateCheck{}, err
	}
	return *st.Update, nil
}

func (s *Store) PutUpdateCheck(_ context.Context, c domain.UpdateCheck) error {
	return s.update(func(st *state) error { st.Update = &c; return nil })
}

// GetRollout returns the current or last rollout.
func (s *Store) GetRollout(context.Context) (domain.Rollout, error) {
	st, err := s.read()
	if err != nil {
		return domain.Rollout{}, err
	}
	if st.Rollout == nil {
		return domain.Rollout{}, fmt.Errorf("rollout: %w", domain.ErrNotFound)
	}
	return *st.Rollout, nil
}

// StartRollout fails with ErrConflict while a rollout runs.
func (s *Store) StartRollout(_ context.Context, r domain.Rollout) error {
	return s.update(func(st *state) error {
		if st.Rollout != nil && st.Rollout.Status == domain.RolloutRunning {
			return fmt.Errorf("%w (%s)", domain.ErrRolloutRunning, st.Rollout.ID)
		}
		st.Rollout = &r
		return nil
	})
}

// RecordRollout stores a node's progress or ends the rollout.
func (s *Store) RecordRollout(_ context.Context, ev domain.RolloutEvent) error {
	return s.update(func(st *state) error {
		if st.Rollout == nil {
			return fmt.Errorf("rollout: %w", domain.ErrNotFound)
		}
		r := st.Rollout.Clone()
		if err := r.Record(ev); err != nil {
			return err
		}
		st.Rollout = &r
		return nil
	})
}

// Snapshot is a copy of everything recorded in the state file, used to carry
// single-node state into Raft when initializing a cluster.
type Snapshot struct {
	Bases         []domain.Base
	Branches      []domain.Branch
	RouteUsers    []domain.RouteUser
	Modules       []domain.ModuleSpec
	Settings      map[string]map[string]string
	Tokens        []domain.APIToken
	OAuthClients  []domain.OAuthClient
	OAuthGrants   []domain.OAuthGrant
	Users         []domain.User
	ModuleData    map[string]map[string][]byte
	BaseRefreshes []domain.BaseRefresh
	Update        *domain.UpdateCheck
	Rollout       *domain.Rollout
	ClusterID     string
}

func (s *Store) legacyAdminActive() bool {
	return s.LegacyAdminActive != nil && s.LegacyAdminActive()
}

// ListUsers returns all users sorted by ID.
func (s *Store) ListUsers(context.Context) ([]domain.User, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.User, 0, len(st.Users))
	for _, u := range st.Users {
		out = append(out, u.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// GetUser returns the user with ID id.
func (s *Store) GetUser(_ context.Context, id string) (domain.User, error) {
	st, err := s.read()
	if err != nil {
		return domain.User{}, err
	}
	u, ok := st.Users[id]
	if !ok {
		return domain.User{}, fmt.Errorf("user %s: %w", id, domain.ErrNotFound)
	}
	return u.Clone(), nil
}

// InsertUser stores a new user, failing with ErrAlreadyExists if ID is taken.
func (s *Store) InsertUser(_ context.Context, u domain.User) error {
	return s.update(func(st *state) error {
		if st.Users == nil {
			st.Users = map[string]domain.User{}
		}
		if _, ok := st.Users[u.ID]; ok {
			return fmt.Errorf("user %s: %w", u.ID, domain.ErrAlreadyExists)
		}
		st.Users[u.ID] = u.Clone()
		return nil
	})
}

// PutUser replaces or creates user u, ensuring at least one active user with a
// password remains when disabling or clearing passwords.
func (s *Store) PutUser(_ context.Context, u domain.User) error {
	return s.update(func(st *state) error {
		if st.Users == nil {
			st.Users = map[string]domain.User{}
		}
		if old, existed := st.Users[u.ID]; existed && old.ActiveWithPassword() && !u.ActiveWithPassword() {
			if err := domain.EnsureActivePasswordUserAfterUpdate(st.Users, u, s.legacyAdminActive()); err != nil {
				return err
			}
		}
		st.Users[u.ID] = u.Clone()
		return nil
	})
}

// DeleteUser removes user id, refusing to remove the last user or the last active
// user with a password.
func (s *Store) DeleteUser(_ context.Context, id string) error {
	return s.update(func(st *state) error {
		cur, ok := st.Users[id]
		if !ok {
			return fmt.Errorf("user %s: %w", id, domain.ErrNotFound)
		}
		if len(st.Users) <= 1 {
			return fmt.Errorf("%w: cannot delete the last user", domain.ErrConflict)
		}
		if cur.ActiveWithPassword() {
			if err := domain.EnsureActivePasswordUserAfterDelete(st.Users, id, false); err != nil {
				return err
			}
		}
		delete(st.Users, id)
		return nil
	})
}

// Snapshot reads the full state file in one pass.
func (s *Store) Snapshot() (Snapshot, error) {
	st, err := s.read()
	if err != nil {
		return Snapshot{}, err
	}
	out := Snapshot{
		Bases:         make([]domain.Base, 0, len(st.Bases)),
		Branches:      make([]domain.Branch, 0, len(st.Branches)),
		RouteUsers:    make([]domain.RouteUser, 0, len(st.RouteUsers)),
		Modules:       make([]domain.ModuleSpec, 0, len(st.Modules)),
		Settings:      st.Settings,
		Tokens:        make([]domain.APIToken, 0, len(st.Tokens)),
		OAuthClients:  make([]domain.OAuthClient, 0, len(st.OAuthClients)),
		OAuthGrants:   make([]domain.OAuthGrant, 0, len(st.OAuthGrants)),
		Users:         make([]domain.User, 0, len(st.Users)),
		ModuleData:    st.ModuleData,
		BaseRefreshes: make([]domain.BaseRefresh, 0, len(st.BaseRefreshes)),
		Update:        st.Update,
		Rollout:       st.Rollout,
		ClusterID:     st.ClusterID,
	}
	for _, b := range st.Bases {
		out.Bases = append(out.Bases, b)
	}
	sort.Slice(out.Bases, func(i, j int) bool { return out.Bases[i].Name.String() < out.Bases[j].Name.String() })
	for _, b := range st.Branches {
		out.Branches = append(out.Branches, b)
	}
	sort.Slice(out.Branches, func(i, j int) bool { return out.Branches[i].Name.String() < out.Branches[j].Name.String() })
	for _, u := range st.RouteUsers {
		out.RouteUsers = append(out.RouteUsers, u)
	}
	sort.Slice(out.RouteUsers, func(i, j int) bool { return out.RouteUsers[i].Name < out.RouteUsers[j].Name })
	for _, m := range st.Modules {
		out.Modules = append(out.Modules, m)
	}
	sort.Slice(out.Modules, func(i, j int) bool { return out.Modules[i].Name < out.Modules[j].Name })
	for _, t := range st.Tokens {
		out.Tokens = append(out.Tokens, t)
	}
	sort.Slice(out.Tokens, func(i, j int) bool { return out.Tokens[i].CreatedAt.Before(out.Tokens[j].CreatedAt) })
	for _, c := range st.OAuthClients {
		out.OAuthClients = append(out.OAuthClients, c.Clone())
	}
	for _, g := range st.OAuthGrants {
		out.OAuthGrants = append(out.OAuthGrants, g.Clone())
	}
	for _, u := range st.Users {
		out.Users = append(out.Users, u.Clone())
	}
	sort.Slice(out.Users, func(i, j int) bool { return out.Users[i].ID < out.Users[j].ID })
	for _, r := range st.BaseRefreshes {
		out.BaseRefreshes = append(out.BaseRefreshes, r)
	}
	sort.Slice(out.BaseRefreshes, func(i, j int) bool { return out.BaseRefreshes[i].Base.String() < out.BaseRefreshes[j].Base.String() })
	return out, nil
}

func (s *Store) ListOAuthClients(context.Context) ([]domain.OAuthClient, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.OAuthClient, 0, len(st.OAuthClients))
	for _, c := range st.OAuthClients {
		out = append(out, c.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *Store) GetOAuthClient(_ context.Context, id string) (domain.OAuthClient, error) {
	st, err := s.read()
	if err != nil {
		return domain.OAuthClient{}, err
	}
	c, ok := st.OAuthClients[id]
	if !ok {
		return domain.OAuthClient{}, fmt.Errorf("oauth client %s: %w", id, domain.ErrNotFound)
	}
	return c.Clone(), nil
}

func (s *Store) PutOAuthClient(_ context.Context, c domain.OAuthClient) error {
	return s.update(func(st *state) error {
		if st.OAuthClients == nil {
			st.OAuthClients = map[string]domain.OAuthClient{}
		}
		st.OAuthClients[c.ID] = c.Clone()
		return nil
	})
}

func (s *Store) DeleteOAuthClient(_ context.Context, id string) error {
	return s.update(func(st *state) error {
		if _, ok := st.OAuthClients[id]; !ok {
			return fmt.Errorf("oauth client %s: %w", id, domain.ErrNotFound)
		}
		delete(st.OAuthClients, id)
		return nil
	})
}

func (s *Store) ListOAuthCodes(context.Context) ([]domain.OAuthCode, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.OAuthCode, 0, len(st.OAuthCodes))
	for _, c := range st.OAuthCodes {
		out = append(out, c.Clone())
	}
	return out, nil
}

func (s *Store) PutOAuthCode(_ context.Context, c domain.OAuthCode) error {
	return s.update(func(st *state) error {
		if st.OAuthCodes == nil {
			st.OAuthCodes = map[string]domain.OAuthCode{}
		}
		st.OAuthCodes[c.ID] = c.Clone()
		return nil
	})
}

func (s *Store) ConsumeOAuthCode(_ context.Context, id string) (domain.OAuthCode, error) {
	var out domain.OAuthCode
	err := s.update(func(st *state) error {
		c, ok := st.OAuthCodes[id]
		if !ok {
			return domain.ErrOAuthInvalidGrant
		}
		out = c.Clone()
		delete(st.OAuthCodes, id)
		return nil
	})
	return out, err
}

func (s *Store) DeleteOAuthCode(_ context.Context, id string) error {
	return s.update(func(st *state) error {
		if _, ok := st.OAuthCodes[id]; !ok {
			return fmt.Errorf("oauth code %s: %w", id, domain.ErrNotFound)
		}
		delete(st.OAuthCodes, id)
		return nil
	})
}

func (s *Store) ListOAuthGrants(context.Context) ([]domain.OAuthGrant, error) {
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]domain.OAuthGrant, 0, len(st.OAuthGrants))
	for _, g := range st.OAuthGrants {
		out = append(out, g.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *Store) GetOAuthGrant(_ context.Context, id string) (domain.OAuthGrant, error) {
	st, err := s.read()
	if err != nil {
		return domain.OAuthGrant{}, err
	}
	g, ok := st.OAuthGrants[id]
	if !ok {
		return domain.OAuthGrant{}, fmt.Errorf("oauth grant %s: %w", id, domain.ErrNotFound)
	}
	return g.Clone(), nil
}

func (s *Store) PutOAuthGrant(_ context.Context, g domain.OAuthGrant) error {
	return s.update(func(st *state) error {
		if st.OAuthGrants == nil {
			st.OAuthGrants = map[string]domain.OAuthGrant{}
		}
		st.OAuthGrants[g.ID] = g.Clone()
		return nil
	})
}

func (s *Store) RotateOAuthRefresh(_ context.Context, req domain.OAuthRotateRequest) (domain.OAuthGrant, error) {
	var out domain.OAuthGrant
	var rotErr error
	err := s.update(func(st *state) error {
		out, rotErr = domain.ApplyOAuthRotate(st.OAuthGrants, req)
		if errors.Is(rotErr, domain.ErrOAuthTokenReuse) {
			return nil // persist deletion of the compromised grant family
		}
		return rotErr
	})
	if err != nil {
		return domain.OAuthGrant{}, err
	}
	return out, rotErr
}

func (s *Store) DeleteOAuthGrant(_ context.Context, id string) error {
	return s.update(func(st *state) error {
		if _, ok := st.OAuthGrants[id]; !ok {
			return fmt.Errorf("oauth grant %s: %w", id, domain.ErrNotFound)
		}
		delete(st.OAuthGrants, id)
		return nil
	})
}
