package raftstore

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/auth"
)

// BackupFormat is the version of the backup file layout.
const BackupFormat = 1

// MaxBackupBytes caps the size of a backup after decompression (a gzip
// can expand a thousandfold), so a hostile file cannot exhaust memory.
var MaxBackupBytes int64 = 64 << 20

// ErrBackupFormat rejects a backup this version cannot read.
var ErrBackupFormat = errors.New("unsupported backup format")

// backupFile is what a backup holds: the cluster's configuration and
// records, without what belongs to the running cluster (nodes, operations,
// the join secret).
type backupFile struct {
	Format     int                          `json:"format"`
	TakenAt    time.Time                    `json:"taken_at"`
	Node       string                       `json:"node"`
	Admin            *auth.Credentials                  `json:"admin,omitempty"`
	Runtimes                  map[string]bool                                        `json:"runtimes,omitempty"`
	RuntimeArtifacts          map[string]map[string][]domain.Artifact                `json:"runtime_artifacts,omitempty"`
	RuntimeExtensions         map[string]map[string]domain.InstalledExtension        `json:"runtime_extensions,omitempty"`
	RuntimeExtensionArtifacts map[string]map[string]map[string][]domain.Artifact     `json:"runtime_extension_artifacts,omitempty"`
	RouteUsers map[string]domain.RouteUser  `json:"route_users,omitempty"`
	Modules    map[string]domain.ModuleSpec `json:"modules,omitempty"`
	Settings   map[string]map[string]string `json:"settings,omitempty"`
	Tokens       map[string]domain.APIToken    `json:"tokens,omitempty"`
	OAuthClients map[string]domain.OAuthClient `json:"oauth_clients,omitempty"`
	OAuthGrants  map[string]domain.OAuthGrant  `json:"oauth_grants,omitempty"`
	Users        map[string]domain.User        `json:"users,omitempty"`
	ModuleData map[string]map[string][]byte `json:"module_data,omitempty"`
	Bases      map[string]domain.Base       `json:"bases,omitempty"`
	Branches   map[string]domain.Branch     `json:"branches,omitempty"`
}

// WriteBackup writes the cluster state as gzipped JSON. It holds secrets
// (password and token hashes, the licence key, module data): keep it as
// carefully as the cluster itself.
func (s *Store) WriteBackup(w io.Writer, node string, now time.Time) error {
	st := s.fsm.State()
	b := backupFile{Format: BackupFormat, TakenAt: now.UTC(), Node: node, Admin: st.Admin, Runtimes: st.Runtimes, RuntimeArtifacts: st.RuntimeArtifacts,
		RuntimeExtensions: st.RuntimeExtensions, RuntimeExtensionArtifacts: st.RuntimeExtensionArtifacts, RouteUsers: st.RouteUsers,
		Modules: st.Modules, Settings: st.Settings, Tokens: st.Tokens, OAuthClients: st.OAuthClients, OAuthGrants: st.OAuthGrants, Users: st.Users, ModuleData: st.ModuleData, Bases: st.Bases, Branches: st.Branches}
	zw := gzip.NewWriter(w)
	if err := json.NewEncoder(zw).Encode(b); err != nil {
		return err
	}
	return zw.Close()
}

// RestoreBackup applies a backup's configuration to this cluster through
// the log: settings (merged, the backup's values win), tokens, the admin
// password, modules and their data, route users and engines. Bases and
// branches are not restored, since their data is not in the backup; the
// summary lists them.
func (s *Store) RestoreBackup(ctx context.Context, r io.Reader) (domain.RestoreSummary, error) {
	b, err := readBackupFile(r)
	if err != nil {
		return domain.RestoreSummary{}, err
	}
	res := &backupRestorer{
		ctx:   ctx,
		store: s,
		sum:   domain.RestoreSummary{TakenAt: b.TakenAt, Node: b.Node, SkippedBases: []string{}, SkippedBranches: []string{}},
	}
	res.restoreAdminAndUsers(b)
	res.restoreSettingsAndTokens(b)
	res.restoreModules(b)
	res.restoreRuntimes(b)
	recordSkippedEntities(b, &res.sum)
	return res.sum, errors.Join(res.errs...)
}

func readBackupFile(r io.Reader) (backupFile, error) {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return backupFile{}, fmt.Errorf("not a db-branch backup: %w", err)
	}
	defer zr.Close()
	lr := &io.LimitedReader{R: zr, N: MaxBackupBytes + 1}
	var b backupFile
	if err := json.NewDecoder(lr).Decode(&b); err != nil {
		if lr.N <= 0 {
			return backupFile{}, fmt.Errorf("%w: a backup expands to at most %d bytes", domain.ErrTooLarge, MaxBackupBytes)
		}
		return backupFile{}, fmt.Errorf("reading backup: %w", err)
	}
	if b.Format != BackupFormat {
		return backupFile{}, fmt.Errorf("%w %d (this version reads %d)", ErrBackupFormat, b.Format, BackupFormat)
	}
	return b, nil
}

type backupRestorer struct {
	ctx   context.Context
	store *Store
	sum   domain.RestoreSummary
	errs  []error
}

func (r *backupRestorer) apply(err error, n *int) {
	if err != nil {
		r.errs = append(r.errs, err)
	} else if n != nil {
		*n++
	}
}

