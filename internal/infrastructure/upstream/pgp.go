// Package upstream resolves MySQL and PostgreSQL minor versions directly
// from official upstream repositories and verifies their PGP signatures against
// pinned key fingerprints.
package upstream

import (
	"bytes"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	pgperrors "github.com/ProtonMail/go-crypto/openpgp/errors"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/db-branch/db-branch/internal/domain"
)

// Pinned upstream OpenPGP primary key fingerprints (40 uppercase hex digits).
const (
	// PGDGFingerprint is PostgreSQL Global Development Group's APT repository signing key (ACCC4CF8).
	PGDGFingerprint = "B97B0AFCAA1A47F044F244A07FCC7D46ACCC4CF8"
	// MariaDBFingerprint is MariaDB Release Signing Key's primary fingerprint (C74CD1D8).
	MariaDBFingerprint = "177F4010FE56CA3336300305F1656F24C74CD1D8"
)

// MySQLFingerprints are Oracle MySQL Release Engineering's signing keys
// (2025/2023, 2022, and legacy 2003 key for 5.6/early 5.7/early 8.0).
var MySQLFingerprints = []string{
	"BCA43417C3B485DD128EC6D4B7B3B788A8D3785C",
	"859BE8D7C586F538430B19C2467B942D3A79BD29",
	"A4A9406876FCBD3C456770C88C718D3B5072E1F5",
}

var (
	//go:embed keys/pgdg.asc
	pgdgKeyAsc []byte
	//go:embed keys/mysql-2025.asc
	mysql2025KeyAsc []byte
	//go:embed keys/mysql-2022.asc
	mysql2022KeyAsc []byte
	//go:embed keys/mysql-legacy.asc
	mysqlLegacyKeyAsc []byte
	//go:embed keys/mariadb.asc
	mariadbKeyAsc []byte
)

// PGDGKeyring returns the embedded PGDG keyring verified against PGDGFingerprint.
func PGDGKeyring() (openpgp.EntityList, error) {
	return LoadPinnedKeyring([][]byte{pgdgKeyAsc}, []string{PGDGFingerprint})
}

// MariaDBKeyring returns the embedded MariaDB Signing Key keyring verified
// against MariaDBFingerprint.
func MariaDBKeyring() (openpgp.EntityList, error) {
	return LoadPinnedKeyring([][]byte{mariadbKeyAsc}, []string{MariaDBFingerprint})
}

// MySQLKeyring returns the embedded Oracle MySQL Release Engineering keyring
// verified against MySQLFingerprints.
func MySQLKeyring() (openpgp.EntityList, error) {
	return LoadPinnedKeyring(
		[][]byte{mysql2025KeyAsc, mysql2022KeyAsc, mysqlLegacyKeyAsc},
		MySQLFingerprints,
	)
}

// LoadPinnedKeyring parses ASCII-armored PGP keys and verifies every key's
// primary fingerprint matches want.
func LoadPinnedKeyring(armors [][]byte, want []string) (openpgp.EntityList, error) {
	var all openpgp.EntityList
	for i, raw := range armors {
		kr, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("read embedded PGP key %d: %w", i, err)
		}
		for _, ent := range kr {
			fpr := primaryFingerprint(ent)
			if i < len(want) && fpr != want[i] {
				return nil, fmt.Errorf("embedded PGP key %d fingerprint %s != %s", i, fpr, want[i])
			}
			if !slices.Contains(want, fpr) {
				return nil, fmt.Errorf("unexpected embedded PGP key fingerprint %s", fpr)
			}
			all = append(all, ent)
		}
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("no embedded PGP keys loaded")
	}
	return all, nil
}

func primaryFingerprint(ent *openpgp.Entity) string {
	if ent == nil || ent.PrimaryKey == nil {
		return ""
	}
	return strings.ToUpper(hex.EncodeToString(ent.PrimaryKey.Fingerprint))
}

func sigError(format string, a ...any) error {
	return &domain.RuntimeInstallError{
		Code:       "signature_invalid",
		Message:    fmt.Sprintf(format, a...),
		Suggestion: "Do not install unverified binaries. Check upstream connectivity and try again.",
		Err:        domain.ErrSignatureInvalid,
	}
}

