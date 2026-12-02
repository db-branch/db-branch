package upstream_test

import (
	"bytes"
	"crypto"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
)

func generateTestEntity(t *testing.T, name string, created time.Time, lifetimeSecs uint32) (*openpgp.Entity, string) {
	t.Helper()
	cfg := &packet.Config{
		DefaultHash:     crypto.SHA256,
		Time:            func() time.Time { return created },
		KeyLifetimeSecs: lifetimeSecs,
	}
	ent, err := openpgp.NewEntity(name, "test", name+"@example.test", cfg)
	if err != nil {
		t.Fatalf("NewEntity: %v", err)
	}
	return ent, strings.ToUpper(strings.ReplaceAll(formatFingerprint(ent.PrimaryKey.Fingerprint), " ", ""))
}

func formatFingerprint(fp []byte) string {
	const hex = "0123456789ABCDEF"
	out := make([]byte, len(fp)*2)
	for i, b := range fp {
		out[i*2] = hex[b>>4]
		out[i*2+1] = hex[b&0x0f]
	}
	return string(out)
}

func clearsignTestMessage(t *testing.T, ent *openpgp.Entity, body []byte, sigTime time.Time) []byte {
	t.Helper()
	var buf bytes.Buffer
	cfg := &packet.Config{DefaultHash: crypto.SHA256, Time: func() time.Time { return sigTime }}
	w, err := clearsign.Encode(&buf, ent.PrivateKey, cfg)
	if err != nil {
		t.Fatalf("clearsign.Encode: %v", err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatalf("clearsign write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("clearsign close: %v", err)
	}
	return buf.Bytes()
}

func detachSignArmoredTest(t *testing.T, ent *openpgp.Entity, body []byte, sigTime time.Time) []byte {
	t.Helper()
	var buf bytes.Buffer
	cfg := &packet.Config{DefaultHash: crypto.SHA256, Time: func() time.Time { return sigTime }}
	if err := openpgp.ArmoredDetachSign(&buf, ent, bytes.NewReader(body), cfg); err != nil {
		t.Fatalf("ArmoredDetachSign: %v", err)
	}
	return buf.Bytes()
}

func TestPinnedKeys_埋め込み公開鍵が正しい指紋で読み込める(t *testing.T) {
	pgdg, err := upstream.PGDGKeyring()
	if err != nil {
		t.Fatalf("PGDGKeyring: %v", err)
	}
	if len(pgdg) != 1 || formatFingerprint(pgdg[0].PrimaryKey.Fingerprint) != upstream.PGDGFingerprint {
		t.Fatalf("PGDG key fingerprint mismatch: got %v", pgdg)
	}

	mysqlKeys, err := upstream.MySQLKeyring()
	if err != nil {
		t.Fatalf("MySQLKeyring: %v", err)
	}
	if len(mysqlKeys) != len(upstream.MySQLFingerprints) {
		t.Fatalf("MySQLKeyring len = %d, want %d", len(mysqlKeys), len(upstream.MySQLFingerprints))
	}
	for i, want := range upstream.MySQLFingerprints {
		if got := formatFingerprint(mysqlKeys[i].PrimaryKey.Fingerprint); got != want {
			t.Errorf("MySQL key[%d] fingerprint = %s, want %s", i, got, want)
		}
	}

	mariaKeys, err := upstream.MariaDBKeyring()
	if err != nil {
		t.Fatalf("MariaDBKeyring: %v", err)
	}
	if len(mariaKeys) != 1 || formatFingerprint(mariaKeys[0].PrimaryKey.Fingerprint) != upstream.MariaDBFingerprint {
		t.Fatalf("MariaDB key fingerprint mismatch: got %v", mariaKeys)
	}
}

func TestVerifyClearsigned_署名検証の成功と拒否(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	good, goodFPR := generateTestEntity(t, "good", now.Add(-time.Hour), 0)
	other, _ := generateTestEntity(t, "other", now.Add(-time.Hour), 0)
	kr := openpgp.EntityList{good, other}
	allowed := []string{goodFPR}

	plain := []byte("Origin: apt.postgresql.org\nSHA256:\n abc 10 main/binary-amd64/Packages.gz\n")
	signed := clearsignTestMessage(t, good, plain, now)

	gotPlain, fpr, err := upstream.VerifyClearsigned(kr, allowed, signed)
	if err != nil {
		t.Fatalf("valid clearsigned failed: %v", err)
	}
	if fpr != goodFPR || !bytes.Contains(gotPlain, []byte("Origin: apt.postgresql.org")) {
		t.Errorf("got fpr=%s plain=%q", fpr, gotPlain)
	}

	// Wrong signer (in keyring, not in allowed fingerprints)
	wrongSig := clearsignTestMessage(t, other, plain, now)
	if _, _, err := upstream.VerifyClearsigned(kr, allowed, wrongSig); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("wrong signer err = %v, want ErrSignatureInvalid", err)
	}

	// Tampered body
	tampered := bytes.Replace(signed, []byte("abc 10"), []byte("def 10"), 1)
	if _, _, err := upstream.VerifyClearsigned(kr, allowed, tampered); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("tampered err = %v, want ErrSignatureInvalid", err)
	}

	// Trailing unsigned text
	withTrailer := append(append([]byte{}, signed...), []byte("\nOrigin: evil\n")...)
	if _, _, err := upstream.VerifyClearsigned(kr, allowed, withTrailer); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("trailing text err = %v, want ErrSignatureInvalid", err)
	}

	// Invalid armor
	if _, _, err := upstream.VerifyClearsigned(kr, allowed, []byte("not pgp")); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("invalid armor err = %v, want ErrSignatureInvalid", err)
	}
}

