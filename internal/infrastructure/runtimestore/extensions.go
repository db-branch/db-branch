package runtimestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/db-branch/db-branch/internal/domain"
)

const extManifestDir = ".db-branch-extensions"

var extLocks sync.Mutex
var extByPath = map[string]*sync.Mutex{}

func lockRuntimeExt(rtPath string) func() {
	clean := filepath.Clean(rtPath)
	extLocks.Lock()
	m := extByPath[clean]
	if m == nil {
		m = &sync.Mutex{}
		extByPath[clean] = m
	}
	extLocks.Unlock()
	m.Lock()
	return m.Unlock
}

func (s Store) extDir(ref domain.RuntimeRef) string {
	return filepath.Join(s.Path(ref), extManifestDir)
}

func (s Store) extManifestFile(ref domain.RuntimeRef, canon string) string {
	return filepath.Join(s.extDir(ref), canon+".json")
}

// HasExtension reports whether ext name is installed in ref.
func (s Store) HasExtension(ctx context.Context, ref domain.RuntimeRef, name string) (bool, error) {
	if ok, _ := s.Has(ctx, ref); !ok {
		return false, nil
	}
	canon, err := domain.ValidateExtensionName(name)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(s.extManifestFile(ref, canon))
	return err == nil, nil
}

// ListExtensions returns all installed add-on extensions for ref, sorted by name.
func (s Store) ListExtensions(ctx context.Context, ref domain.RuntimeRef) ([]domain.InstalledExtension, error) {
	if ok, _ := s.Has(ctx, ref); !ok {
		return nil, fmt.Errorf("%s: %w", ref, domain.ErrRuntimeNotInstalled)
	}
	return s.readExtManifests(ref)
}

