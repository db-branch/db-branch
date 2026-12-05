// Package plugin runs db-branch modules as separate processes and talks to
// them over RPC (hashicorp/go-plugin), so a module ships as its own binary
// and package and the OSS agent stays unchanged.
//
// A module's main:
//
//	func main() {
//		plugin.Serve(ext.Module{Name: "audit-file", Version: "1.0.0", AuditSink: mySink{}})
//	}
//
// The agent loads every module binary in /usr/lib/db-branch/modules at start.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/rpc"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"
	"golang.org/x/sys/unix"

	"github.com/db-branch/db-branch/pkg/ext"
)

// Handshake keeps the agent from running arbitrary binaries as modules (and
// modules from being started by hand). Bump ProtocolVersion on breaking
// changes to the RPC below.
var Handshake = goplugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "DB_BRANCH_MODULE",
	MagicCookieValue: "8f2c1d0e6b7a4c39a5e1d2f3b4c5a6e7",
}

const pluginName = "module"

var (
	// StartTimeout limits how long starting a module process and reading its
	// initial Info may take before Load gives up on that module.
	StartTimeout = 10 * time.Second
	// ControlTimeout limits module lifecycle RPCs (Info, Start, Configure) when
	// the caller passes a context without a deadline.
	ControlTimeout = 10 * time.Second
)

// AuthTimeout limits the calls every sign-in and request goes through
// (Authenticate, ResolvePrincipal, Authorize) when the caller passes a context
// without a deadline: a module that hangs must not hang the console with it.
// authDownFor is how long, after such a call timed out, the module is not
// asked again on that path: each page of the console makes several calls, and
// each would otherwise wait the whole limit.
var (
	AuthTimeout = 10 * time.Second
	authDownFor = 30 * time.Second
)

// HostStreamMask identifies which brokered host services in StartArgs a
// module binary knows how to dial. Older modules (built before this field
// existed) leave HostStreams as 0, meaning StoreID, BranchesID, and APIID
// (present since before 0.1.4) but not UsersID or later streams.
type HostStreamMask uint32

const (
	hostStreamStore HostStreamMask = 1 << iota
	hostStreamBranches
	hostStreamAPI
	hostStreamUsers
)

const (
	legacyHostStreams  = hostStreamStore | hostStreamBranches | hostStreamAPI
	currentHostStreams = hostStreamStore | hostStreamBranches | hostStreamAPI | hostStreamUsers
)

// Info describes a loaded module.
type Info struct {
	Name, Version                                         string
	Authenticator, Authorizer, Sink, Router, Configurable bool
	Handler, Starter                                      bool
	// PasswordChanger: the Authenticator's users may change their password.
	PasswordChanger   bool
	PrincipalResolver bool
	// RequiresLicense: the module needs a licence key.
	RequiresLicense    bool
	PublicPaths        []string
	LoginMethods       []ext.LoginMethod
	BranchPolicy       bool
	BranchExtendPolicy bool
	BranchTTLCap       bool
	// Storage: the module provides storage; SharedStorage: seen by every node.
	Storage, SharedStorage bool
	Masker, MaskPolicy     bool
	// RefreshFollower: the module says which mask runs follow a refresh.
	RefreshFollower bool
	// ServerOptioner adds options to branch servers; RestoreFinisher works
	// on a branch after a restore it started.
	ServerOptioner, RestoreFinisher bool
	Ports                           map[string]int
	Settings                        []ext.Setting
	Pages                           []ext.Page
	// HostStreams declares which StartArgs broker streams this binary dials.
	HostStreams HostStreamMask
	// Privilege is the least privilege the module declares it needs (empty for
	// a module built before the field existed).
	Privilege ext.Privilege
}

// Serve runs m until the agent stops it. Call it from the module's main.
func Serve(m ext.Module) {
	goplugin.Serve(&goplugin.ServeConfig{
		HandshakeConfig: Handshake,
		Plugins:         map[string]goplugin.Plugin{pluginName: &modulePlugin{impl: m}},
	})
}

type modulePlugin struct{ impl ext.Module }

func (p *modulePlugin) Server(b *goplugin.MuxBroker) (any, error) {
	return &rpcServer{m: p.impl, broker: b}, nil
}
func (p *modulePlugin) Client(b *goplugin.MuxBroker, c *rpc.Client) (any, error) {
	return &Remote{c: c, broker: b}, nil
}

// RPCError carries an error across the process boundary as text plus which
// sentinels it wraps (net/rpc needs exported types).
type RPCError struct {
	Msg                                                                      string
	Unauth, Forbid, StopAuth, Invalid, Exists, NotFound, Conflict, Upgrading bool
	WeakPassword                                                             bool
	SSORequired                                                              bool
	RetryAfterNs                                                             int64
}

func toRPC(err error) RPCError {
	if err == nil {
		return RPCError{}
	}
	out := RPCError{
		Msg:          err.Error(),
		Unauth:       errors.Is(err, ext.ErrUnauthenticated),
		Forbid:       errors.Is(err, ext.ErrForbidden),
		StopAuth:     errors.Is(err, ext.ErrStopAuth),
		Invalid:      errors.Is(err, ext.ErrInvalid),
		Exists:       errors.Is(err, ext.ErrAlreadyExists),
		NotFound:     errors.Is(err, ext.ErrNotFound),
		Conflict:     errors.Is(err, ext.ErrConflict),
		Upgrading:    errors.Is(err, ext.ErrClusterUpgrading),
		WeakPassword: errors.Is(err, ext.ErrWeakPassword),
		SSORequired:  errors.Is(err, ext.ErrSSORequired),
	}
	var rl *ext.RateLimitedError
	if errors.As(err, &rl) && rl != nil {
		out.RetryAfterNs = int64(rl.RetryAfter)
	}
	return out
}

type rpcJoinedError struct {
	msg  string
	errs []error
}

func (e rpcJoinedError) Error() string { return e.msg }
func (e rpcJoinedError) Unwrap() []error { return e.errs }

func (e RPCError) err() error {
	if e.Msg == "" {
		return nil
	}
	var sentinels []error
	if e.Unauth {
		sentinels = append(sentinels, ext.ErrUnauthenticated)
	}
	if e.Forbid {
		sentinels = append(sentinels, ext.ErrForbidden)
	}
	if e.StopAuth {
		sentinels = append(sentinels, ext.ErrStopAuth)
	}
	if e.Invalid {
		sentinels = append(sentinels, ext.ErrInvalid)
	}
	if e.Exists {
		sentinels = append(sentinels, ext.ErrAlreadyExists)
	}
	if e.NotFound {
		sentinels = append(sentinels, ext.ErrNotFound)
	}
	if e.Conflict {
		sentinels = append(sentinels, ext.ErrConflict)
	}
	if e.Upgrading {
		sentinels = append(sentinels, ext.ErrClusterUpgrading)
	}
	if e.WeakPassword {
		sentinels = append(sentinels, ext.ErrWeakPassword)
	}
	if e.SSORequired {
		sentinels = append(sentinels, ext.ErrSSORequired)
	}
	if e.RetryAfterNs > 0 {
		sentinels = append(sentinels, &ext.RateLimitedError{RetryAfter: time.Duration(e.RetryAfterNs)})
	}
	if len(sentinels) == 0 {
		return errors.New(e.Msg)
	}
	return rpcJoinedError{msg: e.Msg, errs: sentinels}
}

