package dbbranch

import (
	"context"

	"github.com/db-branch/db-branch/internal/domain"
)

// engineProps returns the ZFS properties the engine asks for that differ from
// DatasetProperties (which <pool>/db-branch sets and children inherit). It
// returns nil when the engine is not registered or needs no overrides.
func engineProps(rt domain.RuntimeRef) map[string]string {
	spec, ok := domain.DefaultRuntimes.Spec(rt.Engine)
	if !ok {
		return nil
	}
	var diff map[string]string
	for k, v := range spec.ZFSProps {
		if cur, set := DatasetProperties[k]; set && cur == v {
			continue
		}
		if diff == nil {
			diff = map[string]string{}
		}
		diff[k] = v
	}
	return diff
}

// cloneEngineProps returns the ZFS properties a clone made from originDS
// should carry. When Storage can read originDS's effective recordsize, the
// clone keeps that recordsize so clones of an existing 16K dataset stay 16K
// while clones of an 8K (or 128K) dataset keep 8K (or 128K).
func (s *Service) cloneEngineProps(ctx context.Context, rt domain.RuntimeRef, originDS string) (map[string]string, error) {
	props := engineProps(rt)
	if len(props) == 0 || originDS == "" {
		return props, nil
	}
	r, ok := s.Storage.(domain.DatasetPropertyReader)
	if !ok {
		return props, nil
	}
	if _, wants := props["recordsize"]; !wants {
		return props, nil
	}
	rec, err := r.DatasetProperty(ctx, originDS, "recordsize")
	if err != nil {
		return nil, err
	}
	if rec == "" {
		return props, nil
	}
	if cur, set := DatasetProperties["recordsize"]; set && cur == rec {
		delete(props, "recordsize")
	} else {
		props["recordsize"] = rec
	}
	return props, nil
}

// applyEngineProps sets the engine's own ZFS properties on a dataset made by
// cloning (a clone takes those of its new parent), matching originDS's
// recordsize when readable. Without Lineage (storage without ZFS properties to
// set) or without differences it does nothing.
func (s *Service) applyEngineProps(ctx context.Context, rt domain.RuntimeRef, originDS, dataset string) error {
	props, err := s.cloneEngineProps(ctx, rt, originDS)
	if err != nil {
		return err
	}
	if s.Lineage == nil || len(props) == 0 {
		return nil
	}
	return s.Lineage.SetProps(ctx, dataset, props)
}
