package httpapi

import (
	"context"
	"errors"
	"testing"

	"github.com/db-branch/db-branch/pkg/ext"
)

type failingAuthorizer struct{ err error }

func (f failingAuthorizer) Authorize(context.Context, ext.Principal, string, ext.Resource) error {
	return f.err
}

func TestRecoveringAuthorizer_飛ばすのは落ちたモジュールに限りadminのセッションだけ(t *testing.T) {
	gone := errors.New("connection is shut down")
	a := recoveringAuthorizer{next: failingAuthorizer{gone}, s: &Server{}}
	admin := ext.Principal{ID: "admin", Roles: []string{"admin"}}
	if err := a.Authorize(context.Background(), admin, "branch.read", ext.Resource{}); err != nil {
		t.Errorf("the admin session with the module gone: %v", err)
	}
	// A token of the admin carries a scope: the module judges it.
	tok := ext.Principal{ID: "admin", Roles: []string{"scope:branches"}}
	if err := a.Authorize(context.Background(), tok, "branch.read", ext.Resource{}); !errors.Is(err, gone) {
		t.Errorf("a scoped token of the admin: %v", err)
	}
	if err := a.Authorize(context.Background(), ext.Principal{ID: "user:a@x.io"}, "branch.read", ext.Resource{}); !errors.Is(err, gone) {
		t.Errorf("a module user: %v", err)
	}
	// A request whose caller has gone away is not waved through.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.Authorize(ctx, admin, "branch.read", ext.Resource{}); !errors.Is(err, gone) {
		t.Errorf("a cancelled request: %v", err)
	}
}

func TestIsAdminName_coreが受け付ける綴りに合わせる(t *testing.T) {
	for _, n := range []string{"admin", "Admin", "ADMIN", " admin "} {
		if !isAdminName(n) {
			t.Errorf("%q is the built-in admin for core", n)
		}
	}
	for _, n := range []string{"", "root", "admin2", "user:admin@x.io", "admin@x.io"} {
		if isAdminName(n) {
			t.Errorf("%q is not the built-in admin", n)
		}
	}
}
