package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"github.com/db-branch/db-branch/pkg/ext"
)

type runtimeJSON struct {
	Runtime string `json:"runtime"`
	Engine  string `json:"engine"`
	Version string `json:"version"`
}

func runtimeViews(refs []domain.RuntimeRef) []runtimeJSON {
	out := make([]runtimeJSON, 0, len(refs))
	for _, r := range refs {
		out = append(out, runtimeJSON{Runtime: r.String(), Engine: string(r.Engine), Version: r.Version})
	}
	return out
}

func (s *Server) listRuntimes(w http.ResponseWriter, r *http.Request) {
	if s.forward(w, r, r.URL.Query().Get("node")) {
		return
	}
	refs, err := s.Runtimes.List(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, items(runtimeViews(refs)))
}

type availableRuntimesResponse struct {
	Items          []domain.AvailableRuntime `json:"items"`
	NextCursor     *string                   `json:"next_cursor"`
	Warnings       []string                  `json:"warnings,omitempty"`
	UpstreamErrors []domain.UpstreamError    `json:"upstream_errors,omitempty"`
}

func clusterPlatforms(st ClusterStatus) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range st.Nodes {
		if n.Down || n.System.Arch == "" {
			continue
		}
		p := domain.Platform(n.System.Arch, n.System.Distro)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func artifactPlatformKey(reqPlatform string, arts []domain.Artifact) string {
	if len(arts) > 0 && arts[0].Arch != "" {
		return arts[0].Arch
	}
	return reqPlatform
}

func matchSeriesFilter(version, series string) bool {
	if series == "" || version == series {
		return true
	}
	return strings.HasPrefix(version, series+".")
}

func (s *Server) availableRuntimes(w http.ResponseWriter, r *http.Request) {
	node := r.URL.Query().Get("node")
	if node != "" && s.forward(w, r, node) {
		return
	}
	var platforms []string
	if s.Cluster != nil && node == "" {
		if st, err := s.Cluster.Status(r.Context()); err == nil {
			if st.Leader != "" && st.Leader != s.Node && s.forward(w, r, st.Leader) {
				return
			}
			platforms = clusterPlatforms(st)
		}
	}
	engine := domain.Engine(r.URL.Query().Get("engine"))
	series := r.URL.Query().Get("series")
	if rr, ok := s.Runtimes.(RuntimeResolver); ok {
		rep := rr.AvailableReport(r.Context(), engine, series, platforms)
		if rep.Items == nil {
			rep.Items = []domain.AvailableRuntime{}
		}
		writeJSON(w, http.StatusOK, availableRuntimesResponse{
			Items:          rep.Items,
			Warnings:       rep.Warnings,
			UpstreamErrors: rep.UpstreamErrors,
		})
		return
	}
	engines := domain.DefaultRuntimes.Engines()
	if engine != "" {
		engines = []domain.Engine{engine}
	}
	var refs []domain.RuntimeRef
	for _, e := range engines {
		for _, ref := range s.Runtimes.Available(e) {
			if matchSeriesFilter(ref.Version, series) {
				refs = append(refs, ref)
			}
		}
	}
	itemsList := make([]domain.AvailableRuntime, 0, len(refs))
	for _, ref := range refs {
		itemsList = append(itemsList, domain.AvailableRuntime{
			Runtime:    ref.String(),
			Engine:     string(ref.Engine),
			Version:    ref.Version,
			Compatible: true,
		})
	}
	writeJSON(w, http.StatusOK, availableRuntimesResponse{Items: itemsList})
}

func (s *Server) installRuntime(w http.ResponseWriter, r *http.Request) {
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
		clusterStatus = st
		rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(rawBody))
		var probe runtimeJSON
		if err := json.Unmarshal(rawBody, &probe); err == nil {
			if ref, err := domain.ParseRuntimeRef(probe.Runtime); err == nil && ref.Engine == domain.MariaDB {
				if !requireClusterProtocolStatus(w, clusterStatus, domain.ProtocolMariaDB, "MariaDB runtimes") {
					return
				}
			}
		}
		if clusterStatus.Leader != "" && clusterStatus.Leader != s.Node && s.forward(w, r, clusterStatus.Leader) {
			return
		}
	}
	var in runtimeJSON
	if !decode(w, r, &in) {
		return
	}
	ref, err := domain.ParseRuntimeRef(in.Runtime)
	if err != nil {
		fail(w, err)
		return
	}
	// In a cluster an engine is always installed everywhere unless a specific
	// node target is requested (e.g. forwarded by installEverywhere).
	if clusterWide {
		s.installEverywhere(w, r, ref, clusterStatus)
		return
	}
	if rr, ok := s.Runtimes.(RuntimeResolver); ok {
		if _, err := rr.Resolve(r.Context(), ref, ""); err != nil {
			fail(w, err)
			return
		}
	}
	s.acceptedResult(w, r, "runtime.install", operation.Target{Resource: "runtime", Name: ref.String()},
		func(ctx context.Context, report func(string)) (any, error) {
			report("downloading")
			err := s.Runtimes.Install(ctx, ref)
			if err != nil && errors.Is(err, domain.ErrRuntimeInstalled) && s.Cluster != nil {
				return domain.RuntimeInstallResult{Runtime: ref, Status: "already_installed"}, nil
			}
			if err == nil {
				s.Bus.PublishTo(operation.Audience{Action: "runtime.read"}, "runtime.updated", runtimeViews([]domain.RuntimeRef{ref})[0])
			}
			s.runtimesChanged()
			return domain.NewRuntimeInstallResult(ref, s.Node, err), err
		})
}