type rpcServer struct {
	m      ext.Module
	broker *goplugin.MuxBroker
}

// AuthenticateReply is the RPC reply of Authenticate.
type AuthenticateReply struct {
	Principal ext.Principal
	Err       RPCError
}

// AuthorizeArgs are the RPC arguments of Authorize.
type AuthorizeArgs struct {
	Principal ext.Principal
	Action    string
	Resource  ext.Resource
}

func (s *rpcServer) Info(_ struct{}, out *Info) error {
	*out = Info{Name: s.m.Name, Version: s.m.Version,
		Authenticator: s.m.Authenticator != nil, Authorizer: s.m.Authorizer != nil, Sink: s.m.AuditSink != nil,
		PasswordChanger: s.passwordChanger() != nil, PrincipalResolver: s.m.PrincipalResolver != nil,
		RequiresLicense: s.m.RequiresLicense, PublicPaths: s.m.PublicPaths, LoginMethods: s.m.LoginMethods,
		BranchPolicy: s.m.BranchPolicy != nil, BranchExtendPolicy: s.branchExtendPolicy() != nil,
		BranchTTLCap: s.branchTTLCap() != nil,
		Router: s.m.Router != nil, Ports: s.m.Ports, Configurable: s.m.Configurable != nil, Settings: s.m.Settings,
		Handler: s.m.Handler != nil, Pages: s.m.Pages, Starter: s.m.Starter != nil,
		Storage: s.m.Storage != nil, SharedStorage: s.m.SharedStorage,
		Masker: s.m.Masker != nil, MaskPolicy: s.m.MaskPolicy != nil, RefreshFollower: s.m.RefreshFollower != nil,
		ServerOptioner: s.m.ServerOptioner != nil, RestoreFinisher: s.m.RestoreFinisher != nil,
		HostStreams: currentHostStreams, Privilege: s.m.Privilege}
	return nil
}

// ServeReply is the RPC reply of Serve.
type ServeReply struct {
	Response ext.Response
	Err      RPCError
}

func (s *rpcServer) Serve(r ext.Request, out *ServeReply) error {
	if s.m.Handler == nil {
		out.Response = ext.Response{Status: 404, ContentType: "text/plain", Body: []byte("this module has no API")}
		return nil
	}
	resp, err := s.m.Handler.Serve(context.Background(), r)
	out.Response, out.Err = resp, toRPC(err)
	return nil
}

// StartArgs are the RPC arguments of Start: the host, with the broker
// stream on which the agent serves the module's Store.
type StartArgs struct {
	Node, DataDir string
	StoreID       uint32
	// BranchesID is the broker stream of the agent's BranchHost (0: none).
	BranchesID uint32
	// APIID is the broker stream of the agent's ModuleAPI (0: none).
	APIID uint32
	// UsersID is the broker stream of the agent's UserStore (0: none).
	UsersID uint32
}

func (s *rpcServer) Start(a StartArgs, out *RPCError) error {
	if s.m.Starter == nil {
		return nil
	}
	conn, err := s.broker.Dial(a.StoreID)
	if err != nil {
		*out = toRPC(err)
		return nil
	}
	h := ext.Host{Node: a.Node, DataDir: a.DataDir, Store: &remoteStore{c: rpc.NewClient(conn)}}
	if a.BranchesID != 0 {
		bconn, err := s.broker.Dial(a.BranchesID)
		if err != nil {
			*out = toRPC(err)
			return nil
		}
		h.Branches = &hostRemote{c: rpc.NewClient(bconn)}
	}
	if a.APIID != 0 {
		aconn, err := s.broker.Dial(a.APIID)
		if err != nil {
			*out = toRPC(err)
			return nil
		}
		h.API = &apiRemote{c: rpc.NewClient(aconn)}
	}
	if a.UsersID != 0 {
		uconn, err := s.broker.Dial(a.UsersID)
		if err != nil {
			*out = toRPC(err)
			return nil
		}
		h.Users = &userRemote{c: rpc.NewClient(uconn)}
	}
	*out = toRPC(s.m.Starter.Start(context.Background(), h))
	return nil
}

// remoteStore is the agent's Store seen from the module.
type remoteStore struct{ c *rpc.Client }

// StoreListReply is the RPC reply of Store.List.
type StoreListReply struct {
	Records map[string][]byte
	Err     RPCError
}

// StorePutArgs are the RPC arguments of Store.Put and Store.Delete.
type StorePutArgs struct {
	Key   string
	Value []byte
}

// StoreGetReply is the RPC reply of Store.Get and Store.Take.
type StoreGetReply struct {
	Value []byte
	OK    bool
	Err   RPCError
}

// StoreBoolReply is the RPC reply of Store.PutIfAbsent.
type StoreBoolReply struct {
	OK  bool
	Err RPCError
}

// StoreStampReply is the RPC reply of Store.Stamp.
type StoreStampReply struct {
	Stamp string
	Err   RPCError
}

func (r *remoteStore) List(context.Context) (map[string][]byte, error) {
	var out StoreListReply
	if err := r.c.Call("Plugin.List", struct{}{}, &out); err != nil {
		return nil, err
	}
	return out.Records, out.Err.err()
}

func (r *remoteStore) Put(_ context.Context, key string, value []byte) error {
	var out RPCError
	if err := r.c.Call("Plugin.Put", StorePutArgs{Key: key, Value: value}, &out); err != nil {
		return err
	}
	return out.err()
}

func (r *remoteStore) Delete(_ context.Context, key string) error {
	var out RPCError
	if err := r.c.Call("Plugin.Delete", StorePutArgs{Key: key}, &out); err != nil {
		return err
	}
	return out.err()
}

func isMissingRPCMethod(err error) bool {
	return err != nil && strings.Contains(err.Error(), "can't find method")
}

func (r *remoteStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	var out StoreGetReply
	if err := r.c.Call("Plugin.Get", StorePutArgs{Key: key}, &out); err != nil {
		if isMissingRPCMethod(err) {
			all, lerr := r.List(ctx)
			if lerr != nil {
				return nil, false, lerr
			}
			v, ok := all[key]
			return v, ok, nil
		}
		return nil, false, err
	}
	return out.Value, out.OK, out.Err.err()
}

func (r *remoteStore) PutIfAbsent(ctx context.Context, key string, value []byte) (bool, error) {
	var out StoreBoolReply
	if err := r.c.Call("Plugin.PutIfAbsent", StorePutArgs{Key: key, Value: value}, &out); err != nil {
		if isMissingRPCMethod(err) {
			all, lerr := r.List(ctx)
			if lerr != nil {
				return false, lerr
			}
			if _, exists := all[key]; exists {
				return false, nil
			}
			return true, r.Put(ctx, key, value)
		}
		return false, err
	}
	return out.OK, out.Err.err()
}