func (r *backupRestorer) restoreAdminAndUsers(b backupFile) {
	if b.Admin != nil {
		err := r.store.Apply(r.ctx, SetAdmin(*b.Admin))
		r.sum.Admin = err == nil
		r.apply(err, nil)
	}
	for _, u := range b.Users {
		r.apply(r.store.PutUser(r.ctx, u), &r.sum.Users)
	}
	if b.Admin == nil || len(b.Admin.Hash) == 0 || r.store.ClusterProtocol() < domain.ProtocolUsers {
		return
	}
	if _, hasAdmin := b.Users[domain.AdminUserID]; hasAdmin {
		return
	}
	gen := b.Admin.Generation
	if cur, err := r.store.GetUser(r.ctx, domain.AdminUserID); err == nil && cur.SessionGen+1 > gen {
		gen = cur.SessionGen + 1
	}
	u := domain.User{
		ID:         domain.AdminUserID,
		Name:       domain.AdminUserID,
		Salt:       append([]byte(nil), b.Admin.Salt...),
		Hash:       append([]byte(nil), b.Admin.Hash...),
		MustChange: b.Admin.MustChange,
		SessionGen: gen,
		CreatedAt:  b.Admin.UpdatedAt,
		UpdatedAt:  b.Admin.UpdatedAt,
	}
	r.apply(r.store.PutUser(r.ctx, u), nil)
}

func (r *backupRestorer) restoreSettingsAndTokens(b backupFile) {
	current := r.store.fsm.State().Settings
	for scope, v := range b.Settings {
		if scope == domain.SeatScope {
			continue // an older ledger would only take people's recent logins away
		}
		merged := map[string]string{}
		for k, x := range current[scope] {
			merged[k] = x
		}
		for k, x := range v {
			merged[k] = x
		}
		r.apply(r.store.PutSettings(r.ctx, scope, merged), &r.sum.Settings)
	}
	for _, t := range b.Tokens {
		r.apply(r.store.PutToken(r.ctx, t), &r.sum.Tokens)
	}
	if r.store.ClusterProtocol() >= domain.ProtocolMCPOAuth {
		for _, c := range b.OAuthClients {
			r.apply(r.store.PutOAuthClient(r.ctx, c), nil)
		}
		for _, g := range b.OAuthGrants {
			r.apply(r.store.PutOAuthGrant(r.ctx, g), nil)
		}
	}
}

func (r *backupRestorer) restoreModules(b backupFile) {
	for _, m := range b.Modules {
		r.apply(r.store.PutModule(r.ctx, m), &r.sum.Modules)
	}
	for module, records := range b.ModuleData {
		for k, v := range records {
			r.apply(r.store.PutModuleData(r.ctx, module, k, v), &r.sum.ModuleData)
		}
	}
	for _, u := range b.RouteUsers {
		r.apply(r.store.PutRouteUser(r.ctx, u), &r.sum.RouteUsers)
	}
}

func (r *backupRestorer) restoreRuntimes(b backupFile) {
	for rt, on := range b.Runtimes {
		ref, err := domain.ParseRuntimeRef(rt)
		if on && err == nil {
			r.apply(r.store.AddRuntime(r.ctx, ref), &r.sum.Runtimes)
		}
	}
	if r.store.ClusterProtocol() >= domain.ProtocolRuntimeArtifacts {
		r.restoreRuntimeArtifacts(b.RuntimeArtifacts)
	}
	if r.store.ClusterProtocol() >= domain.ProtocolRuntimeExtensions {
		r.restoreRuntimeExtensions(b.RuntimeExtensions, b.RuntimeExtensionArtifacts)
	}
}

func (r *backupRestorer) restoreRuntimeArtifacts(all map[string]map[string][]domain.Artifact) {
	for rt, byPlatform := range all {
		ref, err := domain.ParseRuntimeRef(rt)
		if err != nil {
			continue
		}
		for platform, arts := range byPlatform {
			if len(arts) > 0 {
				r.apply(r.store.PutRuntimeArtifacts(r.ctx, ref, platform, arts), nil)
			}
		}
	}
}

func (r *backupRestorer) restoreRuntimeExtensions(exts map[string]map[string]domain.InstalledExtension, arts map[string]map[string]map[string][]domain.Artifact) {
	for rt, byExt := range exts {
		ref, err := domain.ParseRuntimeRef(rt)
		if err != nil {
			continue
		}
		for _, ext := range byExt {
			r.apply(r.store.AddRuntimeExtension(r.ctx, ref, ext), nil)
		}
	}
	for rt, byExt := range arts {
		ref, err := domain.ParseRuntimeRef(rt)
		if err != nil {
			continue
		}
		for extName, byPlatform := range byExt {
			for platform, list := range byPlatform {
				if len(list) > 0 {
					r.apply(r.store.PutRuntimeExtensionArtifacts(r.ctx, ref, extName, platform, list), nil)
				}
			}
		}
	}
}

func recordSkippedEntities(b backupFile, sum *domain.RestoreSummary) {
	for n := range b.Bases {
		sum.SkippedBases = append(sum.SkippedBases, n)
	}
	for n := range b.Branches {
		sum.SkippedBranches = append(sum.SkippedBranches, n)
	}
	sort.Strings(sum.SkippedBases)
	sort.Strings(sum.SkippedBranches)
}
