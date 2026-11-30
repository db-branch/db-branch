package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func shortGPGHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "dbb-gpg-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd := exec.Command("gpgconf", "--kill", "gpg-agent")
		cmd.Env = append(os.Environ(), "GNUPGHOME="+home)
		_ = cmd.Run()
		_ = os.RemoveAll(home)
	})
	return home
}

func generateTestGPGKey(t *testing.T, passphrase string) (fpr string, armoredSecret string, armoredPublic string) {
	t.Helper()
	home := shortGPGHome(t)
	env := append(os.Environ(), "GNUPGHOME="+home)

	batchLines := []string{
		"%echo Generating test key",
		"Key-Type: eddsa",
		"Key-Curve: ed25519",
		"Name-Real: Test Signer",
		"Name-Email: test@example.invalid",
		"Expire-Date: 1d",
	}
	if passphrase == "" {
		batchLines = append(batchLines, "%no-protection")
	} else {
		batchLines = append(batchLines, "Passphrase: "+passphrase)
	}
	batchLines = append(batchLines, "%commit")
	batch := strings.Join(batchLines, "\n") + "\n"
	cmd := exec.Command("gpg", "--batch", "--gen-key")
	cmd.Env = env
	cmd.Stdin = strings.NewReader(batch)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gpg --gen-key failed: %v\n%s", err, out)
	}

	listCmd := exec.Command("gpg", "--list-secret-keys", "--with-colons")
	listCmd.Env = env
	listOut, err := listCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gpg --list-secret-keys failed: %v\n%s", err, listOut)
	}
	for _, line := range strings.Split(string(listOut), "\n") {
		if strings.HasPrefix(line, "fpr:") {
			fields := strings.Split(line, ":")
			if len(fields) > 9 && fields[9] != "" {
				fpr = fields[9]
				break
			}
		}
	}
	if fpr == "" {
		t.Fatalf("no fingerprint in gpg output:\n%s", listOut)
	}

	expSecArgs := []string{"--batch", "--yes"}
	if passphrase != "" {
		expSecArgs = append(expSecArgs, "--pinentry-mode", "loopback", "--passphrase-fd", "0")
	}
	expSecArgs = append(expSecArgs, "--armor", "--export-secret-keys", fpr)
	expSec := exec.Command("gpg", expSecArgs...)
	expSec.Env = env
	if passphrase != "" {
		expSec.Stdin = strings.NewReader(passphrase + "\n")
	}
	secOut, err := expSec.CombinedOutput()
	if err != nil {
		t.Fatalf("export secret key failed: %v\n%s", err, secOut)
	}

	expPub := exec.Command("gpg", "--batch", "--yes", "--armor", "--export", fpr)
	expPub.Env = env
	pubOut, err := expPub.CombinedOutput()
	if err != nil {
		t.Fatalf("export public key failed: %v\n%s", err, pubOut)
	}
	return fpr, string(secOut), string(pubOut)
}

