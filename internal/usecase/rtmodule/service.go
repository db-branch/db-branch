package rtmodule

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
)

// InstallRequest describes a runtime module install or upgrade operation.
type InstallRequest struct {
	Ref       domain.GitHubRef
	Upgrade   bool
	NoRestart bool
	TrustKey  domain.Fingerprint
}

// InstallResult summarizes the outcome of Install.
type InstallResult struct {
	Engine          string
	Version         string
	PreviousVersion string
	Tag             string
	KeyID           string
	KeyFingerprint  domain.Fingerprint
	PreviousKeyID   string
	Upgraded        bool
	User            string
	UserCreated     bool
	UserUID         uint32
	UserGID         uint32
	KeyAdded        bool
	SourceMissing   bool
	Installed       bool
	Restarted       bool
	RestartFailed   bool
	Warnings        []string
}

// Service orchestrates runtime module management through ports.
type Service struct {
	Releases  ReleaseSource
	Extractor ArchiveExtractor
	Keys      KeyStore
	Verifier  Verifier
	Store     ModuleStore
	Users     SystemUsers
	Usage     UsageChecker
	Prompter  TrustPrompter
	Restarter AgentRestarter

	// Arch selects the target Linux architecture ("amd64" or "arm64"; defaults to runtime.GOARCH).
	Arch string
	// MaxDownloadBytes caps a downloaded release asset (defaults to DefaultMaxDownloadBytes).
	MaxDownloadBytes int64
	// CreateTemp creates a temporary file for downloading an archive (defaults to os.CreateTemp).
	CreateTemp func() (TempFile, error)
	// RemoveFile removes a temporary download file (defaults to os.Remove).
	RemoveFile func(path string) error
}

func (s *Service) arch() (string, error) {
	a := s.Arch
	if a == "" {
		a = runtime.GOARCH
	}
	if a != "amd64" && a != "arm64" {
		return "", fmt.Errorf("%w: unsupported architecture %q (want amd64 or arm64)", domain.ErrInvalidRef, a)
	}
	return a, nil
}

func (s *Service) maxDownloadBytes() int64 {
	if s.MaxDownloadBytes > 0 {
		return s.MaxDownloadBytes
	}
	return DefaultMaxDownloadBytes
}

func (s *Service) createTemp() (TempFile, error) {
	if s.CreateTemp != nil {
		return s.CreateTemp()
	}
	return os.CreateTemp("", "db-branch-rtmod-*.tar.gz")
}

func (s *Service) removeFile(path string) {
	if path == "" {
		return
	}
	if s.RemoveFile != nil {
		_ = s.RemoveFile(path)
		return
	}
	_ = os.Remove(path)
}

func wrapBadSignature(err error) error {
	if errors.Is(err, ErrBadSignature) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrBadSignature, err)
}

type verifiedRelease struct {
	rel         Release
	chosen      ReleaseAsset
	parsedAsset domain.ModuleAsset
	extracted   *ExtractedModule
	verified    VerifiedModule
	keyID       string
	keyFP       domain.Fingerprint
	pubKey      ed25519.PublicKey
	keyAdded    bool
	sha256      string
	size        int64
}