func (r *remoteStore) Take(ctx context.Context, key string) ([]byte, bool, error) {
	var out StoreGetReply
	if err := r.c.Call("Plugin.Take", StorePutArgs{Key: key}, &out); err != nil {
		if isMissingRPCMethod(err) {
			all, lerr := r.List(ctx)
			if lerr != nil {
				return nil, false, lerr
			}
			v, ok := all[key]
			if !ok {
				return nil, false, nil
			}
			if derr := r.Delete(ctx, key); derr != nil {
				return nil, false, derr
			}
			return v, true, nil
		}
		return nil, false, err
	}
	return out.Value, out.OK, out.Err.err()
}

func (r *remoteStore) Stamp(context.Context) (string, error) {
	var out StoreStampReply
	if err := r.c.Call("Plugin.Stamp", struct{}{}, &out); err != nil {
		if isMissingRPCMethod(err) {
			return "", nil
		}
		return "", err
	}
	return out.Stamp, out.Err.err()
}

// StoreServer serves a module's Store to it (the agent side).
type StoreServer struct{ S ext.Store }

func (s *StoreServer) List(_ struct{}, out *StoreListReply) error {
	recs, err := s.S.List(context.Background())
	out.Records, out.Err = recs, toRPC(err)
	return nil
}

func (s *StoreServer) Put(a StorePutArgs, out *RPCError) error {
	*out = toRPC(s.S.Put(context.Background(), a.Key, a.Value))
	return nil
}

func (s *StoreServer) Delete(a StorePutArgs, out *RPCError) error {
	*out = toRPC(s.S.Delete(context.Background(), a.Key))
	return nil
}

func (s *StoreServer) Get(a StorePutArgs, out *StoreGetReply) error {
	if aStore, ok := s.S.(ext.AtomicStore); ok {
		v, found, err := aStore.Get(context.Background(), a.Key)
		out.Value, out.OK, out.Err = v, found, toRPC(err)
		return nil
	}
	recs, err := s.S.List(context.Background())
	if err != nil {
		out.Err = toRPC(err)
		return nil
	}
	v, found := recs[a.Key]
	out.Value, out.OK = v, found
	return nil
}

func (s *StoreServer) PutIfAbsent(a StorePutArgs, out *StoreBoolReply) error {
	if aStore, ok := s.S.(ext.AtomicStore); ok {
		okPut, err := aStore.PutIfAbsent(context.Background(), a.Key, a.Value)
		out.OK, out.Err = okPut, toRPC(err)
		return nil
	}
	recs, err := s.S.List(context.Background())
	if err != nil {
		out.Err = toRPC(err)
		return nil
	}
	if _, exists := recs[a.Key]; exists {
		return nil
	}
	if err := s.S.Put(context.Background(), a.Key, a.Value); err != nil {
		out.Err = toRPC(err)
		return nil
	}
	out.OK = true
	return nil
}

func (s *StoreServer) Take(a StorePutArgs, out *StoreGetReply) error {
	if aStore, ok := s.S.(ext.AtomicStore); ok {
		v, found, err := aStore.Take(context.Background(), a.Key)
		out.Value, out.OK, out.Err = v, found, toRPC(err)
		return nil
	}
	recs, err := s.S.List(context.Background())
	if err != nil {
		out.Err = toRPC(err)
		return nil
	}
	v, found := recs[a.Key]
	if !found {
		return nil
	}
	if err := s.S.Delete(context.Background(), a.Key); err != nil {
		out.Err = toRPC(err)
		return nil
	}
	out.Value, out.OK = v, true
	return nil
}

type stampProvider interface {
	Stamp(context.Context) (string, error)
}

func (s *StoreServer) Stamp(_ struct{}, out *StoreStampReply) error {
	if sp, ok := s.S.(stampProvider); ok {
		st, err := sp.Stamp(context.Background())
		out.Stamp, out.Err = st, toRPC(err)
	}
	return nil
}

func (s *rpcServer) Authenticate(c ext.Credentials, out *AuthenticateReply) error {
	if s.m.Authenticator == nil {
		out.Err = toRPC(ext.ErrUnauthenticated)
		return nil
	}
	p, err := s.m.Authenticator.Authenticate(context.Background(), c)
	out.Principal, out.Err = p, toRPC(err)
	return nil
}

func (s *rpcServer) passwordChanger() ext.PasswordChanger {
	pc, _ := s.m.Authenticator.(ext.PasswordChanger)
	return pc
}

func (s *rpcServer) branchExtendPolicy() ext.BranchExtendPolicy {
	ep, _ := s.m.BranchPolicy.(ext.BranchExtendPolicy)
	return ep
}

func (s *rpcServer) branchTTLCap() ext.BranchTTLCap {
	tc, _ := s.m.BranchPolicy.(ext.BranchTTLCap)
	return tc
}

// BranchTTLCapReply is the RPC result of MaxBranchTTL.
type BranchTTLCapReply struct {
	TTL    time.Duration
	Capped bool
}

// ResolvePrincipal resolves a Principal via the module's PrincipalResolver.
func (s *rpcServer) ResolvePrincipal(p ext.Principal, out *AuthenticateReply) error {
	if s.m.PrincipalResolver == nil {
		out.Principal = p
		return nil
	}
	next, err := s.m.PrincipalResolver.ResolvePrincipal(context.Background(), p)
	out.Principal, out.Err = next, toRPC(err)
	return nil
}

// ChangePasswordArgs are the RPC arguments of ChangePassword.
type ChangePasswordArgs struct {
	Principal     ext.Principal
	Current, Next string
}

func (s *rpcServer) ChangePassword(a ChangePasswordArgs, out *RPCError) error {
	pc := s.passwordChanger()
	if pc == nil {
		*out = toRPC(ext.ErrUnauthenticated)
		return nil
	}
	*out = toRPC(pc.ChangePassword(context.Background(), a.Principal, a.Current, a.Next))
	return nil
}

// BranchArgs are the RPC arguments of CheckBranch and SharesBranches.
type BranchArgs struct {
	Principal ext.Principal
	Request   ext.BranchRequest
	Owner     string
}

func (s *rpcServer) CheckBranch(a BranchArgs, out *RPCError) error {
	if s.m.BranchPolicy != nil {
		*out = toRPC(s.m.BranchPolicy.CheckBranch(context.Background(), a.Principal, a.Request))
	}
	return nil
}

func (s *rpcServer) SharesBranches(a BranchArgs, out *bool) error {
	*out = s.m.BranchPolicy != nil && s.m.BranchPolicy.SharesBranches(context.Background(), a.Principal, a.Owner)
	return nil
}

// CheckExtend runs CheckExtend when the module's BranchPolicy implements BranchExtendPolicy.
func (s *rpcServer) CheckExtend(a BranchArgs, out *RPCError) error {
	if ep := s.branchExtendPolicy(); ep != nil {
		*out = toRPC(ep.CheckExtend(context.Background(), a.Principal, a.Request))
	}
	return nil
}

// MaxBranchTTL runs MaxBranchTTL when the module's BranchPolicy implements BranchTTLCap.
func (s *rpcServer) MaxBranchTTL(a BranchArgs, out *BranchTTLCapReply) error {
	if tc := s.branchTTLCap(); tc != nil {
		out.TTL, out.Capped = tc.MaxBranchTTL(context.Background(), a.Principal, a.Request.Base)
	}
	return nil
}