// runtimesChanged lets the cluster announce this node's engines at once.
func (s *Server) runtimesChanged() {
	if s.OnRuntimesChanged != nil {
		s.OnRuntimesChanged()
	}
}

// requireClusterProtocolStatus refuses operations that depend on a newer Raft
// protocol while any cluster member speaks an older one. Real clusters always
// report Protocol >= 1; Protocol == 0 only appears in unit-test stubs that omit it.
func requireClusterProtocolStatus(w http.ResponseWriter, st ClusterStatus, need int, what string) bool {
	if st.Protocol > 0 && st.Protocol < need {
		fail(w, fmt.Errorf("%w: %s require every cluster node to support protocol %d (cluster is at %d)", domain.ErrClusterUpgrading, what, need, st.Protocol))
		return false
	}
	return true
}

func (s *Server) requireClusterProtocol(w http.ResponseWriter, r *http.Request, need int, what string) bool {
	if s.Cluster == nil {
		return true
	}
	st, err := s.Cluster.Status(r.Context())
	if err != nil {
		fail(w, err)
		return false
	}
	return requireClusterProtocolStatus(w, st, need, what)
}

// PeerInstallPoll controls how often installEverywhere polls a peer node's operation.
var PeerInstallPoll = 100 * time.Millisecond

// installEverywhere checks compatibility and installs ref on every reachable node
// before recording ref in the cluster store (so runtimeLoop never races with
// pre-install checks and down/joining nodes get it once verified). If any node
// is incompatible or fails, newly installed copies are rolled back.
func (s *Server) installEverywhere(w http.ResponseWriter, r *http.Request, ref domain.RuntimeRef, st ClusterStatus) {
	if err := s.prepareRuntimeClusterArtifacts(r.Context(), ref, st); err != nil {
		fail(w, err)
		return
	}
	peers := onlinePeers(st, s.Node)
	principal := principalOf(r)
	s.acceptedResult(w, r, "runtime.install", operation.Target{Resource: "runtime", Name: ref.String()},
		func(ctx context.Context, report func(string)) (any, error) {
			return s.execRuntimeInstallEverywhere(ctx, ref, peers, principal, report)
		})
}