func TestSignSHA256SUMS_有効な鍵で署名し不一致や未設定時は警告のみで続行する(t *testing.T) {
	if _, err := exec.LookPath("gpg"); err != nil {
		t.Skip("gpg not installed")
	}

	fpr, secKey, pubKey := generateTestGPGKey(t, "secret-pass")

	t.Run("有効な鍵とパスフレーズで検証可能なSHA256SUMS.ascを生成する", func(t *testing.T) {
		dir := t.TempDir()
		sums := filepath.Join(dir, "SHA256SUMS")
		if err := os.WriteFile(sums, []byte(strings.Repeat("a", 64)+"  db-branch_1.0.0_amd64.deb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fprFile := filepath.Join(dir, "key.fpr")
		if err := os.WriteFile(fprFile, []byte(fpr+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("bash", filepath.Join("sign-sha256sums.sh"), sums, fprFile)
		cmd.Env = append(os.Environ(), "APT_SIGNING_KEY="+secKey, "GPG_PASSPHRASE=secret-pass")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sign-sha256sums.sh failed: %v\n%s", err, out)
		}

		ascPath := sums + ".asc"
		if _, err := os.Stat(ascPath); err != nil {
			t.Fatalf("expected %s to exist: %v", ascPath, err)
		}

		verifyHome := shortGPGHome(t)
		imp := exec.Command("gpg", "--batch", "--import")
		imp.Env = append(os.Environ(), "GNUPGHOME="+verifyHome)
		imp.Stdin = strings.NewReader(pubKey)
		if out, err := imp.CombinedOutput(); err != nil {
			t.Fatalf("gpg import pubkey failed: %v\n%s", err, out)
		}
		ver := exec.Command("gpg", "--verify", ascPath, sums)
		ver.Env = append(os.Environ(), "GNUPGHOME="+verifyHome)
		if out, err := ver.CombinedOutput(); err != nil {
			t.Fatalf("gpg --verify failed: %v\n%s", err, out)
		}
	})

	t.Run("鍵未設定時は警告を出して既存の古いascを削除し終了コード0で返す", func(t *testing.T) {
		dir := t.TempDir()
		sums := filepath.Join(dir, "SHA256SUMS")
		_ = os.WriteFile(sums, []byte("abc  file\n"), 0o644)
		_ = os.WriteFile(sums+".asc", []byte("stale"), 0o644)
		fprFile := filepath.Join(dir, "key.fpr")
		_ = os.WriteFile(fprFile, []byte(fpr+"\n"), 0o644)

		cmd := exec.Command("bash", filepath.Join("sign-sha256sums.sh"), sums, fprFile)
		cmd.Env = append(os.Environ(), "APT_SIGNING_KEY=", "GPG_PASSPHRASE=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected 0 exit when key unset, got %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "::warning::") {
			t.Errorf("expected ::warning:: output, got %s", out)
		}
		if _, err := os.Stat(sums + ".asc"); !os.IsNotExist(err) {
			t.Errorf("expected stale .asc to be removed, stat err=%v", err)
		}
	})

	t.Run("指紋不一致時は警告を出して署名せず既存の古いascを削除する", func(t *testing.T) {
		dir := t.TempDir()
		sums := filepath.Join(dir, "SHA256SUMS")
		_ = os.WriteFile(sums, []byte("abc  file\n"), 0o644)
		_ = os.WriteFile(sums+".asc", []byte("stale"), 0o644)
		fprFile := filepath.Join(dir, "key.fpr")
		_ = os.WriteFile(fprFile, []byte(strings.Repeat("0", 40)+"\n"), 0o644)

		cmd := exec.Command("bash", filepath.Join("sign-sha256sums.sh"), sums, fprFile)
		cmd.Env = append(os.Environ(), "APT_SIGNING_KEY="+secKey, "GPG_PASSPHRASE=secret-pass")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected 0 exit on fingerprint mismatch, got %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "::warning::") {
			t.Errorf("expected ::warning:: output, got %s", out)
		}
		if _, err := os.Stat(sums + ".asc"); !os.IsNotExist(err) {
			t.Errorf("expected no .asc on mismatch, stat err=%v", err)
		}
	})

	t.Run("パスフレーズ誤り時は警告を出して壊れたascや古いascを残さない", func(t *testing.T) {
		dir := t.TempDir()
		sums := filepath.Join(dir, "SHA256SUMS")
		_ = os.WriteFile(sums, []byte("abc  file\n"), 0o644)
		_ = os.WriteFile(sums+".asc", []byte("stale"), 0o644)
		fprFile := filepath.Join(dir, "key.fpr")
		_ = os.WriteFile(fprFile, []byte(fpr+"\n"), 0o644)

		cmd := exec.Command("bash", filepath.Join("sign-sha256sums.sh"), sums, fprFile)
		cmd.Env = append(os.Environ(), "APT_SIGNING_KEY="+secKey, "GPG_PASSPHRASE=wrong-pass")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected 0 exit on wrong passphrase, got %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "::warning::") {
			t.Errorf("expected ::warning:: output, got %s", out)
		}
		if _, err := os.Stat(sums + ".asc"); !os.IsNotExist(err) {
			t.Errorf("expected no .asc on failed sign, stat err=%v", err)
		}
	})

	t.Run("空パスフレーズの鍵でも署名できる", func(t *testing.T) {
		noPassFpr, noPassSec, noPassPub := generateTestGPGKey(t, "")
		dir := t.TempDir()
		sums := filepath.Join(dir, "SHA256SUMS")
		_ = os.WriteFile(sums, []byte(strings.Repeat("b", 64)+"  db-branch_1.0.0_arm64.deb\n"), 0o644)
		fprFile := filepath.Join(dir, "key.fpr")
		_ = os.WriteFile(fprFile, []byte(noPassFpr+"\n"), 0o644)

		cmd := exec.Command("bash", filepath.Join("sign-sha256sums.sh"), sums, fprFile)
		cmd.Env = append(os.Environ(), "APT_SIGNING_KEY="+noPassSec, "GPG_PASSPHRASE=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sign-sha256sums.sh failed for empty passphrase: %v\n%s", err, out)
		}

		verifyHome := shortGPGHome(t)
		imp := exec.Command("gpg", "--batch", "--import")
		imp.Env = append(os.Environ(), "GNUPGHOME="+verifyHome)
		imp.Stdin = strings.NewReader(noPassPub)
		if out, err := imp.CombinedOutput(); err != nil {
			t.Fatalf("gpg import pubkey failed: %v\n%s", err, out)
		}
		ver := exec.Command("gpg", "--verify", sums+".asc", sums)
		ver.Env = append(os.Environ(), "GNUPGHOME="+verifyHome)
		if out, err := ver.CombinedOutput(); err != nil {
			t.Fatalf("gpg --verify failed: %v\n%s", err, out)
		}
	})

	t.Run("引数不正や入力ファイル不存在は終了コード1で失敗する", func(t *testing.T) {
		if err := exec.Command("bash", filepath.Join("sign-sha256sums.sh")).Run(); err == nil {
			t.Error("expected non-zero exit when called without arguments")
		}
		missing := filepath.Join(t.TempDir(), "missing-SHA256SUMS")
		if err := exec.Command("bash", filepath.Join("sign-sha256sums.sh"), missing).Run(); err == nil {
			t.Error("expected non-zero exit when sums file does not exist")
		}
	})

	t.Run("fprFile省略時は既定のpackagingの指紋ファイルを参照して不一致ならスキップする", func(t *testing.T) {
		dir := t.TempDir()
		sums := filepath.Join(dir, "SHA256SUMS")
		_ = os.WriteFile(sums, []byte("abc  file\n"), 0o644)
		cmd := exec.Command("bash", filepath.Join("sign-sha256sums.sh"), sums)
		cmd.Env = append(os.Environ(), "APT_SIGNING_KEY="+secKey, "GPG_PASSPHRASE=secret-pass")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected 0 exit on default fpr mismatch, got %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "::warning::") {
			t.Errorf("expected ::warning:: output, got %s", out)
		}
		if _, err := os.Stat(sums + ".asc"); !os.IsNotExist(err) {
			t.Errorf("expected no .asc on mismatch with default fpr, stat err=%v", err)
		}
	})
}
