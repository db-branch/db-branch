package execx_test

import (
	"context"
	"errors"
	"os/user"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/infrastructure/execx"
)

func lookupFixed(uid, gid string) func(string) (*user.User, error) {
	return func(name string) (*user.User, error) { return &user.User{Username: name, Uid: uid, Gid: gid}, nil }
}

func TestAsUser_ユーザーが引けなければrootのまま走らせずエラーにする(t *testing.T) {
	notFound := errors.New("unknown user")
	r := execx.AsUser{User: "db-branch", Lookup: func(string) (*user.User, error) { return nil, notFound }}

	_, err := r.RunInput(context.Background(), strings.NewReader("x"), "cat")
	if !errors.Is(err, notFound) {
		t.Fatalf("want lookup error, got %v", err)
	}
	if _, err := r.Run(context.Background(), "true"); err == nil {
		t.Error("Run: want error")
	}
	if _, err := r.RunInputEnv(context.Background(), []string{"A=b"}, nil, "true"); err == nil {
		t.Error("RunInputEnv: want error")
	}
}

func TestAsUser_rootやroot_groupの資格情報は拒否する(t *testing.T) {
	for _, ids := range [][2]string{{"0", "100"}, {"100", "0"}} {
		r := execx.AsUser{User: "db-branch", Lookup: lookupFixed(ids[0], ids[1])}
		if _, err := r.Run(context.Background(), "true"); err == nil || !strings.Contains(err.Error(), "root") {
			t.Errorf("ids %v: want root refusal, got %v", ids, err)
		}
	}
}

func TestAsUser_数値でないidはエラーにする(t *testing.T) {
	for _, ids := range [][2]string{{"x", "100"}, {"100", "y"}} {
		r := execx.AsUser{User: "db-branch", Lookup: lookupFixed(ids[0], ids[1])}
		if _, err := r.Run(context.Background(), "true"); err == nil {
			t.Errorf("ids %v: want error", ids)
		}
	}
}

func TestAsUser_既定ではOSのユーザー表を引く(t *testing.T) {
	r := execx.AsUser{User: "db-branch-no-such-user-for-test"}
	if _, err := r.Run(context.Background(), "true"); err == nil {
		t.Fatal("want error for an unknown OS user")
	}
}