func (s *rpcServer) Authorize(a AuthorizeArgs, out *RPCError) error {
	if s.m.Authorizer == nil {
		return nil
	}
	*out = toRPC(s.m.Authorizer.Authorize(context.Background(), a.Principal, a.Action, a.Resource))
	return nil
}

func (s *rpcServer) Record(e ext.Event, out *RPCError) error {
	if s.m.AuditSink == nil {
		return nil
	}
	*out = toRPC(s.m.AuditSink.Record(context.Background(), e))
	return nil
}

func (s *rpcServer) Configure(values map[string]string, out *RPCError) error {
	if s.m.Configurable == nil {
		return nil
	}
	*out = toRPC(s.m.Configurable.Configure(context.Background(), values))
	return nil
}

func (s *rpcServer) Route(c ext.RouteConfig, out *RPCError) error {
	if s.m.Router == nil {
		return nil
	}
	*out = toRPC(s.m.Router.Route(context.Background(), c))
	return nil
}

// MaskReply is the RPC reply of Mask and PrepareMask.
type MaskReply struct {
	Text string
	Err  RPCError
}

// MaskRecordArgs are MaskRecorded's arguments.
type MaskRecordArgs struct {
	Plan     ext.MaskPlan
	Snapshot string
}

func (s *rpcServer) Mask(j ext.MaskJob, out *MaskReply) error {
	if s.m.Masker == nil {
		out.Err = toRPC(errors.New("this module is not a masker"))
		return nil
	}
	log, err := s.m.Masker.Mask(context.Background(), j)
	out.Text, out.Err = log, toRPC(err)
	return nil
}

func (s *rpcServer) PrepareMask(p ext.MaskPlan, out *MaskReply) error {
	out.Text = p.Rules
	if s.m.MaskPolicy != nil {
		rules, err := s.m.MaskPolicy.PrepareMask(context.Background(), p)
		out.Text, out.Err = rules, toRPC(err)
	}
	return nil
}

func (s *rpcServer) VerifyMask(p ext.MaskPlan, out *RPCError) error {
	if s.m.MaskPolicy != nil {
		*out = toRPC(s.m.MaskPolicy.VerifyMask(context.Background(), p))
	}
	return nil
}

func (s *rpcServer) MaskRecorded(a MaskRecordArgs, out *RPCError) error {
	if s.m.MaskPolicy != nil {
		*out = toRPC(s.m.MaskPolicy.MaskRecorded(context.Background(), a.Plan, a.Snapshot))
	}
	return nil
}

func (r *Remote) Mask(ctx context.Context, j ext.MaskJob) (string, error) {
	var out MaskReply
	if err := r.call(ctx, "Plugin.Mask", j, &out); err != nil {
		return "", err
	}
	return out.Text, out.Err.err()
}

func (r *Remote) PrepareMask(ctx context.Context, p ext.MaskPlan) (string, error) {
	var out MaskReply
	if err := r.call(ctx, "Plugin.PrepareMask", p, &out); err != nil {
		return "", err
	}
	return out.Text, out.Err.err()
}

func (r *Remote) VerifyMask(ctx context.Context, p ext.MaskPlan) error {
	var out RPCError
	if err := r.call(ctx, "Plugin.VerifyMask", p, &out); err != nil {
		return err
	}
	return out.err()
}

func (r *Remote) MaskRecorded(ctx context.Context, p ext.MaskPlan, snapshot string) error {
	var out RPCError
	if err := r.call(ctx, "Plugin.MaskRecorded", MaskRecordArgs{Plan: p, Snapshot: snapshot}, &out); err != nil {
		return err
	}
	return out.err()
}

// AfterRefreshArgs are AfterRefresh's arguments.
type AfterRefreshArgs struct{ Base, Snapshot string }

// AfterRefreshReply is the RPC reply of AfterRefresh.
type AfterRefreshReply struct {
	Runs []ext.MaskRun
	Err  RPCError
}

func (s *rpcServer) AfterRefresh(a AfterRefreshArgs, out *AfterRefreshReply) error {
	if s.m.RefreshFollower != nil {
		runs, err := s.m.RefreshFollower.AfterRefresh(context.Background(), a.Base, a.Snapshot)
		out.Runs, out.Err = runs, toRPC(err)
	}
	return nil
}

func (r *Remote) AfterRefresh(ctx context.Context, base, snapshot string) ([]ext.MaskRun, error) {
	var out AfterRefreshReply
	if err := r.call(ctx, "Plugin.AfterRefresh", AfterRefreshArgs{Base: base, Snapshot: snapshot}, &out); err != nil {
		return nil, err
	}
	return out.Runs, out.Err.err()
}

// StorageCall is one storage operation over RPC.
type StorageCall struct {
	Op, Dataset, Snapshot, Target string
	Props                         map[string]string
}

// StorageReply is its result.
type StorageReply struct {
	Exists   bool
	Info     ext.DatasetInfo
	Datasets []string
	Err      RPCError
}

func (s *rpcServer) Storage(c StorageCall, out *StorageReply) error {
	st, ctx := s.m.Storage, context.Background()
	if st == nil {
		out.Err = toRPC(errors.New("this module provides no storage"))
		return nil
	}
	var err error
	switch c.Op {
	case "create":
		err = st.Create(ctx, c.Dataset, c.Props)
	case "snapshot":
		err = st.Snapshot(ctx, c.Dataset, c.Snapshot)
	case "clone":
		err = st.Clone(ctx, c.Dataset, c.Snapshot, c.Target)
	case "rollback":
		err = st.Rollback(ctx, c.Dataset, c.Snapshot)
	case "destroy":
		err = st.Destroy(ctx, c.Dataset)
	case "destroy-snapshot":
		err = st.DestroySnapshot(ctx, c.Dataset, c.Snapshot)
	case "exists":
		out.Exists, err = st.Exists(ctx, c.Dataset)
	case "info":
		out.Info, err = st.Info(ctx, c.Dataset)
	case "mounted":
		out.Datasets, err = st.Mounted(ctx, c.Dataset)
	case "release":
		err = st.Release(ctx, c.Dataset)
	default:
		err = fmt.Errorf("unknown storage operation %q", c.Op)
	}
	out.Err = toRPC(err)
	return nil
}

// storageRemote is a module's Storage seen from the agent.
type storageRemote struct{ r *Remote }

func (s storageRemote) call(ctx context.Context, c StorageCall) (StorageReply, error) {
	var out StorageReply
	if err := s.r.call(ctx, "Plugin.Storage", c, &out); err != nil {
		return out, err
	}
	return out, out.Err.err()
}

func (s storageRemote) do(ctx context.Context, c StorageCall) error { _, err := s.call(ctx, c); return err }

