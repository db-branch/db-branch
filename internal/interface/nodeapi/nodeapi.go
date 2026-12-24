// Package nodeapi is the node-to-node API (port 7070): forwarding writes to
// the leader, adding voters and admitting new nodes with a join token.
package nodeapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/clusterpki"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/usecase/membership"
)

// ErrRejected is returned when the peer refuses: no member certificate or a wrong join secret.
var ErrRejected = errors.New("rejected by cluster")

// Store is the part of the Raft store the node API uses.
type Store interface {
	ApplyAt(ctx context.Context, c raftstore.Command) (uint64, error)
	IsLeader() bool
	Leader() (id, raftAddr string)
	AddNonvoter(id, addr string) error
	Servers(ctx context.Context) ([]membership.Server, error)
	JoinSecretHash() string
	JoinSecretExpiresAt() int64
	SetJoinSecretHash(ctx context.Context, hash string) error
	ConsumeJoinSecret(ctx context.Context, hash string, now time.Time) error
	GetNode(name string) (domain.Node, bool)
	ListNodes(ctx context.Context) ([]domain.Node, error)
	ModuleDataOp(ctx context.Context, req raftstore.ModuleDataOpRequest) (raftstore.ModuleDataOpResponse, error)
}

// Server answers other nodes.
type Server struct {
	Store  Store
	Client *Client
	CA     *clusterpki.CA
	// API is this node's own /v1 handler (the socket's, trusted), reached by
	// other members under /internal/v1/api/ to run work on this node.
	API http.Handler
	// Artifact opens a runtime archive for another node (the leader serves
	// them so only it downloads from upstream). Optional.
	Artifact func(ctx context.Context, ref domain.RuntimeRef, arch string, part int) (io.ReadCloser, error)
	// ModuleArtifact opens a cluster-synced runtime module archive for another node. Optional.
	ModuleArtifact    func(ctx context.Context, name, version, arch string) (io.ReadCloser, error)
	ResolveArtifact   func(ctx context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error)
	ExtensionArtifact func(ctx context.Context, ref domain.RuntimeRef, extName, arch string, part int) (io.ReadCloser, error)
	ResolveExtension  func(ctx context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error)
	// SendBase streams a base's snapshots (see dbbranch.Service.SendBase). Optional.
	SendBase func(ctx context.Context, base domain.Name, from, to string, w io.Writer) error
	// ServiceIDs returns the db-branch uid/gid of the cluster, told to nodes
	// that join so they can adopt them before any data arrives. Optional.
	ServiceIDs func() domain.ServiceIDs

	joinMu sync.Mutex
}

// APIPrefix is where a member's /v1 API is mounted on the node API.
const APIPrefix = "/internal/v1/api"

const (
	forwardedHeader = "X-Db-Branch-Forwarded"
	principalHeader = "X-Db-Branch-Principal"
)

// Handler returns the routes. The TLS listener must use ServerTLS(false) so a
// joining node without a certificate can reach /join; every other route
// requires a verified member certificate.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/join", s.join)
	mux.HandleFunc("POST /internal/v1/apply", member(s.apply))
	mux.HandleFunc("POST /internal/v1/voters", member(s.addMember))
	mux.HandleFunc("POST /internal/v1/moduledata", member(s.moduleDataOp))
	if s.Artifact != nil {
		mux.HandleFunc("GET /internal/v1/artifacts/{engine}/{version}", member(s.artifact))
	}
	if s.ModuleArtifact != nil {
		mux.HandleFunc("GET /internal/v1/module-artifacts/{name}/{version}", member(s.moduleArtifact))
	}
	if s.ResolveArtifact != nil {
		mux.HandleFunc("GET /internal/v1/artifacts/{engine}/{version}/meta", member(s.artifactMeta))
	}
	if s.ExtensionArtifact != nil {
		mux.HandleFunc("GET /internal/v1/extensions/{engine}/{version}/{ext}", member(s.extensionArtifact))
	}
	if s.ResolveExtension != nil {
		mux.HandleFunc("GET /internal/v1/extensions/{engine}/{version}/{ext}/meta", member(s.extensionMeta))
	}
	if s.SendBase != nil {
		mux.HandleFunc("GET /internal/v1/bases/{name}/stream", member(s.stream))
	}
	if s.API != nil {
		mux.Handle(APIPrefix+"/", member(http.StripPrefix(APIPrefix, forwardedAPI(s.API)).ServeHTTP))
	}
	return mux
}

