package plugin_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/db-branch/db-branch/pkg/ext"
	"github.com/db-branch/db-branch/pkg/ext/plugin"
)

// modOpts describes the module a test installs as 10-test (or Binary).
type modOpts struct {
	Info     string // what the module declares in the handshake
	Manifest string
	Binary   string // file name, default 10-test
	Name     string // Info.Name, default the binary's name
	Full     bool   // the module has every port (default: none that decides or records trust)
}

func privModuleDir(t *testing.T, info, manifest string) string {
	t.Helper()
	return privModuleIn(t, trustedTempDir(t), modOpts{Info: info, Manifest: manifest})
}

// privModuleIn installs a module in dir: a launcher that notes it was started
// (dir/<binary>.started) and runs this test binary as the module.
func privModuleIn(t *testing.T, dir string, o modOpts) string {
	t.Helper()
	if o.Binary == "" {
		o.Binary = "10-test"
	}
	if o.Name == "" {
		o.Name = o.Binary
	}
	self, _ := os.Executable()
	lean := " DBB_TEST_MODULE_LEAN=1"
	if o.Full {
		lean = ""
	}
	script := "#!/bin/sh\ntouch " + filepath.Join(dir, o.Binary+".started") + "\nDBB_TEST_MODULE_OUT=" + filepath.Join(t.TempDir(), "audit.jsonl") +
		" DBB_TEST_MODULE_NAME=" + o.Name + " DBB_TEST_MODULE_PRIVILEGE=" + o.Info + lean + " exec " + self + "\n"
	bin := filepath.Join(dir, o.Binary)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if o.Manifest != "" {
		p := filepath.Join(dir, o.Binary+plugin.ManifestSuffix)
		if err := os.WriteFile(p, []byte(o.Manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func writeManifest(t *testing.T, dir, body string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(dir, "10-test.module.json")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// ownIDs stands for the service account: the test's own ids, which it may set
// without privilege.
type credProbe struct {
	calls int
	users []string
	err   error
}

func (c *credProbe) cred(user string) (*syscall.Credential, error) {
	c.calls++
	c.users = append(c.users, user)
	if c.err != nil {
		return nil, c.err
	}
	return &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), NoSetGroups: true}, nil
}

func recordingLog() (*slog.Logger, *bytes.Buffer) {
	var b bytes.Buffer
	return slog.New(slog.NewTextHandler(&b, nil)), &b
}

func idOf(t *testing.T, m *plugin.Loaded) string {
	t.Helper()
	resp, err := m.Module.Handler.Serve(ctx, ext.Request{Path: "/id"})
	if err != nil {
		t.Fatal(err)
	}
	return string(resp.Body)
}

func TestLoad_privilegeがserviceかisolatedのモジュールは対応するアカウントの資格情報で起動する(t *testing.T) {
	for priv, account := range map[ext.Privilege]string{
		ext.PrivilegeService:  "db-branch",             // the database service user: reaches the database sockets
		ext.PrivilegeIsolated: "db-branch-mod-10-test", // an account of its own
	} {
		t.Run(string(priv), func(t *testing.T) {
			dir := privModuleDir(t, string(priv), `{"privilege":"`+string(priv)+`"}`)
			probe := &credProbe{}
			mods, err := plugin.LoadForTestAs(dir, dir, asRoot, probe.cred, quiet())
			if err != nil || len(mods) != 1 {
				t.Fatalf("Load = %v %v", mods, err)
			}
			defer mods[0].Close()

			if probe.calls != 1 || probe.users[0] != account {
				t.Errorf("credential resolved %d times for %v, want once for %s", probe.calls, probe.users, account)
			}
			if mods[0].Privilege != priv || mods[0].Cred == nil {
				t.Errorf("Privilege = %q, Cred = %v, want %s with a credential", mods[0].Privilege, mods[0].Cred, priv)
			}
			if got := idOf(t, mods[0]); !strings.HasPrefix(got, fmt.Sprintf("%d %d ", os.Getuid(), os.Getgid())) {
				t.Errorf("module ids = %q, want uid %d gid %d", got, os.Getuid(), os.Getgid())
			}
			// 環境は PATH だけ、作業ディレクトリは / のまま。
			resp, _ := mods[0].Module.Handler.Serve(ctx, ext.Request{Path: "/cwd"})
			if string(resp.Body) != "/" {
				t.Errorf("cwd = %q, want /", resp.Body)
			}
		})
	}
}

func TestLoad_privilegeがrootのモジュールは資格情報を変えず警告もしない(t *testing.T) {
	dir := privModuleDir(t, "root", `{"privilege":"root"}`)
	probe := &credProbe{}
	log, logged := recordingLog()
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, probe.cred, log)
	if err != nil || len(mods) != 1 {
		t.Fatalf("Load = %v %v", mods, err)
	}
	defer mods[0].Close()

	if probe.calls != 0 || mods[0].Privilege != ext.PrivilegeRoot || mods[0].Cred != nil {
		t.Errorf("calls = %d, Privilege = %q, Cred = %v; want root without a credential", probe.calls, mods[0].Privilege, mods[0].Cred)
	}
	if strings.Contains(logged.String(), "level=WARN") {
		t.Errorf("declared root module warned: %s", logged)
	}
}

func TestLoad_宣言のない古いモジュールは互換のためrootで起動し警告する(t *testing.T) {
	dir := privModuleDir(t, "", "") // no manifest, and the module declares nothing
	probe := &credProbe{}
	log, logged := recordingLog()
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, probe.cred, log)
	if err != nil || len(mods) != 1 {
		t.Fatalf("Load = %v %v", mods, err)
	}
	defer mods[0].Close()

	if probe.calls != 0 || mods[0].Privilege != ext.PrivilegeRoot || mods[0].Cred != nil {
		t.Errorf("calls = %d, Privilege = %q; want root", probe.calls, mods[0].Privilege)
	}
	if !mods[0].Legacy {
		t.Error("Legacy = false for a module without a privilege declaration")
	}
	for _, want := range []string{"level=WARN", "10-test", "privilege"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log does not contain %q: %s", want, logged)
		}
	}
}