func (s *Service) prepareVerifiedRelease(ctx context.Context, req InstallRequest, persistKey bool) (*verifiedRelease, error) {
	if _, err := domain.ParseGitHubRef(req.Ref.String()); err != nil {
		return nil, err
	}
	arch, err := s.arch()
	if err != nil {
		return nil, err
	}
	rel, err := s.Releases.GetRelease(ctx, req.Ref)
	if err != nil {
		return nil, err
	}
	chosen, parsedAsset, err := selectReleaseAsset(rel, req.Ref.Tag, arch)
	if err != nil {
		return nil, err
	}
	tmpPath, sum, size, err := s.downloadToTemp(ctx, chosen)
	if err != nil {
		return nil, err
	}
	defer s.removeFile(tmpPath)

	extracted, err := s.Extractor.ExtractToStaging(ctx, tmpPath, parsedAsset.Engine)
	if err != nil {
		return nil, err
	}
	rollback := func(keyAdded bool, keyID string) {
		if keyAdded && keyID != "" {
			_ = s.Keys.Remove(keyID)
		}
		if extracted.Cleanup != nil {
			extracted.Cleanup()
		}
	}

	keyID, keyFP, pubKey, keyAdded, err := s.verifyAndTrustSignature(ctx, extracted, req, rel.Tag, persistKey)
	if err != nil {
		rollback(false, "")
		return nil, err
	}
	verified, err := s.Verifier.VerifyStaging(extracted.StageDir, parsedAsset.Engine)
	if err != nil {
		rollback(keyAdded, keyID)
		return nil, err
	}
	if err := verifyManifestContract(verified, extracted.ManifestRaw, parsedAsset, rel.Tag, keyID); err != nil {
		rollback(keyAdded, keyID)
		return nil, err
	}
	return &verifiedRelease{
		rel: rel, chosen: chosen, parsedAsset: parsedAsset, extracted: extracted,
		verified: verified, keyID: keyID, keyFP: keyFP, pubKey: pubKey, keyAdded: keyAdded,
		sha256: sum, size: size,
	}, nil
}

// Install downloads, verifies, and atomically installs or upgrades a runtime module.
func (s *Service) Install(ctx context.Context, req InstallRequest) (InstallResult, error) {
	if _, err := domain.ParseGitHubRef(req.Ref.String()); err != nil {
		return InstallResult{}, err
	}
	if _, err := s.arch(); err != nil {
		return InstallResult{}, err
	}

	// 1. Lock the module store for the entire install lifecycle.
	unlock, err := s.Store.Lock(ctx)
	if err != nil {
		return InstallResult{}, err
	}
	defer unlock()

	prep, err := s.prepareVerifiedRelease(ctx, req, true)
	if err != nil {
		return InstallResult{}, err
	}
	if prep.extracted.Cleanup != nil {
		defer prep.extracted.Cleanup()
	}

	committed := false
	defer func() {
		if !committed && prep.keyAdded && prep.keyID != "" {
			_ = s.Keys.Remove(prep.keyID)
		}
	}()

	// 6. Check existing module state, upgrade monotonicity, and provenance.
	engine := prep.verified.Manifest.Engine
	canonicalRepo := domain.GitHubRef{Owner: req.Ref.Owner, Repo: req.Ref.Repo}.String()
	upgradeInfo, err := s.checkExistingModule(engine, prep.verified.Manifest.ModuleVersion, canonicalRepo, prep.keyID, req.Upgrade)
	if err != nil {
		return InstallResult{}, err
	}

	// 7. Ensure isolated OS system user exists.
	userCreated, uid, gid, err := s.Users.EnsureSystemUser(ctx, prep.verified.Manifest.RunAsUser)
	if err != nil {
		return InstallResult{}, err
	}

	// 8. Write provenance metadata and atomically commit.
	if prep.extracted.WriteSource == nil {
		return InstallResult{}, errors.New("extracted module missing WriteSource callback")
	}
	if err := prep.extracted.WriteSource(ModuleSource{
		Repo:  canonicalRepo,
		Tag:   prep.rel.Tag,
		KeyID: prep.keyID,
	}); err != nil {
		return InstallResult{}, err
	}
	if err := s.Store.Commit(prep.extracted.StageDir, engine, upgradeInfo.upgraded); err != nil {
		return InstallResult{}, err
	}
	committed = true

	res := InstallResult{
		Engine:          engine,
		Version:         prep.verified.Manifest.ModuleVersion,
		PreviousVersion: upgradeInfo.previousVersion,
		Tag:             prep.rel.Tag,
		KeyID:           prep.keyID,
		KeyFingerprint:  prep.keyFP,
		PreviousKeyID:   upgradeInfo.previousKeyID,
		Upgraded:        upgradeInfo.upgraded,
		User:            prep.verified.Manifest.RunAsUser,
		UserCreated:     userCreated,
		UserUID:         uid,
		UserGID:         gid,
		KeyAdded:        prep.keyAdded,
		SourceMissing:   upgradeInfo.sourceMissing,
		Installed:       true,
		Warnings:        upgradeInfo.warnings,
	}

	// 9. Restart agent unless suppressed.
	if !req.NoRestart {
		if err := s.Restarter.Restart(ctx); err != nil {
			res.RestartFailed = true
			return res, fmt.Errorf("runtime module %q installed, but restarting agent failed: %w", engine, err)
		}
		res.Restarted = true
	}

	// 10. Cleanup & unlock run via defers.
	return res, nil
}