func (s *Server) prepareRuntimeClusterArtifacts(ctx context.Context, ref domain.RuntimeRef, st ClusterStatus) error {
	rr, ok := s.Runtimes.(RuntimeResolver)
	if !ok {
		for _, a := range s.Runtimes.Available(ref.Engine) {
			if a == ref {
				return nil
			}
		}
		return fmt.Errorf("%s: %w", ref, domain.ErrRuntimeNotFound)
	}
	platforms := clusterPlatformsOrDefault(st)
	resolved := make(map[string][]domain.Artifact, len(platforms))
	for _, p := range platforms {
		arts, err := rr.Resolve(ctx, ref, p)
		if err != nil {
			return err
		}
		key := artifactPlatformKey(p, arts)
		if key != "" && len(arts) > 0 {
			resolved[key] = arts
		}
	}
	cas, ok := s.Cluster.(ClusterArtifactStore)
	if !ok {
		return nil
	}
	for key, arts := range resolved {
		if err := cas.PutRuntimeArtifacts(ctx, ref, key, arts); err != nil && !errors.Is(err, domain.ErrClusterUpgrading) {
			_ = cas.DeleteRuntimeArtifacts(ctx, ref)
			return err
		}
	}
	return nil
}

func (s *Server) execRuntimeInstallEverywhere(ctx context.Context, ref domain.RuntimeRef, peers []string, principal ext.Principal, report func(string)) (any, error) {
	report("downloading")
	localErr := s.Runtimes.Install(ctx, ref)
	localInstalled := localErr == nil
	if errors.Is(localErr, domain.ErrRuntimeInstalled) {
		localErr = nil
	}
	s.runtimesChanged()

	peerResults := runPeerInstalls(peers, func(name string) extPeerResult {
		installed, failure := s.installOnPeer(ctx, principal, name, ref)
		return extPeerResult{node: name, installed: installed, failure: failure}
	})
	failures := collectNodeInstallFailures(ref, s.Node, localErr, peerResults)
	if len(failures) == 0 {
		if err := s.Cluster.AddRuntime(ctx, ref); err != nil {
			s.rollbackRuntimeInstall(ctx, ref, principal, localInstalled, peerResults)
			return domain.NewRuntimeInstallResult(ref, s.Node, err), err
		}
		s.Bus.PublishTo(operation.Audience{Action: "runtime.read"}, "runtime.updated", runtimeViews([]domain.RuntimeRef{ref})[0])
		return domain.NewRuntimeInstallResult(ref, "", nil), nil
	}
	s.rollbackRuntimeInstall(ctx, ref, principal, localInstalled, peerResults)
	return combineInstallFailures(ref, failures, localErr)
}

func (s *Server) rollbackRuntimeInstall(ctx context.Context, ref domain.RuntimeRef, principal ext.Principal, localInstalled bool, peerResults []extPeerResult) {
	if cas, ok := s.Cluster.(ClusterArtifactStore); ok {
		_ = cas.DeleteRuntimeArtifacts(ctx, ref)
	}
	if localInstalled {
		_ = s.Runtimes.Remove(ctx, ref)
		s.runtimesChanged()
	}
	for _, pr := range peerResults {
		if pr.installed {
			s.removeOnPeer(ctx, principal, pr.node, ref)
		}
	}
}

func clusterPlatformsOrDefault(st ClusterStatus) []string {
	platforms := clusterPlatforms(st)
	if len(platforms) == 0 {
		return []string{""}
	}
	return platforms
}

func onlinePeers(st ClusterStatus, self string) []string {
	var peers []string
	for _, n := range st.Nodes {
		if n.Name != self && !n.Down {
			peers = append(peers, n.Name)
		}
	}
	return peers
}

func runPeerInstalls(peers []string, fn func(peer string) extPeerResult) []extPeerResult {
	results := make([]extPeerResult, len(peers))
	if len(peers) == 0 {
		return results
	}
	var wg sync.WaitGroup
	for i, peer := range peers {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			results[idx] = fn(name)
		}(i, peer)
	}
	wg.Wait()
	return results
}

