//go:build linux

package plugin_test

import (
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/db-branch/db-branch/pkg/ext"
	"github.com/db-branch/db-branch/pkg/ext/plugin"
)

// 攻撃の形: service / isolated で動くモジュール(DB のアカウントや管理者の入力から乗っ取られた
// 場合)が、root の資源に触れない。root で実行したときだけ走る(VM で sudo)。
func TestLoad_rootで動かないモジュールはrootの資源に触れない(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to start a process as another account")
	}
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("no nobody account: %v", err)
	}
	uid, _ := strconv.ParseUint(nobody.Uid, 10, 32)
	gid, _ := strconv.ParseUint(nobody.Gid, 10, 32)

	// The test binary must be reachable by the other account: go test builds it
	// in a 0700 directory.
	base, err := os.MkdirTemp("/var/tmp", "dbb-priv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	self, _ := os.Executable()
	copied := filepath.Join(base, "module-bin")
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(copied, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	src.Close()
	dst.Close()

	modules := filepath.Join(base, "modules")
	if err := os.Mkdir(modules, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nDBB_TEST_MODULE_OUT=" + filepath.Join(base, "audit.jsonl") + " DBB_TEST_MODULE_NAME=10-test DBB_TEST_MODULE_LEAN=1 DBB_TEST_MODULE_PRIVILEGE=isolated exec " + copied + "\n"
	if err := os.WriteFile(filepath.Join(modules, "10-test"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modules, "10-test"+plugin.ManifestSuffix), []byte(`{"privilege":"isolated"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	secret := filepath.Join(base, "secret") // e.g. a proxy credential, an audit journal
	if err := os.WriteFile(secret, []byte("root only"), 0o600); err != nil {
		t.Fatal(err)
	}
	rootDir := filepath.Join(base, "root-data") // another module's DataDir
	if err := os.Mkdir(rootDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cred := func(string) (*syscall.Credential, error) {
		return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
	}
	mods, err := plugin.LoadForTestAs(modules, base, asRoot, cred, quiet())
	if err != nil || len(mods) != 1 {
		t.Fatalf("Load = %v %v", mods, err)
	}
	defer mods[0].Close()
	h := mods[0].Module.Handler

	id, _ := h.Serve(ctx, ext.Request{Path: "/id"})
	fields := strings.Fields(string(id.Body))
	if len(fields) < 2 || fields[0] != nobody.Uid || fields[1] != nobody.Gid {
		t.Fatalf("module runs as %q, want %s:%s", id.Body, nobody.Uid, nobody.Gid)
	}
	if strings.Contains(string(id.Body), " 0") || strings.Contains(string(id.Body), "[0") {
		t.Errorf("module kept a root group: %q", id.Body)
	}
	if rest := strings.TrimSpace(strings.Join(fields[2:], " ")); rest != "[]" {
		t.Errorf("module kept supplementary groups %s (the agent's db-branch-admin, for one)", rest)
	}
	if r, _ := h.Serve(ctx, ext.Request{Path: "/read", RawQuery: secret}); r.Status != 403 {
		t.Errorf("module read a root-only file: status %d body %q", r.Status, r.Body)
	}
	if r, _ := h.Serve(ctx, ext.Request{Path: "/write", RawQuery: filepath.Join(rootDir, "planted")}); r.Status != 403 {
		t.Errorf("module wrote into a root-only directory: status %d body %q", r.Status, r.Body)
	}
	if _, err := os.Stat(filepath.Join(rootDir, "planted")); err == nil {
		t.Error("a file was planted in the root-only directory")
	}
	if r, _ := h.Serve(ctx, ext.Request{Path: "/read", RawQuery: "/etc/shadow"}); r.Status != 403 {
		t.Errorf("module read /etc/shadow: status %d", r.Status)
	}
}
