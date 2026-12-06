package plugin

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/pkg/ext"
)

type fakeUserHost struct {
	calls      []string
	fail       error
	lastUpdate ext.UserUpdate
}

func (f *fakeUserHost) ListUsers(context.Context) ([]ext.User, error) {
	f.calls = append(f.calls, "list")
	if f.fail != nil {
		return nil, f.fail
	}
	return []ext.User{{ID: "admin", Name: "admin"}, {ID: "user:a@example.com", Email: "a@example.com", Name: "Alice"}}, nil
}

func (f *fakeUserHost) GetUser(_ context.Context, id string) (ext.User, error) {
	f.calls = append(f.calls, "get "+id)
	if f.fail != nil {
		return ext.User{}, f.fail
	}
	return ext.User{ID: id, Name: "Alice", MustChange: true}, nil
}

func (f *fakeUserHost) CreateUser(_ context.Context, in ext.UserCreate) (ext.User, error) {
	f.calls = append(f.calls, "create "+in.Email)
	if f.fail != nil {
		return ext.User{}, f.fail
	}
	return ext.User{ID: "user:" + in.Email, Email: in.Email, Name: in.Name, MustChange: in.MustChange, HasPassword: !in.EmptyPassword}, nil
}

func (f *fakeUserHost) UpdateUser(_ context.Context, id string, in ext.UserUpdate) (ext.User, error) {
	f.calls = append(f.calls, "update "+id)
	f.lastUpdate = in
	if f.fail != nil {
		return ext.User{}, f.fail
	}
	disabled := in.Disabled != nil && *in.Disabled
	mustChange := in.MustChange != nil && *in.MustChange
	return ext.User{ID: id, Disabled: disabled, MustChange: mustChange}, nil
}

func (f *fakeUserHost) DeleteUser(_ context.Context, id string) error {
	f.calls = append(f.calls, "delete "+id)
	return f.fail
}

func (f *fakeUserHost) VerifyPassword(_ context.Context, client, username, _ string) (ext.User, error) {
	f.calls = append(f.calls, "verify "+client+" "+username)
	if f.fail != nil {
		return ext.User{}, f.fail
	}
	return ext.User{ID: "user:" + username, Email: username, Name: username}, nil
}

func TestRPCError_全センチネルと複数合成とRateLimitedErrorを運ぶ(t *testing.T) {
	sentinels := []error{
		ext.ErrUnauthenticated,
		ext.ErrForbidden,
		ext.ErrStopAuth,
		ext.ErrInvalid,
		ext.ErrAlreadyExists,
		ext.ErrNotFound,
		ext.ErrConflict,
		ext.ErrClusterUpgrading,
		ext.ErrWeakPassword,
		ext.ErrSSORequired,
	}
	for _, s := range sentinels {
		back := toRPC(s).err()
		if !errors.Is(back, s) {
			t.Errorf("sentinel %v lost across RPC: %v", s, back)
		}
	}
	joined := errors.Join(ext.ErrUnauthenticated, ext.ErrStopAuth)
	backJoined := toRPC(joined).err()
	if !errors.Is(backJoined, ext.ErrUnauthenticated) || !errors.Is(backJoined, ext.ErrStopAuth) {
		t.Errorf("joined error lost sentinels: %v", backJoined)
	}
	rl := &ext.RateLimitedError{RetryAfter: 42 * time.Second}
	backRL := toRPC(rl).err()
	var gotRL *ext.RateLimitedError
	if !errors.As(backRL, &gotRL) || gotRL.RetryAfter != 42*time.Second {
		t.Errorf("RateLimitedError = %v (%+v)", backRL, gotRL)
	}
}