func TestLoad_manifestが不正なモジュールは起動せずrootへ落とさない(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		mode os.FileMode
	}{
		"空のオブジェクト":         {`{}`, 0o644},
		"未知のprivilege":     {`{"privilege":"admin"}`, 0o644},
		"privilegeが空":      {`{"privilege":""}`, 0o644},
		"壊れたJSON":          {`{`, 0o644},
		"未知のフィールド":         {`{"privilege":"service","extra":1}`, 0o644},
		"後続のゴミ":            {`{"privilege":"service"}{"privilege":"root"}`, 0o644},
		"他人が書き換えられる":       {`{"privilege":"service"}`, 0o666},
		"大きすぎる":            {`{"privilege":"service","pad":"` + strings.Repeat("x", 8<<10) + `"}`, 0o644},
		"配列":               {`[]`, 0o644},
		"privilegeの大文字小文字": {`{"privilege":"Root"}`, 0o644},
	} {
		t.Run(name, func(t *testing.T) {
			dir := privModuleDir(t, "", tc.body)
			writeManifest(t, dir, tc.body, tc.mode)
			probe := &credProbe{}
			mods, err := plugin.LoadForTestAs(dir, dir, asRoot, probe.cred, quiet())
			for _, m := range mods {
				m.Close()
			}
			var le *plugin.LoadError
			if len(mods) != 0 || !errors.As(err, &le) || le.Name != "10-test" {
				t.Fatalf("mods = %d, err = %v; want a LoadError for 10-test and nothing started", len(mods), err)
			}
			if probe.calls != 0 {
				t.Errorf("a service credential was resolved for an invalid manifest")
			}
		})
	}
}

func TestLoad_manifestがシンボリックリンクなら信用しない(t *testing.T) {
	dir := privModuleDir(t, "", "")
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{"privilege":"service"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "10-test.module.json")); err != nil {
		t.Fatal(err)
	}
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
	for _, m := range mods {
		m.Close()
	}
	if len(mods) != 0 || !errors.Is(err, plugin.ErrUntrusted) {
		t.Fatalf("mods = %d, err = %v; want ErrUntrusted", len(mods), err)
	}
}