func collectNodeInstallFailures(ref domain.RuntimeRef, selfNode string, localErr error, peerResults []extPeerResult) []domain.NodeInstallFailure {
	var failures []domain.NodeInstallFailure
	if localErr != nil {
		localRes := domain.NewRuntimeInstallResult(ref, selfNode, localErr)
		if len(localRes.Nodes) > 0 {
			failures = append(failures, localRes.Nodes...)
		} else {
			failures = append(failures, domain.NodeInstallFailure{
				Node:       selfNode,
				Code:       localRes.Code,
				Error:      localErr.Error(),
				Issues:     localRes.Issues,
				Suggestion: localRes.Suggestion,
			})
		}
	}
	for _, pr := range peerResults {
		if pr.failure != nil {
			failures = append(failures, *pr.failure)
		}
	}
	return failures
}

func (s *Server) installOnPeer(ctx context.Context, p ext.Principal, node string, ref domain.RuntimeRef) (newlyInstalled bool, failure *domain.NodeInstallFailure) {
	body, _ := json.Marshal(map[string]string{"runtime": ref.String()})
	installed, _, failure := s.installPeerOp(ctx, p, node, "/v1/runtimes?node="+url.QueryEscape(node), body)
	return installed, failure
}

func (s *Server) installPeerOp(ctx context.Context, p ext.Principal, node, path string, body []byte) (newlyInstalled bool, result *domain.RuntimeInstallResult, failure *domain.NodeInstallFailure) {
	req, err := http.NewRequestWithContext(withPrincipal(ctx, p), http.MethodPost, path, bytes.NewReader(body))
	if err != nil {
		return false, nil, &domain.NodeInstallFailure{Node: node, Code: "install_failed", Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	rec, err := s.forwardTo(req, node)
	if err != nil {
		return false, nil, &domain.NodeInstallFailure{Node: node, Code: "install_failed", Error: err.Error()}
	}
	if rec.status >= 300 {
		code, msg := errorCodeAndMessage(rec.body.Bytes())
		if code == "" {
			code = "install_failed"
		}
		return false, nil, &domain.NodeInstallFailure{Node: node, Code: code, Error: msg}
	}
	var op struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.body.Bytes(), &op); err != nil || op.ID == "" {
		return false, nil, &domain.NodeInstallFailure{Node: node, Code: "install_failed", Error: "invalid operation response from peer"}
	}
	for {
		getReq, _ := http.NewRequestWithContext(withPrincipal(ctx, p), http.MethodGet, "/v1/operations/"+url.PathEscape(op.ID), nil)
		getRec, err := s.forwardTo(getReq, node)
		if err != nil {
			return false, nil, &domain.NodeInstallFailure{Node: node, Code: "install_failed", Error: err.Error()}
		}
		if getRec.status >= 300 {
			code, msg := errorCodeAndMessage(getRec.body.Bytes())
			if code == "" {
				code = "install_failed"
			}
			if msg == "" {
				msg = fmt.Sprintf("peer returned HTTP %d polling operation %s", getRec.status, op.ID)
			}
			return false, nil, &domain.NodeInstallFailure{Node: node, Code: code, Error: msg}
		}
		var opView struct {
			State  string                       `json:"state"`
			Error  string                       `json:"error"`
			Result *domain.RuntimeInstallResult `json:"result"`
		}
		if err := json.Unmarshal(getRec.body.Bytes(), &opView); err != nil || opView.State == "" {
			return false, nil, &domain.NodeInstallFailure{Node: node, Code: "install_failed", Error: "invalid operation status from peer"}
		}
		switch opView.State {
		case string(operation.Succeeded):
			if opView.Result != nil && opView.Result.Status == "already_installed" {
				return false, opView.Result, nil
			}
			return true, opView.Result, nil
		case string(operation.Failed):
			f := domain.NodeInstallFailure{Node: node, Code: "install_failed", Error: opView.Error}
			if opView.Result != nil {
				if opView.Result.Code != "" {
					f.Code = opView.Result.Code
				}
				if opView.Result.Error != "" {
					f.Error = opView.Result.Error
				}
				f.Issues = opView.Result.Issues
				f.Suggestion = opView.Result.Suggestion
				if len(opView.Result.Nodes) > 0 && opView.Result.Nodes[0].Distro != "" {
					f.Distro = opView.Result.Nodes[0].Distro
				}
			}
			return false, opView.Result, &f
		}
		select {
		case <-ctx.Done():
			return false, nil, &domain.NodeInstallFailure{Node: node, Code: "install_failed", Error: ctx.Err().Error()}
		case <-time.After(PeerInstallPoll):
		}
	}
}

func (s *Server) removeOnPeer(ctx context.Context, p ext.Principal, node string, ref domain.RuntimeRef) {
	s.removePeerPath(ctx, p, node, "/v1/runtimes/"+url.PathEscape(string(ref.Engine))+"/"+url.PathEscape(ref.Version)+"?node="+url.QueryEscape(node))
}

func (s *Server) removePeerPath(ctx context.Context, p ext.Principal, node, path string) {
	req, err := http.NewRequestWithContext(withPrincipal(ctx, p), http.MethodDelete, path, nil)
	if err != nil {
		return
	}
	_, _ = s.forwardTo(req, node)
}

func combineInstallFailures(ref domain.RuntimeRef, failures []domain.NodeInstallFailure, localErr error) (domain.RuntimeInstallResult, error) {
	code := failures[0].Code
	var issues []domain.CompatIssue
	var suggestion string
	parts := make([]string, 0, len(failures))
	hasIncompat := errors.Is(localErr, domain.ErrRuntimeIncompatible)
	for _, f := range failures {
		if f.Code == "runtime_incompatible" {
			hasIncompat = true
			code = "runtime_incompatible"
		}
		if len(issues) == 0 && len(f.Issues) > 0 {
			issues = f.Issues
		}
		if suggestion == "" && f.Suggestion != "" {
			suggestion = f.Suggestion
		}
		parts = append(parts, f.Node+": "+f.Error)
	}
	if hasIncompat && suggestion == "" {
		suggestion = domain.DefaultCompatSuggestion
	}
	msg := strings.Join(parts, "; ")
	res := domain.RuntimeInstallResult{
		Runtime:    ref,
		Status:     "failed",
		Code:       code,
		Error:      msg,
		Issues:     issues,
		Nodes:      failures,
		Suggestion: suggestion,
	}
	if hasIncompat {
		return res, fmt.Errorf("%w: %s", domain.ErrRuntimeIncompatible, msg)
	}
	return res, errors.New(msg)
}

func errorCodeAndMessage(body []byte) (string, string) {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error.Message != "" {
		return env.Error.Code, env.Error.Message
	}
	return "", strings.TrimSpace(string(body))
}

// removeEverywhere stops installing ref on new nodes and removes it from
// every node where nothing uses it; nodes that still use it are named.
func (s *Server) removeEverywhere(w http.ResponseWriter, r *http.Request, ref domain.RuntimeRef) {
	st, err := s.Cluster.Status(r.Context())
	if err == nil {
		err = s.Cluster.RemoveRuntime(r.Context(), ref)
	}
	if err != nil {
		fail(w, err)
		return
	}
	var problems []string
	for _, n := range st.Nodes {
		if n.Down {
			problems = append(problems, n.Name+": down")
			continue
		}
		if n.Name == s.Node {
			if err := s.Runtimes.Remove(r.Context(), ref); err != nil && !errors.Is(err, domain.ErrRuntimeNotInstalled) {
				problems = append(problems, n.Name+": "+err.Error())
			}
			s.runtimesChanged()
			continue
		}
		sub := r.Clone(r.Context())
		sub.URL.RawQuery = url.Values{"node": {n.Name}}.Encode()
		rec, err := s.forwardTo(sub, n.Name)
		if err == nil && rec.status >= 300 && rec.status != http.StatusNotFound {
			err = errors.New(errorMessage(rec.body.Bytes()))
		}
		if err != nil {
			problems = append(problems, n.Name+": "+err.Error())
		}
	}
	if len(problems) > 0 {
		fail(w, fmt.Errorf("%w: %s was not removed everywhere (%s)", domain.ErrInUse, ref, strings.Join(problems, "; ")))
		return
	}
	s.Bus.PublishTo(operation.Audience{Action: "runtime.read"}, "runtime.deleted", map[string]string{"runtime": ref.String()})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) removeRuntime(w http.ResponseWriter, r *http.Request) {
	if s.forward(w, r, r.URL.Query().Get("node")) {
		return
	}
	if s.Cluster != nil && r.URL.Query().Get("node") == "" {
		ref, err := domain.ParseRuntimeRef(r.PathValue("engine") + "@" + r.PathValue("version"))
		if err != nil {
			fail(w, err)
			return
		}
		s.removeEverywhere(w, r, ref)
		return
	}
	ref, err := domain.ParseRuntimeRef(r.PathValue("engine") + "@" + r.PathValue("version"))
	if err == nil {
		err = s.Runtimes.Remove(r.Context(), ref)
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.Bus.PublishTo(operation.Audience{Action: "runtime.read"}, "runtime.deleted", map[string]string{"runtime": ref.String()})
	s.runtimesChanged()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listOperations(w http.ResponseWriter, r *http.Request) {
	p := principalOf(r)
	list := []operation.Operation{}
	for _, op := range s.Ops.List() {
		if s.canSeeOperation(r.Context(), p, op) {
			list = append(list, op)
		}
	}
	writeJSON(w, http.StatusOK, items(list))
}

func (s *Server) getOperation(w http.ResponseWriter, r *http.Request) {
	op, err := s.Ops.Get(r.PathValue("id"))
	if err == nil && !s.canSeeOperation(r.Context(), principalOf(r), op) {
		err = operation.ErrNotFound // do not reveal that the operation exists
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, op)
}

// events streams changes as Server-Sent Events.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "internal", "streaming unsupported")
		return
	}
	lastID, _ := strconv.ParseUint(r.Header.Get("Last-Event-ID"), 10, 64)
	p := principalOf(r)
	s.seedBranchAudiences(r.Context())
	sub := s.Bus.Subscribe(lastID)
	defer sub.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if sub.Resync {
		fmt.Fprint(w, "event: resync\ndata: {}\n\n")
	}
	flusher.Flush()

	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case ev, ok := <-sub.Events():
			if !ok {
				return // dropped for reading too slowly; the client reconnects
			}
			cur, rerr := s.resolvePrincipal(r.Context(), p)
			if rerr != nil {
				return
			}
			if !s.canReceive(r.Context(), cur, ev.Audience) {
				continue
			}
			if op, ok := ev.Data.(operation.Operation); ok && !s.canSeeOperation(r.Context(), cur, op) {
				continue
			}
			data, _ := json.Marshal(ev.Data)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, data)
			flusher.Flush()
		}
	}
}