func selectReleaseAsset(rel Release, requestedTag, arch string) (ReleaseAsset, domain.ModuleAsset, error) {
	if rel.Draft {
		return ReleaseAsset{}, domain.ModuleAsset{}, fmt.Errorf("release %q is a draft", rel.Tag)
	}
	if rel.Prerelease {
		return ReleaseAsset{}, domain.ModuleAsset{}, fmt.Errorf("release %q is a prerelease", rel.Tag)
	}
	if rel.Tag == "" {
		return ReleaseAsset{}, domain.ModuleAsset{}, errors.New("release tag is empty")
	}
	if requestedTag != "" && rel.Tag != requestedTag {
		return ReleaseAsset{}, domain.ModuleAsset{}, fmt.Errorf("release tag %q does not match requested tag %q", rel.Tag, requestedTag)
	}
	var (
		matchedAsset  ReleaseAsset
		matchedParsed domain.ModuleAsset
		matches       int
	)
	for _, a := range rel.Assets {
		parsed, err := domain.ParseModuleAssetName(a.Name)
		if err != nil || parsed.Arch != arch {
			continue
		}
		matchedAsset = a
		matchedParsed = parsed
		matches++
	}
	if matches != 1 {
		return ReleaseAsset{}, domain.ModuleAsset{}, fmt.Errorf("%w: expected exactly 1 linux/%s runtime module asset in release %q, found %d", domain.ErrUnsupportedArch, arch, rel.Tag, matches)
	}
	tagVersion := strings.TrimPrefix(rel.Tag, "v")
	if matchedParsed.Version != tagVersion {
		return ReleaseAsset{}, domain.ModuleAsset{}, fmt.Errorf("asset version %q does not match release tag %q", matchedParsed.Version, rel.Tag)
	}
	return matchedAsset, matchedParsed, nil
}

type existingModuleCheck struct {
	upgraded        bool
	previousVersion string
	previousKeyID   string
	sourceMissing   bool
	warnings        []string
}

func (s *Service) checkExistingModule(engine, newVersion, canonicalRepo, newKeyID string, upgrade bool) (existingModuleCheck, error) {
	existing, err := s.Store.Get(engine)
	if errors.Is(err, domain.ErrNotFound) {
		if upgrade {
			return existingModuleCheck{}, fmt.Errorf("%w: runtime module %q is not installed", domain.ErrNotFound, engine)
		}
		return existingModuleCheck{}, nil
	}
	if err != nil {
		return existingModuleCheck{}, err
	}
	if !upgrade {
		return existingModuleCheck{}, fmt.Errorf("%w: runtime module %q (%s) is already installed; pass --upgrade to update", domain.ErrAlreadyInstalled, engine, existing.Manifest.ModuleVersion)
	}
	if err := domain.CheckModuleUpgrade(existing.Manifest.ModuleVersion, newVersion); err != nil {
		return existingModuleCheck{}, err
	}

	out := existingModuleCheck{
		upgraded:        true,
		previousVersion: existing.Manifest.ModuleVersion,
	}
	src, srcErr := s.Store.ReadSource(engine)
	switch {
	case srcErr == nil:
		if !strings.EqualFold(src.Repo, canonicalRepo) {
			return existingModuleCheck{}, fmt.Errorf("%w: %w: installed module %q came from %s, refusing upgrade from %s",
				domain.ErrConflict, ErrSourceMismatch, engine, src.Repo, canonicalRepo)
		}
	case errors.Is(srcErr, domain.ErrNotFound):
		// Per design §7 #2: modules installed before .source.json (e.g. .deb) may still be upgraded,
		// recording that provenance was absent.
		out.sourceMissing = true
		out.warnings = append(out.warnings, fmt.Sprintf("existing runtime module %q has no provenance metadata (.source.json); upgrading from %s", engine, canonicalRepo))
	default:
		return existingModuleCheck{}, srcErr
	}

	if existing.KeyID != "" && existing.KeyID != newKeyID {
		out.previousKeyID = existing.KeyID
		out.warnings = append(out.warnings, fmt.Sprintf("signing key changed from %q to %q", existing.KeyID, newKeyID))
	}
	return out, nil
}

