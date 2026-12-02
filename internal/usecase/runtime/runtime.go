// Package runtime manages the database engine binaries installed on a node.
package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
)

// Service installs, lists and removes runtimes.
type Service struct {
	Catalog domain.RuntimeCatalog
	Cache   domain.ArtifactCache
	Store   domain.RuntimeStore
	// Arch is this node's architecture in Go notation (amd64, arm64).
	Arch string
	// Distro is the operating system ("ubuntu-26.04"; see osrelease), which
	// picks the builds of runtimes that link the system libraries. Empty when
	// unknown: such runtimes then cannot be installed.
	Distro string
	// InUse reports whether a base or branch on this node runs ref. Optional.
	InUse func(ctx context.Context, ref domain.RuntimeRef) (bool, error)
	// ExtInUse reports whether a base or branch on this node using ref relies on ext. Optional.
	ExtInUse func(ctx context.Context, ref domain.RuntimeRef, ext domain.PGExtensionSpec) (bool, error)
	// RunningInstances returns the names of running bases/branches on ref affected by preloadLibs. Optional.
	RunningInstances func(ctx context.Context, ref domain.RuntimeRef, preloadLibs []string) []string
}

func (s Service) platform() string { return domain.Platform(s.Arch, s.Distro) }

// Install downloads ref's archive from the catalog and unpacks it.
func (s Service) lookup(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
	if s.Catalog == nil {
		return nil, domain.ErrRuntimeNotFound
	}
	if platform == "" {
		platform = s.platform()
	}
	if cc, ok := s.Catalog.(domain.ContextualCatalog); ok {
		return cc.ResolveRuntime(ctx, ref, platform)
	}
	return s.Catalog.Lookup(ref, platform)
}

// Resolve resolves the download artifacts for ref on platform using the active
// catalog (upstream-aware when ContextualCatalog is configured).
func (s Service) Resolve(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
	return s.lookup(ctx, ref, platform)
}

// Install downloads and unpacks ref onto this node.
func (s Service) Install(ctx context.Context, ref domain.RuntimeRef) error {
	has, err := s.Store.Has(ctx, ref)
	if err != nil {
		return err
	}
	if has {
		return fmt.Errorf("%s: %w", ref, domain.ErrRuntimeInstalled)
	}
	artifacts, err := s.lookup(ctx, ref, s.platform())
	if err != nil {
		return fmt.Errorf("%s (%s): %w", ref, s.Arch, err)
	}
	archives := make([]string, 0, len(artifacts))
	for _, a := range artifacts {
		path, err := s.Cache.Get(ctx, a)
		if err != nil {
			return fmt.Errorf("download %s: %w", ref, err)
		}
		archives = append(archives, path)
	}
	return s.Store.Install(ctx, ref, archives)
}

// Remove deletes an installed runtime.
func (s Service) Remove(ctx context.Context, ref domain.RuntimeRef) error {
	has, err := s.Store.Has(ctx, ref)
	if err != nil {
		return err
	}
	if !has {
		return fmt.Errorf("%s: %w", ref, domain.ErrRuntimeNotInstalled)
	}
	if s.InUse != nil {
		used, err := s.InUse(ctx, ref)
		if err != nil {
			return err
		}
		if used {
			return fmt.Errorf("%w: a base or branch on this node runs %s", domain.ErrInUse, ref)
		}
	}
	return s.Store.Remove(ctx, ref)
}

// List returns the installed runtimes.
func (s Service) List(ctx context.Context) ([]domain.RuntimeRef, error) {
	return s.Store.List(ctx)
}

// Available returns the versions of engine the catalog offers for this node.
func (s Service) Available(engine domain.Engine) []domain.RuntimeRef {
	return s.Catalog.Available(engine, s.platform())
}

// AvailableReport returns available versions and per-platform compatibility
// reasons across the given platforms (defaulting to this node's platform).
func (s Service) AvailableReport(ctx context.Context, engine domain.Engine, series string, platforms []string) domain.AvailableReport {
	if s.Catalog == nil {
		return domain.AvailableReport{}
	}
	if len(platforms) == 0 {
		platforms = []string{s.platform()}
	}
	if cc, ok := s.Catalog.(domain.ContextualCatalog); ok {
		return cc.AvailableReport(ctx, engine, series, platforms)
	}
	engines := []domain.Engine{domain.MySQL, domain.MariaDB, domain.Postgres}
	if engine != "" {
		engines = []domain.Engine{engine}
	}
	var items []domain.AvailableRuntime
	for _, e := range engines {
		for _, ref := range s.Catalog.Available(e, platforms[0]) {
			if !matchesRuntimeSeries(ref, series) {
				continue
			}
			items = append(items, domain.AvailableRuntime{
				Ref:        ref,
				Runtime:    ref.String(),
				Engine:     string(ref.Engine),
				Version:    ref.Version,
				Builtin:    true,
				Compatible: true,
			})
		}
	}
	return domain.AvailableReport{Items: items}
}

func matchesRuntimeSeries(ref domain.RuntimeRef, series string) bool {
	if series == "" {
		return true
	}
	return ref.Version == series || strings.HasPrefix(ref.Version, series+".")
}

// Missing returns the runtimes of desired that are not installed here.
func (s Service) Missing(ctx context.Context, desired []domain.RuntimeRef) ([]domain.RuntimeRef, error) {
	var out []domain.RuntimeRef
	for _, ref := range desired {
		has, err := s.Store.Has(ctx, ref)
		if err != nil {
			return nil, err
		}
		if !has {
			out = append(out, ref)
		}
	}
	return out, nil
}

// ArtifactPath returns a verified local copy of ref's archive for platform, for
// serving to other nodes (the leader fetches it from upstream once).
func (s Service) ArtifactPath(ctx context.Context, ref domain.RuntimeRef, platform string, part int) (string, error) {
	artifacts, err := s.lookup(ctx, ref, platform)
	if err != nil {
		return "", fmt.Errorf("%s (%s): %w", ref, platform, err)
	}
	if part < 0 || part >= len(artifacts) {
		return "", fmt.Errorf("%s (%s) part %d: %w", ref, platform, part, domain.ErrRuntimeNotFound)
	}
	return s.Cache.Get(ctx, artifacts[part])
}