func TestVerifyDetachedArmored_履歴鍵や改ざんや期限切れを検証する(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	// Key that was valid 3 years ago for 1 year (expired 2 years ago, like MySQL 2022 key).
	created := now.Add(-3 * 365 * 24 * time.Hour)
	histKey, histFPR := generateTestEntity(t, "hist", created, uint32((365 * 24 * time.Hour).Seconds()))
	other, _ := generateTestEntity(t, "other", created, 0)
	kr := openpgp.EntityList{histKey, other}
	allowed := []string{histFPR}

	payload := []byte("mysql binary archive bytes")
	// Signed while histKey was still valid.
	validSig := detachSignArmoredTest(t, histKey, payload, created.Add(30*24*time.Hour))
	fpr, err := upstream.VerifyDetachedArmored(kr, allowed, bytes.NewReader(payload), validSig)
	if err != nil {
		t.Fatalf("historical valid sig failed: %v", err)
	}
	if fpr != histFPR {
		t.Errorf("fpr = %s, want %s", fpr, histFPR)
	}

	// Tampered archive bytes
	if _, err := upstream.VerifyDetachedArmored(kr, allowed, bytes.NewReader([]byte("tampered")), validSig); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("tampered archive err = %v, want ErrSignatureInvalid", err)
	}

	// Wrong signer
	wrongSig := detachSignArmoredTest(t, other, payload, created.Add(30*24*time.Hour))
	if _, err := upstream.VerifyDetachedArmored(kr, allowed, bytes.NewReader(payload), wrongSig); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("wrong signer err = %v, want ErrSignatureInvalid", err)
	}

	// Future-dated signature
	futureSig := detachSignArmoredTest(t, other, payload, now.Add(7*24*time.Hour))
	if _, err := upstream.VerifyDetachedArmored(openpgp.EntityList{other}, []string{formatFingerprint(other.PrimaryKey.Fingerprint)}, bytes.NewReader(payload), futureSig); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("future sig err = %v, want ErrSignatureInvalid", err)
	}

	// Corrupt armor
	if _, err := upstream.VerifyDetachedArmored(kr, allowed, bytes.NewReader(payload), []byte("corrupt")); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("corrupt armor err = %v, want ErrSignatureInvalid", err)
	}

	// Armor block that isn't a signature
	var nonSig bytes.Buffer
	aw, _ := armor.Encode(&nonSig, "PGP PUBLIC KEY BLOCK", nil)
	_, _ = aw.Write([]byte("nope"))
	_ = aw.Close()
	if _, err := upstream.VerifyDetachedArmored(kr, allowed, bytes.NewReader(payload), nonSig.Bytes()); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("non-sig armor err = %v, want ErrSignatureInvalid", err)
	}
}
