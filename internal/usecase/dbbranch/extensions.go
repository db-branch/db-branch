package dbbranch

import (
	"context"
	"sort"

	"github.com/db-branch/db-branch/internal/domain"
)

func (s *Service) localSpecsForRuntime(ctx context.Context, ref domain.RuntimeRef) ([]localInstanceSpec, error) {
	bases, err := s.Store.ListBases(ctx)
	if err != nil {
		return nil, err
	}
	branches, err := s.Store.ListBranches(ctx)
	if err != nil {
		return nil, err
	}
	var out []localInstanceSpec
	for _, b := range bases {
		if b.Node != s.Node || b.Runtime != ref {
			continue
		}
		spec, err := s.spec(ctx, baseServerID(b.Name), s.baseDataset(b.Name), b.Runtime, b.Port)
		if err != nil {
			continue
		}
		out = append(out, localInstanceSpec{label: "base:" + b.Name.String(), server: spec})
	}
	for _, br := range branches {
		if br.Node != s.Node || br.Runtime != ref {
			continue
		}
		spec, err := s.spec(ctx, branchServerID(br.Name), s.branchDataset(br.Name), br.Runtime, br.Port)
		if err != nil {
			continue
		}
		out = append(out, localInstanceSpec{label: "branch:" + br.Name.String(), server: spec})
	}
	return out, nil
}

type localInstanceSpec struct {
	label  string
	server domain.Server
}

// ExtensionInUse reports whether any local base or branch using ref actively
// depends on ext (either via CREATE EXTENSION or shared_preload_libraries).
func (s *Service) ExtensionInUse(ctx context.Context, ref domain.RuntimeRef, ext domain.PGExtensionSpec) (bool, error) {
	srv, err := s.server(ref)
	if err != nil {
		return false, nil
	}
	inspector, ok := srv.(domain.ExtensionInspector)
	if !ok {
		return false, nil
	}
	specs, err := s.localSpecsForRuntime(ctx, ref)
	if err != nil {
		return false, err
	}
	targets := make(map[string]bool, len(ext.SQLNames)+len(ext.PreloadLibs))
	for _, n := range ext.SQLNames {
		targets[n] = true
	}
	for _, l := range ext.PreloadLibs {
		targets[l] = true
	}
	for _, item := range specs {
		used, err := inspector.InstanceExtensions(ctx, item.server)
		if err != nil {
			return false, err
		}
		for _, name := range used {
			if targets[name] {
				return true, nil
			}
		}
	}
	return false, nil
}

// RunningInstancesNeedingPreload returns sorted labels ("base:<name>" or
// "branch:<name>") of running local instances on ref whose active server
// configuration does not yet include all preloadLibs.
func (s *Service) RunningInstancesNeedingPreload(ctx context.Context, ref domain.RuntimeRef, preloadLibs []string) []string {
	if len(preloadLibs) == 0 {
		return nil
	}
	srv, err := s.server(ref)
	if err != nil {
		return nil
	}
	inspector, ok := srv.(domain.ExtensionInspector)
	if !ok {
		return nil
	}
	specs, err := s.localSpecsForRuntime(ctx, ref)
	if err != nil {
		return nil
	}
	var out []string
	for _, item := range specs {
		running, err := srv.Running(ctx, item.server)
		if err != nil || !running {
			continue
		}
		active := make(map[string]bool)
		for _, lib := range inspector.InstancePreloads(item.server) {
			active[lib] = true
		}
		missing := false
		for _, lib := range preloadLibs {
			if !active[lib] {
				missing = true
				break
			}
		}
		if missing {
			out = append(out, item.label)
		}
	}
	sort.Strings(out)
	return out
}
