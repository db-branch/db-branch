package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"github.com/db-branch/db-branch/pkg/ext"
)

type availableExtensionsResponse struct {
	Items          []domain.AvailableExtension `json:"items"`
	NextCursor     *string                     `json:"next_cursor"`
	Warnings       []string                    `json:"warnings,omitempty"`
	UpstreamErrors []domain.UpstreamError      `json:"upstream_errors,omitempty"`
}

func (s *Server) extensionRuntime(w http.ResponseWriter, r *http.Request) (domain.RuntimeRef, RuntimesExtensions, bool) {
	ref, err := domain.ParseRuntimeRef(r.PathValue("engine") + "@" + r.PathValue("version"))
	if err != nil {
		fail(w, err)
		return domain.RuntimeRef{}, nil, false
	}
	re, ok := s.Runtimes.(RuntimesExtensions)
	if !ok {
		fail(w, fmt.Errorf("%w: runtime extensions are unavailable", domain.ErrFeatureNotSupported))
		return domain.RuntimeRef{}, nil, false
	}
	return ref, re, true
}

func (s *Server) availableExtensions(w http.ResponseWriter, r *http.Request) {
	node := r.URL.Query().Get("node")
	if node != "" && s.forward(w, r, node) {
		return
	}
	var platforms []string
	if s.Cluster != nil && node == "" {
		st, err := s.Cluster.Status(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		if st.Leader == "" {
			fail(w, domain.ErrNoLeader)
			return
		}
		if st.Leader != s.Node && s.forward(w, r, st.Leader) {
			return
		}
		platforms = clusterPlatforms(st)
	}
	ref, re, ok := s.extensionRuntime(w, r)
	if !ok {
		return
	}
	rep := re.AvailableExtensions(r.Context(), ref, platforms)
	if rep.Items == nil {
		rep.Items = []domain.AvailableExtension{}
	}
	writeJSON(w, http.StatusOK, availableExtensionsResponse{
		Items:          rep.Items,
		Warnings:       rep.Warnings,
		UpstreamErrors: rep.UpstreamErrors,
	})
}

func (s *Server) listExtensions(w http.ResponseWriter, r *http.Request) {
	if s.forward(w, r, r.URL.Query().Get("node")) {
		return
	}
	ref, re, ok := s.extensionRuntime(w, r)
	if !ok {
		return
	}
	exts, err := re.ListExtensions(r.Context(), ref)
	if err != nil {
		fail(w, err)
		return
	}
	if exts == nil {
		exts = []domain.InstalledExtension{}
	}
	writeJSON(w, http.StatusOK, items(exts))
}

func (s *Server) installExtension(w http.ResponseWriter, r *http.Request) {
	node := r.URL.Query().Get("node")
	if node != "" && s.forward(w, r, node) {
		return
	}
	var clusterStatus ClusterStatus
	clusterWide := s.Cluster != nil && node == ""
	if clusterWide {
		st, err := s.Cluster.Status(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		if st.Leader == "" {
			fail(w, domain.ErrNoLeader)
			return
		}
		if !requireClusterProtocolStatus(w, st, domain.ProtocolRuntimeExtensions, "runtime extensions") {
			return
		}
		if st.Leader != s.Node && s.forward(w, r, st.Leader) {
			return
		}
		clusterStatus = st
	}
	ref, re, ok := s.extensionRuntime(w, r)
	if !ok {
		return
	}
	var in struct {
		Extension string `json:"extension"`
	}
	if !decode(w, r, &in) {
		return
	}
	extName, err := domain.ValidateExtensionName(in.Extension)
	if err != nil {
		fail(w, err)
		return
	}
	if clusterWide {
		s.installExtensionEverywhere(w, r, ref, extName, clusterStatus, re)
		return
	}
	if s.Cluster == nil {
		if existing, lerr := re.ListExtensions(r.Context(), ref); lerr != nil {
			fail(w, lerr)
			return
		} else {
			for _, e := range existing {
				if e.Name == extName {
					fail(w, fmt.Errorf("%s on %s: %w", extName, ref, domain.ErrExtensionInstalled))
					return
				}
			}
		}
		if _, _, err := re.ResolveExtension(r.Context(), ref, extName, ""); err != nil {
			fail(w, err)
			return
		}
	}
	s.acceptedResult(w, r, "runtime.extension.install", operation.Target{Resource: "runtime_extension", Name: ref.String() + "/" + extName},
		func(ctx context.Context, report func(string)) (any, error) {
			report("downloading")
			inst, err := re.InstallExtension(ctx, ref, extName)
			if err != nil && errors.Is(err, domain.ErrExtensionInstalled) && s.Cluster != nil {
				return domain.RuntimeInstallResult{Runtime: ref, Extension: extName, Status: "already_installed"}, nil
			}
			if err == nil {
				s.runtimesChanged()
			}
			res := domain.NewRuntimeInstallResult(ref, s.Node, err)
			res.Extension = extName
			res.Preload = inst.PreloadLibs
			res.RestartRequired = inst.AffectedInstances
			return res, err
		})
}

func (s *Server) installExtensionEverywhere(w http.ResponseWriter, r *http.Request, ref domain.RuntimeRef, extName string, st ClusterStatus, re RuntimesExtensions) {
	extVersion, err := s.prepareExtensionClusterArtifacts(r.Context(), ref, extName, st, re)
	if err != nil {
		fail(w, err)
		return
	}
	peers := onlinePeers(st, s.Node)
	principal := principalOf(r)
	extPathBase := "/v1/runtimes/" + url.PathEscape(string(ref.Engine)) + "/" + url.PathEscape(ref.Version) + "/extensions"
	body, _ := json.Marshal(map[string]string{"extension": extName})

	s.acceptedResult(w, r, "runtime.extension.install", operation.Target{Resource: "runtime_extension", Name: ref.String() + "/" + extName},
		func(ctx context.Context, report func(string)) (any, error) {
			return s.execExtensionInstallEverywhere(ctx, ref, extName, extVersion, extPathBase, body, peers, principal, re, report)
		})
}

func (s *Server) prepareExtensionClusterArtifacts(ctx context.Context, ref domain.RuntimeRef, extName string, st ClusterStatus, re RuntimesExtensions) (string, error) {
	platforms := clusterPlatformsOrDefault(st)
	resolved := map[string][]domain.Artifact{}
	var extVersion string
	for _, p := range platforms {
		arts, ver, err := re.ResolveExtension(ctx, ref, extName, p)
		if err != nil {
			return "", err
		}
		if extVersion == "" && ver != "" {
			extVersion = ver
		}
		key := artifactPlatformKey(p, arts)
		if key != "" && len(arts) > 0 {
			resolved[key] = arts
		}
	}
	if ces, ok := s.Cluster.(ClusterExtensionStore); ok {
		for key, arts := range resolved {
			if err := ces.PutRuntimeExtensionArtifacts(ctx, ref, extName, key, arts); err != nil {
				_ = ces.DeleteRuntimeExtensionArtifacts(ctx, ref, extName)
				return "", err
			}
		}
	}
	return extVersion, nil
}

func (s *Server) execExtensionInstallEverywhere(ctx context.Context, ref domain.RuntimeRef, extName, extVersion, extPathBase string, body []byte, peers []string, principal ext.Principal, re RuntimesExtensions, report func(string)) (any, error) {
	report("downloading")
	localInst, localErr := re.InstallExtension(ctx, ref, extName)
	localInstalled := localErr == nil
	if errors.Is(localErr, domain.ErrExtensionInstalled) {
		localErr = nil
	}
	if localInstalled {
		s.runtimesChanged()
	}

	peerResults := runPeerInstalls(peers, func(name string) extPeerResult {
		installed, peerRes, failure := s.installPeerOp(ctx, principal, name, extPathBase+"?node="+url.QueryEscape(name), body)
		return extPeerResult{node: name, installed: installed, res: peerRes, failure: failure}
	})
	failures := collectNodeInstallFailures(ref, s.Node, localErr, peerResults)
	if len(failures) == 0 {
		return s.finishExtensionInstallEverywhere(ctx, ref, extName, extVersion, extPathBase, principal, re, localInst, localInstalled, peerResults)
	}
	s.rollbackExtensionInstall(ctx, ref, extName, extPathBase, principal, re, localInstalled, peerResults)
	res, err := combineInstallFailures(ref, failures, localErr)
	res.Extension = extName
	return res, err
}

func (s *Server) finishExtensionInstallEverywhere(ctx context.Context, ref domain.RuntimeRef, extName, extVersion, extPathBase string, principal ext.Principal, re RuntimesExtensions, localInst domain.InstalledExtension, localInstalled bool, peerResults []extPeerResult) (any, error) {
	spec, _ := domain.LookupPGExtension(extName)
	meta := domain.InstalledExtension{
		Name:        extName,
		Version:     firstNonEmpty(localInst.Version, extVersion),
		SQLNames:    append([]string(nil), spec.SQLNames...),
		PreloadLibs: append([]string(nil), spec.PreloadLibs...),
	}
	if ces, ok := s.Cluster.(ClusterExtensionStore); ok {
		if err := ces.AddRuntimeExtension(ctx, ref, meta); err != nil {
			s.rollbackExtensionInstall(ctx, ref, extName, extPathBase, principal, re, localInstalled, peerResults)
			res := domain.NewRuntimeInstallResult(ref, s.Node, err)
			res.Extension = extName
			return res, err
		}
	}
	preloads, restart := collectClusterRestartNotices(s.Node, localInst, peerResults)
	return domain.RuntimeInstallResult{
		Runtime:         ref,
		Extension:       extName,
		Status:          "installed",
		Preload:         preloads,
		RestartRequired: restart,
	}, nil
}

func (s *Server) rollbackExtensionInstall(ctx context.Context, ref domain.RuntimeRef, extName, extPathBase string, principal ext.Principal, re RuntimesExtensions, localInstalled bool, peerResults []extPeerResult) {
	if ces, ok := s.Cluster.(ClusterExtensionStore); ok {
		_ = ces.DeleteRuntimeExtensionArtifacts(ctx, ref, extName)
	}
	if localInstalled {
		_ = re.RemoveExtension(ctx, ref, extName)
		s.runtimesChanged()
	}
	for _, pr := range peerResults {
		if pr.installed {
			s.removePeerPath(ctx, principal, pr.node, extPathBase+"/"+url.PathEscape(extName)+"?node="+url.QueryEscape(pr.node))
		}
	}
}

type extPeerResult struct {
	node      string
	installed bool
	res       *domain.RuntimeInstallResult
	failure   *domain.NodeInstallFailure
}

func collectClusterRestartNotices(localNode string, localInst domain.InstalledExtension, peers []extPeerResult) (preloads, restart []string) {
	seenPreload := map[string]bool{}
	for _, p := range localInst.PreloadLibs {
		if !seenPreload[p] {
			seenPreload[p] = true
			preloads = append(preloads, p)
		}
	}
	for _, inst := range localInst.AffectedInstances {
		restart = append(restart, localNode+":"+inst)
	}
	for _, peer := range peers {
		if peer.res == nil {
			continue
		}
		for _, p := range peer.res.Preload {
			if !seenPreload[p] {
				seenPreload[p] = true
				preloads = append(preloads, p)
			}
		}
		for _, inst := range peer.res.RestartRequired {
			restart = append(restart, peer.node+":"+inst)
		}
	}
	return preloads, restart
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s *Server) removeExtension(w http.ResponseWriter, r *http.Request) {
	node := r.URL.Query().Get("node")
	if s.forward(w, r, node) {
		return
	}
	ref, re, ok := s.extensionRuntime(w, r)
	if !ok {
		return
	}
	extName, err := domain.ValidateExtensionName(r.PathValue("extension"))
	if err != nil {
		fail(w, err)
		return
	}
	if r.URL.Query().Get("check") == "1" {
		if uc, ok := re.(ExtensionUsageChecker); ok {
			used, err := uc.ExtensionInUse(r.Context(), ref, extName)
			if err != nil && !errors.Is(err, domain.ErrRuntimeNotInstalled) {
				fail(w, err)
				return
			}
			if used {
				fail(w, fmt.Errorf("%w: extension %s is in use", domain.ErrInUse, extName))
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.Cluster != nil && node == "" {
		s.removeExtensionEverywhere(w, r, ref, extName, re)
		return
	}
	if err := re.RemoveExtension(r.Context(), ref, extName); err != nil {
		fail(w, err)
		return
	}
	s.runtimesChanged()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) peerExtDelete(ctx context.Context, principal ext.Principal, node, extPath string, checkOnly bool) (bool, string) {
	target := extPath + "?node=" + url.QueryEscape(node)
	if checkOnly {
		target += "&check=1"
	}
	req, _ := http.NewRequestWithContext(withPrincipal(ctx, principal), http.MethodDelete, target, nil)
	rec, err := s.forwardTo(req, node)
	if err == nil && rec.status == http.StatusNotFound {
		return false, ""
	}
	if err == nil && rec.status >= 300 {
		err = errors.New(errorMessage(rec.body.Bytes()))
	}
	if err != nil {
		return false, node + ": " + err.Error()
	}
	return true, ""
}

func (s *Server) removeExtensionEverywhere(w http.ResponseWriter, r *http.Request, ref domain.RuntimeRef, extName string, re RuntimesExtensions) {
	st, err := s.Cluster.Status(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	if st.Leader == "" {
		fail(w, domain.ErrNoLeader)
		return
	}
	if !requireClusterProtocolStatus(w, st, domain.ProtocolRuntimeExtensions, "runtime extensions") {
		return
	}
	if st.Leader != s.Node && s.forward(w, r, st.Leader) {
		return
	}
	principal := principalOf(r)
	extPath := "/v1/runtimes/" + url.PathEscape(string(ref.Engine)) + "/" + url.PathEscape(ref.Version) + "/extensions/" + url.PathEscape(extName)

	// Preflight check across all nodes first so no node deletes files while another uses the extension.
	var problems []string
	for _, n := range st.Nodes {
		if n.Down {
			problems = append(problems, n.Name+": down")
			continue
		}
		if n.Name == s.Node {
			if uc, ok := re.(ExtensionUsageChecker); ok {
				used, uerr := uc.ExtensionInUse(r.Context(), ref, extName)
				if uerr != nil && !errors.Is(uerr, domain.ErrRuntimeNotInstalled) {
					problems = append(problems, n.Name+": "+uerr.Error())
				} else if used {
					problems = append(problems, n.Name+": extension in use")
				}
			}
			continue
		}
		if _, prob := s.peerExtDelete(r.Context(), principal, n.Name, extPath, true); prob != "" {
			problems = append(problems, prob)
		}
	}
	if len(problems) > 0 {
		fail(w, fmt.Errorf("%w: extension %s could not be removed everywhere (%s)", domain.ErrInUse, extName, strings.Join(problems, "; ")))
		return
	}

	// Remove on nodes first; commit RemoveRuntimeExtension only once all nodes succeeded so
	// runtimeLoop heals any partial deletion automatically if a node fails mid-way.
	deletedAny := false
	for _, n := range st.Nodes {
		if n.Down {
			continue
		}
		if n.Name == s.Node {
			err := re.RemoveExtension(r.Context(), ref, extName)
			if err == nil {
				deletedAny = true
				s.runtimesChanged()
			} else if !errors.Is(err, domain.ErrRuntimeNotInstalled) && !errors.Is(err, domain.ErrExtensionNotInstalled) {
				problems = append(problems, n.Name+": "+err.Error())
			}
			continue
		}
		deleted, prob := s.peerExtDelete(r.Context(), principal, n.Name, extPath, false)
		if prob != "" {
			problems = append(problems, prob)
		} else if deleted {
			deletedAny = true
		}
	}
	if len(problems) > 0 {
		fail(w, fmt.Errorf("extension %s was not removed everywhere (%s)", extName, strings.Join(problems, "; ")))
		return
	}
	if !deletedAny {
		fail(w, fmt.Errorf("%s on %s: %w", extName, ref, domain.ErrExtensionNotInstalled))
		return
	}
	if ces, ok := s.Cluster.(ClusterExtensionStore); ok {
		if err := ces.RemoveRuntimeExtension(r.Context(), ref, extName); err != nil {
			fail(w, err)
			return
		}
		_ = ces.DeleteRuntimeExtensionArtifacts(r.Context(), ref, extName)
	}
	w.WriteHeader(http.StatusNoContent)
}