func (s storageRemote) Create(ctx context.Context, ds string, props map[string]string) error {
	return s.do(ctx, StorageCall{Op: "create", Dataset: ds, Props: props})
}
func (s storageRemote) Snapshot(ctx context.Context, ds, snap string) error {
	return s.do(ctx, StorageCall{Op: "snapshot", Dataset: ds, Snapshot: snap})
}
func (s storageRemote) Clone(ctx context.Context, ds, snap, target string) error {
	return s.do(ctx, StorageCall{Op: "clone", Dataset: ds, Snapshot: snap, Target: target})
}
func (s storageRemote) Rollback(ctx context.Context, ds, snap string) error {
	return s.do(ctx, StorageCall{Op: "rollback", Dataset: ds, Snapshot: snap})
}
func (s storageRemote) Destroy(ctx context.Context, ds string) error {
	return s.do(ctx, StorageCall{Op: "destroy", Dataset: ds})
}
func (s storageRemote) DestroySnapshot(ctx context.Context, ds, snap string) error {
	return s.do(ctx, StorageCall{Op: "destroy-snapshot", Dataset: ds, Snapshot: snap})
}
func (s storageRemote) Exists(ctx context.Context, ds string) (bool, error) {
	out, err := s.call(ctx, StorageCall{Op: "exists", Dataset: ds})
	return out.Exists, err
}
func (s storageRemote) Info(ctx context.Context, ds string) (ext.DatasetInfo, error) {
	out, err := s.call(ctx, StorageCall{Op: "info", Dataset: ds})
	return out.Info, err
}
func (s storageRemote) Mounted(ctx context.Context, parent string) ([]string, error) {
	out, err := s.call(ctx, StorageCall{Op: "mounted", Dataset: parent})
	return out.Datasets, err
}
func (s storageRemote) Release(ctx context.Context, ds string) error {
	return s.do(ctx, StorageCall{Op: "release", Dataset: ds})
}

// Remote is a module seen from the agent. It implements every port; Info
// says which ones the module really provides.
type Remote struct {
	c         *rpc.Client
	broker    *goplugin.MuxBroker
	mu        sync.Mutex
	infoKnown bool
	streams   HostStreamMask
	// downUntil: until then the sign-in and authorization calls fail at once
	// (the module did not answer within AuthTimeout).
	downUntil time.Time
}

func withDefaultDeadline(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); !ok && d > 0 {
		return context.WithTimeout(ctx, d)
	}
	return ctx, func() {}
}

// authCall is call for the sign-in and authorization path: bounded by
// AuthTimeout when the caller set no deadline, and failing at once for
// authDownFor after the module did not answer in time.
func (r *Remote) authCall(ctx context.Context, method string, args, reply any) error {
	r.mu.Lock()
	down := time.Now().Before(r.downUntil)
	r.mu.Unlock()
	if down {
		return errors.New("the module did not answer in time a moment ago; not asked again yet")
	}
	_, callerSetDeadline := ctx.Deadline()
	cctx, cancel := withDefaultDeadline(ctx, AuthTimeout)
	defer cancel()
	err := r.call(cctx, method, args, reply)
	if errors.Is(err, context.DeadlineExceeded) && !callerSetDeadline && ctx.Err() == nil {
		r.mu.Lock()
		r.downUntil = time.Now().Add(authDownFor)
		r.mu.Unlock()
	}
	return err
}

func (r *Remote) call(ctx context.Context, method string, args, reply any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := r.c.Go(method, args, reply, make(chan *rpc.Call, 1)).Done
	select {
	case c := <-done:
		return c.Error
	case <-ctx.Done():
		return ctx.Err()
	}
}

func acceptAndServe(b *goplugin.MuxBroker, id uint32, v any) {
	conn, err := b.Accept(id)
	if err != nil {
		return
	}
	srv := rpc.NewServer()
	if err := srv.RegisterName("Plugin", v); err != nil {
		_ = conn.Close()
		return
	}
	srv.ServeConn(conn)
}

func (r *Remote) hostStreams(ctx context.Context) (HostStreamMask, error) {
	r.mu.Lock()
	known, streams := r.infoKnown, r.streams
	r.mu.Unlock()
	if !known {
		info, err := r.infoContext(ctx)
		if err != nil {
			return 0, err
		}
		streams = info.HostStreams
	}
	if streams == 0 {
		return legacyHostStreams, nil
	}
	return streams, nil
}

// Serve passes a request to the module's Handler.
func (r *Remote) Serve(ctx context.Context, req ext.Request) (ext.Response, error) {
	var out ServeReply
	if err := r.call(ctx, "Plugin.Serve", req, &out); err != nil {
		return ext.Response{}, err
	}
	return out.Response, out.Err.err()
}

// Start gives the module its host; the agent serves only the brokered host
// services the module supports so older modules never wait on unused streams.
func (r *Remote) Start(ctx context.Context, h ext.Host) error {
	ctx, cancel := withDefaultDeadline(ctx, ControlTimeout)
	defer cancel()
	streams, err := r.hostStreams(ctx)
	if err != nil {
		return err
	}
	id := r.broker.NextId()
	go acceptAndServe(r.broker, id, &StoreServer{S: h.Store})
	args := StartArgs{Node: h.Node, DataDir: h.DataDir, StoreID: id}
	if h.Branches != nil && streams&hostStreamBranches != 0 {
		args.BranchesID = r.broker.NextId()
		go acceptAndServe(r.broker, args.BranchesID, &BranchHostServer{H: h.Branches})
	}
	if h.API != nil && streams&hostStreamAPI != 0 {
		args.APIID = r.broker.NextId()
		go acceptAndServe(r.broker, args.APIID, &APIServer{A: h.API})
	}
	if h.Users != nil && streams&hostStreamUsers != 0 {
		args.UsersID = r.broker.NextId()
		go acceptAndServe(r.broker, args.UsersID, &UserHostServer{U: h.Users})
	}
	var out RPCError
	if err := r.call(ctx, "Plugin.Start", args, &out); err != nil {
		return err
	}
	return out.err()
}

func (r *Remote) infoContext(ctx context.Context) (Info, error) {
	ctx, cancel := withDefaultDeadline(ctx, ControlTimeout)
	defer cancel()
	var out Info
	err := r.call(ctx, "Plugin.Info", struct{}{}, &out)
	if err == nil {
		r.mu.Lock()
		r.streams = out.HostStreams
		r.infoKnown = true
		r.mu.Unlock()
	}
	return out, err
}

// Info asks the module what it is.
func (r *Remote) Info() (Info, error) {
	return r.infoContext(context.Background())
}

func (r *Remote) Authenticate(ctx context.Context, c ext.Credentials) (ext.Principal, error) {
	var out AuthenticateReply
	if err := r.authCall(ctx, "Plugin.Authenticate", c, &out); err != nil {
		return ext.Principal{}, err
	}
	return out.Principal, out.Err.err()
}

// passwordRemote is a remote Authenticator whose users change passwords.
type passwordRemote struct{ *Remote }

func (r passwordRemote) ChangePassword(ctx context.Context, p ext.Principal, current, next string) error {
	var out RPCError
	if err := r.call(ctx, "Plugin.ChangePassword", ChangePasswordArgs{Principal: p, Current: current, Next: next}, &out); err != nil {
		return err
	}
	return out.err()
}