var socketOnlyRoutes = map[string]bool{
	"POST /v1/auth/reset":      true,
	"POST /v1/backups/restore": true,
	"POST /v1/cluster/token":   true,
	// Records a spec every node installs as root and trusts the key of.
	"POST /v1/modules/runtime": true,
}

// forwardedAPI ensures requests reaching /internal/v1/api/ over mTLS carry both
// forwarding headers so they can never be mistaken for local UNIX socket calls,
// and refuses socket-only routes over the node-to-node API.
func forwardedAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fwd := r.Header.Values(forwardedHeader)
		prin := r.Header.Values(principalHeader)
		if len(fwd) != 1 || fwd[0] == "" || len(prin) != 1 || prin[0] == "" {
			http.Error(w, "forwarded headers required", http.StatusForbidden)
			return
		}
		if socketOnlyRoutes[r.Method+" "+path.Clean(r.URL.Path)] {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code":    "socket_only",
				"message": "this operation is only allowed on a node's local socket",
			}})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func delHeaderFold(h http.Header, name string) {
	for k := range h {
		if strings.EqualFold(k, name) {
			delete(h, k)
		}
	}
}

func firstHeaderFold(h http.Header, name string) string {
	for k, vs := range h {
		if strings.EqualFold(k, name) {
			for _, v := range vs {
				if v != "" {
					return v
				}
			}
		}
	}
	return ""
}

func member(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			http.Error(w, "member certificate required", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func reply(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, domain.ErrNoLeader):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, domain.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, domain.ErrRolloutRunning):
		http.Error(w, err.Error(), http.StatusLocked) // 409 means "already exists" to Forward
	case errors.Is(err, domain.ErrAlreadyExists):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, domain.ErrClusterUpgrading):
		http.Error(w, err.Error(), http.StatusPreconditionFailed)
	case errors.Is(err, raftstore.ErrInvalidJoinSecret), errors.Is(err, raftstore.ErrExpiredJoinSecret):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, domain.ErrModuleDataTooLarge):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, domain.ErrOAuthInvalidGrant):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, domain.ErrOAuthTokenReuse):
		http.Error(w, err.Error(), http.StatusUnauthorized)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

type joinRequest struct {
	Secret string `json:"secret"`
}

type joinResponse struct {
	CACert []byte `json:"ca_cert"`
	CAKey  []byte `json:"ca_key"`
	// ServiceIDs are the db-branch uid/gid the cluster uses (absent from
	// members of older versions).
	ServiceIDs *domain.ServiceIDs `json:"service_ids,omitempty"`
	// Nodes lists the current cluster members' names so a joiner can fail
	// fast if its hostname collides with an existing member.
	Nodes []string `json:"nodes,omitempty"`
}

// decodeSmall reads a small JSON request body (join and voter requests are
// a few hundred bytes), refusing more than maxSmallBody: /join takes
// requests without a certificate.
func decodeSmall(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeLimit(w, r, v, maxSmallBody)
}

func decodeLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return false
	}
	return true
}

const (
	maxSmallBody      = 64 << 10
	maxModuleOpBody   = 256 << 10 // accommodates base64-encoded 64 KiB module values plus JSON framing
)

