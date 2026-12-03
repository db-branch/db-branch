package rtserver_test

import (
	"os"
	"os/user"
	"path/filepath"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/rtserver"
)

func TestNewSystem_実際のsystemdとファイルシステムで動く構成を作る(t *testing.T) {
	e := newEnv(t)
	srv := rtserver.NewSystem(domain.EngineSpec{Engine: "fakeengine"}, e.prov, "db-branch-rt-fakeengine", "/var/lib/db-branch", "10.0.0.1")
	if srv.User != "db-branch-rt-fakeengine" || srv.StateRoot != "/var/lib/db-branch/instances" ||
		srv.RuntimeRoot != "/var/lib/db-branch/runtimes" || srv.Bind != "10.0.0.1" || srv.Run == nil ||
		srv.StartTimeout != 2*time.Minute || srv.PollInterval <= 0 {
		t.Fatalf("%+v", srv)
	}
}

func TestNewSystem_ディレクトリを作り自分のユーザーには渡せる(t *testing.T) {
	cur, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	srv := rtserver.NewSystem(domain.EngineSpec{}, nil, cur.Username, "/x", "")
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := srv.Mkdir(dir); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Fatalf("%v", err)
	}
	if err := srv.Chown(cur.Username, dir); err != nil {
		t.Fatal(err)
	}
	if err := srv.Chown("db-branch-rt-no-such-user-xyz", dir); err == nil {
		t.Fatal("an unknown user must be an error")
	}
}

func TestNewSystem_親ディレクトリは誰でも通れ末端だけを絞る(t *testing.T) {
	srv := rtserver.NewSystem(domain.EngineSpec{}, nil, "x", "/x", "")
	base := t.TempDir()
	dir := filepath.Join(base, "run", "engine", "id")
	if err := srv.Mkdir(dir); err != nil {
		t.Fatal(err)
	}
	// The module runs as its own user and has to walk down to its directory.
	for _, d := range []string{filepath.Join(base, "run"), filepath.Join(base, "run", "engine")} {
		if st, _ := os.Stat(d); st.Mode().Perm()&0o005 != 0o005 {
			t.Errorf("%s is %v: others must be able to enter it", d, st.Mode().Perm())
		}
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o750 {
		t.Errorf("the instance's own directory is %v, want 0750", st.Mode().Perm())
	}
	// Making it again is fine.
	if err := srv.Mkdir(dir); err != nil {
		t.Fatal(err)
	}
}

func TestNewSystem_既存の親ディレクトリが0750でも通過可能な0755へ修復し末端は0750を保つ(t *testing.T) {
	cur, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	base := t.TempDir()
	runRoot := filepath.Join(base, "run")
	engDir := filepath.Join(runRoot, "mongodb")
	instDir := filepath.Join(engDir, "branch-x")
	stateRoot := filepath.Join(base, "instances")
	dataDir := filepath.Join(base, "data")
	for _, d := range []string{runRoot, engDir, stateRoot} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}

	e := newEnv(t)
	srv := rtserver.NewSystem(domain.EngineSpec{Engine: "mongodb", Protocols: []domain.ProtocolPort{{Name: "mongodb", Primary: true}}}, e.prov, cur.Username, base, "127.0.0.1")
	srv.RunRoot = runRoot
	srv.StateRoot = stateRoot
	if err := srv.Initialize(t.Context(), domain.Server{
		ID:      "branch-x",
		Runtime: domain.RuntimeRef{Engine: "mongodb", Version: "8.0.38"},
		DataDir: dataDir,
		Port:    27017,
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	for _, d := range []string{runRoot, engDir, stateRoot} {
		st, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o755 {
			t.Errorf("%s perm = %v, want 0755", d, st.Mode().Perm())
		}
	}
	for _, d := range []string{instDir, filepath.Join(stateRoot, "branch-x")} {
		st, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o750 {
			t.Errorf("%s perm = %v, want 0750", d, st.Mode().Perm())
		}
	}

	// MakeParentDir が失敗する場合はエラーを返す。
	blocker := filepath.Join(base, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.RunRoot = filepath.Join(blocker, "run")
	if err := srv.Initialize(t.Context(), domain.Server{
		ID:      "branch-x",
		Runtime: domain.RuntimeRef{Engine: "mongodb", Version: "8.0.38"},
		DataDir: dataDir,
		Port:    27017,
	}); err == nil {
		t.Fatal("expected error when RunRoot cannot be created")
	}

	// 既存の過剰許可末端ディレクトリを 0750 に締め、symlink には chmod しない。
	wideLeaf := filepath.Join(base, "wide-parent", "leaf")
	if err := os.MkdirAll(wideLeaf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wideLeaf, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := rtserver.MakeDir(wideLeaf); err != nil {
		t.Fatalf("MakeDir(wideLeaf): %v", err)
	}
	if st, err := os.Stat(wideLeaf); err != nil || st.Mode().Perm() != 0o750 {
		t.Fatalf("wideLeaf perm = %v, err=%v, want 0750", st.Mode().Perm(), err)
	}

	symTarget := filepath.Join(base, "sym-target")
	if err := os.MkdirAll(symTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(symTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	symLink := filepath.Join(base, "sym-link")
	if err := os.Symlink(symTarget, symLink); err != nil {
		t.Fatal(err)
	}
	if err := rtserver.MakeParentDir(symLink); err == nil {
		t.Error("MakeParentDir on symlink must fail")
	}
	if err := rtserver.MakeDir(symLink); err == nil {
		t.Error("MakeDir on symlink must fail")
	}
	if st, err := os.Stat(symTarget); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("symlink target perm changed to %v, err=%v", st.Mode().Perm(), err)
	}

	// 新規ネスト中間ディレクトリも umask に関わらず 0755 になる。
	nested := filepath.Join(base, "fresh-a", "fresh-b")
	if err := rtserver.MakeParentDir(nested); err != nil {
		t.Fatalf("MakeParentDir(nested): %v", err)
	}
	for _, d := range []string{filepath.Join(base, "fresh-a"), nested} {
		if st, err := os.Stat(d); err != nil || st.Mode().Perm() != 0o755 {
			t.Errorf("%s perm = %v, err=%v, want 0755", d, st.Mode().Perm(), err)
		}
	}
}

func TestNewSystem_ダンプとその親ディレクトリがモジュール所有かを確かめられる(t *testing.T) {
	cur, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	srv := rtserver.NewSystem(domain.EngineSpec{}, nil, cur.Username, "/x", "")
	dir := t.TempDir()
	f := filepath.Join(dir, "d")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !srv.OwnedBy(cur.Username, f) {
		t.Fatal("a file and its directory owned by the user must count as theirs")
	}
	if srv.OwnedBy("db-branch-rt-no-such-user-xyz", f) {
		t.Fatal("an unknown user owns nothing")
	}
	if srv.OwnedBy(cur.Username, filepath.Join(dir, "missing")) {
		t.Fatal("a missing file is not owned")
	}
	if cur.Uid != "0" && srv.OwnedBy("root", f) {
		t.Fatal("a file of another user must not count as root's")
	}
}