type sessionJSON struct {
	User      map[string]any `json:"user"`
	CSRFToken string         `json:"csrf_token"`
	ExpiresAt string         `json:"expires_at"`
	// CanChangePassword: the account page may offer a password change.
	CanChangePassword bool `json:"can_change_password"`
	// MustChangePassword: the password is an initial one; the console asks for a
	// new one before anything else (every other call is refused until then).
	MustChangePassword bool `json:"must_change_password"`
	// Language is the user's chosen console language ("": the browser's).
	Language string `json:"language"`
	// AdminTourSeen and TourSeen record whether the admin / user first-visit
	// tours have been shown for this user.
	AdminTourSeen bool `json:"admin_tour_seen"`
	TourSeen      bool `json:"tour_seen"`
	// Can tells the console which of consoleActions the user may do, so
	// it shows only the pages and buttons that work for them.
	Can map[string]bool `json:"can"`
	// BranchPrefix is put in front of the branch names this user types on
	// the user page ("" for admins, who name branches exactly).
	BranchPrefix string `json:"branch_prefix"`
}

// consoleActions are the actions whose pages and buttons the console
// shows or hides.
var consoleActions = []string{"base.read", "base.create", "base.delete", "base.load", "base.snapshot", "base.publish", "base.refresh", "base.refresh.read",
	"runtime.install", "cluster.read", "setting.write", "module.install", "token.write", "backup.read", "route-user.write", "user.read", "user.write", "update.read", "update.check", "update.apply", "license.write", "usage.read",
	"branch.read", "branch.create", "branch.connect", "branch.query", "branch.extend", "branch.pause", "branch.resume", "branch.update", "branch.reset", "branch.delete", "branch.recreate", "branch.checkpoint", "branch.checkpoint.delete", "branch.checkpoint_delete", "branch.restore", "branch.upgrade", "branch.fork", "branch.merge"}