func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	var in joinRequest
	if !decodeSmall(w, r, &in) {
		return
	}
	want := s.Store.JoinSecretHash()
	got := clusterpki.HashSecret(in.Secret)
	if want == "" || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
		http.Error(w, "invalid join secret", http.StatusForbidden)
		return
	}
	now := time.Now()
	if exp := s.Store.JoinSecretExpiresAt(); exp > 0 && now.Unix() >= exp {
		http.Error(w, "join token expired", http.StatusForbidden)
		return
	}
	err := s.Store.ConsumeJoinSecret(r.Context(), got, now)
	if errors.Is(err, domain.ErrClusterUpgrading) {
		// Mixed-version cluster: serialize fallback on this node and re-check
		// the hash before clearing via Protocol 1 so concurrent joins here
		// cannot both consume the same token.
		s.joinMu.Lock()
		if cur := s.Store.JoinSecretHash(); cur == "" || subtle.ConstantTimeCompare([]byte(cur), []byte(got)) != 1 {
			s.joinMu.Unlock()
			http.Error(w, raftstore.ErrInvalidJoinSecret.Error(), http.StatusForbidden)
			return
		}
		err = s.Store.SetJoinSecretHash(r.Context(), "")
		s.joinMu.Unlock()
	}
	if err != nil {
		if errors.Is(err, ErrRejected) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		reply(w, err)
		return
	}
	cert, key := s.CA.PEM()
	out := joinResponse{CACert: cert, CAKey: key}
	if s.ServiceIDs != nil {
		if ids := s.ServiceIDs(); ids.Valid() {
			out.ServiceIDs = &ids
		}
	}
	seen := map[string]bool{}
	if nodes, err := s.Store.ListNodes(r.Context()); err == nil {
		for _, n := range nodes {
			seen[n.Name] = true
		}
	}
	if srvs, err := s.Store.Servers(r.Context()); err == nil {
		for _, srv := range srvs {
			if srv.ID != "" {
				seen[srv.ID] = true
			}
		}
	}
	for name := range seen {
		out.Nodes = append(out.Nodes, name)
	}
	sort.Strings(out.Nodes)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) apply(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c, err := raftstore.DecodeCommand(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.checkMember(r.Context(), c); err != nil {
		reply(w, err)
		return
	}
	idx, err := s.Store.ApplyAt(r.Context(), c)
	if err != nil {
		reply(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(applyResponse{Index: idx})
}

// checkMember makes the leader refuse the heartbeat (put_node) of a node that
// is not in the Raft configuration: a node taken out of the cluster that still
// runs would otherwise bring its record back. A node is added to the
// configuration (join) before it first reports itself.
func (s *Server) checkMember(ctx context.Context, c raftstore.Command) error {
	if c.Op != "put_node" || c.Node == nil || !s.Store.IsLeader() {
		return nil
	}
	servers, err := s.Store.Servers(ctx)
	if err != nil || len(servers) == 0 {
		return nil // cannot tell: do not refuse
	}
	if !slices.ContainsFunc(servers, func(sv membership.Server) bool { return sv.ID == c.Node.Name }) {
		return fmt.Errorf("node %s is not a member of the cluster: %w", c.Node.Name, domain.ErrNotFound)
	}
	return nil
}

// lazyWriter sends the 200 header with the first byte of the stream, so an
// error found before streaming can still become an error status.
type lazyWriter struct {
	w       http.ResponseWriter
	started bool
}

func (l *lazyWriter) Write(b []byte) (int, error) {
	if !l.started {
		l.started = true
		l.w.Header().Set("Content-Type", "application/octet-stream")
		l.w.WriteHeader(http.StatusOK)
	}
	return l.w.Write(b)
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	name, err := domain.ParseName(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	lw := &lazyWriter{w: w}
	err = s.SendBase(r.Context(), name, q.Get("from"), q.Get("to"), lw)
	switch {
	case err == nil && !lw.started:
		w.WriteHeader(http.StatusOK)
	case err == nil:
	case lw.started:
		// Cut the connection so the receiver sees a broken stream, never a short one.
		panic(http.ErrAbortHandler)
	case errors.Is(err, domain.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) writeArtifactStream(w http.ResponseWriter, open func() (io.ReadCloser, error)) {
	rc, err := open()
	switch {
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrRuntimeNotFound), errors.Is(err, domain.ErrExtensionNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	if _, err := io.Copy(w, rc); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) artifact(w http.ResponseWriter, r *http.Request) {
	ref, err := domain.ParseRuntimeRef(r.PathValue("engine") + "@" + r.PathValue("version"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	part, _ := strconv.Atoi(r.URL.Query().Get("part"))
	arch := r.URL.Query().Get("arch")
	s.writeArtifactStream(w, func() (io.ReadCloser, error) {
		return s.Artifact(r.Context(), ref, arch, part)
	})
}

func (s *Server) extensionArtifact(w http.ResponseWriter, r *http.Request) {
	ref, err := domain.ParseRuntimeRef(r.PathValue("engine") + "@" + r.PathValue("version"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	extName := r.PathValue("ext")
	part, _ := strconv.Atoi(r.URL.Query().Get("part"))
	arch := r.URL.Query().Get("arch")
	s.writeArtifactStream(w, func() (io.ReadCloser, error) {
		return s.ExtensionArtifact(r.Context(), ref, extName, arch, part)
	})
}

func (s *Server) moduleArtifact(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	version := r.PathValue("version")
	if name == "" || version == "" {
		http.Error(w, "name and version are required", http.StatusBadRequest)
		return
	}
	arch := r.URL.Query().Get("arch")
	s.writeArtifactStream(w, func() (io.ReadCloser, error) {
		return s.ModuleArtifact(r.Context(), name, version, arch)
	})
}

type artifactMetaError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type artifactMetaResponse struct {
	Items   []domain.Artifact `json:"items"`
	Version string            `json:"version,omitempty"`
}

var artifactMetaSentinels = []struct {
	err    error
	code   string
	status int
}{
	{domain.ErrRuntimeNotFound, "runtime_not_found", http.StatusUnprocessableEntity},
	{domain.ErrExtensionNotFound, "extension_not_found", http.StatusUnprocessableEntity},
	{domain.ErrInvalidExtension, "invalid_extension", http.StatusBadRequest},
	{domain.ErrUnsupportedArch, "unsupported_arch", http.StatusUnprocessableEntity},
	{domain.ErrUnsupportedDistro, "unsupported_distro", http.StatusUnprocessableEntity},
	{domain.ErrSignatureInvalid, "signature_invalid", http.StatusBadGateway},
	{domain.ErrUpstreamUnreachable, "upstream_unreachable", http.StatusBadGateway},
	{domain.ErrDownloadFailed, "download_failed", http.StatusBadGateway},
}

func writeArtifactMeta(w http.ResponseWriter, arts []domain.Artifact, ver string, err error) {
	if err != nil {
		code, status := "", http.StatusInternalServerError
		for _, m := range artifactMetaSentinels {
			if errors.Is(err, m.err) {
				code, status = m.code, m.status
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(artifactMetaError{Code: code, Message: err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(artifactMetaResponse{Items: arts, Version: ver})
}

func (s *Server) artifactMeta(w http.ResponseWriter, r *http.Request) {
	ref, err := domain.ParseRuntimeRef(r.PathValue("engine") + "@" + r.PathValue("version"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	arts, err := s.ResolveArtifact(r.Context(), ref, r.URL.Query().Get("platform"))
	writeArtifactMeta(w, arts, "", err)
}

func (s *Server) extensionMeta(w http.ResponseWriter, r *http.Request) {
	ref, err := domain.ParseRuntimeRef(r.PathValue("engine") + "@" + r.PathValue("version"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	arts, ver, err := s.ResolveExtension(r.Context(), ref, r.PathValue("ext"), r.URL.Query().Get("platform"))
	writeArtifactMeta(w, arts, ver, err)
}

type applyResponse struct {
	Index uint64 `json:"index"`
}

type voterRequest struct {
	ID          string `json:"id"`
	RaftAddress string `json:"raft_address"`
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request) {
	var in voterRequest
	if !decodeSmall(w, r, &in) {
		return
	}
	if s.Store.IsLeader() {
		reply(w, s.Store.AddNonvoter(in.ID, in.RaftAddress))
		return
	}
	id, _ := s.Store.Leader()
	leader, ok := s.Store.GetNode(id)
	if id == "" || !ok {
		reply(w, domain.ErrNoLeader)
		return
	}
	reply(w, s.Client.AddMember(r.Context(), leader.Address, in.ID, in.RaftAddress))
}

func (s *Server) moduleDataOp(w http.ResponseWriter, r *http.Request) {
	if !s.Store.IsLeader() {
		reply(w, domain.ErrNoLeader)
		return
	}
	var in raftstore.ModuleDataOpRequest
	if !decodeLimit(w, r, &in, maxModuleOpBody) {
		return
	}
	resp, err := s.Store.ModuleDataOp(r.Context(), in)
	if err != nil {
		reply(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// Client calls other nodes with this node's member certificate.
type Client struct {
	http      *http.Client
	tr        *http.Transport
	upgradeTr *http.Transport
	// streams has no overall timeout: a snapshot stream may take long.
	streams *http.Client
}

var _ raftstore.Forwarder = (*Client)(nil)

// NewClient returns a client using tlsConfig (normally NodeCert.ClientTLS).
func NewClient(tlsConfig *tls.Config) *Client {
	tr := &http.Transport{TLSClientConfig: tlsConfig}
	var upgradeTLS *tls.Config
	if tlsConfig != nil {
		upgradeTLS = tlsConfig.Clone()
		upgradeTLS.NextProtos = []string{"http/1.1"}
	}
	upgradeTr := &http.Transport{TLSClientConfig: upgradeTLS}
	return &Client{
		http:      &http.Client{Timeout: 30 * time.Second, Transport: tr},
		tr:        tr,
		upgradeTr: upgradeTr,
		streams:   &http.Client{Transport: tr},
	}
}

func (c *Client) post(ctx context.Context, addr, path string, in, out any) error {
	b, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+addr+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var msg bytes.Buffer
	switch {
	case resp.StatusCode == http.StatusForbidden:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%w: %s", ErrRejected, bytes.TrimSpace(msg.Bytes()))
	case resp.StatusCode == http.StatusServiceUnavailable:
		return domain.ErrNoLeader
	case resp.StatusCode == http.StatusPreconditionFailed:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%w: %s", domain.ErrClusterUpgrading, bytes.TrimSpace(msg.Bytes()))
	case resp.StatusCode == http.StatusLocked:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%s: %w", bytes.TrimSpace(msg.Bytes()), domain.ErrRolloutRunning)
	case resp.StatusCode == http.StatusConflict:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%s: %w", bytes.TrimSpace(msg.Bytes()), domain.ErrAlreadyExists)
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%w: %s", domain.ErrModuleDataTooLarge, bytes.TrimSpace(msg.Bytes()))
	case resp.StatusCode == http.StatusNotFound:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%w: %s", domain.ErrUnsupported, bytes.TrimSpace(msg.Bytes()))
	case resp.StatusCode == http.StatusBadRequest:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%w: %s", domain.ErrOAuthInvalidGrant, bytes.TrimSpace(msg.Bytes()))
	case resp.StatusCode == http.StatusUnauthorized:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%w: %s", domain.ErrOAuthTokenReuse, bytes.TrimSpace(msg.Bytes()))
	case resp.StatusCode >= 300:
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("%s%s: %s: %s", addr, path, resp.Status, bytes.TrimSpace(msg.Bytes()))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// Forward sends a command to the leader's node API.
func (c *Client) Forward(ctx context.Context, apiAddr string, cmd raftstore.Command) (uint64, error) {
	data, err := cmd.Encode()
	if err != nil {
		return 0, err
	}
	var out applyResponse
	err = c.post(ctx, apiAddr, "/internal/v1/apply", json.RawMessage(data), &out)
	return out.Index, err
}

// AddMember asks the cluster (via any member) to add this node as a non-voter
// (an older leader adds a voter instead; the route keeps its old name).
func (c *Client) AddMember(ctx context.Context, apiAddr, id, raftAddr string) error {
	return c.post(ctx, apiAddr, "/internal/v1/voters", voterRequest{ID: id, RaftAddress: raftAddr}, nil)
}

// ModuleDataOp forwards an atomic module-data operation to the leader's node API.
func (c *Client) ModuleDataOp(ctx context.Context, apiAddr string, req raftstore.ModuleDataOpRequest) (raftstore.ModuleDataOpResponse, error) {
	var out raftstore.ModuleDataOpResponse
	err := c.post(ctx, apiAddr, "/internal/v1/moduledata", req, &out)
	return out, err
}

// JoinInfo is what a member hands a joining node.
type JoinInfo struct {
	CACert, CAKey []byte
	// ServiceIDs are the cluster's db-branch uid/gid (zero from a member of
	// an older version, which does not know them).
	ServiceIDs domain.ServiceIDs
	// Nodes are the names of the current cluster members (empty from older versions).
	Nodes []string
}

// Join presents the token's secret to a member, trusting it only if its CA
// matches the token's fingerprint, and returns the cluster CA.
func Join(ctx context.Context, apiAddr string, tok clusterpki.Token) (JoinInfo, error) {
	var out joinResponse
	err := NewClient(clusterpki.PinnedTLS(tok.Fingerprint)).post(ctx, apiAddr, "/internal/v1/join", joinRequest{Secret: tok.Secret}, &out)
	info := JoinInfo{CACert: out.CACert, CAKey: out.CAKey, Nodes: out.Nodes}
	if out.ServiceIDs != nil {
		info.ServiceIDs = *out.ServiceIDs
	}
	return info, err
}

// Proxy returns a handler that passes /v1 requests to the member at apiAddr,
// which runs them as if they had arrived on its own socket. The caller must
// have authenticated the request already.
// Proxy returns an HTTP handler that forwards requests to a member's /internal/v1/api.
func (c *Client) Proxy(apiAddr string) http.Handler {
	return c.proxyWith(apiAddr, c.tr)
}

// UpgradeProxy forwards HTTP/1.1 Upgrade (e.g. WebSocket) connections over mTLS using HTTP/1.1 ALPN.
func (c *Client) UpgradeProxy(apiAddr string) http.Handler {
	return c.proxyWith(apiAddr, c.upgradeTr)
}

func (c *Client) proxyWith(apiAddr string, tr *http.Transport) http.Handler {
	target := &url.URL{Scheme: "https", Host: apiAddr, Path: APIPrefix}
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			delHeaderFold(r.Out.Header, "Cookie")
			// Keep internal forwarding headers even if a client sent a Connection
			// hop-by-hop header naming them (ReverseProxy strips hop-by-hop headers
			// before Rewrite runs).
			for _, h := range []string{forwardedHeader, principalHeader} {
				delHeaderFold(r.Out.Header, h)
				if v := firstHeaderFold(r.In.Header, h); v != "" {
					r.Out.Header.Set(h, v)
				}
			}
		},
		Transport: tr,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"code": "node_unreachable", "message": fmt.Sprintf("node %s: %v", apiAddr, err)}})
		},
	}
}

// OpenStream fetches a base's snapshot stream from the member at apiAddr.
func (c *Client) OpenStream(ctx context.Context, apiAddr string, base domain.Name, from, to string) (io.ReadCloser, error) {
	q := url.Values{"from": {from}, "to": {to}}
	u := url.URL{Scheme: "https", Host: apiAddr, Path: "/internal/v1/bases/" + base.String() + "/stream", RawQuery: q.Encode()}
	return c.get(ctx, u)
}

// get opens a streamed response; a 404 becomes domain.ErrNotFound.
func (c *Client) get(ctx context.Context, u url.URL) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.streams.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		err := fmt.Errorf("%s: %s: %s", u.Path, resp.Status, bytes.TrimSpace(msg))
		if resp.StatusCode == http.StatusNotFound {
			err = fmt.Errorf("%w: %v", domain.ErrNotFound, err)
		}
		return nil, err
	}
	return resp.Body, nil
}

// OpenArtifact fetches a runtime archive for arch from the member at apiAddr.
// The caller verifies it against its own pinned digest.
func (c *Client) OpenArtifact(ctx context.Context, apiAddr string, ref domain.RuntimeRef, arch string, part int) (io.ReadCloser, error) {
	q := url.Values{"arch": {arch}, "part": {strconv.Itoa(part)}}
	return c.get(ctx, url.URL{Scheme: "https", Host: apiAddr, Path: "/internal/v1/artifacts/" + url.PathEscape(string(ref.Engine)) + "/" + url.PathEscape(ref.Version), RawQuery: q.Encode()})
}

// OpenExtensionArtifact fetches an extension package archive from the member at apiAddr.
func (c *Client) OpenExtensionArtifact(ctx context.Context, apiAddr string, ref domain.RuntimeRef, extName, arch string, part int) (io.ReadCloser, error) {
	q := url.Values{"arch": {arch}, "part": {strconv.Itoa(part)}}
	return c.get(ctx, url.URL{Scheme: "https", Host: apiAddr, Path: "/internal/v1/extensions/" + url.PathEscape(string(ref.Engine)) + "/" + url.PathEscape(ref.Version) + "/" + url.PathEscape(extName), RawQuery: q.Encode()})
}

// OpenModuleArtifact fetches a cluster-synced runtime module archive from apiAddr.
func (c *Client) OpenModuleArtifact(ctx context.Context, apiAddr, name, version, arch string) (io.ReadCloser, error) {
	q := url.Values{"arch": {arch}}
	return c.get(ctx, url.URL{Scheme: "https", Host: apiAddr, Path: "/internal/v1/module-artifacts/" + url.PathEscape(name) + "/" + url.PathEscape(version), RawQuery: q.Encode()})
}

// ResolveArtifact asks the cluster leader at apiAddr to resolve upstream
// artifacts for ref and platform. Older leaders return domain.ErrUnsupported.
func (c *Client) ResolveArtifact(ctx context.Context, apiAddr string, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
	out, err := c.fetchMeta(ctx, apiAddr, "/internal/v1/artifacts/"+url.PathEscape(string(ref.Engine))+"/"+url.PathEscape(ref.Version)+"/meta", platform)
	return out.Items, err
}

// ResolveExtension asks the cluster leader at apiAddr to resolve upstream
// packages and version for extName on ref and platform.
func (c *Client) ResolveExtension(ctx context.Context, apiAddr string, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error) {
	out, err := c.fetchMeta(ctx, apiAddr, "/internal/v1/extensions/"+url.PathEscape(string(ref.Engine))+"/"+url.PathEscape(ref.Version)+"/"+url.PathEscape(extName)+"/meta", platform)
	return out.Items, out.Version, err
}

func (c *Client) fetchMeta(ctx context.Context, apiAddr, path, platform string) (artifactMetaResponse, error) {
	q := url.Values{"platform": {platform}}
	u := url.URL{Scheme: "https", Host: apiAddr, Path: path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return artifactMetaResponse{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return artifactMetaResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return artifactMetaResponse{}, fmt.Errorf("%w: %s", domain.ErrUnsupported, bytes.TrimSpace(msg))
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		var apiErr artifactMetaError
		if json.Unmarshal(body, &apiErr) == nil && apiErr.Message != "" {
			for _, m := range artifactMetaSentinels {
				if apiErr.Code == m.code {
					return artifactMetaResponse{}, fmt.Errorf("%w: %s", m.err, apiErr.Message)
				}
			}
			return artifactMetaResponse{}, fmt.Errorf("%s%s: %s: %s", apiAddr, u.Path, resp.Status, apiErr.Message)
		}
		return artifactMetaResponse{}, fmt.Errorf("%s%s: %s: %s", apiAddr, u.Path, resp.Status, bytes.TrimSpace(body))
	}
	var out artifactMetaResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return artifactMetaResponse{}, err
	}
	return out, nil
}