func TestLoad_サービスアカウントを解決できなければrootで起動せず理由つきで失敗する(t *testing.T) {
	dir := privModuleDir(t, "service", `{"privilege":"service"}`)
	probe := &credProbe{err: errors.New(`user "db-branch" does not exist`)}
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, probe.cred, quiet())
	for _, m := range mods {
		m.Close()
	}
	var le *plugin.LoadError
	if len(mods) != 0 || !errors.As(err, &le) {
		t.Fatalf("mods = %d, err = %v; want a LoadError and no fallback to root", len(mods), err)
	}
	if !strings.Contains(err.Error(), `"db-branch"`) || !strings.Contains(err.Error(), "service") {
		t.Errorf("error does not say why: %v", err)
	}
}

func TestLoad_rootが必要と宣言したモジュールをserviceで起動したら理由つきで失敗する(t *testing.T) {
	// モジュールは Info で privilege = root と申告するが、manifest は service で起動させる。
	dir := privModuleDir(t, "root", `{"privilege":"service"}`)
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
	for _, m := range mods {
		m.Close()
	}
	var le *plugin.LoadError
	if len(mods) != 0 || !errors.As(err, &le) || le.Name != "10-test" {
		t.Fatalf("mods = %d, err = %v; want a LoadError for 10-test", len(mods), err)
	}
	for _, want := range []string{"needs root", "service", "10-test.module.json"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestLoad_serviceで動くモジュールが他ユーザーから実行できないなら理由つきで失敗する(t *testing.T) {
	dir := privModuleDir(t, "service", `{"privilege":"service"}`)
	if err := os.Chmod(filepath.Join(dir, "10-test"), 0o700); err != nil {
		t.Fatal(err)
	}
	probe := &credProbe{}
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, probe.cred, quiet())
	for _, m := range mods {
		m.Close()
	}
	if len(mods) != 0 || err == nil || !strings.Contains(err.Error(), "readable and executable by others") {
		t.Fatalf("mods = %d, err = %v; want a reason about the binary's mode", len(mods), err)
	}
}

func TestLoad_manifestはrootで動くと書いたモジュールにも効きInfoはserviceと申告できる(t *testing.T) {
	// 過剰な権限(manifest が root、モジュールは service で足りると申告)は起動を妨げないが、記録される。
	dir := privModuleDir(t, "service", `{"privilege":"root"}`)
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
	if err != nil || len(mods) != 1 {
		t.Fatalf("Load = %v %v", mods, err)
	}
	defer mods[0].Close()
	if mods[0].Privilege != ext.PrivilegeRoot || mods[0].Info.Privilege != ext.PrivilegeService {
		t.Errorf("Privilege = %q, Info.Privilege = %q", mods[0].Privilege, mods[0].Info.Privilege)
	}
}

func TestLoad_isolatedのアカウント名にできない名前のモジュールは起動しない(t *testing.T) {
	dir := privModuleDir(t, "", `{"privilege":"isolated"}`)
	long := filepath.Join(dir, "a-module-with-a-far-too-long-name")
	if err := os.Rename(filepath.Join(dir, "10-test"), long); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "10-test.module.json"), long+plugin.ManifestSuffix); err != nil {
		t.Fatal(err)
	}
	probe := &credProbe{}
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, probe.cred, quiet())
	for _, m := range mods {
		m.Close()
	}
	if len(mods) != 0 || err == nil || probe.calls != 0 {
		t.Fatalf("mods = %d, err = %v, calls = %d; want a refusal before any account is made", len(mods), err, probe.calls)
	}
}

