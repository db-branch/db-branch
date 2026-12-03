package execx

import (
	"context"
	"os"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestRunDir_資格情報を子プロセスに渡す(t *testing.T) {
	// The caller's own ids with NoSetGroups need no privilege.
	cred := &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), NoSetGroups: true}
	var out strings.Builder
	if err := (Runner{}).runDir(context.Background(), "", nil, nil, &out, cred, "id", "-u"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != strconv.Itoa(os.Getuid()) {
		t.Errorf("uid = %q", got)
	}
}

func TestAsUser_引いたuidとgidを資格情報にする(t *testing.T) {
	a := AsUser{User: "db-branch", Lookup: func(name string) (*user.User, error) {
		return &user.User{Username: name, Uid: "108", Gid: "112"}, nil
	}}
	cred, err := a.credential()
	if err != nil {
		t.Fatal(err)
	}
	if cred.Uid != 108 || cred.Gid != 112 || cred.NoSetGroups {
		t.Errorf("cred = %+v", cred)
	}
}

func TestAsUser_rootで動くときは別ユーザーで実行する(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to change user")
	}
	a := AsUser{User: "x", Lookup: func(string) (*user.User, error) { return &user.User{Uid: "65534", Gid: "65534"}, nil }}
	out, err := a.RunInput(context.Background(), nil, "id", "-u")
	if err != nil || strings.TrimSpace(string(out)) != "65534" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	if _, err := a.RunInput(context.Background(), nil, "sh", "-c", "exit 3"); err == nil {
		t.Error("want error from failing command")
	}
}
