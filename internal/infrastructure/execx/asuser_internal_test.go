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

func TestAsUser_実行して標準出力とエラーを返す(t *testing.T) {
	own := &user.User{Uid: strconv.Itoa(os.Getuid()), Gid: strconv.Itoa(os.Getgid())}
	if os.Getuid() == 0 {
		own = &user.User{Uid: "65534", Gid: "65534"} // root is refused: run as nobody
	}
	a := AsUser{User: "x", Lookup: func(string) (*user.User, error) { return own, nil }, noSetGroups: os.Getuid() != 0}
	out, err := a.RunInput(context.Background(), strings.NewReader("hi"), "cat")
	if err != nil || string(out) != "hi" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	if _, err := a.Run(context.Background(), "sh", "-c", "exit 3"); err == nil {
		t.Error("want error from failing command")
	}
}