func TestServiceUserFor_モジュールごとの専用アカウント名(t *testing.T) {
	for name, want := range map[string]string{"audit": "db-branch-mod-audit", "greenmask-mysql": "db-branch-mod-greenmask-mysql", "10-test": "db-branch-mod-10-test"} {
		if got, err := plugin.ServiceUserFor(name); err != nil || got != want {
			t.Errorf("ServiceUserFor(%q) = %q, %v; want %q", name, got, err, want)
		}
	}
	for _, bad := range []string{"", "Audit", "a_b", "-x", "a.b", "../x", "a b", "this-name-is-far-too-long", "x\n"} {
		if got, err := plugin.ServiceUserFor(bad); err == nil {
			t.Errorf("ServiceUserFor(%q) = %q, want an error", bad, got)
		}
	}
}

func TestLoad_宣言より低い権限で起動されたモジュールは理由つきで失敗する(t *testing.T) {
	// 序列は root > service > isolated。モジュールの申告に足りない起動はすべて拒否する。
	for _, tc := range []struct{ manifest, declares string }{
		{"service", "root"}, {"isolated", "root"}, {"isolated", "service"},
	} {
		t.Run(tc.manifest+"で起動され"+tc.declares+"を申告", func(t *testing.T) {
			dir := privModuleDir(t, tc.declares, `{"privilege":"`+tc.manifest+`"}`)
			mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
			for _, m := range mods {
				m.Close()
			}
			if len(mods) != 0 || err == nil || !strings.Contains(err.Error(), "needs "+tc.declares) {
				t.Fatalf("mods = %d, err = %v; want a refusal that says it needs %s", len(mods), err, tc.declares)
			}
		})
	}
	// 申告より高い権限は構わない。
	for _, tc := range []struct{ manifest, declares string }{{"service", "isolated"}, {"root", "service"}, {"root", "isolated"}, {"service", "service"}} {
		dir := privModuleDir(t, tc.declares, `{"privilege":"`+tc.manifest+`"}`)
		mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
		if err != nil || len(mods) != 1 {
			t.Errorf("manifest %s, declares %s: %v %v", tc.manifest, tc.declares, mods, err)
		}
		for _, m := range mods {
			m.Close()
		}
	}
}

func started(dir, binary string) bool {
	_, err := os.Stat(filepath.Join(dir, binary+".started"))
	return err == nil
}

func TestLoad_service以下のモジュールは起動の前にディレクトリを用意し_失敗したら起動しない(t *testing.T) {
	type call struct {
		name     string
		cred     *syscall.Credential
		wasAlive bool
	}
	for _, priv := range []string{"service", "isolated"} {
		t.Run(priv, func(t *testing.T) {
			dir := privModuleDir(t, priv, `{"privilege":"`+priv+`"}`)
			var calls []call
			prepare := func(name string, cred *syscall.Credential) error {
				calls = append(calls, call{name, cred, started(dir, "10-test")})
				return nil
			}
			mods, err := plugin.LoadForTestWith(dir, dir, asRoot, (&credProbe{}).cred, prepare, quiet())
			if err != nil || len(mods) != 1 {
				t.Fatalf("Load = %v %v", mods, err)
			}
			mods[0].Close()
			if len(calls) != 1 || calls[0].name != "10-test" || calls[0].cred == nil || calls[0].wasAlive {
				t.Errorf("prepare calls = %+v, want one for 10-test with a credential, before the process started", calls)
			}
		})
	}

	// 失敗したら、プロセスは起動されない。
	dir := privModuleDir(t, "isolated", `{"privilege":"isolated"}`)
	boom := errors.New("cannot re-own")
	mods, err := plugin.LoadForTestWith(dir, dir, asRoot, (&credProbe{}).cred, func(string, *syscall.Credential) error { return boom }, quiet())
	for _, m := range mods {
		m.Close()
	}
	if len(mods) != 0 || !errors.Is(err, boom) || started(dir, "10-test") {
		t.Fatalf("mods = %d, err = %v, started = %v; want a failure that never started the module", len(mods), err, started(dir, "10-test"))
	}
}

func TestLoad_rootのモジュールでは起動前の準備を呼ばない(t *testing.T) {
	// root の DataDir は、申告した名前(Info.Name)で起動後に用意される。
	dir := privModuleDir(t, "root", `{"privilege":"root"}`)
	called := false
	mods, err := plugin.LoadForTestWith(dir, dir, asRoot, (&credProbe{}).cred, func(string, *syscall.Credential) error { called = true; return nil }, quiet())
	if err != nil || len(mods) != 1 {
		t.Fatalf("Load = %v %v", mods, err)
	}
	mods[0].Close()
	if called {
		t.Error("prepare was called for a root module")
	}
}