func (s *Service) downloadToTemp(ctx context.Context, asset ReleaseAsset) (string, string, int64, error) {
	f, err := s.createTemp()
	if err != nil {
		return "", "", 0, err
	}
	path := f.Name()
	h := sha256.New()
	n, err := s.Releases.DownloadAsset(ctx, asset, s.maxDownloadBytes(), io.MultiWriter(f, h))
	if err != nil {
		_ = f.Close()
		s.removeFile(path)
		return "", "", 0, err
	}
	if err := f.Close(); err != nil {
		s.removeFile(path)
		return "", "", 0, err
	}
	return path, hex.EncodeToString(h.Sum(nil)), n, nil
}

func (s *Service) hashReleaseAsset(ctx context.Context, asset ReleaseAsset) (string, int64, error) {
	h := sha256.New()
	n, err := s.Releases.DownloadAsset(ctx, asset, s.maxDownloadBytes(), h)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// PrepareClusterInstall fetches, verifies, and resolves all cluster-architecture
// release assets for req without committing to the local module store.
func (s *Service) PrepareClusterInstall(ctx context.Context, req InstallRequest, arches []string) (domain.ModuleSpec, error) {
	unlock, err := s.Store.Lock(ctx)
	if err != nil {
		return domain.ModuleSpec{}, err
	}
	defer unlock()

	prep, err := s.prepareVerifiedRelease(ctx, req, true)
	if err != nil {
		return domain.ModuleSpec{}, err
	}
	if prep.extracted.Cleanup != nil {
		defer prep.extracted.Cleanup()
	}
	// Roll back any newly approved key before returning so preparing metadata never
	// mutates local trust state ahead of Raft commit; each node's sync installs it.
	defer func() {
		if prep.keyAdded && prep.keyID != "" {
			_ = s.Keys.Remove(prep.keyID)
		}
	}()

	arch, _ := s.arch()
	assets := map[string]domain.ModuleAssetSpec{
		arch: {Name: prep.chosen.Name, URL: prep.chosen.DownloadURL, SHA256: prep.sha256, Size: prep.size},
	}
	for _, a := range arches {
		if a == "" {
			continue
		}
		if _, done := assets[a]; done {
			continue
		}
		other, otherParsed, err := selectReleaseAsset(prep.rel, prep.rel.Tag, a)
		if err != nil {
			return domain.ModuleSpec{}, err
		}
		if otherParsed.Engine != prep.verified.Manifest.Engine {
			return domain.ModuleSpec{}, fmt.Errorf("%w: linux/%s asset engine %q does not match %q",
				domain.ErrInvalidManifest, a, otherParsed.Engine, prep.verified.Manifest.Engine)
		}
		sum, size, err := s.hashReleaseAsset(ctx, other)
		if err != nil {
			return domain.ModuleSpec{}, err
		}
		assets[a] = domain.ModuleAssetSpec{Name: other.Name, URL: other.DownloadURL, SHA256: sum, Size: size}
	}

	canonicalRepo := domain.GitHubRef{Owner: req.Ref.Owner, Repo: req.Ref.Repo}.String()
	return domain.ModuleSpec{
		Name:           domain.RuntimeModuleName(prep.verified.Manifest.Engine),
		Version:        prep.verified.Manifest.ModuleVersion,
		Wanted:         true,
		Kind:           domain.ModuleKindRuntime,
		Source:         domain.SourceGitHub,
		Repo:           canonicalRepo,
		Tag:            prep.rel.Tag,
		KeyID:          prep.keyID,
		KeyFingerprint: prep.keyFP.String(),
		PublicKey:      base64.StdEncoding.EncodeToString(prep.pubKey),
		Assets:         assets,
	}, nil
}

// InstallFromArchive verifies and atomically commits a pre-downloaded runtime
// module archive for a cluster-synced ModuleSpec.
func (s *Service) InstallFromArchive(ctx context.Context, spec domain.ModuleSpec, archivePath string, upgrade bool) error {
	engine := spec.Engine()
	if err := domain.ValidRuntimeModuleEngine(engine); err != nil {
		return err
	}
	unlock, err := s.Store.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	extracted, err := s.Extractor.ExtractToStaging(ctx, archivePath, engine)
	if err != nil {
		return err
	}
	if extracted.Cleanup != nil {
		defer extracted.Cleanup()
	}

	keyID, keyAdded, err := s.verifyClusterArchiveSignature(extracted, spec)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if keyAdded && !committed {
			_ = s.Keys.Remove(keyID)
		}
	}()
	verified, err := s.Verifier.VerifyStaging(extracted.StageDir, engine)
	if err != nil {
		return err
	}
	asset := domain.ModuleAsset{Engine: engine, Version: spec.Version}
	if err := verifyManifestContract(verified, extracted.ManifestRaw, asset, spec.Tag, keyID); err != nil {
		return err
	}
	if _, _, _, err := s.Users.EnsureSystemUser(ctx, verified.Manifest.RunAsUser); err != nil {
		return err
	}
	if extracted.WriteSource == nil {
		return errors.New("extracted module missing WriteSource callback")
	}
	if err := extracted.WriteSource(ModuleSource{Repo: spec.Repo, Tag: spec.Tag, KeyID: keyID}); err != nil {
		return err
	}
	if err := s.Store.Commit(extracted.StageDir, engine, upgrade); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *Service) trustedKeyFingerprint(tk TrustKey) domain.Fingerprint {
	if tk.Fingerprint.String() != "" {
		return tk.Fingerprint
	}
	computed, _ := domain.NewFingerprint(tk.PublicKey)
	return computed
}

