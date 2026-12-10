package dbbranch

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/db-branch/db-branch/internal/domain"
)

// ConfigView describes the current overrides and layered effective settings for
// a base or branch.
type ConfigView struct {
	Engine         domain.Engine        `json:"engine"`
	Runtime        string               `json:"runtime"`
	EngineOverride string               `json:"engine_override"`
	BaseOverride   string               `json:"base_override"`
	Effective      []domain.ConfigEntry `json:"effective"`
	Warnings       []string             `json:"warnings,omitempty"`
}

// BaseConfigResult is returned by SetBaseConfig with the updated base and any warnings.
type BaseConfigResult struct {
	Base     domain.Base
	Warnings []string
}

// SetEngineConfigs updates the cluster-wide default config override fragments per engine.
func (s *Service) SetEngineConfigs(cfgs map[domain.Engine]string) {
	cp := make(map[domain.Engine]string, len(cfgs))
	for k, v := range cfgs {
		cp[k] = v
	}
	s.limits.Lock()
	defer s.limits.Unlock()
	s.engineConfigs = cp
}

// EngineConfig returns the current cluster-wide default config override for engine.
func (s *Service) EngineConfig(engine domain.Engine) string {
	s.limits.RLock()
	defer s.limits.RUnlock()
	return s.engineConfigs[engine]
}

func (s *Service) warnConfig(id string) func([]string) {
	if s.Logf == nil {
		return nil
	}
	return func(warnings []string) {
		for _, w := range warnings {
			s.Logf("%s: %s", id, w)
		}
	}
}

// ValidateEngineConfig checks syntax, forbidden keys, duplicates, and (when runtimes
// are installed) runtime binary acceptance for an engine-wide default config override.
func (s *Service) ValidateEngineConfig(ctx context.Context, engine domain.Engine, raw string) ([]string, error) {
	if _, err := domain.ParseAndValidateConfigOverride(engine, raw); err != nil {
		return nil, err
	}
	norm, err := domain.NormalizeConfigOverrideText(raw)
	if err != nil {
		return nil, err
	}
	if norm == "" {
		return nil, nil
	}
	var warnings []string
	installed := s.installedEngineRuntimes(ctx, engine)
	if len(installed) > 0 {
		w, err := s.validateAcrossRuntimes(ctx, installed, norm)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, w...)
	}
	var rt domain.RuntimeRef
	if len(installed) > 0 {
		rt = installed[0]
	} else {
		rt = domain.RuntimeRef{Engine: engine}
	}
	warnings = append(warnings, s.probeConfigWarnings(ctx, rt, norm, "")...)
	return warnings, nil
}

func (s *Service) installedEngineRuntimes(ctx context.Context, engine domain.Engine) []domain.RuntimeRef {
	if s.Runtimes == nil {
		return nil
	}
	all, err := s.Runtimes.List(ctx)
	if err != nil {
		return nil
	}
	var out []domain.RuntimeRef
	for _, r := range all {
		if r.Engine == engine {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version > out[j].Version })
	return out
}

func (s *Service) validateAcrossRuntimes(ctx context.Context, runtimes []domain.RuntimeRef, engineCfg string) ([]string, error) {
	srv, err := s.server(runtimes[0])
	if err != nil {
		return nil, nil
	}
	cv, ok := srv.(domain.ConfigValidator)
	if !ok {
		return nil, nil
	}
	var errs []error
	var passed int
	var warnings []string
	for _, rt := range runtimes {
		spec := domain.Server{
			ID:                "validate-" + string(rt.Engine),
			Runtime:           rt,
			Port:              3306,
			MemoryMB:          s.memory(),
			MySQLProfile:      s.mysqlProfile(),
			PerformanceSchema: s.mysqlPerfSchema(),
			EngineConfig:      engineCfg,
		}
		if err := cv.ValidateConfig(ctx, spec); err != nil {
			if !errors.Is(err, domain.ErrInvalidConfigOverride) {
				err = fmt.Errorf("%w: %v", domain.ErrInvalidConfigOverride, err)
			}
			errs = append(errs, fmt.Errorf("%s: %w", rt, err))
			warnings = append(warnings, fmt.Sprintf("runtime %s did not accept this override: %v", rt, err))
		} else {
			passed++
		}
	}
	if passed == 0 && len(errs) > 0 {
		return nil, errs[0]
	}
	return warnings, nil
}

// SetBaseConfig validates and persists a per-base config override fragment.
func (s *Service) SetBaseConfig(ctx context.Context, name domain.Name, raw string) (BaseConfigResult, error) {
	base, err := s.Store.GetBase(ctx, name)
	if err != nil {
		return BaseConfigResult{}, err
	}
	if err := domain.MustSupportConfigOverride(base.Runtime.Engine); err != nil {
		return BaseConfigResult{}, err
	}
	if _, err := domain.ParseAndValidateConfigOverride(base.Runtime.Engine, raw); err != nil {
		return BaseConfigResult{}, err
	}
	norm, err := domain.NormalizeConfigOverrideText(raw)
	if err != nil {
		return BaseConfigResult{}, err
	}
	engineCfg := s.EngineConfig(base.Runtime.Engine)
	if norm != "" {
		if err := s.validateBaseWithRuntime(ctx, base, engineCfg, norm); err != nil {
			return BaseConfigResult{}, err
		}
	}
	warnings := s.probeConfigWarnings(ctx, base.Runtime, engineCfg, norm)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.Store.GetBase(ctx, name); err != nil {
		return BaseConfigResult{}, err
	}
	if err := s.Store.SetBaseConfig(ctx, name, norm); err != nil {
		return BaseConfigResult{}, err
	}
	updated, err := s.Store.GetBase(ctx, name)
	return BaseConfigResult{Base: updated, Warnings: warnings}, err
}