// ResolvePrincipal implements ext.PrincipalResolver over RPC.
func (r *Remote) ResolvePrincipal(ctx context.Context, p ext.Principal) (ext.Principal, error) {
	var out AuthenticateReply
	if err := r.authCall(ctx, "Plugin.ResolvePrincipal", p, &out); err != nil {
		return ext.Principal{}, err
	}
	return out.Principal, out.Err.err()
}

// CheckBranch implements ext.BranchPolicy for a module that has one.
func (r *Remote) CheckBranch(ctx context.Context, p ext.Principal, req ext.BranchRequest) error {
	var out RPCError
	if err := r.call(ctx, "Plugin.CheckBranch", BranchArgs{Principal: p, Request: req}, &out); err != nil {
		return err
	}
	return out.err()
}

// SharesBranches implements ext.BranchPolicy.
func (r *Remote) SharesBranches(ctx context.Context, p ext.Principal, owner string) bool {
	var out bool
	return r.call(ctx, "Plugin.SharesBranches", BranchArgs{Principal: p, Owner: owner}, &out) == nil && out
}

type extendPolicyRemote struct{ *Remote }

func (r extendPolicyRemote) CheckExtend(ctx context.Context, p ext.Principal, req ext.BranchRequest) error {
	var out RPCError
	if err := r.call(ctx, "Plugin.CheckExtend", BranchArgs{Principal: p, Request: req}, &out); err != nil {
		return err
	}
	return out.err()
}

type ttlCapPolicyRemote struct{ *Remote }

func (r ttlCapPolicyRemote) MaxBranchTTL(ctx context.Context, p ext.Principal, base string) (time.Duration, bool) {
	var out BranchTTLCapReply
	if err := r.call(ctx, "Plugin.MaxBranchTTL", BranchArgs{Principal: p, Request: ext.BranchRequest{Base: base}}, &out); err != nil {
		return 0, false
	}
	return out.TTL, out.Capped
}

func remoteBranchPolicy(r *Remote, info Info) ext.BranchPolicy {
	switch {
	case info.BranchExtendPolicy && info.BranchTTLCap:
		return fullPolicyRemote{extendPolicyRemote{r}, ttlCapPolicyRemote{r}}
	case info.BranchExtendPolicy:
		return extendPolicyRemote{r}
	case info.BranchTTLCap:
		return ttlCapPolicyRemote{r}
	default:
		return r
	}
}

type fullPolicyRemote struct {
	extendPolicyRemote
	ttlCapPolicyRemote
}

func (r fullPolicyRemote) CheckBranch(ctx context.Context, p ext.Principal, req ext.BranchRequest) error {
	return r.extendPolicyRemote.CheckBranch(ctx, p, req)
}

func (r fullPolicyRemote) SharesBranches(ctx context.Context, p ext.Principal, owner string) bool {
	return r.extendPolicyRemote.SharesBranches(ctx, p, owner)
}

func (r *Remote) Authorize(ctx context.Context, p ext.Principal, action string, res ext.Resource) error {
	var out RPCError
	if err := r.authCall(ctx, "Plugin.Authorize", AuthorizeArgs{Principal: p, Action: action, Resource: res}, &out); err != nil {
		return err
	}
	return out.err()
}

func (r *Remote) Record(ctx context.Context, e ext.Event) error {
	var out RPCError
	if err := r.call(ctx, "Plugin.Record", e, &out); err != nil {
		return err
	}
	return out.err()
}

func (r *Remote) Configure(ctx context.Context, values map[string]string) error {
	ctx, cancel := withDefaultDeadline(ctx, ControlTimeout)
	defer cancel()
	var out RPCError
	if err := r.call(ctx, "Plugin.Configure", values, &out); err != nil {
		return err
	}
	return out.err()
}

func (r *Remote) Route(ctx context.Context, c ext.RouteConfig) error {
	var out RPCError
	if err := r.call(ctx, "Plugin.Route", c, &out); err != nil {
		return err
	}
	return out.err()
}

// LoadError records a failure to validate or start a single module binary.
// Name is the directory entry basename (matching Info.Name for standard
// module binaries when Info could not be read).
type LoadError struct {
	Name string
	Path string
	Err  error
}

func (e *LoadError) Error() string { return fmt.Sprintf("module %s: %v", e.Path, e.Err) }
func (e *LoadError) Unwrap() error { return e.Err }

// Loaded is a running module.
type Loaded struct {
	Path   string
	Info   Info
	Module ext.Module
	// Privilege is the account the process runs as: what its manifest names,
	// or root for a module without one.
	Privilege ext.Privilege
	// Cred is the service account's credential for a module run as it; nil
	// for a module run as root.
	Cred *syscall.Credential
	// Legacy: the module has no manifest, so it runs as root for compatibility.
	Legacy bool
	client *goplugin.Client
}

// Close stops the module process.
func (l *Loaded) Close() { l.client.Kill() }

// ErrUntrusted is returned for a module file or directory that the agent must
// not execute: relative or traversal path, not owned by root, writable by
// group or others, a symbolic link, special mode bits, missing owner execute
// permission, or not the expected file type.
var ErrUntrusted = errors.New("module file is not trusted")

func fileOwner(fi fs.FileInfo) (uint32, bool) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Uid, true
	}
	return 0, false
}

type loader struct {
	trustRoot string
	ownerOf   func(fs.FileInfo) (uint32, bool)
	// serviceCred resolves the account of a service module (default: look it
	// up).
	serviceCred func(user string) (*syscall.Credential, error)
	// prepareDir makes the directory of a module that runs as an unprivileged
	// account, owned by it, before the module's process starts.
	prepareDir func(name string, cred *syscall.Credential) error
}

func (l loader) owner(fi fs.FileInfo) (uint32, bool) {
	if l.ownerOf != nil {
		return l.ownerOf(fi)
	}
	return fileOwner(fi)
}

func classifyOpenErr(path string, err error) error {
	switch {
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.EMLINK):
		return fmt.Errorf("%w: %s is a symbolic link: %w", ErrUntrusted, path, err)
	case errors.Is(err, syscall.ENOTDIR):
		return fmt.Errorf("%w: %s is not a directory: %w", ErrUntrusted, path, err)
	case errors.Is(err, syscall.ENXIO), errors.Is(err, syscall.EOPNOTSUPP):
		return fmt.Errorf("%w: %s is not a regular file: %w", ErrUntrusted, path, err)
	default:
		return err
	}
}

func (l loader) checkTrustInfo(path string, fi fs.FileInfo, wantDir bool) error {
	return l.checkTrustFile(path, fi, wantDir, !wantDir)
}

// checkTrustFile checks type, mode bits and owner; wantExec asks for the
// owner-execute bit (a binary, not a manifest).
func (l loader) checkTrustFile(path string, fi fs.FileInfo, wantDir, wantExec bool) error {
	mode := fi.Mode()
	if wantDir {
		if !mode.IsDir() {
			return fmt.Errorf("%w: %s is not a directory", ErrUntrusted, path)
		}
	} else if !mode.IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrUntrusted, path)
	}
	special := fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	if wantDir {
		special = fs.ModeSetuid | fs.ModeSticky
	}
	if mode&special != 0 {
		return fmt.Errorf("%w: %s has unsafe mode bits (%s)", ErrUntrusted, path, mode)
	}
	if uid, ok := l.owner(fi); !ok || uid != 0 {
		return fmt.Errorf("%w: %s is not owned by root", ErrUntrusted, path)
	}
	perm := mode.Perm()
	if perm&0o022 != 0 {
		return fmt.Errorf("%w: %s is writable by group or others (%04o)", ErrUntrusted, path, perm)
	}
	if wantExec && perm&0o100 == 0 {
		return fmt.Errorf("%w: %s is not executable by owner (%04o)", ErrUntrusted, path, perm)
	}
	return nil
}