func (s *Service) verifyClusterArchiveSignature(extracted *ExtractedModule, spec domain.ModuleSpec) (string, bool, error) {
	if len(extracted.SignatureRaw) == 0 {
		return "", false, fmt.Errorf("%w: missing manifest.json.sig", ErrBadSignature)
	}
	keyID, sigBytes, err := s.Verifier.ParseSignature(extracted.SignatureRaw)
	if err != nil {
		return "", false, wrapBadSignature(err)
	}
	if spec.KeyID == "" {
		return "", false, fmt.Errorf("%w: cluster record missing pinned signing key_id", domain.ErrKeyMismatch)
	}
	if keyID != spec.KeyID {
		return "", false, fmt.Errorf("%w: archive signed by %q, want %q", ErrBadSignature, keyID, spec.KeyID)
	}
	if spec.KeyFingerprint == "" {
		return "", false, fmt.Errorf("%w: cluster record missing pinned key fingerprint", domain.ErrKeyMismatch)
	}
	wantFP, fpErr := domain.ParseFingerprint(spec.KeyFingerprint)
	if fpErr != nil {
		return "", false, fmt.Errorf("%w: invalid cluster key fingerprint: %v", domain.ErrKeyMismatch, fpErr)
	}

	tk, err := s.Keys.Get(keyID)
	if err == nil {
		trustedFP := s.trustedKeyFingerprint(tk)
		if !trustedFP.Equal(wantFP) {
			return "", false, fmt.Errorf("%w: local trusted key %q has fingerprint %s, cluster recorded %s", domain.ErrKeyMismatch, keyID, trustedFP, wantFP)
		}
		if err := s.Verifier.VerifyWithKey(tk.PublicKey, extracted.ManifestRaw, sigBytes); err != nil {
			return "", false, wrapBadSignature(err)
		}
		return keyID, false, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return "", false, err
	}
	if spec.PublicKey == "" {
		return "", false, fmt.Errorf("%w: signing key %q is not trusted locally and cluster record has no approved public key", domain.ErrKeyUntrusted, keyID)
	}
	pub, fp, err := s.Verifier.ParsePublicKey([]byte(spec.PublicKey))
	if err != nil {
		return "", false, wrapBadSignature(err)
	}
	if !fp.Equal(wantFP) {
		return "", false, fmt.Errorf("%w: cluster public key %q has fingerprint %s, want %s", domain.ErrKeyMismatch, keyID, fp, wantFP)
	}
	if err := s.Verifier.VerifyWithKey(pub, extracted.ManifestRaw, sigBytes); err != nil {
		return "", false, wrapBadSignature(err)
	}
	if _, err := s.Keys.Add(keyID, pub); err != nil {
		return "", false, err
	}
	return keyID, true, nil
}