// adminUser is the session user of the built-in admin password.
const adminUser = "admin"

// passwordChanger is who changes the signed-in user's password: the
// built-in/core password user, a module that supports it, or no one.
func (s *Server) passwordChanger(sess auth.Session) (ext.PasswordChanger, bool) {
	if sess.User == adminUser {
		return nil, true
	}
	if slices.Contains(sess.Roles, ext.NoPasswordRole) {
		return nil, false
	}
	if pc, ok := s.Ext.Authenticator.(ext.PasswordChanger); ok {
		return pc, true
	}
	if s.Auth != nil && s.Auth.Users != nil {
		if u, err := s.Auth.Users.GetUser(context.Background(), sess.User); err == nil {
			return nil, len(u.Hash) > 0
		}
	}
	return nil, false
}

func (s *Server) sessionView(ctx context.Context, sess auth.Session) sessionJSON {
	p := ext.Principal{ID: sess.User, Name: sess.Name, Roles: sess.Roles}
	if resolved, err := s.resolvePrincipal(ctx, p); err == nil {
		p = resolved
	}
	sess.Name, sess.Roles = p.Name, p.Roles
	v := sessionView(sess)
	v.MustChangePassword = sess.MustChange
	az := s.authorizer()
	v.Can = map[string]bool{}
	actions := append([]string{}, consoleActions...)
	for _, m := range s.activeModules() { // a module's pages and API; entries are "name version"
		name, _, _ := strings.Cut(m, " ")
		actions = append(actions, "ext."+name+".read", "ext."+name+".write")
	}
	for _, a := range actions {
		kind, _, _ := strings.Cut(a, ".")
		v.Can[a] = az.Authorize(ctx, p, a, ext.Resource{Kind: kind}) == nil
	}
	v.BranchPrefix = branchPrefix(p)
	_, v.CanChangePassword = s.passwordChanger(sess)
	prefs := s.preferences(ctx, sess.User)
	v.Language = prefs["language"]
	v.AdminTourSeen = prefs["admin_tour_seen"] == "1"
	v.TourSeen = prefs["tour_seen"] == "1"
	return v
}