// VerifyClearsigned verifies a clearsigned PGP document (such as APT InRelease)
// against keyring and allowedFingerprints, returning its verified plaintext.
func VerifyClearsigned(keyring openpgp.EntityList, allowedFingerprints []string, signed []byte) ([]byte, string, error) {
	block, rest := clearsign.Decode(signed)
	if block == nil {
		return nil, "", sigError("PGP clearsigned message could not be decoded")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, "", sigError("PGP clearsigned message contains trailing unsigned data")
	}
	if block.ArmoredSignature == nil || block.ArmoredSignature.Body == nil {
		return nil, "", sigError("PGP clearsigned message has no signature")
	}
	cfg := &packet.Config{MinRSABits: 1024}
	ent, err := openpgp.CheckDetachedSignature(keyring, bytes.NewReader(block.Bytes), block.ArmoredSignature.Body, cfg)
	if err != nil {
		return nil, "", sigError("PGP signature verification failed: %v", err)
	}
	fpr := primaryFingerprint(ent)
	if fpr == "" || !slices.Contains(allowedFingerprints, fpr) {
		return nil, "", sigError("PGP signer %s is not in the pinned allowlist", fpr)
	}
	return block.Plaintext, fpr, nil
}

// VerifyDetachedArmored verifies an ASCII-armored detached PGP signature (.asc)
// over data against keyring and allowedFingerprints. Signatures from historical
// releases are checked at their creation timestamp so rotated keys remain valid
// for archives signed before their expiration.
func VerifyDetachedArmored(keyring openpgp.EntityList, allowedFingerprints []string, data io.ReadSeeker, sigArmored []byte) (string, error) {
	sigTime, err := signatureCreationTime(sigArmored)
	if err != nil {
		return "", sigError("invalid detached PGP signature: %v", err)
	}
	if sigTime.After(time.Now().Add(24 * time.Hour)) {
		return "", sigError("PGP signature creation time %s is in the future", sigTime.UTC().Format(time.RFC3339))
	}
	if _, err := data.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("seek signed file: %w", err)
	}
	ent, err := openpgp.CheckArmoredDetachedSignature(keyring, data, bytes.NewReader(sigArmored), &packet.Config{MinRSABits: 1024})
	if err != nil && isExpiredErr(err) {
		if _, serr := data.Seek(0, io.SeekStart); serr != nil {
			return "", fmt.Errorf("seek signed file: %w", serr)
		}
		cfg := &packet.Config{
			Time:       func() time.Time { return sigTime },
			MinRSABits: 1024,
		}
		ent, err = openpgp.CheckArmoredDetachedSignature(keyring, data, bytes.NewReader(sigArmored), cfg)
	}
	if err != nil {
		return "", sigError("PGP detached signature verification failed: %v", err)
	}
	fpr := primaryFingerprint(ent)
	if fpr == "" || !slices.Contains(allowedFingerprints, fpr) {
		return "", sigError("PGP signer %s is not in the pinned allowlist", fpr)
	}
	return fpr, nil
}

func isExpiredErr(err error) bool {
	return err == pgperrors.ErrSignatureExpired || err == pgperrors.ErrKeyExpired ||
		strings.Contains(err.Error(), "expired")
}

func signatureCreationTime(sigArmored []byte) (time.Time, error) {
	blk, err := armor.Decode(bytes.NewReader(sigArmored))
	if err != nil {
		return time.Time{}, err
	}
	if blk.Type != openpgp.SignatureType {
		return time.Time{}, fmt.Errorf("unexpected armor type %q", blk.Type)
	}
	pr := packet.NewReader(blk.Body)
	for {
		p, err := pr.Next()
		if err != nil {
			return time.Time{}, err
		}
		if sp, ok := p.(*packet.Signature); ok {
			if sp.CreationTime.IsZero() {
				return time.Time{}, fmt.Errorf("signature missing creation time")
			}
			return sp.CreationTime, nil
		}
	}
}