// openTrustedDir walks from trustRoot (default "/") to dir one path component
// at a time using openat(O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC), verifying
// every ancestor directory and dir itself so no unprivileged user can swap a
// directory or binary along the path.
func (l loader) openTrustedDir(dir string) (*os.File, string, error) {
	if !filepath.IsAbs(dir) {
		return nil, "", fmt.Errorf("%w: %s must be an absolute path", ErrUntrusted, dir)
	}
	for _, seg := range strings.Split(dir, string(os.PathSeparator)) {
		if seg == ".." {
			return nil, "", fmt.Errorf("%w: %s must not contain '..'", ErrUntrusted, dir)
		}
	}
	cleanDir := filepath.Clean(dir)
	root := l.trustRoot
	if root == "" {
		root = string(os.PathSeparator)
	}
	root = filepath.Clean(root)
	rel, err := filepath.Rel(root, cleanDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil, "", fmt.Errorf("%w: %s is outside trust root %s", ErrUntrusted, cleanDir, root)
	}
	df, err := os.OpenFile(root, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", classifyOpenErr(root, err)
	}
	fi, err := df.Stat()
	if err == nil {
		err = l.checkTrustInfo(root, fi, true)
	}
	if err != nil {
		_ = df.Close()
		return nil, "", err
	}
	if rel == "." {
		return df, cleanDir, nil
	}
	cur := root
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		cur = filepath.Join(cur, part)
		childFD, err := unix.Openat(int(df.Fd()), part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		_ = df.Close()
		if err != nil {
			return nil, "", classifyOpenErr(cur, &os.PathError{Op: "open", Path: cur, Err: err})
		}
		df = os.NewFile(uintptr(childFD), cur)
		fi, err := df.Stat()
		if err == nil {
			err = l.checkTrustInfo(cur, fi, true)
		}
		if err != nil {
			_ = df.Close()
			return nil, "", err
		}
	}
	return df, cleanDir, nil
}

// Load starts every trusted module binary in dir (sorted by name). Because a
// module runs as the agent (root), dir must be an absolute path without ".."
// segments, every directory from "/" through dir must be a real directory
// owned by root without group/other write or setuid/sticky bits, and each
// executable must be a root-owned regular file with owner-execute permission,
// no group/other write, no setuid/setgid/sticky bits, and not a symbolic link.
// Each module process runs with working directory "/" and a minimal explicit
// environment (PATH=/usr/sbin:/usr/bin:/sbin:/bin); the agent's host
// environment is not inherited. A missing dir means no modules.
//
// The account a module runs as comes from its manifest, <binary>.module.json
// next to it (root-owned, not writable by others, not a link):
// {"privilege":"service"} runs it as its own account, ServiceUserPrefix + its
// name, with no supplementary groups,
// {"privilege":"root"} as the agent. A module without a manifest runs as root
// for compatibility, with a warning. An invalid manifest, or a service account
// that cannot be used, stops that module from starting: it is never run as
// root instead.
func Load(dir string, log *slog.Logger) ([]*Loaded, error) {
	return (loader{}).load(dir, log)
}

// Options are what the agent supplies to LoadWith.
type Options struct {
	// ServiceCred resolves the account of a module declared service or isolated
	// (the agent creates an isolated module's account first). Default: look the
	// account up.
	ServiceCred func(user string) (*syscall.Credential, error)
	// PrepareDir makes the directory of a module that runs as an unprivileged
	// account (named by its binary) owned by cred, before the module's process
	// starts: while it runs, it could race the change. A module for which it
	// fails is not started. Default: nothing.
	PrepareDir func(name string, cred *syscall.Credential) error
}

// LoadWith is Load with the agent's hooks.
func LoadWith(dir string, log *slog.Logger, o Options) ([]*Loaded, error) {
	return (loader{serviceCred: o.ServiceCred, prepareDir: o.PrepareDir}).load(dir, log)
}

func (l loader) load(dir string, log *slog.Logger) ([]*Loaded, error) {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if dir == "" {
		return nil, nil
	}
	df, cleanDir, err := l.openTrustedDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		if errors.Is(err, ErrUntrusted) {
			log.Warn("refusing untrusted module directory", "dir", dir, "err", err)
		}
		return nil, err
	}
	defer df.Close()
	entries, err := df.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	type candidate struct {
		name   string
		path   string
		priv   ext.Privilege
		legacy bool
		cred   *syscall.Credential
		mod    *Loaded
		err    error
	}
	var candidates []candidate
	var errs []error
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(cleanDir, name)
		if e.Type()&(fs.ModeSocket|fs.ModeDevice|fs.ModeCharDevice) != 0 {
			err := fmt.Errorf("%w: %s is not a regular file", ErrUntrusted, path)
			log.Warn("skipping untrusted module", "path", path, "err", err)
			errs = append(errs, &LoadError{Name: name, Path: path, Err: err})
			continue
		}
		fd, err := unix.Openat(int(df.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			err = classifyOpenErr(path, err)
			if errors.Is(err, ErrUntrusted) {
				log.Warn("skipping untrusted module", "path", path, "err", err)
			} else {
				log.Warn("skipping unreadable module", "path", path, "err", err)
			}
			errs = append(errs, &LoadError{Name: name, Path: path, Err: err})
			continue
		}
		f := os.NewFile(uintptr(fd), path)
		info, statErr := f.Stat()
		_ = f.Close()
		if statErr != nil {
			errs = append(errs, &LoadError{Name: name, Path: path, Err: statErr})
			continue
		}
		if info.Mode().IsDir() || (info.Mode().IsRegular() && info.Mode().Perm()&0o111 == 0) {
			continue
		}
		if err := l.checkTrustInfo(path, info, false); err != nil {
			log.Warn("skipping untrusted module", "path", path, "err", err)
			errs = append(errs, &LoadError{Name: name, Path: path, Err: err})
			continue
		}
		c := candidate{name: name, path: path, priv: ext.PrivilegeRoot}
		declared := false
		if prev, ok, err := l.readPrivilege(df, cleanDir, name); err != nil {
			log.Warn("skipping module with an unusable privilege manifest", "path", path, "err", err)
			errs = append(errs, &LoadError{Name: name, Path: path, Err: err})
			continue
		} else if ok {
			c.priv, declared = prev, true
		}
		c.legacy = !declared
		if c.priv != ext.PrivilegeRoot {
			cred, err := l.credentialFor(c.priv, name, info.Mode().Perm())
			if err != nil {
				log.Warn("skipping module", "path", path, "err", err)
				errs = append(errs, &LoadError{Name: name, Path: path, Err: err})
				continue
			}
			if l.prepareDir != nil {
				if err := l.prepareDir(name, cred); err != nil {
					err = fmt.Errorf("module %s: preparing its directory: %w", name, err)
					log.Warn("skipping module", "path", path, "err", err)
					errs = append(errs, &LoadError{Name: name, Path: path, Err: err})
					continue
				}
			}
			c.cred = cred
		}
		candidates = append(candidates, c)
	}
	var wg sync.WaitGroup
	for i := range candidates {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := &candidates[i]
			c.mod, c.err = start(c.path, c.priv, c.cred, c.legacy)
		}(i)
	}
	wg.Wait()
	var out []*Loaded
	owner := map[string]string{} // module name -> the binary that has it
	for _, c := range candidates {
		if c.err != nil {
			errs = append(errs, &LoadError{Name: c.name, Path: c.path, Err: c.err})
			continue
		}
		// A name is the module's identity: its directory, its settings and its
		// store follow it, so two modules must not share one.
		if first, dup := owner[c.mod.Info.Name]; dup {
			c.mod.Close()
			err := fmt.Errorf("module name %q is already used by %s", c.mod.Info.Name, first)
			log.Warn("skipping module", "path", c.path, "err", err)
			errs = append(errs, &LoadError{Name: c.name, Path: c.path, Err: err})
			continue
		}
		owner[c.mod.Info.Name] = c.path
		log.Info("module loaded", "name", c.mod.Info.Name, "version", c.mod.Info.Version, "path", c.path, "privilege", c.mod.Privilege)
		switch {
		case c.legacy:
			log.Warn("module has no privilege manifest, so it runs as root (kept for compatibility); the package should ship "+c.name+ManifestSuffix,
				"path", c.path, "declares", c.mod.Info.Privilege)
		case c.mod.Info.Privilege.Valid() && c.mod.Info.Privilege.Rank() < c.priv.Rank():
			log.Info("module runs with more privilege than it declares it needs", "path", c.path, "runs_as", c.priv, "declares", c.mod.Info.Privilege)
		}
		out = append(out, c.mod)
	}
	return out, errors.Join(errs...)
}