func sessionView(sess auth.Session) sessionJSON {
	name := sess.Name
	if name == "" {
		name = sess.User
	}
	roles := sess.Roles
	if roles == nil {
		roles = []string{}
	}
	return sessionJSON{User: map[string]any{"id": sess.User, "name": name, "roles": roles}, CSRFToken: sess.CSRF, ExpiresAt: ts(sess.ExpiresAt)}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	who := ext.Principal{ID: in.Username, Name: in.Username}
	client := ClientKey(s.ClientIP(r))
	ctx, note := withFallbackNote(auth.WithClient(r.Context(), client))
	p, err := s.authenticator().Authenticate(ctx, ext.Credentials{Username: in.Username, Password: in.Password, Client: client})
	var sess auth.Session
	if err == nil {
		if resolved, rerr := s.resolvePrincipal(ctx, p); rerr != nil {
			err = rerr
		} else {
			p = resolved
			who = p
			// A new person is turned away once the licence's seats are used;
			// the built-in admin and everyone already counted pass.
			if s.Seats != nil {
				err = s.Seats.AdmitLogin(ctx, p.ID)
			}
			if err == nil {
				sess, err = s.Auth.Begin(p.ID, p.Name, p.Roles)
			}
		}
	}
	if err != nil {
		status := http.StatusUnauthorized
		if errors.Is(err, domain.ErrSeatLimit) {
			status = http.StatusForbidden
		}
		s.audit(r, who, "auth.login", ext.Resource{Kind: "auth"}, ext.OutcomeFailed, status)
		fail(w, err)
		return
	}
	res := ext.Resource{Kind: "auth"}
	if note.skipped.Load() {
		res.Name = "builtin-fallback" // a module did not answer; see recovery.go
	}
	s.audit(r, who, "auth.login", res, ext.OutcomeOK, http.StatusOK)
	if s.Seats != nil {
		if err := s.Seats.RecordLogin(ctx, p.ID); err != nil && s.Log != nil {
			s.Log.Warn("could not record the sign-in in the seat ledger", "user", p.ID, "err", err)
		}
	}
	setSessionCookie(w, sess)
	writeJSON(w, http.StatusOK, s.sessionView(r.Context(), sess))
}

