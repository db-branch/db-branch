package raftstore_test

import (
	"bytes"
	"compress/gzip"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/usecase/auth"
)

var taken = time.Date(2026, 11, 10, 3, 0, 0, 0, time.UTC)

func TestBackup_設定と記録を書き出し別のクラスタに戻せる(t *testing.T) {
	src := newCluster(t, 1).leader(t)
	_ = raftstore.AdminStore{Store: src}.Save(auth.Credentials{Hash: []byte("pw-hash")})
	_ = src.PutSettings(ctx, "core", map[string]string{"license.key": "dbbl1.x", "branch.memory_mb": "512"})
	_ = src.PutToken(ctx, domain.APIToken{ID: "t1", Name: "ci", Scope: "full", Hash: "h1"})
	_ = src.PutModule(ctx, domain.ModuleSpec{Name: "auth", Version: "1.0", Wanted: true})
	_ = src.PutModuleData(ctx, "auth", "user/a@example.com", []byte(`{"email":"a@example.com"}`))
	_ = src.PutRouteUser(ctx, domain.RouteUser{Name: "app"})
	_ = src.AddRuntime(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"})
	_ = src.PutRuntimeArtifacts(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, "amd64", []domain.Artifact{{URL: "https://cdn.mysql.com/8.4.13.tar.xz", SHA256: "abc", Size: 42, Arch: "amd64"}})
	_ = src.PutBase(ctx, domain.Base{Name: name("prod")})
	_ = src.PutBranch(ctx, domain.Branch{Name: name("feature-x")})

	var buf bytes.Buffer
	if err := src.WriteBackup(&buf, "node1", taken); err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	var plain bytes.Buffer
	_, _ = plain.ReadFrom(zr)
	if !strings.Contains(plain.String(), `"node":"node1"`) || strings.Contains(plain.String(), "join_secret") || strings.Contains(plain.String(), `"operations"`) {
		t.Errorf("backup content: %s", plain.String())
	}

	dst := newCluster(t, 1).leader(t)
	_ = dst.PutSettings(ctx, "core", map[string]string{"branch.default_ttl": "24h"})
	sum, err := dst.RestoreBackup(ctx, bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	st := dst.State()
	if st.Admin == nil || string(st.Admin.Hash) != "pw-hash" {
		t.Errorf("admin %+v", st.Admin)
	}
	if st.Settings["core"]["license.key"] != "dbbl1.x" || st.Settings["core"]["branch.default_ttl"] != "24h" {
		t.Errorf("settings merged: %v", st.Settings)
	}
	if st.Tokens["t1"].Hash != "h1" || !st.Modules["auth"].Wanted || string(st.ModuleData["auth"]["user/a@example.com"]) == "" || len(st.RouteUsers) != 1 || !st.Runtimes["mysql@8.4.13"] {
		t.Errorf("state %+v", st)
	}
	if arts := st.RuntimeArtifacts["mysql@8.4.13"]["amd64"]; len(arts) != 1 || arts[0].SHA256 != "abc" {
		t.Errorf("runtime artifacts not restored: %+v", st.RuntimeArtifacts)
	}
	// Bases and branches are recorded but not restored: their data is not in the backup.
	if len(st.Bases) != 0 || len(st.Branches) != 0 {
		t.Errorf("records restored without data: %v %v", st.Bases, st.Branches)
	}
	if sum.Tokens != 1 || sum.Settings != 1 || sum.ModuleData != 1 || strings.Join(sum.SkippedBases, ",") != "prod" || strings.Join(sum.SkippedBranches, ",") != "feature-x" || !sum.TakenAt.Equal(taken) || sum.Node != "node1" {
		t.Errorf("summary %+v", sum)
	}
}

func TestRestore_壊れたファイルや別形式は断る(t *testing.T) {
	dst := newCluster(t, 1).leader(t)
	if _, err := dst.RestoreBackup(ctx, strings.NewReader("not gzip")); err == nil {
		t.Error("not gzip")
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(`{"format":99}`))
	_ = zw.Close()
	if _, err := dst.RestoreBackup(ctx, bytes.NewReader(buf.Bytes())); !errors.Is(err, raftstore.ErrBackupFormat) {
		t.Errorf("unknown format: %v", err)
	}
	buf.Reset()
	zw = gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(`{`))
	_ = zw.Close()
	if _, err := dst.RestoreBackup(ctx, bytes.NewReader(buf.Bytes())); err == nil {
		t.Error("truncated JSON")
	}
}

func TestBackup_忘却したモジュールの記録はバックアップに含まれず復元されない(t *testing.T) {
	src := newCluster(t, 1).leader(t)
	_ = src.PutModule(ctx, domain.ModuleSpec{Name: "auth", Version: "1.0", Wanted: true})
	_ = src.PutModule(ctx, domain.ModuleSpec{Name: "audit", Version: "1.0", Wanted: false})
	if err := src.DeleteModule(ctx, "audit"); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := src.WriteBackup(&buf, "node1", taken); err != nil {
		t.Fatal(err)
	}

	dst := newCluster(t, 1).leader(t)
	if _, err := dst.RestoreBackup(ctx, bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	st := dst.State()
	if _, ok := st.Modules["audit"]; ok {
		t.Errorf("forgotten module restored from backup: %+v", st.Modules)
	}
	if !st.Modules["auth"].Wanted {
		t.Errorf("wanted module missing after restore: %+v", st.Modules)
	}
}

func TestRestore_展開後の大きさが上限を超えるgzipは断る(t *testing.T) {
	old := raftstore.MaxBackupBytes
	raftstore.MaxBackupBytes = 1 << 10
	t.Cleanup(func() { raftstore.MaxBackupBytes = old })
	dst := newCluster(t, 1).leader(t)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(`{"format":1,"node":"` + strings.Repeat("a", 1<<20) + `"}`))
	_ = zw.Close()
	if buf.Len() > 1<<13 {
		t.Fatalf("test data should compress well: %d", buf.Len())
	}
	if _, err := dst.RestoreBackup(ctx, bytes.NewReader(buf.Bytes())); !errors.Is(err, domain.ErrTooLarge) {
		t.Errorf("zip bomb: %v", err)
	}
}

func TestRestore_席の台帳は戻さず今の台帳を残す(t *testing.T) {
	src := newCluster(t, 1).leader(t)
	_ = src.TouchSeat(ctx, "user:a@x.io", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	var buf bytes.Buffer
	if err := src.WriteBackup(&buf, "node1", taken); err != nil {
		t.Fatal(err)
	}
	dst := newCluster(t, 1).leader(t)
	_ = dst.TouchSeat(ctx, "user:a@x.io", time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	if _, err := dst.RestoreBackup(ctx, bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	if got := dst.State().Settings[domain.SeatScope]["user:a@x.io"]; got != "2026-12-05" {
		t.Errorf("the ledger was rolled back: %q", got)
	}
}

func TestRestore_管理ユーザー引き継ぎ_OAuth_拡張と並び順を固定する(t *testing.T) {
	src := newCluster(t, 1).leader(t)
	_ = raftstore.AdminStore{Store: src}.Save(auth.Credentials{
		Salt: []byte("s1"), Hash: []byte("h1"), MustChange: true, Generation: 1, UpdatedAt: taken,
	})
	_ = src.PutOAuthClient(ctx, domain.OAuthClient{ID: "oc1", RedirectURIs: []string{"http://localhost/cb"}, CreatedAt: taken})
	_ = src.PutOAuthGrant(ctx, domain.OAuthGrant{ID: "og1", ClientID: "oc1", Owner: "user:a@x.io", CreatedAt: taken, AccessExpiresAt: taken.Add(time.Hour), RefreshExpiresAt: taken.Add(2 * time.Hour)})
	pg18 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	_ = src.AddRuntime(ctx, pg18)
	_ = src.AddRuntimeExtension(ctx, pg18, domain.InstalledExtension{Name: "pgvector", Version: "0.8.0"})
	_ = src.PutRuntimeExtensionArtifacts(ctx, pg18, "pgvector", "amd64/ubuntu-24.04", []domain.Artifact{{URL: "https://example.com/pgv.deb", SHA256: "deadbeef", Size: 10, Arch: "amd64/ubuntu-24.04"}})
	_ = src.PutBase(ctx, domain.Base{Name: name("z-base")})
	_ = src.PutBase(ctx, domain.Base{Name: name("a-base")})
	_ = src.PutBranch(ctx, domain.Branch{Name: name("z-br")})
	_ = src.PutBranch(ctx, domain.Branch{Name: name("a-br")})

	var buf bytes.Buffer
	if err := src.WriteBackup(&buf, "node1", taken); err != nil {
		t.Fatal(err)
	}

	// Destination already has an admin user with SessionGen=5 -> restored admin user should bump to 6.
	dst := newCluster(t, 1).leader(t)
	_ = dst.PutUser(ctx, domain.User{ID: domain.AdminUserID, Name: domain.AdminUserID, SessionGen: 5, CreatedAt: taken, UpdatedAt: taken})

	sum, err := dst.RestoreBackup(ctx, bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	st := dst.State()
	if !sum.Admin || st.Users[domain.AdminUserID].SessionGen != 6 || !st.Users[domain.AdminUserID].MustChange {
		t.Errorf("admin user synthesis mismatch: sum=%+v user=%+v", sum, st.Users[domain.AdminUserID])
	}
	if _, ok := st.OAuthClients["oc1"]; !ok {
		t.Errorf("missing OAuthClient oc1: %+v", st.OAuthClients)
	}
	if _, ok := st.OAuthGrants["og1"]; !ok {
		t.Errorf("missing OAuthGrant og1: %+v", st.OAuthGrants)
	}
	if ext, ok := st.RuntimeExtensions["postgres@18.7"]["pgvector"]; !ok || ext.Version != "0.8.0" {
		t.Errorf("missing runtime extension: %+v", st.RuntimeExtensions)
	}
	if arts := st.RuntimeExtensionArtifacts["postgres@18.7"]["pgvector"]["amd64/ubuntu-24.04"]; len(arts) != 1 || arts[0].SHA256 != "deadbeef" {
		t.Errorf("missing runtime extension artifacts: %+v", st.RuntimeExtensionArtifacts)
	}
	if strings.Join(sum.SkippedBases, ",") != "a-base,z-base" {
		t.Errorf("SkippedBases order = %v, want [a-base z-base]", sum.SkippedBases)
	}
	if strings.Join(sum.SkippedBranches, ",") != "a-br,z-br" {
		t.Errorf("SkippedBranches order = %v, want [a-br z-br]", sum.SkippedBranches)
	}
}