func verifyManifestContract(verified VerifiedModule, manifestRaw []byte, asset domain.ModuleAsset, tag, keyID string) error {
	if !verified.Signed {
		return fmt.Errorf("%w: module is not signed", ErrBadSignature)
	}
	if verified.KeyID != "" && verified.KeyID != keyID {
		return fmt.Errorf("%w: verified key_id %q does not match signature key_id %q", ErrBadSignature, verified.KeyID, keyID)
	}
	if err := domain.ValidRuntimeModuleEngine(verified.Manifest.Engine); err != nil {
		return fmt.Errorf("%w: %w", domain.ErrInvalidManifest, err)
	}
	if verified.Manifest.Engine != asset.Engine {
		return fmt.Errorf("%w: manifest engine %q does not match asset engine %q", domain.ErrInvalidManifest, verified.Manifest.Engine, asset.Engine)
	}
	wantUser := domain.RuntimeUserPrefix + verified.Manifest.Engine
	if verified.Manifest.RunAsUser != wantUser {
		return fmt.Errorf("%w: run_as_user %q must equal %q", domain.ErrInvalidManifest, verified.Manifest.RunAsUser, wantUser)
	}
	var raw struct {
		RunAsUser string `json:"run_as_user"`
	}
	if err := json.Unmarshal(manifestRaw, &raw); err != nil || raw.RunAsUser != wantUser {
		return fmt.Errorf("%w: manifest JSON run_as_user %q must explicitly equal %q", domain.ErrInvalidManifest, raw.RunAsUser, wantUser)
	}
	tagVersion := strings.TrimPrefix(tag, "v")
	if verified.Manifest.ModuleVersion != asset.Version || verified.Manifest.ModuleVersion != tagVersion {
		return fmt.Errorf("%w: manifest module_version %q does not match asset/tag version %q", domain.ErrInvalidManifest, verified.Manifest.ModuleVersion, asset.Version)
	}
	return nil
}

