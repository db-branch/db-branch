package license_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/pkg/ext/license"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
)

func issue(t *testing.T, root, issuing license.Signer, l license.License) string {
	t.Helper()
	cert, err := license.Certify(ctx, root, issuing.Public(), "issuer-2026", t0.AddDate(0, -1, 0), t0.AddDate(1, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	key, err := license.Issue(ctx, issuing, cert, l)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func lic() license.License {
	return license.License{ID: "L-1", Customer: "Acme", Modules: []string{"auth", "audit"}, MaxNodes: 3, IssuedAt: t0, Expires: t0.AddDate(1, 0, 0), GraceDays: 14}
}

func TestCheck_正しく発行されたライセンスは通り状態を判断する(t *testing.T) {
	root, issuing := license.NewLocalSigner(), license.NewLocalSigner()
	key := issue(t, root, issuing, lic())
	pub, err := license.ParsePublicKey(license.PublicPEM(root.Public()))
	if err != nil {
		t.Fatal(err)
	}
	l, st, err := license.Check(pub, key, "audit", t0.AddDate(0, 6, 0), 3)
	if err != nil || st != license.Valid || l.Customer != "Acme" || !st.Usable() {
		t.Fatalf("Check = %+v %s %v", l, st, err)
	}
	for when, want := range map[time.Time]license.State{
		t0.AddDate(1, 0, 3):  license.Grace,
		t0.AddDate(1, 0, 15): license.Expired,
	} {
		if _, st, _ := license.Check(pub, key, "audit", when, 3); st != want {
			t.Errorf("%v: %s, want %s", when, st, want)
		}
	}
	if license.Expired.Usable() || license.OverNodes.Usable() {
		t.Error("expired and over-nodes are not usable")
	}
	// The number of nodes is no longer limited: max_nodes is read and ignored.
	if _, st, _ := license.Check(pub, key, "audit", t0, 4000); st != license.Valid {
		t.Errorf("many nodes: %s, want valid", st)
	}
	if _, _, err := license.Check(pub, key, "billing", t0, 1); !errors.Is(err, license.ErrNotCovered) {
		t.Errorf("module not bought: %v", err)
	}
	all := lic()
	all.Modules, all.MaxNodes = []string{"*"}, 0
	if _, st, err := license.Check(pub, issue(t, root, issuing, all), "anything", t0, 100); err != nil || st != license.Valid {
		t.Errorf("all modules, no node limit: %s %v", st, err)
	}
}

func TestVerify_偽物や改ざんや別の根の鍵は断る(t *testing.T) {
	root, issuing := license.NewLocalSigner(), license.NewLocalSigner()
	key := issue(t, root, issuing, lic())
	parts := strings.Split(key, ".")

	other := license.NewLocalSigner()
	if _, err := license.Verify(other.Public(), key); !errors.Is(err, license.ErrInvalid) {
		t.Errorf("another root: %v", err)
	}
	// A licence signed by a key the root never certified.
	rogue := license.NewLocalSigner()
	forged := issue(t, rogue, rogue, lic())
	fp := strings.Split(forged, ".")
	if _, err := license.Verify(root.Public(), strings.Join(append(fp[:3], parts[3], parts[4]), ".")); !errors.Is(err, license.ErrInvalid) {
		t.Errorf("signature by an uncertified key: %v", err)
	}
	// Tampered payload (more nodes).
	tampered := append([]string{}, parts...)
	tampered[1] = strings.Replace(parts[1], "A", "B", 1)
	if _, err := license.Verify(root.Public(), strings.Join(tampered, ".")); !errors.Is(err, license.ErrInvalid) {
		t.Errorf("tampered: %v", err)
	}
	for _, bad := range []string{"", "dbbl1.a.b", "xxxx.a.b.c.d", "dbbl1.!!.b.c.d", "dbbl1." + parts[1] + "." + parts[2] + ".!!.x"} {
		if _, err := license.Verify(root.Public(), bad); !errors.Is(err, license.ErrInvalid) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestVerify_証明書の期間外に発行したものは断る(t *testing.T) {
	root, issuing := license.NewLocalSigner(), license.NewLocalSigner()
	late := lic()
	late.IssuedAt = t0.AddDate(2, 0, 0) // after the issuer certificate ran out
	if _, err := license.Verify(root.Public(), issue(t, root, issuing, late)); !errors.Is(err, license.ErrInvalid) {
		t.Errorf("issued after the certificate: %v", err)
	}
}

type badSigner struct{ license.LocalSigner }

func (badSigner) Sign(context.Context, []byte) ([]byte, error) { return nil, errors.New("kms down") }

func Test鍵の扱いの失敗(t *testing.T) {
	if _, err := license.ParsePublicKey([]byte("nope")); !errors.Is(err, license.ErrInvalid) {
		t.Error("no pem")
	}
	k384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if _, err := license.ParsePublicKey(license.PublicPEM(&k384.PublicKey)); !errors.Is(err, license.ErrInvalid) {
		t.Error("P-384 accepted")
	}
	root := license.NewLocalSigner()
	if _, err := license.Certify(ctx, badSigner{root}, root.Public(), "x", t0, t0); err == nil {
		t.Error("root signing failure")
	}
	if _, err := license.Certify(ctx, root, &ecdsa.PublicKey{}, "x", t0, t0); err == nil {
		t.Error("bad issuing key")
	}
	if _, err := license.Issue(ctx, badSigner{root}, "c.d", lic()); err == nil {
		t.Error("issuing failure")
	}
	// An issuer certificate holding a non-P-256 key.
	cert, _ := license.Certify(ctx, root, &k384.PublicKey, "x", t0.AddDate(-1, 0, 0), t0.AddDate(1, 0, 0))
	issuing := license.LocalSigner{Key: k384}
	key, _ := license.Issue(ctx, issuing, cert, lic())
	if _, err := license.Verify(root.Public(), key); !errors.Is(err, license.ErrInvalid) {
		t.Errorf("P-384 issuer: %v", err)
	}
}

func TestPlan_監査ログはBusinessだけでほかの機能はどのプランでも使える(t *testing.T) {
	others := []string{license.FeatureUsers, license.FeatureSSO, license.FeatureHistory}
	for _, c := range []struct {
		plan  string
		audit bool
	}{
		{license.PlanFree, false}, {license.Lite, false}, {license.Team, false}, {"startup", false}, {"growth", false},
		{license.Business, true}, {"enterprise", true}, {"", true},
	} {
		l := license.License{Plan: c.plan}
		for _, f := range others {
			if !l.Has(f) {
				t.Errorf("%q should have %s", c.plan, f)
			}
		}
		if l.Has(license.FeatureAudit) != c.audit {
			t.Errorf("%q: audit = %v, want %v", c.plan, !c.audit, c.audit)
		}
		// Discontinued, opt-in features stay opt-in.
		if l.Has(license.FeatureMasking) || l.Has(license.FeatureDiff) {
			t.Errorf("%q must not have masking or diff", c.plan)
		}
	}
	if (license.License{Plan: "bogus"}).Has(license.FeatureUsers) {
		t.Error("an unknown plan has nothing")
	}
	if !license.ValidPlan(license.Lite) || !license.ValidPlan(license.Team) || !license.ValidPlan(license.Business) || license.ValidPlan("growth") || license.ValidPlan("bogus") {
		t.Error("ValidPlan: keys are issued for lite, team or business only")
	}
}

func TestSeats_プランが人数の上限を決めMaxUsersが上書きする(t *testing.T) {
	for _, c := range []struct {
		l    license.License
		want int
	}{
		{license.License{Plan: license.Lite}, 20},
		{license.License{Plan: license.Team}, 20},
		{license.License{Plan: license.Business}, 0},
		{license.License{Plan: "startup"}, 20},
		{license.License{Plan: "enterprise"}, 0},
		{license.License{Plan: ""}, 0},
		{license.License{Plan: license.Team, MaxUsers: 50}, 50},
		{license.License{Plan: license.Business, MaxUsers: 100}, 100},
		{license.License{Plan: license.Team, MaxUsers: -3}, 20},
		{license.License{Plan: "bogus"}, license.FreeUsers},
	} {
		if got := c.l.Seats(); got != c.want {
			t.Errorf("%+v: Seats() = %d, want %d", c.l, got, c.want)
		}
	}
	if license.PlanUsers(license.Team) != 20 || license.PlanUsers(license.Business) != 0 || license.PlanUsers("bogus") != license.FreeUsers {
		t.Error("PlanUsers")
	}
}

func TestFree_キーなしでも5人までは有料モジュールがすべて使えて期限がない(t *testing.T) {
	l := license.Free()
	if l.Seats() != 5 || license.FreeUsers != 5 || l.Plan != license.PlanFree {
		t.Fatalf("Free = %+v, seats %d", l, l.Seats())
	}
	for _, f := range []string{license.FeatureUsers, license.FeatureSSO, license.FeatureHistory, license.FeatureTunnel} {
		if !l.Has(f) {
			t.Errorf("Free should have %s", f)
		}
	}
	if l.Has(license.FeatureAudit) {
		t.Error("Free has no audit log: Business only")
	}
	if !l.Covers("auth") || !l.Covers("fsx") || l.Has(license.FeatureMasking) || l.Has(license.FeatureDiff) {
		t.Error("Free covers every paid module but not the discontinued opt-ins")
	}
	if st := l.State(t0.AddDate(50, 0, 0), 9999); st != license.Valid {
		t.Errorf("Free never expires: %s", st)
	}
}

func TestVerify_人数の項目は署名されて戻り古い鍵はそれを持たない(t *testing.T) {
	root, issuing := license.NewLocalSigner(), license.NewLocalSigner()
	l := lic()
	l.Plan, l.MaxUsers = license.Team, 35
	got, err := license.Verify(root.Public(), issue(t, root, issuing, l))
	if err != nil || got.MaxUsers != 35 || got.Seats() != 35 {
		t.Fatalf("Verify = %+v %v", got, err)
	}
	old, err := license.Verify(root.Public(), issue(t, root, issuing, lic()))
	if err != nil || old.MaxUsers != 0 {
		t.Fatalf("a key without max_users: %+v %v", old, err)
	}
}

func TestVerify_以前のプランのキーは今のプランとして読む(t *testing.T) {
	root, issuing := license.NewLocalSigner(), license.NewLocalSigner()
	for old, now := range map[string]string{"startup": license.Team, "growth": license.Team, "enterprise": license.Business, "": license.Business, license.Team: license.Team} {
		l := lic()
		l.Plan = old
		got, err := license.Verify(root.Public(), issue(t, root, issuing, l))
		if err != nil || got.Plan != now {
			t.Errorf("%q reads as %q (%v), want %q", old, got.Plan, err, now)
		}
	}
}

func TestVerify_サブスクリプションの項目は署名されて戻り古い鍵はそれを持たない(t *testing.T) {
	root, issuing := license.NewLocalSigner(), license.NewLocalSigner()
	l := lic()
	l.Billing, l.Subscription, l.RenewURL = license.Monthly, "sub_123", "https://licenses.example.com/renew"
	got, err := license.Verify(root.Public(), issue(t, root, issuing, l))
	if err != nil || got.Billing != "monthly" || got.Subscription != "sub_123" || got.RenewURL != l.RenewURL {
		t.Fatalf("%+v %v", got, err)
	}
	old, err := license.Verify(root.Public(), issue(t, root, issuing, lic()))
	if err != nil || old.Billing != "" || old.Subscription != "" || old.RenewURL != "" {
		t.Errorf("%+v %v", old, err)
	}
	if license.Yearly != "yearly" {
		t.Error(license.Yearly)
	}
}

func TestHas_マスク管理はどのプランにも入らずモジュールを名指ししたときだけ使える(t *testing.T) {
	for _, plan := range []string{license.Lite, license.Team, license.Business} {
		l := license.License{Plan: plan, Modules: []string{"*"}}
		if l.Has(license.FeatureMasking) {
			t.Errorf("a plain %s key must not enable masking governance", plan)
		}
		l.Modules = []string{"auth", "masking"}
		if !l.Has(license.FeatureMasking) {
			t.Errorf("a %s key naming the masking module enables it", plan)
		}
	}
}

func TestHas_diffはどのプランにも入らずモジュールを名指ししたときだけ使える(t *testing.T) {
	for _, plan := range []string{license.Lite, license.Team, license.Business, "startup"} {
		l := license.License{Plan: plan, Modules: []string{"*"}}
		if l.Has(license.FeatureDiff) {
			t.Errorf("a plain %s key must not enable diff", plan)
		}
		l.Modules = []string{"history", "diff"}
		if !l.Has(license.FeatureDiff) {
			t.Errorf("a %s key naming the diff module enables it", plan)
		}
	}
	if license.Free().Has(license.FeatureDiff) {
		t.Error("Free does not enable diff")
	}
}

func TestHas_tunnel機能はLite_Team_Businessに含まれ未知プランでは無効(t *testing.T) {
	for _, plan := range []string{license.Lite, license.Team, license.Business, license.PlanFree} {
		l := license.License{Plan: plan}
		if !l.Has(license.FeatureTunnel) {
			t.Errorf("plan %s should include FeatureTunnel", plan)
		}
	}
	if (license.License{Plan: "unknown"}).Has(license.FeatureTunnel) {
		t.Error("unknown plan must not include FeatureTunnel")
	}
}
