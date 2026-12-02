package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/db-branch/db-branch/internal/domain"
)

func validatePGExtensionTarget(ref domain.RuntimeRef, extName string) (domain.PGExtensionSpec, error) {
	if ref.Engine != domain.Postgres {
		return domain.PGExtensionSpec{}, fmt.Errorf("%w: extensions are only supported on postgres", domain.ErrExtensionNotFound)
	}
	canon, err := domain.ValidateExtensionName(extName)
	if err != nil {
		return domain.PGExtensionSpec{}, err
	}
	spec, _ := domain.LookupPGExtension(canon)
	return spec, nil
}

func (s Service) requireExtensionStore(ctx context.Context, ref domain.RuntimeRef) (domain.ExtensionStore, error) {
	has, err := s.Store.Has(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, domain.ErrRuntimeNotInstalled
	}
	es, ok := s.Store.(domain.ExtensionStore)
	if !ok {
		return nil, errors.New("runtime store does not support extensions")
	}
	return es, nil
}

// ResolveExtension returns the upstream package artifacts and extension version
// for installing extName onto ref on platform (defaulting to the local node).
func (s Service) ResolveExtension(ctx context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error) {
	spec, err := validatePGExtensionTarget(ref, extName)
	if err != nil {
		return nil, "", err
	}
	if s.Catalog == nil {
		return nil, "", domain.ErrExtensionNotFound
	}
	resolver, ok := s.Catalog.(domain.ExtensionResolver)
	if !ok {
		return nil, "", domain.ErrExtensionNotFound
	}
	if platform == "" {
		platform = s.platform()
	}
	return resolver.ResolveExtension(ctx, ref, spec.Name, platform)
}

// AvailableExtensions lists catalog-available PostgreSQL extensions for ref,
// annotated with whether each extension is already installed locally.
func (s Service) AvailableExtensions(ctx context.Context, ref domain.RuntimeRef, platforms []string) domain.AvailableExtensionReport {
	if ref.Engine != domain.Postgres || s.Catalog == nil {
		return domain.AvailableExtensionReport{}
	}
	resolver, ok := s.Catalog.(domain.ExtensionResolver)
	if !ok {
		return domain.AvailableExtensionReport{}
	}
	if len(platforms) == 0 {
		platforms = []string{s.platform()}
	}
	rep := resolver.AvailableExtensions(ctx, ref, platforms)
	if es, ok := s.Store.(domain.ExtensionStore); ok {
		if installed, err := es.ListExtensions(ctx, ref); err == nil {
			byName := make(map[string]bool, len(installed))
			for _, e := range installed {
				byName[e.Name] = true
			}
			for i := range rep.Items {
				if byName[rep.Items[i].Name] {
					rep.Items[i].Installed = true
				}
			}
		}
	}
	return rep
}

// ListExtensions returns all add-on extensions installed into ref.
func (s Service) ListExtensions(ctx context.Context, ref domain.RuntimeRef) ([]domain.InstalledExtension, error) {
	has, err := s.Store.Has(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, domain.ErrRuntimeNotInstalled
	}
	es, ok := s.Store.(domain.ExtensionStore)
	if !ok {
		return nil, nil
	}
	return es.ListExtensions(ctx, ref)
}

func (s Service) prepareExtInstall(ctx context.Context, ref domain.RuntimeRef, extName string) (domain.PGExtensionSpec, domain.ExtensionStore, error) {
	spec, err := validatePGExtensionTarget(ref, extName)
	if err != nil {
		return domain.PGExtensionSpec{}, nil, err
	}
	es, err := s.requireExtensionStore(ctx, ref)
	if err != nil {
		return domain.PGExtensionSpec{}, nil, err
	}
	already, err := es.HasExtension(ctx, ref, spec.Name)
	if err != nil {
		return domain.PGExtensionSpec{}, nil, err
	}
	if already {
		return domain.PGExtensionSpec{}, nil, domain.ErrExtensionInstalled
	}
	return spec, es, nil
}

// InstallExtension resolves extName from the catalog and installs it into ref.
func (s Service) InstallExtension(ctx context.Context, ref domain.RuntimeRef, extName string) (domain.InstalledExtension, error) {
	spec, es, err := s.prepareExtInstall(ctx, ref, extName)
	if err != nil {
		return domain.InstalledExtension{}, err
	}
	arts, extVer, err := s.ResolveExtension(ctx, ref, spec.Name, "")
	if err != nil {
		return domain.InstalledExtension{}, err
	}
	return s.installExtensionArtifacts(ctx, ref, es, spec, extVer, arts)
}