func (s Store) readExtManifests(ref domain.RuntimeRef) ([]domain.InstalledExtension, error) {
	entries, err := os.ReadDir(s.extDir(ref))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []domain.InstalledExtension
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.extDir(ref), e.Name()))
		if err != nil {
			continue
		}
		var ext domain.InstalledExtension
		if json.Unmarshal(raw, &ext) == nil && ext.Name != "" {
			out = append(out, ext)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// InstallExtension unpacks archives in staging, runs ExtFixups and ExtCheck,
// commits files into ref's runtime directory, and writes the extension manifest.
func (s Store) InstallExtension(ctx context.Context, ref domain.RuntimeRef, ext domain.InstalledExtension, archives []string) error {
	canon, err := domain.ValidateExtensionName(ext.Name)
	if err != nil {
		return err
	}
	ext.Name = canon
	rtDir := s.Path(ref)
	unlock := lockRuntimeExt(rtDir)
	defer unlock()

	if ok, _ := s.Has(ctx, ref); !ok {
		return fmt.Errorf("%s: %w", ref, domain.ErrRuntimeNotInstalled)
	}
	manifestPath := s.extManifestFile(ref, canon)
	if _, err := os.Stat(manifestPath); err == nil {
		return fmt.Errorf("%s on %s: %w", canon, ref, domain.ErrExtensionInstalled)
	}

	staging := filepath.Join(rtDir, fmt.Sprintf(".ext-staging-%d", rand.Int64()))
	if err := os.Mkdir(staging, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(staging)

	for _, archive := range archives {
		if err := s.unpack(ctx, archive, staging); err != nil {
			return fmt.Errorf("unpack %s (%s): %w", canon, ref, err)
		}
	}
	if fix := s.ExtFixups[ref.Engine]; fix != nil {
		if err := fix(ctx, ref, ext, staging, rtDir); err != nil {
			return fmt.Errorf("prepare extension %s (%s): %w", canon, ref, err)
		}
	}
	if s.ExtCheck != nil {
		if err := s.ExtCheck(ctx, ref, staging, rtDir); err != nil {
			return err
		}
	}

	files, err := collectStagingFiles(staging)
	if err != nil {
		return err
	}
	extOwned := s.installedExtFiles(ref)
	backupDir := filepath.Join(staging, ".backup")
	commit, err := commitStagingTree(staging, rtDir, backupDir, files, extOwned)
	if err != nil {
		rollbackCommit(rtDir, backupDir, commit.created, commit.backedUp)
		return err
	}
	ext.Files = commit.owned
	if err := os.MkdirAll(s.extDir(ref), 0o755); err != nil {
		rollbackCommit(rtDir, backupDir, commit.created, commit.backedUp)
		return err
	}
	raw, _ := json.MarshalIndent(ext, "", "  ")
	tmpManifest := manifestPath + fmt.Sprintf(".tmp-%d", rand.Int64())
	if err := os.WriteFile(tmpManifest, append(raw, '\n'), 0o644); err != nil {
		_ = os.Remove(tmpManifest)
		rollbackCommit(rtDir, backupDir, commit.created, commit.backedUp)
		return err
	}
	if err := os.Rename(tmpManifest, manifestPath); err != nil {
		_ = os.Remove(tmpManifest)
		rollbackCommit(rtDir, backupDir, commit.created, commit.backedUp)
		return err
	}
	return nil
}

func (s Store) installedExtFiles(ref domain.RuntimeRef) map[string]bool {
	others, _ := s.readExtManifests(ref)
	owned := map[string]bool{}
	for _, o := range others {
		for _, f := range o.Files {
			owned[f] = true
		}
	}
	return owned
}

type commitResult struct {
	created  []string
	backedUp []string
	owned    []string
}

func rollbackCommit(rtDir, backupDir string, created, backedUp []string) {
	for _, p := range created {
		full := filepath.Join(rtDir, filepath.FromSlash(p))
		_ = os.Remove(full)
		pruneEmptyParents(filepath.Dir(full), rtDir)
	}
	for _, p := range backedUp {
		src := filepath.Join(backupDir, filepath.FromSlash(p))
		dst := filepath.Join(rtDir, filepath.FromSlash(p))
		_ = os.MkdirAll(filepath.Dir(dst), 0o755)
		_ = os.Rename(src, dst)
	}
}

// RemoveExtension deletes an installed extension's manifest and files not shared
// with any other installed extension on ref.
func (s Store) RemoveExtension(ctx context.Context, ref domain.RuntimeRef, name string) error {
	canon, err := domain.ValidateExtensionName(name)
	if err != nil {
		return err
	}
	rtDir := s.Path(ref)
	unlock := lockRuntimeExt(rtDir)
	defer unlock()

	if ok, _ := s.Has(ctx, ref); !ok {
		return fmt.Errorf("%s: %w", ref, domain.ErrRuntimeNotInstalled)
	}
	manifestPath := s.extManifestFile(ref, canon)
	raw, err := os.ReadFile(manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s on %s: %w", canon, ref, domain.ErrExtensionNotInstalled)
	}
	if err != nil {
		return err
	}
	var target domain.InstalledExtension
	if err := json.Unmarshal(raw, &target); err != nil {
		return err
	}

	others, _ := s.readExtManifests(ref)
	shared := map[string]bool{}
	for _, o := range others {
		if o.Name == canon {
			continue
		}
		for _, f := range o.Files {
			shared[f] = true
		}
	}

	if err := os.Remove(manifestPath); err != nil {
		return err
	}
	for _, rel := range target.Files {
		if shared[rel] {
			continue
		}
		dst := filepath.Join(rtDir, filepath.FromSlash(rel))
		_ = os.Remove(dst)
		pruneEmptyParents(filepath.Dir(dst), rtDir)
	}
	return nil
}

func collectStagingFiles(staging string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(staging, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == staging || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(staging, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(files)
	return files, err
}

func commitStagingTree(staging, rtDir, backupDir string, files []string, extOwned map[string]bool) (commitResult, error) {
	var res commitResult
	for _, rel := range files {
		src := filepath.Join(staging, filepath.FromSlash(rel))
		dst := filepath.Join(rtDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return res, err
		}
		dstInfo, statErr := os.Lstat(dst)
		existed := statErr == nil
		if existed && !dstInfo.IsDir() {
			bak := filepath.Join(backupDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(bak), 0o755); err != nil {
				return res, err
			}
			if err := os.Rename(dst, bak); err != nil {
				return res, err
			}
			res.backedUp = append(res.backedUp, rel)
		}
		if err := os.Rename(src, dst); err != nil {
			return res, err
		}
		if !existed {
			res.created = append(res.created, rel)
			res.owned = append(res.owned, rel)
		} else if extOwned[rel] {
			res.owned = append(res.owned, rel)
		}
	}
	return res, nil
}

func pruneEmptyParents(dir, stopAt string) {
	cleanStop := filepath.Clean(stopAt)
	for {
		cleanDir := filepath.Clean(dir)
		if cleanDir == cleanStop || !strings.HasPrefix(cleanDir, cleanStop+string(filepath.Separator)) {
			return
		}
		entries, err := os.ReadDir(cleanDir)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(cleanDir); err != nil {
			return
		}
		dir = filepath.Dir(cleanDir)
	}
}
