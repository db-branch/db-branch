package httpapi

import (
	"context"
	"fmt"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext"
)

// Modules is the cluster module use case the API needs.
type Modules interface {
	Install(ctx context.Context, name, version string) (domain.ModuleSpec, error)
	Remove(ctx context.Context, name string) error
	Forget(ctx context.Context, name string) error
	List(ctx context.Context) ([]domain.ModuleSpec, error)
	// ListedAvailable lists modules offered by the APT repositories filtered by
	// the modules.listed setting, with descriptions.
	ListedAvailable(ctx context.Context) (map[string]string, error)
}

// RuntimeModuleInstaller is an optional extension of Modules for
// cluster-synced GitHub runtime modules.
type RuntimeModuleInstaller interface {
	InstallRuntimeGitHub(ctx context.Context, m domain.ModuleSpec, upgrade bool) (domain.ModuleSpec, error)
}

// recoveryExempt: what the built-in admin may still do on a node that lacks a
// module: manage core's users (reset a password, add another admin). Others
// are held back: with the module's authorizer absent, nothing else would stop a
// session minted elsewhere (a module user's) from taking over the admin.
func recoveryExempt(p ext.Principal, action string) bool {
	return isAdminSession(p) && strings.HasPrefix(action, "user.")
}

// moduleExempt actions work while modules are pending, so a node can be
// inspected and its modules fixed.
func moduleExempt(action string) bool {
	switch {
	case strings.HasPrefix(action, "auth."), strings.HasPrefix(action, "module."), strings.HasPrefix(action, "setting."), strings.HasPrefix(action, "license."):
		return true
	}
	switch action {
	case "cluster.read", "capability.read", "event.read", "operation.read", "metrics.read":
		return true
	}
	return false
}

type moduleNodeJSON struct {
	Node    string `json:"node"`
	Loaded  string `json:"loaded"` // version running there, "" if none
	Current bool   `json:"current"`
	// Problem is the module's complaint on that node, e.g. about the licence.
	Problem string `json:"problem,omitempty"`
}

type moduleJSON struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Wanted  bool   `json:"wanted"`
	// Kind is "runtime" for a database engine (a plugin: left out); Source is
	// "apt", "local", or "github" for it.
	Kind   string           `json:"kind,omitempty"`
	Source string           `json:"source,omitempty"`
	Repo   string           `json:"repo,omitempty"`
	Tag    string           `json:"tag,omitempty"`
	KeyID  string           `json:"key_id,omitempty"`
	Nodes  []moduleNodeJSON `json:"nodes"`
	// RequiresLicense: the module works only under a licence key.
	RequiresLicense bool `json:"requires_license"`
	// Beta: true when the module is outside the default listed set.
	Beta bool `json:"beta,omitempty"`
	// Discontinued: the module is no longer offered. An existing install keeps
	// working; a new install is refused.
	Discontinued bool `json:"discontinued,omitempty"`
}

// loadedModules maps node -> module -> version from heartbeats (or this
// node), and node -> module -> problem.
func (s *Server) loadedModules(ctx context.Context) (map[string]map[string]string, map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	problems := map[string]map[string]string{}
	add := func(node string, lists ...[]string) {
		if out[node] == nil {
			out[node] = map[string]string{}
		}
		for _, mods := range lists {
			for _, m := range mods {
				name, version, _ := strings.Cut(m, " ")
				out[node][name] = version
			}
		}
	}
	if s.Cluster == nil {
		add(s.Node, s.activeModules(), s.activeRuntimeModules())
		if s.ModuleProblems != nil {
			problems[s.Node] = s.ModuleProblems()
		}
		return out, problems, nil
	}
	st, err := s.Cluster.Status(ctx)
	for _, n := range st.Nodes {
		add(n.Name, n.Modules, n.RuntimeModules)
		problems[n.Name] = n.ModuleProblems
	}
	return out, problems, err
}

func (s *Server) withModules(w http.ResponseWriter) bool {
	if s.ModuleAdmin == nil {
		writeError(w, http.StatusServiceUnavailable, "not_initialized", "modules are not available on this node")
		return false
	}
	return true
}