func (s *Service) verifyAndTrustSignature(
	ctx context.Context,
	extracted *ExtractedModule,
	req InstallRequest,
	tag string,
	persistKey bool,
) (keyID string, fp domain.Fingerprint, pubKey ed25519.PublicKey, keyAdded bool, err error) {
	if len(extracted.SignatureRaw) == 0 {
		return "", domain.Fingerprint{}, nil, false, fmt.Errorf("%w: missing manifest.json.sig", ErrBadSignature)
	}
	keyID, sigBytes, err := s.Verifier.ParseSignature(extracted.SignatureRaw)
	if err != nil {
		return "", domain.Fingerprint{}, nil, false, wrapBadSignature(err)
	}

	tk, err := s.Keys.Get(keyID)
	if err == nil {
		// Registered key: verify strictly with the stored key only.
		// Never consult the bundled candidate key, prompt, or overwrite.
		if err := s.Verifier.VerifyWithKey(tk.PublicKey, extracted.ManifestRaw, sigBytes); err != nil {
			return "", domain.Fingerprint{}, nil, false, wrapBadSignature(err)
		}
		trustedFP := s.trustedKeyFingerprint(tk)
		if req.TrustKey.String() != "" && !trustedFP.Equal(req.TrustKey) {
			return "", domain.Fingerprint{}, nil, false, fmt.Errorf("%w: trusted key %q has fingerprint %s, want %s", domain.ErrKeyMismatch, keyID, trustedFP, req.TrustKey)
		}
		return keyID, trustedFP, tk.PublicKey, false, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return "", domain.Fingerprint{}, nil, false, err
	}

	// Unregistered key: require a matching bundled candidate key.
	if len(extracted.CandidateKeyRaw) == 0 || extracted.CandidateKeyID == "" || extracted.CandidateKeyID != keyID {
		return "", domain.Fingerprint{}, nil, false, fmt.Errorf("%w: signing key %q is not trusted and no matching bundled public key was provided", domain.ErrKeyUntrusted, keyID)
	}
	candPub, candFP, err := s.Verifier.ParsePublicKey(extracted.CandidateKeyRaw)
	if err != nil {
		return "", domain.Fingerprint{}, nil, false, wrapBadSignature(err)
	}
	// Verify the signature BEFORE prompting or checking TrustKey so an invalid key is never presented.
	if err := s.Verifier.VerifyWithKey(candPub, extracted.ManifestRaw, sigBytes); err != nil {
		return "", domain.Fingerprint{}, nil, false, wrapBadSignature(err)
	}

	if req.TrustKey.String() != "" {
		if !candFP.Equal(req.TrustKey) {
			return "", domain.Fingerprint{}, nil, false, fmt.Errorf("%w: candidate key %q has fingerprint %s, want %s", domain.ErrKeyMismatch, keyID, candFP, req.TrustKey)
		}
	} else {
		if s.Prompter == nil {
			return "", domain.Fingerprint{}, nil, false, fmt.Errorf("%w: signing key %q (fingerprint %s) is not trusted; pass --trust-key %s", domain.ErrKeyUntrusted, keyID, candFP, candFP)
		}
		ok, pErr := s.Prompter.ConfirmTrust(ctx, keyID, candFP, req.Ref, tag)
		if pErr != nil {
			return "", domain.Fingerprint{}, nil, false, pErr
		}
		if !ok {
			return "", domain.Fingerprint{}, nil, false, fmt.Errorf("%w: signing key %q (fingerprint %s) was not approved", domain.ErrKeyUntrusted, keyID, candFP)
		}
	}

	if !persistKey {
		return keyID, candFP, candPub, false, nil
	}
	added, err := s.Keys.Add(keyID, candPub)
	if err != nil {
		return "", domain.Fingerprint{}, nil, false, err
	}
	if added.Fingerprint.String() != "" {
		candFP = added.Fingerprint
	}
	return keyID, candFP, candPub, true, nil
}

// ModuleInfo is one locally installed runtime module entry returned by List.
type ModuleInfo struct {
	Engine    string
	Version   string
	Signed    bool
	KeyID     string
	RunAsUser string
	Status    string
	Warning   string
	Err       error
}

// RemoveResult summarizes the outcome of Remove.
type RemoveResult struct {
	Engine        string
	Removed       bool
	Restarted     bool
	RestartFailed bool
	UserKept      string
	KeyIDKept     string
}

var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func validKeyID(id string) bool {
	return keyIDPattern.MatchString(id) && id != "." && !strings.Contains(id, "..")
}

// List returns all locally installed runtime modules and their verification state.
func (s *Service) List() []ModuleInfo {
	raw := s.Store.List()
	out := make([]ModuleInfo, 0, len(raw))
	for _, m := range raw {
		engine := m.Engine
		if engine == "" {
			engine = m.Manifest.Engine
		}
		status := "ok"
		switch {
		case m.Err != nil:
			status = "error"
		case !m.Signed:
			status = "unsigned"
		}
		out = append(out, ModuleInfo{
			Engine:    engine,
			Version:   m.Manifest.ModuleVersion,
			Signed:    m.Signed,
			KeyID:     m.KeyID,
			RunAsUser: m.Manifest.RunAsUser,
			Status:    status,
			Warning:   m.Warning,
			Err:       m.Err,
		})
	}
	return out
}

