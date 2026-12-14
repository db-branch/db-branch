package seats_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/seats"
)

var (
	ctx = context.Background()
	now = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
)

type fakeStore struct {
	seats    map[string]time.Time
	touches  int
	readErr  error
	touchErr error
}

func (f *fakeStore) TouchSeat(_ context.Context, id string, at time.Time) error {
	if f.touchErr != nil {
		return f.touchErr
	}
	f.touches++
	if f.seats == nil {
		f.seats = map[string]time.Time{}
	}
	f.seats[id] = time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
	return nil
}

func (f *fakeStore) ReleaseSeat(_ context.Context, id string) error {
	if f.touchErr != nil {
		return f.touchErr
	}
	delete(f.seats, id)
	return nil
}

func (f *fakeStore) Seats(context.Context) (map[string]time.Time, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := map[string]time.Time{}
	for k, v := range f.seats {
		out[k] = v
	}
	return out, nil
}

type rig struct {
	*seats.Service
	store *fakeStore
	limit int
	paid  bool
}

func newRig(limit int, signedIn ...string) *rig {
	r := &rig{store: &fakeStore{seats: map[string]time.Time{}}, limit: limit, paid: true}
	for _, id := range signedIn {
		r.store.seats[id] = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	}
	r.Service = &seats.Service{
		Store: r.store,
		Clock: func() time.Time { return now },
		Limit: func(context.Context) int { return r.limit },
		Paid:  func(context.Context) bool { return r.paid },
	}
	return r
}

func TestAdmitLogin_5人目は入れて6人目の初回ログインは断る(t *testing.T) {
	r := newRig(5, "u1", "u2", "u3", "u4")
	if err := r.AdmitLogin(ctx, "u5"); err != nil {
		t.Fatalf("5th person: %v", err)
	}
	_ = r.RecordLogin(ctx, "u5")
	err := r.AdmitLogin(ctx, "u6")
	var le *domain.SeatLimitError
	if !errors.Is(err, domain.ErrSeatLimit) || !errors.As(err, &le) || le.Used != 5 || le.Limit != 5 {
		t.Fatalf("6th person: %v", err)
	}
}

func TestAdmitLogin_超過しても人数に入っている人は入れる(t *testing.T) {
	r := newRig(5, "u1", "u2", "u3", "u4", "u5", "u6", "u7") // 7 of 5: the limit was lowered
	for _, id := range []string{"u1", "u7"} {
		if err := r.AdmitLogin(ctx, id); err != nil {
			t.Errorf("%s is counted and must sign in: %v", id, err)
		}
	}
	if err := r.AdmitLogin(ctx, "u8"); !errors.Is(err, domain.ErrSeatLimit) {
		t.Errorf("a new person: %v", err)
	}
}

func TestAdmitLogin_30日の境目で枠が空く(t *testing.T) {
	r := newRig(2, "u1")
	r.store.seats["u2"] = time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC) // 29 days before the 5th: counts
	if err := r.AdmitLogin(ctx, "u3"); !errors.Is(err, domain.ErrSeatLimit) {
		t.Fatalf("29 days: %v", err)
	}
	r.store.seats["u2"] = time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC) // 30 days before: dropped out
	if err := r.AdmitLogin(ctx, "u3"); err != nil {
		t.Fatalf("30 days: %v", err)
	}
}

func TestAdmitLogin_組み込みのadminは数えず断らない(t *testing.T) {
	r := newRig(1, "u1")
	if err := r.AdmitLogin(ctx, domain.AdminUserID); err != nil {
		t.Fatalf("admin: %v", err)
	}
	if err := r.RecordLogin(ctx, domain.AdminUserID); err != nil || r.store.touches != 0 {
		t.Errorf("admin is not recorded: %v, touches %d", err, r.store.touches)
	}
	u, _ := r.Usage(ctx)
	if u.Used != 1 {
		t.Errorf("used = %d, want 1 (admin not counted)", u.Used)
	}
}

func TestAdmitLogin_有料モジュールがなければ数えず制限もしない(t *testing.T) {
	r := newRig(1, "u1", "u2")
	r.paid = false
	if err := r.AdmitLogin(ctx, "u3"); err != nil {
		t.Errorf("no paid module: %v", err)
	}
	if err := r.RecordLogin(ctx, "u3"); err != nil || r.store.touches != 0 {
		t.Errorf("nothing is recorded: %v, touches %d", err, r.store.touches)
	}
	if u, err := r.Usage(ctx); err != nil || u.Enabled {
		t.Errorf("Usage = %+v %v, want disabled", u, err)
	}
	if err := r.AdmitNewUser(ctx, "new@x.io"); err != nil {
		t.Errorf("new user without a paid module: %v", err)
	}
}

func TestAdmitLogin_上限なしなら誰でも入れる(t *testing.T) {
	r := newRig(0, "u1", "u2", "u3", "u4", "u5", "u6", "u7")
	if err := r.AdmitLogin(ctx, "u99"); err != nil {
		t.Errorf("unlimited: %v", err)
	}
	if u, _ := r.Usage(ctx); u.Limit != 0 || u.Used != 7 || u.Over {
		t.Errorf("Usage = %+v", u)
	}
}