func (s *Server) current(r *http.Request) (auth.Session, bool) {
	sess, ok := r.Context().Value(ctxKey{}).(auth.Session)
	return sess, ok
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "local connections have no console session")
		return
	}
	writeJSON(w, http.StatusOK, s.sessionView(r.Context(), sess))
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if sess, ok := s.current(r); ok {
		// If the revocation cannot be recorded cluster-wide, keep the cookie
		// and report 503 so the caller knows the session may still work on
		// other nodes (or after a restart) and can log out again later.
		if err := s.Auth.Logout(sess.Token); err != nil {
			if errors.Is(err, domain.ErrClusterUpgrading) {
				writeError(w, http.StatusServiceUnavailable, "cluster_upgrading",
					"this node ended your session, but the cluster is still upgrading so other nodes or a restart may still accept it; log out again after the upgrade finishes")
				return
			}
			writeError(w, http.StatusServiceUnavailable, "logout_not_recorded", "the logout could not be recorded for every node; the session is still open, try again")
			return
		}
		if aid := authIDOf(r); aid != "" {
			s.revokeTunnels(r.Context(), "auth:"+aid, "logout")
		} else if sess.ID != "" {
			s.revokeTunnels(r.Context(), "auth:session:"+sess.ID, "logout")
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if !decode(w, r, &in) {
		return
	}
	sess, ok := s.current(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "use `db-branch admin reset-password` on the node")
		return
	}
	pc, ok := s.passwordChanger(sess)
	switch {
	case !ok:
		writeError(w, http.StatusForbidden, "managed_elsewhere", "this account's password is managed by your sign-in provider")
		return
	case pc != nil:
		if err := pc.ChangePassword(r.Context(), ext.Principal{ID: sess.User, Name: sess.Name, Roles: sess.Roles}, in.Current, in.New); err != nil {
			fail(w, err)
			return
		}
		if s.Auth != nil {
			if fresh, rerr := s.Auth.Reissue(sess); rerr == nil {
				setSessionCookie(w, fresh)
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	fresh, err := s.Auth.ChangePassword(sess.Token, in.Current, in.New)
	if err != nil {
		fail(w, err)
		return
	}
	setSessionCookie(w, fresh)
	w.WriteHeader(http.StatusNoContent)
}

// resetPassword sets a new random admin password (for the whole cluster in
// cluster mode) and ends every session. Socket only: whoever can reach the
// socket is root or in the db-branch-admin group on a node.
func (s *Server) resetPassword(local bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !allowSocketOnly(w, r, local, "run `db-branch admin reset-password` on a node") {
			return
		}
		password := auth.GeneratePassword()
		if err := s.Auth.SetPassword(password); err != nil {
			fail(w, err)
			return
		}
		if s.OnPasswordReset != nil {
			s.OnPasswordReset()
		}
		s.revokeTunnels(r.Context(), domain.AdminUserID, "password_reset")
		writeJSON(w, http.StatusOK, map[string]string{"password": password})
	}
}

// errorMessage extracts the message from an error envelope, or returns the body.
func errorMessage(body []byte) string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error.Message != "" {
		return env.Error.Message
	}
	return strings.TrimSpace(string(body))
}

// setSessionCookie stores the session until it expires, so it survives
// closing the browser.
func setSessionCookie(w http.ResponseWriter, sess auth.Session) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: sess.Token, Path: "/", Expires: sess.ExpiresAt,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}