// InstallExtensionFromArtifacts downloads arts and installs extName into ref
// without re-querying the upstream catalog (used by cluster peers).
func (s Service) InstallExtensionFromArtifacts(ctx context.Context, ref domain.RuntimeRef, extName, extVer string, arts []domain.Artifact) (domain.InstalledExtension, error) {
	spec, es, err := s.prepareExtInstall(ctx, ref, extName)
	if err != nil {
		return domain.InstalledExtension{}, err
	}
	return s.installExtensionArtifacts(ctx, ref, es, spec, extVer, arts)
}

func (s Service) installExtensionArtifacts(ctx context.Context, ref domain.RuntimeRef, es domain.ExtensionStore, spec domain.PGExtensionSpec, extVer string, arts []domain.Artifact) (domain.InstalledExtension, error) {
	paths, err := s.downloadArtifacts(ctx, arts)
	if err != nil {
		return domain.InstalledExtension{}, err
	}
	inst := domain.InstalledExtension{
		Name:        spec.Name,
		Version:     extVer,
		SQLNames:    append([]string(nil), spec.SQLNames...),
		PreloadLibs: append([]string(nil), spec.PreloadLibs...),
	}
	if err := es.InstallExtension(ctx, ref, inst, paths); err != nil {
		return domain.InstalledExtension{}, err
	}
	if len(spec.PreloadLibs) > 0 && s.RunningInstances != nil {
		if affected := s.RunningInstances(ctx, ref, spec.PreloadLibs); len(affected) > 0 {
			inst.RestartRequired = true
			inst.AffectedInstances = affected
		}
	}
	return inst, nil
}

func (s Service) downloadArtifacts(ctx context.Context, arts []domain.Artifact) ([]string, error) {
	paths := make([]string, len(arts))
	for i, a := range arts {
		p, err := s.Cache.Get(ctx, a)
		if err != nil {
			return nil, err
		}
		paths[i] = p
	}
	return paths, nil
}

// ExtensionArtifactPath ensures the extension's part-th archive for platform is
// cached locally and returns its file path for serving to cluster peers.
func (s Service) ExtensionArtifactPath(ctx context.Context, ref domain.RuntimeRef, extName, platform string, part int) (string, error) {
	arts, _, err := s.ResolveExtension(ctx, ref, extName, platform)
	if err != nil {
		return "", err
	}
	if part < 0 || part >= len(arts) {
		return "", fmt.Errorf("artifact part %d out of range [0, %d)", part, len(arts))
	}
	return s.Cache.Get(ctx, arts[part])
}

// ExtensionInUse reports whether extName is installed on ref and actively used by
// a local base or branch.
func (s Service) ExtensionInUse(ctx context.Context, ref domain.RuntimeRef, extName string) (bool, error) {
	spec, err := validatePGExtensionTarget(ref, extName)
	if err != nil {
		return false, err
	}
	es, err := s.requireExtensionStore(ctx, ref)
	if err != nil {
		return false, err
	}
	has, err := es.HasExtension(ctx, ref, spec.Name)
	if err != nil || !has {
		return false, err
	}
	if s.ExtInUse == nil {
		return false, nil
	}
	return s.ExtInUse(ctx, ref, spec)
}

// RemoveExtension removes extName from ref after verifying no local base or
// branch uses it.
func (s Service) RemoveExtension(ctx context.Context, ref domain.RuntimeRef, extName string) error {
	spec, err := validatePGExtensionTarget(ref, extName)
	if err != nil {
		return err
	}
	es, err := s.requireExtensionStore(ctx, ref)
	if err != nil {
		return err
	}
	has, err := es.HasExtension(ctx, ref, spec.Name)
	if err != nil {
		return err
	}
	if !has {
		return domain.ErrExtensionNotInstalled
	}
	if s.ExtInUse != nil {
		used, err := s.ExtInUse(ctx, ref, spec)
		if err != nil {
			return err
		}
		if used {
			return fmt.Errorf("%w: extension %s is in use by a base or branch", domain.ErrInUse, spec.Name)
		}
	}
	return es.RemoveExtension(ctx, ref, spec.Name)
}