func (s *Server) listModules(w http.ResponseWriter, r *http.Request) {
	if !s.withModules(w) {
		return
	}
	specs, err := s.ModuleAdmin.List(r.Context())
	var loaded, problems map[string]map[string]string
	if err == nil {
		loaded, problems, err = s.loadedModules(r.Context())
	}
	if err != nil {
		fail(w, err)
		return
	}
	nodes := make([]string, 0, len(loaded))
	for n := range loaded {
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)
	out := make([]moduleJSON, 0, len(specs))
	for _, m := range specs {
		v := moduleJSON{
			Name:            m.Name,
			Version:         m.Version,
			Wanted:          m.Wanted,
			Kind:            m.Kind,
			Source:          m.Source,
			Repo:            m.Repo,
			Tag:             m.Tag,
			KeyID:           m.KeyID,
			Nodes:           []moduleNodeJSON{},
			RequiresLicense: slices.Contains(s.PaidModules, m.Name),
			Beta:            domain.IsBetaModule(m.Name) && !domain.IsDiscontinuedModule(m.Name),
			Discontinued:    domain.IsDiscontinuedModule(m.Name),
		}
		for _, n := range nodes {
			got := loaded[n][m.Name]
			v.Nodes = append(v.Nodes, moduleNodeJSON{Node: n, Loaded: got, Current: got != "" && got == m.Version, Problem: problems[n][m.Name]})
		}
		out = append(out, v)
	}
	// What the repositories offer (filtered by modules.listed); without them (offline), just what is recorded.
	available, err := s.ModuleAdmin.ListedAvailable(r.Context())
	if err != nil {
		available = map[string]string{}
	}
	var betaAvailable []string
	for name := range available {
		if domain.IsBetaModule(name) {
			betaAvailable = append(betaAvailable, name)
		}
	}
	sort.Strings(betaAvailable)
	resp := map[string]any{"items": out, "next_cursor": nil, "available": available}
	if len(betaAvailable) > 0 {
		resp["beta_available"] = betaAvailable
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) installModule(w http.ResponseWriter, r *http.Request) {
	if !s.withModules(w) {
		return
	}
	var in struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if !decode(w, r, &in) {
		return
	}
	if rm, ok := s.ModuleAdmin.(RuntimeModuleInstaller); ok {
		if specs, err := s.ModuleAdmin.List(r.Context()); err == nil {
			for _, spec := range specs {
				if spec.Name == in.Name && spec.IsClusterSyncedRuntime() {
					if in.Version != "" && in.Version != spec.Version {
						fail(w, fmt.Errorf("%w: %s is a cluster-synced runtime module; upgrade it via POST /v1/modules/runtime", domain.ErrInvalidModule, in.Name))
						return
					}
					m, err := rm.InstallRuntimeGitHub(r.Context(), spec, false)
					if err != nil {
						fail(w, err)
						return
					}
					s.Bus.PublishTo(operation.Audience{Action: "module.read"}, "module.updated", m)
					writeJSON(w, http.StatusOK, m)
					return
				}
			}
		}
	}
	m, err := s.ModuleAdmin.Install(r.Context(), in.Name, in.Version)
	if err != nil {
		fail(w, err)
		return
	}
	s.Bus.PublishTo(operation.Audience{Action: "module.read"}, "module.updated", m)
	writeJSON(w, http.StatusOK, m)
}

// installRuntimeModule records a cluster-synced runtime module spec. Every node
// then installs its archive as root and trusts the spec's key, so the trust
// must originate from someone who approved that key on a node: only the node's
// own socket (root or db-branch-admin) may call it, never a remote token,
// console session, or a request forwarded from another node.
func (s *Server) installRuntimeModule(local bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !allowSocketOnly(w, r, local, "run `sudo db-branch module install github:<owner>/<repo>` on a cluster node") {
			return
		}
		s.recordRuntimeModule(w, r)
	}
}

func (s *Server) recordRuntimeModule(w http.ResponseWriter, r *http.Request) {
	if !s.withModules(w) {
		return
	}
	rm, ok := s.ModuleAdmin.(RuntimeModuleInstaller)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "not_initialized", "runtime module cluster installation is not available on this node")
		return
	}
	var in struct {
		Spec    domain.ModuleSpec `json:"spec"`
		Upgrade bool              `json:"upgrade"`
	}
	if !decode(w, r, &in) {
		return
	}
	m, err := rm.InstallRuntimeGitHub(r.Context(), in.Spec, in.Upgrade)
	if err != nil {
		fail(w, err)
		return
	}
	s.Bus.PublishTo(operation.Audience{Action: "module.read"}, "module.updated", m)
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) removeModule(w http.ResponseWriter, r *http.Request) {
	if !s.withModules(w) {
		return
	}
	if err := s.ModuleAdmin.Remove(r.Context(), r.PathValue("name")); err != nil {
		fail(w, err)
		return
	}
	s.Bus.PublishTo(operation.Audience{Action: "module.read"}, "module.updated", map[string]string{"name": r.PathValue("name")})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) forgetModule(w http.ResponseWriter, r *http.Request) {
	if !s.withModules(w) {
		return
	}
	if err := s.ModuleAdmin.Forget(r.Context(), r.PathValue("name")); err != nil {
		fail(w, err)
		return
	}
	s.Bus.PublishTo(operation.Audience{Action: "module.read"}, "module.updated", map[string]string{"name": r.PathValue("name")})
	w.WriteHeader(http.StatusNoContent)
}