// Remove deletes an installed runtime module when no bases or branches use it.
// OS users and trusted signing keys are intentionally left in place.
func (s *Service) Remove(ctx context.Context, engine string, noRestart bool) (RemoveResult, error) {
	if err := domain.ValidRuntimeModuleEngine(engine); err != nil {
		return RemoveResult{}, err
	}
	unlock, err := s.Store.Lock(ctx)
	if err != nil {
		return RemoveResult{}, err
	}
	defer unlock()

	userKept := domain.RuntimeUserPrefix + engine
	var keyIDKept string
	existing, err := s.Store.Get(engine)
	if errors.Is(err, domain.ErrNotFound) {
		return RemoveResult{}, err
	}
	if err == nil {
		if existing.Manifest.RunAsUser != "" {
			userKept = existing.Manifest.RunAsUser
		}
		keyIDKept = existing.KeyID
	} else if src, sErr := s.Store.ReadSource(engine); sErr == nil {
		keyIDKept = src.KeyID
	}

	bases, branches, err := s.Usage.InUse(ctx, domain.Engine(engine))
	if err != nil {
		return RemoveResult{}, err
	}
	if len(bases) > 0 || len(branches) > 0 {
		return RemoveResult{}, formatInUseError(engine, bases, branches)
	}

	if err := s.Store.Remove(engine); err != nil {
		return RemoveResult{}, err
	}

	res := RemoveResult{
		Engine:    engine,
		Removed:   true,
		UserKept:  userKept,
		KeyIDKept: keyIDKept,
	}
	if !noRestart {
		if err := s.Restarter.Restart(ctx); err != nil {
			res.RestartFailed = true
			return res, fmt.Errorf("runtime module %q removed, but restarting agent failed: %w", engine, err)
		}
		res.Restarted = true
	}
	return res, nil
}

func formatInUseError(engine string, bases, branches []string) error {
	var parts []string
	if n := len(bases); n > 0 {
		noun := "base"
		if n != 1 {
			noun = "bases"
		}
		parts = append(parts, fmt.Sprintf("%d %s (%s)", n, noun, strings.Join(bases, ", ")))
	}
	if n := len(branches); n > 0 {
		noun := "branch"
		if n != 1 {
			noun = "branches"
		}
		parts = append(parts, fmt.Sprintf("%d %s (%s)", n, noun, strings.Join(branches, ", ")))
	}
	return fmt.Errorf("%w: cannot remove runtime module %q: engine is in use by %s; delete them first",
		domain.ErrInUse, engine, strings.Join(parts, " and "))
}

// TrustAdd parses pubRaw, optionally verifies it against expected, and registers it under keyID.
func (s *Service) TrustAdd(keyID string, pubRaw []byte, expected domain.Fingerprint) (TrustKey, error) {
	if !validKeyID(keyID) {
		return TrustKey{}, fmt.Errorf("%w: invalid key_id %q", domain.ErrInvalidRef, keyID)
	}
	pub, fp, err := s.Verifier.ParsePublicKey(pubRaw)
	if err != nil {
		return TrustKey{}, err
	}
	if expected.String() != "" && !fp.Equal(expected) {
		return TrustKey{}, fmt.Errorf("%w: key %q has fingerprint %s, want %s", domain.ErrKeyMismatch, keyID, fp, expected)
	}
	return s.Keys.Add(keyID, pub)
}

// TrustList returns all trusted keys from the key store.
func (s *Service) TrustList() ([]TrustKey, error) {
	return s.Keys.List()
}

// TrustRemove deletes keyID unless any installed runtime module is signed by it.
func (s *Service) TrustRemove(ctx context.Context, keyID string) error {
	if !validKeyID(keyID) {
		return fmt.Errorf("%w: invalid key_id %q", domain.ErrInvalidRef, keyID)
	}
	unlock, err := s.Store.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	var usedBy []string
	for _, m := range s.Store.List() {
		if m.KeyID == keyID {
			eng := m.Engine
			if eng == "" {
				eng = m.Manifest.Engine
			}
			usedBy = append(usedBy, eng)
		}
	}
	if len(usedBy) > 0 {
		return fmt.Errorf("%w: trusted key %q is used by installed runtime module(s) %s; remove them first with `db-branch module remove <engine>`",
			domain.ErrInUse, keyID, strings.Join(usedBy, ", "))
	}
	return s.Keys.Remove(keyID)
}
