package licensing_test

import (
	"strings"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/licensing"
	"github.com/db-branch/db-branch/pkg/ext/license"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
)

type fakeModules struct {
	available  map[string]string
	specs      []domain.ModuleSpec
	installed  []string
	fail       error
	listFail   error
	installErr error
}

func (f *fakeModules) Available(context.Context) (map[string]string, error) {
	return f.available, f.fail
}
func (f *fakeModules) List(context.Context) ([]domain.ModuleSpec, error) { return f.specs, f.listFail }
func (f *fakeModules) Install(_ context.Context, name, _ string) (domain.ModuleSpec, error) {
	if f.installErr != nil {
		return domain.ModuleSpec{}, f.installErr
	}
	f.installed = append(f.installed, name)
	return domain.ModuleSpec{Name: name, Wanted: true}, nil
}

type fakeSettings struct {
	put  map[string]string
	fail error
}

func (f *fakeSettings) Put(_ context.Context, scope string, v map[string]string) error {
	if scope != "core" || f.fail != nil {
		return errors.Join(errors.New("cannot save"), f.fail)
	}
	f.put = v
	return nil
}

func (f *fakeSettings) Values(_ context.Context, scope string) (map[string]string, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	return f.put, nil
}

func keyFor(t *testing.T, root license.LocalSigner, l license.License) string {
	t.Helper()
	issuing := license.NewLocalSigner()
	cert, _ := license.Certify(ctx, root, issuing.Public(), "t", t0.Add(-time.Hour), t0.Add(time.Hour))
	key, err := license.Issue(ctx, issuing, cert, l)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func setup(t *testing.T) (*licensing.Service, license.LocalSigner, *fakeModules, *fakeSettings) {
	root := license.NewLocalSigner()
	mods := &fakeModules{
		available: map[string]string{"auth": "users", "audit": "audit log", "proxysql": "routing"},
		specs:     []domain.ModuleSpec{{Name: "audit", Wanted: true}},
	}
	set := &fakeSettings{}
	s := &licensing.Service{Root: root.Public(), Clock: func() time.Time { return t0 }, Nodes: func() int { return 3 }, Modules: mods, Settings: set}
	return s, root, mods, set
}

func TestVerify_提供終了のモジュールは対象に入れずUnavailableにする(t *testing.T) {
	s, root, mods, _ := setup(t)
	mods.available["masking"] = "Masking"
	mods.available["fsx"] = "FSx storage"
	key := keyFor(t, root, license.License{ID: "L9", Modules: []string{"audit", "fsx", "masking"}, MaxNodes: 5, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	r, err := s.Verify(ctx, key)
	if err != nil || !slices.Equal(r.Modules, []string{"audit", "fsx"}) || !slices.Equal(r.Unavailable, []string{"masking"}) {
		t.Fatalf("modules %v unavailable %v err %v", r.Modules, r.Unavailable, err)
	}
	if r, err := s.Apply(ctx, key); err != nil || slices.Contains(r.Enabled, "masking") || !slices.Contains(r.Enabled, "fsx") {
		t.Errorf("Apply = %+v %v", r, err)
	}
}

func TestVerify_署名と状態と対象モジュールを返す(t *testing.T) {
	s, root, _, set := setup(t)
	key := keyFor(t, root, license.License{ID: "L1", Customer: "Acme", Modules: []string{"auth", "audit", "sso"}, MaxNodes: 5, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	r, err := s.Verify(ctx, key)
	if err != nil || r.State != license.Valid || r.License.Customer != "Acme" {
		t.Fatalf("%+v %v", r, err)
	}
	if !slices.Equal(r.Modules, []string{"audit", "auth"}) || !slices.Equal(r.Unavailable, []string{"sso"}) {
		t.Errorf("modules %v unavailable %v", r.Modules, r.Unavailable)
	}
	if set.put != nil {
		t.Error("verifying saves nothing")
	}
	over := keyFor(t, root, license.License{ID: "L2", Modules: []string{"auth"}, MaxNodes: 2, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	if r, _ := s.Verify(ctx, over); r.State != license.Valid {
		t.Errorf("max_nodes is ignored: %s", r.State)
	}
	if _, err := s.Verify(ctx, "dbbl1.bad"); !errors.Is(err, license.ErrInvalid) {
		t.Errorf("garbage: %v", err)
	}
	other := license.NewLocalSigner()
	if _, err := s.Verify(ctx, keyFor(t, other, license.License{ID: "L3", Modules: []string{"auth"}, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})); !errors.Is(err, license.ErrInvalid) {
		t.Errorf("another root: %v", err)
	}
}

func TestApply_正しいキーを保存し対象のモジュールを有効にする(t *testing.T) {
	s, root, mods, set := setup(t)
	key := keyFor(t, root, license.License{ID: "L1", Modules: []string{"auth", "audit"}, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	r, err := s.Apply(ctx, " "+key+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if set.put["license.key"] != key {
		t.Errorf("saved %v", set.put)
	}
	// audit is already enabled; proxysql is not in the licence.
	if !slices.Equal(mods.installed, []string{"auth"}) || !slices.Equal(r.Enabled, []string{"auth"}) {
		t.Errorf("installed %v, report %v", mods.installed, r.Enabled)
	}
}

func TestApply_使えないキーは保存しない(t *testing.T) {
	s, root, mods, set := setup(t)
	expired := keyFor(t, root, license.License{ID: "L1", Modules: []string{"auth"}, IssuedAt: t0.Add(-30 * time.Minute), Expires: t0.Add(-time.Minute)})
	if _, err := s.Apply(ctx, expired); !errors.Is(err, licensing.ErrUnusable) {
		t.Errorf("expired: %v", err)
	}
	if _, err := s.Apply(ctx, "nonsense"); err == nil {
		t.Error("invalid key applied")
	}
	if set.put != nil || len(mods.installed) != 0 {
		t.Errorf("saved %v installed %v", set.put, mods.installed)
	}
}

func TestApply_全モジュールのライセンスは勝手に入れない(t *testing.T) {
	s, root, mods, set := setup(t)
	key := keyFor(t, root, license.License{ID: "L1", Modules: []string{"*"}, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	r, err := s.Apply(ctx, key)
	if err != nil || set.put == nil || len(mods.installed) != 0 || !r.All {
		t.Errorf("%+v %v installed %v", r, err, mods.installed)
	}
}

func TestLicensing_オフラインAPTエラー時でもVerifyとApplyが成功する(t *testing.T) {
	s, root, mods, set := setup(t)
	mods.fail = errors.New("apt: cannot reach the repository")
	key := keyFor(t, root, license.License{ID: "L1", Modules: []string{"auth", "*"}, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	r, err := s.Verify(ctx, key)
	if err != nil || r.State != license.Valid || !r.All || !r.Offline || !slices.Equal(r.Unavailable, []string{"auth"}) {
		t.Fatalf("verify: %+v %v", r, err)
	}
	if _, err := s.Apply(ctx, key); err != nil || set.put["license.key"] != key || len(mods.installed) != 0 {
		t.Errorf("apply: %v saved %v installed %v", err, set.put, mods.installed)
	}
}

func TestVerify_キャンセルされたときはオフライン扱いにせずエラーを返す(t *testing.T) {
	s, root, mods, _ := setup(t)
	mods.fail = context.Canceled
	key := keyFor(t, root, license.License{ID: "L1", Modules: []string{"auth"}, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	c, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Verify(c, key); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

func TestVerify_ルート鍵がなければ検証できない(t *testing.T) {
	s, _, _, _ := setup(t)
	s.Root = nil
	if _, err := s.Verify(ctx, "x"); !errors.Is(err, licensing.ErrNoRoot) {
		t.Errorf("%v", err)
	}
}

func TestApply_保存や有効化に失敗したら伝える(t *testing.T) {
	s, root, mods, set := setup(t)
	key := keyFor(t, root, license.License{ID: "L1", Modules: []string{"auth"}, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	set.fail = errors.New("no leader")
	if _, err := s.Apply(ctx, key); err == nil {
		t.Error("save failure")
	}
	set.fail = nil
	mods.listFail = errors.New("store down")
	if _, err := s.Apply(ctx, key); err == nil {
		t.Error("list failure")
	}
	mods.listFail = nil
	mods.installErr = errors.New("no package")
	r, err := s.Apply(ctx, key)
	if err == nil || len(r.Enabled) != 0 {
		t.Errorf("install failure: %+v %v", r, err)
	}
}

func TestCurrent_保存したキーを確かめる(t *testing.T) {
	s, root, _, set := setup(t)
	if r, ok, err := s.Current(ctx); ok || err != nil || !r.Free {
		t.Errorf("no key is Free: %+v %v %v", r, ok, err)
	}
	key := keyFor(t, root, license.License{ID: "L1", Modules: []string{"auth"}, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	set.put = map[string]string{"license.key": key}
	r, ok, err := s.Current(ctx)
	if !ok || err != nil || r.License.ID != "L1" {
		t.Errorf("%+v %v %v", r, ok, err)
	}
	set.fail = errors.New("no leader")
	if _, _, err := s.Current(ctx); err == nil {
		t.Error("settings unreadable")
	}
}

func TestCurrent_無効なキーはFreeとして扱い理由を添える(t *testing.T) {
	s, root, _, set := setup(t)
	other := license.NewLocalSigner()
	for name, key := range map[string]string{
		"garbage":       "dbbl1.garbage",
		"not a key":     "hello",
		"bad signature": keyFor(t, other, license.License{ID: "F1", Modules: []string{"*"}, Plan: license.Business, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)}),
	} {
		set.put = map[string]string{"license.key": key}
		r, ok, err := s.Current(ctx)
		if !ok || err != nil || !r.Free || r.Invalid == "" || r.License.Seats() != license.FreeUsers || r.License.Has(license.FeatureAudit) || r.State != license.Valid {
			t.Errorf("%s: want Free with a reason, got %+v %v %v", name, r, ok, err)
		}
	}
	// Past the grace period: Free, with the date in the reason.
	set.put = map[string]string{"license.key": keyFor(t, root, license.License{ID: "E1", Modules: []string{"*"}, Plan: license.Business, GraceDays: 7, IssuedAt: t0, Expires: t0.AddDate(0, 0, 10)})}
	s.Clock = func() time.Time { return t0.AddDate(0, 0, 18) }
	if r, ok, err := s.Current(ctx); !ok || err != nil || !r.Free || !strings.Contains(r.Invalid, "E1") || r.License.Plan != license.PlanFree {
		t.Errorf("expired past grace: %+v %v %v", r, ok, err)
	}
	// In the grace period the key still applies, as before.
	s.Clock = func() time.Time { return t0.AddDate(0, 0, 12) }
	if r, ok, err := s.Current(ctx); !ok || err != nil || r.Free || r.Invalid != "" || r.License.ID != "E1" || r.State != license.Grace {
		t.Errorf("in grace: %+v %v %v", r, ok, err)
	}
	// A build that cannot verify keys cannot say the key is bad.
	s.Root = nil
	if _, ok, err := s.Current(ctx); !ok || !errors.Is(err, licensing.ErrNoRoot) {
		t.Errorf("no root: %v %v", ok, err)
	}
}

func TestCurrent_キーがなければFreeを返し期限も試用もない(t *testing.T) {
	s, root, _, set := setup(t)
	{
		r, ok, err := s.Current(ctx)
		if ok || err != nil || !r.Free || !r.All || r.State != license.Valid || r.License.Seats() != 5 || r.License.Plan != license.PlanFree {
			t.Fatalf("free: %+v %v %v", r, ok, err)
		}
	}
	s.Clock = func() time.Time { return t0.AddDate(5, 0, 0) }
	if r, _, _ := s.Current(ctx); r.State != license.Valid {
		t.Errorf("Free never expires: %+v", r)
	}
	// A saved key replaces Free.
	set.put = map[string]string{"license.key": keyFor(t, root, license.License{ID: "L1", Modules: []string{"auth"}, IssuedAt: t0, Expires: t0.AddDate(10, 0, 0)})}
	if r, ok, err := s.Current(ctx); !ok || err != nil || r.Free || r.License.ID != "L1" {
		t.Errorf("with a key: %+v %v %v", r, ok, err)
	}
	set.put = nil
	set.fail = errors.New("no leader")
	if _, ok, err := s.Current(ctx); ok || err == nil {
		t.Errorf("settings unreadable: %v %v", ok, err)
	}
}

func TestSeats_保存したキーの人数上限を返し読めなければゆるい側に倒す(t *testing.T) {
	s, root, _, set := setup(t)
	if n := s.Seats(ctx); n != license.FreeUsers {
		t.Errorf("no key: %d, want %d", n, license.FreeUsers)
	}
	team := keyFor(t, root, license.License{ID: "L1", Modules: []string{"*"}, Plan: license.Team, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	set.put = map[string]string{"license.key": team}
	if n := s.Seats(ctx); n != 20 {
		t.Errorf("team: %d", n)
	}
	biz := keyFor(t, root, license.License{ID: "L2", Modules: []string{"*"}, Plan: license.Business, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	set.put = map[string]string{"license.key": biz}
	if n := s.Seats(ctx); n != 0 {
		t.Errorf("business: %d, want 0 (no limit)", n)
	}
	custom := keyFor(t, root, license.License{ID: "L3", Modules: []string{"*"}, Plan: license.Team, MaxUsers: 12, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	set.put = map[string]string{"license.key": custom}
	if n := s.Seats(ctx); n != 12 {
		t.Errorf("max_users: %d", n)
	}
	// Past its end an expired key is Free (five people); in its grace period it still counts by its own seats.
	s.Clock = func() time.Time { return t0.AddDate(3, 0, 0) }
	if n := s.Seats(ctx); n != license.FreeUsers {
		t.Errorf("expired: %d", n)
	}
	graceKey := keyFor(t, root, license.License{ID: "L4", Modules: []string{"*"}, Plan: license.Team, MaxUsers: 12, GraceDays: 30, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0)})
	set.put = map[string]string{"license.key": graceKey}
	s.Clock = func() time.Time { return t0.AddDate(1, 0, 10) }
	if n := s.Seats(ctx); n != 12 {
		t.Errorf("in grace: %d", n)
	}
	set.put = map[string]string{"license.key": "dbbl1.garbage"}
	if n := s.Seats(ctx); n != license.FreeUsers {
		t.Errorf("an invalid key is Free: %d", n)
	}
	set.put = nil
	set.fail = errors.New("no leader")
	if n := s.Seats(ctx); n != 0 {
		t.Errorf("settings unreadable: %d, want 0 (no limit)", n)
	}
	s.Root = nil
	set.fail = nil
	set.put = map[string]string{"license.key": team}
	if n := s.Seats(ctx); n != license.FreeUsers {
		t.Errorf("a build that cannot verify keys: %d", n)
	}
}

func TestAuditLicensed_監査ログはBusinessの有効なキーのときだけ使える(t *testing.T) {
	s, root, _, set := setup(t)
	if s.AuditLicensed(ctx) {
		t.Error("no key (Free) has no audit log")
	}
	key := func(plan string, mods []string, days int, grace int) string {
		return keyFor(t, root, license.License{ID: "A-" + plan, Modules: mods, Plan: plan, GraceDays: grace, IssuedAt: t0, Expires: t0.AddDate(0, 0, days)})
	}
	for _, c := range []struct {
		name string
		key  string
		want bool
	}{
		{"team", key(license.Team, []string{"*"}, 365, 0), false},
		{"lite", key(license.Lite, []string{"*"}, 365, 0), false},
		{"business", key(license.Business, []string{"*"}, 365, 0), true},
		{"business without the audit module in the key", key(license.Business, []string{"auth"}, 365, 0), false},
		{"business, expired", key(license.Business, []string{"*"}, -10, 0), false},
		{"business, expired but in grace", key(license.Business, []string{"*"}, -10, 30), true},
		{"garbage", "dbbl1.garbage", false},
	} {
		set.put = map[string]string{"license.key": c.key}
		if got := s.AuditLicensed(ctx); got != c.want {
			t.Errorf("%s: AuditLicensed = %v, want %v", c.name, got, c.want)
		}
	}
	set.fail = errors.New("raft down")
	if s.AuditLicensed(ctx) {
		t.Error("an unreadable store never closes the audit gate")
	}
}
