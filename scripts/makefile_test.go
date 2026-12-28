package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// makeCover runs `make cover` with a fake go command, so nothing is compiled.
func makeCover(t *testing.T, fakeGo string) error {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\n"+fakeGo+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("make", "-C", "..", "cover", "COVER_MIN=95")
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "MAKEFLAGS=")
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	return err
}

func TestMakeCover_終了コード(t *testing.T) {
	const covered = `echo "ok  example/pkg 0.1s coverage: 100.0% of statements"`
	for _, c := range []struct {
		name, fakeGo string
		ok           bool
	}{
		{"テストが通りカバレッジが足りれば成功", `[ "$1" = list ] && { echo example/pkg; exit 0; }; ` + covered, true},
		{"パッケージの一覧に失敗したら失敗", `[ "$1" = list ] && exit 1; ` + covered, false},
		{"ビルドに失敗したら失敗", `[ "$1" = list ] && { echo example/pkg; exit 0; }; echo "go: updates to go.mod needed" >&2; exit 1`, false},
		{"カバレッジが 95% 未満なら失敗", `[ "$1" = list ] && { echo example/pkg; exit 0; }; echo "ok  example/pkg 0.1s coverage: 94.9% of statements"`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := makeCover(t, c.fakeGo); (err == nil) != c.ok {
				t.Errorf("make cover: err = %v, 成功するはず = %v", err, c.ok)
			}
		})
	}
}