func TestLoad_root以外のモジュールの名前はバイナリ名と同じでなければならない(t *testing.T) {
	// 攻撃: モジュールが別のモジュール(例: root の audit)の名前を名乗り、その DataDir を自分の所有に付け替えさせる。
	for _, priv := range []string{"service", "isolated"} {
		dir := privModuleIn(t, trustedTempDir(t), modOpts{Info: priv, Manifest: `{"privilege":"` + priv + `"}`, Name: "audit"})
		mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
		for _, m := range mods {
			m.Close()
		}
		if len(mods) != 0 || err == nil || !strings.Contains(err.Error(), "named like its binary") {
			t.Errorf("%s: mods = %d, err = %v; want a refusal that says the name must be the binary's", priv, len(mods), err)
		}
	}
	// root の古いモジュールは、名前がバイナリ名と違ってもよい(互換)。
	dir := privModuleIn(t, trustedTempDir(t), modOpts{Name: "other-name"})
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
	if err != nil || len(mods) != 1 || mods[0].Info.Name != "other-name" {
		t.Errorf("legacy root module with another name: %v %v", mods, err)
	}
	for _, m := range mods {
		m.Close()
	}
}

func TestLoad_パスの要素にならない名前のモジュールは_どの権限でも起動しない(t *testing.T) {
	for _, name := range []string{"../../etc", "a/b", "..", ".", "a\x01b"} {
		for _, manifest := range []string{"", `{"privilege":"root"}`} {
			dir := privModuleIn(t, trustedTempDir(t), modOpts{Name: name, Manifest: manifest})
			mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
			for _, m := range mods {
				m.Close()
			}
			if len(mods) != 0 || err == nil {
				t.Errorf("name %q (manifest %q): mods = %d, err = %v; want a refusal", name, manifest, len(mods), err)
			}
		}
	}
}

func TestLoad_serviceでは認証や認可や監査を決めるポートを持つモジュールを起動しない(t *testing.T) {
	// service は DB サーバーと同じアカウント。DB サーバーを乗っ取った者がソケットを差し替えれば、
	// 認可が「誰でも許可」になる。そうしたポートは root か isolated に置く。
	full := modOpts{Full: true}
	for _, tc := range []struct {
		priv string
		ok   bool
	}{{"service", false}, {"isolated", true}, {"root", true}} {
		o := full
		o.Manifest = `{"privilege":"` + tc.priv + `"}`
		dir := privModuleIn(t, trustedTempDir(t), o)
		mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
		for _, m := range mods {
			m.Close()
		}
		switch {
		case tc.ok && (err != nil || len(mods) != 1):
			t.Errorf("%s with every port: %v %v", tc.priv, mods, err)
		case !tc.ok && (len(mods) != 0 || err == nil || !strings.Contains(err.Error(), "authorizer")):
			t.Errorf("%s with every port: mods = %d, err = %v; want a refusal that names the ports", tc.priv, len(mods), err)
		}
	}
}

func TestLoad_同じ名前を名乗る2つ目のモジュールは起動しない(t *testing.T) {
	dir := trustedTempDir(t)
	privModuleIn(t, dir, modOpts{Binary: "10-first", Name: "same"})
	privModuleIn(t, dir, modOpts{Binary: "20-second", Name: "same"})
	mods, err := plugin.LoadForTestAs(dir, dir, asRoot, (&credProbe{}).cred, quiet())
	for _, m := range mods {
		defer m.Close()
	}
	var le *plugin.LoadError
	if len(mods) != 1 || mods[0].Path != filepath.Join(dir, "10-first") || !errors.As(err, &le) || le.Name != "20-second" {
		t.Fatalf("mods = %d, err = %v; want only 10-first and a LoadError for 20-second", len(mods), err)
	}
}