func TestAdmitLogin_台帳が読めないときは通す(t *testing.T) {
	r := newRig(1, "u1")
	r.store.readErr = errors.New("raft down")
	if err := r.AdmitLogin(ctx, "u2"); err != nil {
		t.Errorf("fail open: %v", err)
	}
	if err := r.AdmitNewUser(ctx, "new@x.io"); err != nil {
		t.Errorf("fail open: %v", err)
	}
	if _, err := r.Usage(ctx); err == nil {
		t.Error("Usage should report the read error")
	}
}

func TestAdmitNewUser_人数が上限に達していたら新しい利用者を断る(t *testing.T) {
	r := newRig(3, "u1", "u2")
	if err := r.AdmitNewUser(ctx, "new@x.io"); err != nil {
		t.Fatalf("room for a third: %v", err)
	}
	r.store.seats["u3"] = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	if err := r.AdmitNewUser(ctx, "new@x.io"); !errors.Is(err, domain.ErrSeatLimit) {
		t.Fatalf("full: %v", err)
	}
}

func TestRecordLogin_同じ日の2回目は書かず翌日は書く(t *testing.T) {
	r := newRig(5)
	_ = r.RecordLogin(ctx, "u1")
	_ = r.RecordLogin(ctx, "u1")
	if r.store.touches != 1 {
		t.Fatalf("touches = %d, want 1", r.store.touches)
	}
	now = now.AddDate(0, 0, 1)
	defer func() { now = now.AddDate(0, 0, -1) }()
	_ = r.RecordLogin(ctx, "u1")
	if r.store.touches != 2 {
		t.Errorf("touches = %d, want 2", r.store.touches)
	}
	r.store.touchErr = errors.New("cluster upgrading")
	if err := r.RecordLogin(ctx, "u2"); err == nil {
		t.Error("a write failure is reported (the caller only logs it)")
	}
}

func TestUsage_人数と上限と超過(t *testing.T) {
	r := newRig(5, "u1", "u2", "u3", "u4", "u5")
	u, err := r.Usage(ctx)
	if err != nil || !u.Enabled || u.Used != 5 || u.Limit != 5 || u.Over || u.WindowDays != domain.SeatDays {
		t.Fatalf("at the limit: %+v %v", u, err)
	}
	r.store.seats["u6"] = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	if u, _ = r.Usage(ctx); !u.Over || u.Used != 6 {
		t.Errorf("over: %+v", u)
	}
}

func TestAdmitNewUser_すでに数えられた人のアカウントは上限でも作り直せる(t *testing.T) {
	r := newRig(2, "u1")
	id := domain.UserIDForEmail("back@x.io")
	r.store.seats[id] = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	if err := r.AdmitNewUser(ctx, "back@x.io"); err != nil {
		t.Errorf("a counted person re-created: %v", err)
	}
	if err := r.AdmitNewUser(ctx, "other@x.io"); !errors.Is(err, domain.ErrSeatLimit) {
		t.Errorf("a new person at the limit: %v", err)
	}
}

func TestRelease_消した人の席を台帳から外し人数が実際に戻る(t *testing.T) {
	r := newRig(2, "user:a@x.io", "user:b@x.io")
	if u, _ := r.Usage(ctx); u.Used != 2 {
		t.Fatalf("Usage = %+v", u)
	}
	if err := r.AdmitNewUser(ctx, "new@x.io"); !errors.Is(err, domain.ErrSeatLimit) {
		t.Fatalf("full: %v", err)
	}
	if err := r.Release(ctx, "user:a@x.io"); err != nil {
		t.Fatal(err)
	}
	if u, _ := r.Usage(ctx); u.Used != 1 || u.Over {
		t.Errorf("after the release: %+v", u)
	}
	if err := r.AdmitNewUser(ctx, "new@x.io"); err != nil {
		t.Errorf("room again: %v", err)
	}
	// Nobody else is touched; the built-in admin and an empty id are no-ops.
	if err := r.Release(ctx, domain.AdminUserID); err != nil || r.Release(ctx, "") != nil {
		t.Error("admin and empty are not counted")
	}
	if u, _ := r.Usage(ctx); u.Used != 1 {
		t.Errorf("Usage = %+v", u)
	}
	// Service tokens, anonymous, and local callers are never counted as seats.
	for _, nonSeat := range []string{"token:ci-1", "anonymous", "local"} {
		rFull := newRig(1, "user:a@x.io")
		if err := rFull.AdmitLogin(ctx, nonSeat); err != nil {
			t.Errorf("%q admitted unexpectedly failed: %v", nonSeat, err)
		}
		if err := rFull.RecordLogin(ctx, nonSeat); err != nil || rFull.store.touches != 0 {
			t.Errorf("%q recorded seat touches=%d err=%v", nonSeat, rFull.store.touches, err)
		}
	}
	// Without a paid module nothing is kept, so nothing is released; a failing store is reported.
	r.paid = false
	if err := r.Release(ctx, "user:b@x.io"); err != nil || len(r.store.seats) != 1 {
		t.Errorf("no paid module: %v %v", err, r.store.seats)
	}
	r.paid = true
	r.store.touchErr = errors.New("raft down")
	if err := r.Release(ctx, "user:b@x.io"); err == nil {
		t.Error("a failing store is reported")
	}
}