const defaultModulePATH = "/usr/sbin:/usr/bin:/sbin:/bin"

func start(path string, priv ext.Privilege, cred *syscall.Credential, legacy bool) (*Loaded, error) {
	cmd := exec.Command(path)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=" + defaultModulePATH}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: cred}
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig:  Handshake,
		Plugins:          map[string]goplugin.Plugin{pluginName: &modulePlugin{}},
		Cmd:              cmd,
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolNetRPC},
		StartTimeout:     StartTimeout,
		// go-plugin would add the agent's whole environment (secrets included) to cmd.Env.
		SkipHostEnv: true,
		Logger:      hclog.New(&hclog.LoggerOptions{Output: io.Discard}),
	})
	abort := func(err error) (*Loaded, error) {
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		client.Kill()
		return nil, err
	}
	rpcClient, err := client.Client()
	if err != nil {
		return abort(err)
	}
	raw, err := rpcClient.Dispense(pluginName)
	if err != nil {
		return abort(err)
	}
	remote := raw.(*Remote)
	ctx, cancel := withDefaultDeadline(context.Background(), StartTimeout)
	defer cancel()
	info, err := remote.infoContext(ctx)
	if err != nil {
		return abort(err)
	}
	if info.Privilege != "" && !info.Privilege.Valid() {
		return abort(fmt.Errorf("module declares an unknown privilege %q", info.Privilege))
	}
	if !validModuleName(info.Name) {
		return abort(fmt.Errorf("module name %q cannot be a directory name", info.Name))
	}
	if priv != ext.PrivilegeRoot {
		// The module's directory and account were chosen from its binary's name,
		// which root installed. A name it gave itself could point its directory,
		// which is handed to its account, at another module's.
		if info.Name != filepath.Base(path) {
			return abort(fmt.Errorf("module %q runs as an unprivileged account, so it must be named like its binary %q", info.Name, filepath.Base(path)))
		}
	}
	if priv == ext.PrivilegeService {
		if ports := trustPorts(info); len(ports) > 0 {
			return abort(fmt.Errorf("module %q is declared privilege service, which is the database servers' account and can be reached through a branch login; "+
				"a module with a say in who may do what or what is recorded (%s) must be root or isolated",
				info.Name, strings.Join(ports, ", ")))
		}
	}
	if info.Privilege.Valid() && info.Privilege.Rank() > priv.Rank() {
		return abort(fmt.Errorf("module needs %s (it declares privilege %q) but %s starts it as %q; "+
			"it would fail on the operations that need it. Raise the manifest only for a module you trust with that privilege",
			info.Privilege, info.Privilege, filepath.Base(path)+ManifestSuffix, priv))
	}
	m := ext.Module{Name: info.Name, Version: info.Version, Privilege: info.Privilege}
	if info.Authenticator {
		m.Authenticator = remote
		if info.PasswordChanger {
			m.Authenticator = passwordRemote{remote}
		}
	}
	if info.PrincipalResolver {
		m.PrincipalResolver = remote
	}
	if info.Authorizer {
		m.Authorizer = remote
	}
	if info.Sink {
		m.AuditSink = remote
	}
	if info.Router {
		m.Router, m.Ports = remote, info.Ports
	}
	m.Settings, m.Pages, m.RequiresLicense = info.Settings, info.Pages, info.RequiresLicense
	m.PublicPaths, m.LoginMethods = info.PublicPaths, info.LoginMethods
	if info.BranchPolicy {
		m.BranchPolicy = remoteBranchPolicy(remote, info)
	}
	if info.Configurable {
		m.Configurable = remote
	}
	if info.Handler {
		m.Handler = remote
	}
	if info.Starter {
		m.Starter = remote
	}
	if info.Masker {
		m.Masker = remote
	}
	if info.MaskPolicy {
		m.MaskPolicy = remote
	}
	if info.RefreshFollower {
		m.RefreshFollower = remote
	}
	if info.Storage {
		m.Storage, m.SharedStorage = storageRemote{remote}, info.SharedStorage
	}
	if info.ServerOptioner {
		m.ServerOptioner = remote
	}
	if info.RestoreFinisher {
		m.RestoreFinisher = remote
	}
	return &Loaded{Path: path, Info: info, Module: m, Privilege: priv, Cred: cred, Legacy: legacy, client: client}, nil
}

// validModuleName reports whether a module's name can be a directory name.
func validModuleName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if r == '/' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// trustPorts lists the ports of a module that decide or record trust: whom to
// let in and what to allow, what is audited, and where data lives.
func trustPorts(i Info) []string {
	var out []string
	for _, p := range []struct {
		has  bool
		name string
	}{
		{i.Authenticator, "authenticator"}, {i.PrincipalResolver, "principal resolver"}, {i.Authorizer, "authorizer"},
		{i.Sink, "audit sink"}, {i.BranchPolicy || i.BranchExtendPolicy || i.BranchTTLCap, "branch policy"},
		{i.MaskPolicy, "mask policy"}, {i.Storage, "storage"},
	} {
		if p.has {
			out = append(out, p.name)
		}
	}
	return out
}