func Test_モジュールはエージェントのユーザー操作を呼べる(t *testing.T) {
	fu := &fakeUserHost{}
	st := starter{host: make(chan ext.Host, 1)}
	r := remoteFor(t, ext.Module{Name: "m", Starter: st})
	if err := r.Start(ctx, ext.Host{Node: "n1", Store: memStore{}, Users: fu}); err != nil {
		t.Fatal(err)
	}
	u := (<-st.host).Users
	if u == nil {
		t.Fatal("no user host")
	}
	if list, err := u.ListUsers(ctx); err != nil || len(list) != 2 {
		t.Fatalf("ListUsers = %+v %v", list, err)
	}
	if got, err := u.GetUser(ctx, "user:a@example.com"); err != nil || !got.MustChange {
		t.Fatalf("GetUser = %+v %v", got, err)
	}
	if created, err := u.CreateUser(ctx, ext.UserCreate{Email: "b@example.com", Name: "Bob", Password: "pw", MustChange: true}); err != nil || created.ID != "user:b@example.com" || !created.HasPassword {
		t.Fatalf("CreateUser = %+v %v", created, err)
	}
	dis := true
	if upd, err := u.UpdateUser(ctx, "user:b@example.com", ext.UserUpdate{Disabled: &dis}); err != nil || !upd.Disabled {
		t.Fatalf("UpdateUser = %+v %v", upd, err)
	}
	enable := false
	noMustChange := false
	clearName := ""
	emptyPW := ""
	if _, err := u.UpdateUser(ctx, "user:b@example.com", ext.UserUpdate{Name: &clearName, Password: &emptyPW, Disabled: &enable, MustChange: &noMustChange}); err != nil {
		t.Fatalf("UpdateUser enable = %v", err)
	}
	if fu.lastUpdate.Name == nil || *fu.lastUpdate.Name != "" {
		t.Fatalf("Name=&\"\" lost over RPC: %+v", fu.lastUpdate.Name)
	}
	if fu.lastUpdate.Password == nil || *fu.lastUpdate.Password != "" {
		t.Fatalf("Password=&\"\" lost over RPC: %+v", fu.lastUpdate.Password)
	}
	if fu.lastUpdate.Disabled == nil || *fu.lastUpdate.Disabled {
		t.Fatalf("Disabled=&false lost over RPC: %+v", fu.lastUpdate.Disabled)
	}
	if fu.lastUpdate.MustChange == nil || *fu.lastUpdate.MustChange {
		t.Fatalf("MustChange=&false lost over RPC: %+v", fu.lastUpdate.MustChange)
	}
	if ver, err := u.VerifyPassword(ctx, "1.2.3.4", "b@example.com", "pw"); err != nil || ver.ID != "user:b@example.com" {
		t.Fatalf("VerifyPassword = %+v %v", ver, err)
	}
	if err := u.DeleteUser(ctx, "user:b@example.com"); err != nil {
		t.Fatalf("DeleteUser = %v", err)
	}
	fu.fail = ext.ErrConflict
	if _, err := u.UpdateUser(ctx, "user:a@example.com", ext.UserUpdate{}); !errors.Is(err, ext.ErrConflict) {
		t.Fatalf("error sentinel = %v, want ErrConflict", err)
	}
}

type stampedUserHost struct {
	*fakeUserHost
	stamp string
}

func (s *stampedUserHost) Stamp(context.Context) (string, error) {
	if s.fail != nil {
		return "", s.fail
	}
	return s.stamp, nil
}

// legacyUserHostServer mimics an older agent without the "stamp" UserHostCall op.
type legacyUserHostServer struct{ U ext.UserStore }

func (s *legacyUserHostServer) Call(c UserHostCall, out *UserHostReply) error {
	if c.Op == "stamp" {
		out.Err = toRPC(errors.New(`unknown user host operation "stamp"`))
		return nil
	}
	return (&UserHostServer{U: s.U}).Call(c, out)
}

func TestUserRemote_Stamp委譲と古いホストでのフォールバック(t *testing.T) {
	su := &stampedUserHost{fakeUserHost: &fakeUserHost{}, stamp: "u1"}
	ur := &userRemote{c: dialRPCForTest(t, &UserHostServer{U: su})}
	if got, err := ur.Stamp(ctx); err != nil || got != "u1" {
		t.Fatalf("Stamp = (%q, %v), want u1", got, err)
	}
	su.fail = errors.New("boom")
	if _, err := ur.Stamp(ctx); err == nil {
		t.Fatal("expected error from stampedUserHost")
	}
	plainUR := &userRemote{c: dialRPCForTest(t, &UserHostServer{U: &fakeUserHost{}})}
	if got, err := plainUR.Stamp(ctx); err != nil || got != "" {
		t.Fatalf("plain user Stamp = (%q, %v), want empty", got, err)
	}
	legacyUR := &userRemote{c: dialRPCForTest(t, &legacyUserHostServer{U: &fakeUserHost{}})}
	if got, err := legacyUR.Stamp(ctx); err != nil || got != "" {
		t.Fatalf("legacy user Stamp = (%q, %v), want empty", got, err)
	}
}