func (s *Service) validateBaseWithRuntime(ctx context.Context, base domain.Base, engineCfg, baseCfg string) error {
	srv, err := s.server(base.Runtime)
	if err != nil {
		return nil
	}
	cv, ok := srv.(domain.ConfigValidator)
	if !ok || s.Runtimes == nil {
		return nil
	}
	has, err := s.Runtimes.Has(ctx, base.Runtime)
	if err != nil || !has {
		return nil
	}
	spec := s.validationSpec(ctx, baseServerID(base.Name), s.baseDataset(base.Name), base.Runtime, base.Port, engineCfg, baseCfg)
	if err := cv.ValidateConfig(ctx, spec); err != nil {
		if !errors.Is(err, domain.ErrInvalidConfigOverride) {
			return fmt.Errorf("%w: %v", domain.ErrInvalidConfigOverride, err)
		}
		return err
	}
	return nil
}

func (s *Service) validationSpec(ctx context.Context, id, dataset string, rt domain.RuntimeRef, port int, engineCfg, baseCfg string) domain.Server {
	spec, err := s.spec(ctx, id, dataset, rt, port)
	if err != nil {
		spec = domain.Server{
			ID:                id,
			Runtime:           rt,
			Port:              port,
			MemoryMB:          s.memory(),
			MySQLProfile:      s.mysqlProfile(),
			PerformanceSchema: s.mysqlPerfSchema(),
			EngineConfig:      engineCfg,
		}
	}
	spec.BaseConfig = baseCfg
	spec.OnConfigWarnings = nil
	return spec
}

func (s *Service) probeConfigWarnings(ctx context.Context, rt domain.RuntimeRef, engineCfg, baseCfg string) []string {
	var extra []string
	if s.ServerOptions != nil {
		if lines, err := s.ServerOptions(ctx, domain.Branch{Runtime: rt, Record: true}, false); err == nil {
			extra = lines
		}
	}
	if srv, err := s.server(rt); err == nil {
		if ci, ok := srv.(domain.ConfigInspector); ok {
			spec := domain.Server{
				ID:                "probe",
				Runtime:           rt,
				MemoryMB:          s.memory(),
				MySQLProfile:      s.mysqlProfile(),
				PerformanceSchema: s.mysqlPerfSchema(),
				EngineConfig:      engineCfg,
				BaseConfig:        baseCfg,
				Extra:             extra,
			}
			return ci.InspectConfig(ctx, spec).Warnings
		}
	}
	return domain.LayerConfigOverrides(rt.Engine, engineCfg, baseCfg, extra).Warnings
}

// InspectBaseConfig returns the layered effective configuration and source layers for base.
func (s *Service) InspectBaseConfig(ctx context.Context, name domain.Name) (ConfigView, error) {
	base, err := s.Store.GetBase(ctx, name)
	if err != nil {
		return ConfigView{}, err
	}
	if err := domain.MustSupportConfigOverride(base.Runtime.Engine); err != nil {
		return ConfigView{}, err
	}
	engineCfg := s.EngineConfig(base.Runtime.Engine)
	spec := s.validationSpec(ctx, baseServerID(base.Name), s.baseDataset(base.Name), base.Runtime, base.Port, engineCfg, base.ConfigOverride)
	eff := s.inspectSpec(ctx, spec)
	return ConfigView{
		Engine:         base.Runtime.Engine,
		Runtime:        base.Runtime.String(),
		EngineOverride: engineCfg,
		BaseOverride:   base.ConfigOverride,
		Effective:      eff.Entries,
		Warnings:       eff.Warnings,
	}, nil
}

// InspectBranchConfig returns the layered effective configuration and source layers for branch.
func (s *Service) InspectBranchConfig(ctx context.Context, name domain.Name) (ConfigView, error) {
	br, err := s.Store.GetBranch(ctx, name)
	if err != nil {
		return ConfigView{}, err
	}
	if err := domain.MustSupportConfigOverride(br.Runtime.Engine); err != nil {
		return ConfigView{}, err
	}
	engineCfg := s.EngineConfig(br.Runtime.Engine)
	var baseCfg string
	if base, berr := s.Store.GetBase(ctx, br.Base); berr == nil {
		baseCfg = base.ConfigOverride
	}
	spec, err := s.branchSpec(ctx, br, s.branchDataset(br.Name), false, false)
	if err != nil {
		spec = s.validationSpec(ctx, branchServerID(br.Name), s.branchDataset(br.Name), br.Runtime, br.Port, engineCfg, baseCfg)
		if s.ServerOptions != nil {
			if extra, oerr := s.ServerOptions(ctx, br, false); oerr == nil {
				spec.Extra = extra
			}
		}
	}
	spec.OnConfigWarnings = nil
	eff := s.inspectSpec(ctx, spec)
	return ConfigView{
		Engine:         br.Runtime.Engine,
		Runtime:        br.Runtime.String(),
		EngineOverride: engineCfg,
		BaseOverride:   baseCfg,
		Effective:      eff.Entries,
		Warnings:       eff.Warnings,
	}, nil
}

func (s *Service) inspectSpec(ctx context.Context, spec domain.Server) domain.EffectiveConfig {
	if srv, err := s.server(spec.Runtime); err == nil {
		if ci, ok := srv.(domain.ConfigInspector); ok {
			return ci.InspectConfig(ctx, spec)
		}
	}
	layered := domain.LayerConfigOverrides(spec.Runtime.Engine, spec.EngineConfig, spec.BaseConfig, spec.Extra)
	return domain.EffectiveConfig{
		Entries:  domain.MergeEffectiveEntries(spec.Runtime.Engine, layered.Entries),
		Warnings: layered.Warnings,
	}
}
