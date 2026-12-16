// Package tunnel manages ephemeral HTTPS/WebSocket tunnel sessions to branch DB ports.
package tunnel

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext"
)

const (
	// JITUserPrefix identifies short-lived per-tunnel database logins created by the tunnel manager.
	JITUserPrefix = "_t_"
	jitCleanupTimeout = 10 * time.Second
)

var (
	// ErrBranchNotRunning is returned when creating a tunnel to a stopped or unready branch.
	ErrBranchNotRunning = errors.New("branch is not ready for tunneling")
	// ErrLimitExceeded is returned when node or per-user tunnel limits are reached.
	ErrLimitExceeded = errors.New("tunnel limit exceeded")
	// ErrSessionNotFound is returned when a tunnel ID does not exist or already expired.
	ErrSessionNotFound = errors.New("tunnel session not found")
	// ErrTicketUsed is returned when reusing an already-consumed single-use ticket.
	ErrTicketUsed = errors.New("tunnel ticket already used")
	// ErrHandshakeExpired is returned when /connect arrives after handshake_timeout.
	ErrHandshakeExpired = errors.New("tunnel handshake expired")
	// ErrInvalidTicket is returned when the single-use ticket does not match.
	ErrInvalidTicket = errors.New("invalid tunnel ticket")
	// ErrDisabled is returned when the tunnel module is disabled or unavailable.
	ErrDisabled = errors.New("tunnel feature is disabled")
)

// CredentialProvisioner manages ephemeral per-session database accounts on branch servers.
type CredentialProvisioner interface {
	CreateJITUser(ctx context.Context, branch domain.Branch, host, user, password string, expiresAt time.Time) error
	KillUser(ctx context.Context, branch domain.Branch, user string) error
	DropJITUser(ctx context.Context, branch domain.Branch, host, user string) error
	SweepJITUsers(ctx context.Context, branch domain.Branch, prefix string, activeUsers map[string]bool) error
}

// AuditEvent carries structured lifecycle details for tunnel audit sinks.
type AuditEvent struct {
	Action     string
	Principal  ext.Principal
	Branch     string
	Remote     string
	TunnelID   string
	JITUser    string
	Node       string
	DurationMS int64
	BytesTX    int64
	BytesRX    int64
	Reason     string
}

// Config controls tunnel limits and timeouts. Zero values fall back to safe defaults.
type Config struct {
	Enabled          bool
	LocalHost        string
	HandshakeTimeout time.Duration
	IdleTimeout      time.Duration
	MaxTTL           time.Duration
	MaxPerNode       int
	MaxPerUser       int
	MaxStreams       int
	Clock            func() time.Time
	Provisioner      CredentialProvisioner
	OnAudit          func(ctx context.Context, ev AuditEvent)
	Log              *slog.Logger
}

// DefaultConfig returns the Phase 1 default configuration.
func DefaultConfig() Config {
	return Config{
		Enabled:          true,
		LocalHost:        "127.0.0.1",
		HandshakeTimeout: 30 * time.Second,
		IdleTimeout:      10 * time.Minute,
		MaxTTL:           8 * time.Hour,
		MaxPerNode:       100,
		MaxPerUser:       5,
		MaxStreams:       64,
	}
}

func normalizeConfig(cfg Config) Config {
	def := DefaultConfig()
	if strings.TrimSpace(cfg.LocalHost) == "" || cfg.LocalHost == "0.0.0.0" || cfg.LocalHost == "::" {
		cfg.LocalHost = def.LocalHost
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = def.HandshakeTimeout
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = def.IdleTimeout
	}
	if cfg.MaxTTL <= 0 {
		cfg.MaxTTL = def.MaxTTL
	}
	if cfg.MaxPerNode <= 0 {
		cfg.MaxPerNode = def.MaxPerNode
	}
	if cfg.MaxPerUser <= 0 {
		cfg.MaxPerUser = def.MaxPerUser
	}
	if cfg.MaxStreams <= 0 {
		cfg.MaxStreams = def.MaxStreams
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return cfg
}

// CreateInput describes a request to open an ephemeral tunnel session.
type CreateInput struct {
	Branch    domain.Branch
	Principal ext.Principal
	AuthID    string
	ClientIP  string
}

// ConsumeInput authenticates a WebSocket upgrade for an existing tunnel session.
type ConsumeInput struct {
	ID         string
	BranchName string
	Ticket     string
	Principal  ext.Principal
}

// ListFilter narrows Manager.List results when fields are non-empty.
type ListFilter struct {
	Branch  string
	OwnerID string
}

// Info is a secret-free summary of a pending or active tunnel session.
type Info struct {
	ID          string    `json:"id"`
	Branch      string    `json:"branch"`
	Node        string    `json:"node"`
	OwnerID     string    `json:"owner_id"`
	ClientIP    string    `json:"client_ip,omitempty"`
	JITUser     string    `json:"jit_user,omitempty"`
	State       string    `json:"state"`
	CreatedAt   time.Time `json:"created_at"`
	ConnectedAt time.Time `json:"connected_at,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
	BytesTX     int64     `json:"bytes_tx"`
	BytesRX     int64     `json:"bytes_rx"`
}

// Session describes an active or pending tunnel session.
type Session struct {
	ID          string
	Ticket      string
	BranchName  string
	Node        string
	OwnerID     string
	AuthID      string
	ClientIP    string
	TargetHost  string
	TargetPort  int
	Engine      string
	Database    string
	User        string
	Password    string
	JIT         bool
	CreatedAt   time.Time
	ConnectedAt time.Time
	ExpiresAt   time.Time
	IdleTimeout time.Duration
	MaxStreams  int
	Context     context.Context
	BytesTX     *atomic.Int64
	BytesRX     *atomic.Int64
}

// TargetAddr returns the local host:port of the branch DB process.
func (s Session) TargetAddr() string {
	return net.JoinHostPort(s.TargetHost, strconv.Itoa(s.TargetPort))
}

// Info converts Session state into a secret-free Info summary.
func (s Session) Info(connected bool) Info {
	state := "pending"
	if connected {
		state = "connected"
	}
	jitUser := ""
	if s.JIT {
		jitUser = s.User
	}
	var tx, rx int64
	if s.BytesTX != nil {
		tx = s.BytesTX.Load()
	}
	if s.BytesRX != nil {
		rx = s.BytesRX.Load()
	}
	return Info{
		ID:          s.ID,
		Branch:      s.BranchName,
		Node:        s.Node,
		OwnerID:     s.OwnerID,
		ClientIP:    s.ClientIP,
		JITUser:     jitUser,
		State:       state,
		CreatedAt:   s.CreatedAt,
		ConnectedAt: s.ConnectedAt,
		ExpiresAt:   s.ExpiresAt,
		BytesTX:     tx,
		BytesRX:     rx,
	}
}

type sessionEntry struct {
	sess         Session
	branch       domain.Branch
	principal    ext.Principal
	ticketHash   [32]byte
	pendingUntil time.Time
	connected    bool
	cancel       context.CancelFunc

	mu          sync.Mutex
	closeReason string
	cleanupOnce sync.Once
	prov        CredentialProvisioner
}

type creatingEntry struct {
	ownerID    string
	authID     string
	branchName string
	aborted    bool
}

type cleanupItem struct {
	entry   *sessionEntry
	reason  string
	clock   func() time.Time
	onAudit func(context.Context, AuditEvent)
	log     *slog.Logger
}

// Manager holds in-memory pending and active tunnel sessions on this node.
type Manager struct {
	mu       sync.Mutex
	cfg      Config
	sessions map[string]*sessionEntry
	creating map[string]*creatingEntry
}

// NewManager creates a Manager with normalized defaults.
func NewManager(cfg Config) *Manager {
	return &Manager{
		cfg:      normalizeConfig(cfg),
		sessions: map[string]*sessionEntry{},
		creating: map[string]*creatingEntry{},
	}
}

// SetConfig replaces active limits and timeouts for subsequent tunnels.
// Disabling tunnels immediately closes and revokes active sessions.
func (m *Manager) SetConfig(cfg Config) {
	m.mu.Lock()
	if m.cfg.LocalHost != "" && strings.TrimSpace(cfg.LocalHost) == "" {
		cfg.LocalHost = m.cfg.LocalHost
	}
	if cfg.Clock == nil {
		cfg.Clock = m.cfg.Clock
	}
	if cfg.Provisioner == nil {
		cfg.Provisioner = m.cfg.Provisioner
	}
	if cfg.OnAudit == nil {
		cfg.OnAudit = m.cfg.OnAudit
	}
	if cfg.Log == nil {
		cfg.Log = m.cfg.Log
	}
	wasEnabled := m.cfg.Enabled
	m.cfg = normalizeConfig(cfg)
	var items []cleanupItem
	if wasEnabled && !m.cfg.Enabled {
		for _, c := range m.creating {
			c.aborted = true
		}
		for id, e := range m.sessions {
			items = append(items, m.makeCleanupItemLocked(e, "tunnel_disabled"))
			delete(m.sessions, id)
		}
	}
	m.mu.Unlock()
	runCleanups(items)
}

// Config returns a copy of the active tunnel configuration.
func (m *Manager) Config() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

func (m *Manager) makeCleanupItemLocked(e *sessionEntry, reason string) cleanupItem {
	return cleanupItem{
		entry:   e,
		reason:  reason,
		clock:   m.cfg.Clock,
		onAudit: m.cfg.OnAudit,
		log:     m.cfg.Log,
	}
}

func runCleanups(items []cleanupItem) {
	if len(items) == 0 {
		return
	}
	for _, it := range items {
		if it.entry.cancel != nil {
			it.entry.cancel()
		}
	}
	if len(items) == 1 {
		cleanupOne(items[0])
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(item cleanupItem) {
			defer wg.Done()
			defer func() { <-sem }()
			cleanupOne(item)
		}(it)
	}
	wg.Wait()
}

func cleanupOne(it cleanupItem) {
	e := it.entry
	if e.cancel != nil {
		e.cancel()
	}
	e.cleanupOnce.Do(func() {
		e.mu.Lock()
		if e.closeReason == "" {
			e.closeReason = it.reason
		}
		finalReason := e.closeReason
		e.mu.Unlock()

		cleanupJITUser(it)
		emitTunnelCloseAudit(it, finalReason)
	})
}

func cleanupJITUser(it cleanupItem) {
	e := it.entry
	if !e.sess.JIT || e.prov == nil {
		return
	}
	dropCtx, cancel := context.WithTimeout(context.Background(), jitCleanupTimeout)
	defer cancel()
	if err := e.prov.KillUser(dropCtx, e.branch, e.sess.User); err != nil && it.log != nil {
		it.log.Warn("killing tunnel JIT user", "branch", e.sess.BranchName, "user", e.sess.User, "err", err)
	}
	if err := e.prov.DropJITUser(dropCtx, e.branch, e.sess.TargetHost, e.sess.User); err != nil && it.log != nil {
		it.log.Warn("dropping tunnel JIT user", "branch", e.sess.BranchName, "user", e.sess.User, "err", err)
	}
}

func emitTunnelCloseAudit(it cleanupItem, finalReason string) {
	if it.onAudit == nil {
		return
	}
	e := it.entry
	var durMS int64
	if !e.sess.ConnectedAt.IsZero() && it.clock != nil {
		if d := it.clock().Sub(e.sess.ConnectedAt); d > 0 {
			durMS = d.Milliseconds()
		}
	}
	jitUser := ""
	if e.sess.JIT {
		jitUser = e.sess.User
	}
	it.onAudit(context.Background(), AuditEvent{
		Action:     "tunnel.close",
		Principal:  e.principal,
		Branch:     e.sess.BranchName,
		Remote:     e.sess.ClientIP,
		TunnelID:   e.sess.ID,
		JITUser:    jitUser,
		Node:       e.sess.Node,
		DurationMS: durMS,
		BytesTX:    e.sess.BytesTX.Load(),
		BytesRX:    e.sess.BytesRX.Load(),
		Reason:     finalReason,
	})
}

func (m *Manager) collectExpiredLocked(now time.Time) []cleanupItem {
	var items []cleanupItem
	for id, e := range m.sessions {
		if !e.connected && now.After(e.pendingUntil) {
			items = append(items, m.makeCleanupItemLocked(e, "handshake_timeout"))
			delete(m.sessions, id)
			continue
		}
		if e.connected && !e.sess.ExpiresAt.IsZero() && now.After(e.sess.ExpiresAt) {
			items = append(items, m.makeCleanupItemLocked(e, "max_ttl"))
			delete(m.sessions, id)
		}
	}
	return items
}

// Reap removes expired pending handshakes and expired active sessions and cleans up their JIT users.
func (m *Manager) Reap() {
	m.mu.Lock()
	items := m.collectExpiredLocked(m.cfg.Clock())
	m.mu.Unlock()
	runCleanups(items)
}

// HasBranchActivity reports whether branchName currently has any non-expired
// pending, connected, or in-creation tunnel sessions.
func (m *Manager) HasBranchActivity(branchName string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	expired := m.collectExpiredLocked(m.cfg.Clock())
	active := false
	for _, e := range m.sessions {
		if e.sess.BranchName == branchName {
			active = true
			break
		}
	}
	if !active {
		for _, c := range m.creating {
			if c.branchName == branchName && !c.aborted {
				active = true
				break
			}
		}
	}
	m.mu.Unlock()
	runCleanups(expired)
	return active
}

func defaultDBForEngine(engine string) string {
	if engine == "postgres" {
		return "postgres"
	}
	return ""
}

func randomTunnelID() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "tun_" + hex.EncodeToString(buf), nil
}

func randomJITCredentials() (user, password string, err error) {
	uBuf := make([]byte, 6)
	if _, err := rand.Read(uBuf); err != nil {
		return "", "", err
	}
	pwBuf := make([]byte, 24)
	if _, err := rand.Read(pwBuf); err != nil {
		return "", "", err
	}
	return JITUserPrefix + hex.EncodeToString(uBuf), base64.RawURLEncoding.EncodeToString(pwBuf), nil
}

func randomTicket() (raw string, digest [32]byte, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", digest, err
	}
	raw = base64.RawURLEncoding.EncodeToString(buf)
	digest = sha256.Sum256([]byte(raw))
	return raw, digest, nil
}

// Create allocates a single-use tunnel session, ticket, and (when configured) ephemeral JIT DB credentials.
func (m *Manager) Create(ctx context.Context, in CreateInput) (Session, error) {
	if err := ctx.Err(); err != nil {
		return Session{}, err
	}
	if in.Branch.Status != domain.BranchReady || in.Branch.Port <= 0 {
		return Session{}, ErrBranchNotRunning
	}

	m.mu.Lock()
	now := m.cfg.Clock()
	expired := m.collectExpiredLocked(now)
	cfg := m.cfg
	if !cfg.Enabled {
		m.mu.Unlock()
		runCleanups(expired)
		return Session{}, ErrDisabled
	}
	if err := m.checkLimitsLocked(in.Principal.ID, cfg); err != nil {
		m.mu.Unlock()
		runCleanups(expired)
		return Session{}, err
	}
	id, ticket, digest, dbUser, dbPass, jit, err := allocateSessionSecrets(in.Branch, cfg.Provisioner != nil)
	if err != nil {
		m.mu.Unlock()
		runCleanups(expired)
		return Session{}, err
	}
	expiresAt := now.Add(cfg.MaxTTL)
	reservation := &creatingEntry{ownerID: in.Principal.ID, authID: in.AuthID, branchName: in.Branch.Name.String()}
	if jit {
		m.creating[dbUser] = reservation
	}
	m.mu.Unlock()
	runCleanups(expired)

	if jit {
		if err := m.provisionJIT(ctx, cfg.Provisioner, in.Branch, cfg.LocalHost, dbUser, dbPass, expiresAt); err != nil {
			m.mu.Lock()
			delete(m.creating, dbUser)
			m.mu.Unlock()
			return Session{}, err
		}
	}

	return m.finishCreate(ctx, in, cfg, reservation, id, ticket, digest, dbUser, dbPass, jit, now, expiresAt)
}

func (m *Manager) checkLimitsLocked(ownerID string, cfg Config) error {
	total := len(m.sessions) + len(m.creating)
	if total >= cfg.MaxPerNode {
		return fmt.Errorf("%w: max tunnels per node (%d) reached", ErrLimitExceeded, cfg.MaxPerNode)
	}
	userCount := 0
	for _, e := range m.sessions {
		if e.sess.OwnerID == ownerID {
			userCount++
		}
	}
	for _, c := range m.creating {
		if c.ownerID == ownerID {
			userCount++
		}
	}
	if userCount >= cfg.MaxPerUser {
		return fmt.Errorf("%w: max tunnels per user (%d) reached", ErrLimitExceeded, cfg.MaxPerUser)
	}
	return nil
}

func allocateSessionSecrets(b domain.Branch, withJIT bool) (id, ticket string, digest [32]byte, user, pass string, jit bool, err error) {
	if id, err = randomTunnelID(); err != nil {
		return
	}
	if ticket, digest, err = randomTicket(); err != nil {
		return
	}
	if !withJIT {
		return id, ticket, digest, b.User, b.Password, false, nil
	}
	if user, pass, err = randomJITCredentials(); err != nil {
		return
	}
	return id, ticket, digest, user, pass, true, nil
}

func (m *Manager) provisionJIT(ctx context.Context, prov CredentialProvisioner, b domain.Branch, host, user, pass string, expiresAt time.Time) error {
	if err := prov.CreateJITUser(ctx, b, host, user, pass, expiresAt); err != nil {
		dropCtx, cancel := context.WithTimeout(context.Background(), jitCleanupTimeout)
		if derr := prov.DropJITUser(dropCtx, b, host, user); derr != nil && m.cfg.Log != nil {
			m.cfg.Log.Warn("rolling back tunnel JIT user", "branch", b.Name, "user", user, "err", derr)
		}
		cancel()
		return err
	}
	return nil
}

func (m *Manager) finishCreate(
	ctx context.Context,
	in CreateInput, cfg Config, res *creatingEntry,
	id, ticket string, digest [32]byte, dbUser, dbPass string, jit bool, now, expiresAt time.Time,
) (Session, error) {
	m.mu.Lock()
	if jit {
		delete(m.creating, dbUser)
	}
	aborted := res.aborted || !m.cfg.Enabled || ctx.Err() != nil
	if aborted {
		log := m.cfg.Log
		m.mu.Unlock()
		if jit && cfg.Provisioner != nil {
			dropCtx, cancel := context.WithTimeout(context.Background(), jitCleanupTimeout)
			if derr := cfg.Provisioner.DropJITUser(dropCtx, in.Branch, cfg.LocalHost, dbUser); derr != nil && log != nil {
				log.Warn("dropping aborted tunnel JIT user", "branch", in.Branch.Name, "user", dbUser, "err", derr)
			}
			cancel()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Session{}, ctxErr
		}
		return Session{}, ErrSessionNotFound
	}
	entry := &sessionEntry{
		sess: Session{
			ID:          id,
			BranchName:  in.Branch.Name.String(),
			Node:        in.Branch.Node,
			OwnerID:     in.Principal.ID,
			AuthID:      in.AuthID,
			ClientIP:    in.ClientIP,
			TargetHost:  cfg.LocalHost,
			TargetPort:  in.Branch.Port,
			Engine:      string(in.Branch.Runtime.Engine),
			Database:    defaultDBForEngine(string(in.Branch.Runtime.Engine)),
			User:        dbUser,
			Password:    dbPass,
			JIT:         jit,
			CreatedAt:   now,
			ExpiresAt:   expiresAt,
			IdleTimeout: cfg.IdleTimeout,
			MaxStreams:  cfg.MaxStreams,
			BytesTX:     &atomic.Int64{},
			BytesRX:     &atomic.Int64{},
		},
		branch:       in.Branch,
		principal:    in.Principal,
		ticketHash:   digest,
		pendingUntil: now.Add(cfg.HandshakeTimeout),
		prov:         cfg.Provisioner,
	}
	m.sessions[id] = entry
	out := entry.sess
	out.Ticket = ticket
	m.mu.Unlock()
	return out, nil
}

// Consume validates a pending session and ticket once, returning a live session context and cleanup release func.
func (m *Manager) Consume(in ConsumeInput) (Session, func(), error) {
	m.mu.Lock()
	now := m.cfg.Clock()
	entry, ok := m.sessions[in.ID]
	if !ok {
		expired := m.collectExpiredLocked(now)
		m.mu.Unlock()
		runCleanups(expired)
		return Session{}, nil, ErrSessionNotFound
	}
	if !entry.connected && now.After(entry.pendingUntil) {
		expired := m.collectExpiredLocked(now)
		m.mu.Unlock()
		runCleanups(expired)
		return Session{}, nil, ErrHandshakeExpired
	}
	expired := m.collectExpiredLocked(now)

	if entry.sess.BranchName != in.BranchName || entry.sess.OwnerID != in.Principal.ID {
		m.mu.Unlock()
		runCleanups(expired)
		return Session{}, nil, fmt.Errorf("%w: tunnel belongs to another branch or user", ext.ErrForbidden)
	}
	if entry.connected {
		m.mu.Unlock()
		runCleanups(expired)
		return Session{}, nil, ErrTicketUsed
	}
	gotDigest := sha256.Sum256([]byte(in.Ticket))
	if subtle.ConstantTimeCompare(gotDigest[:], entry.ticketHash[:]) != 1 {
		m.mu.Unlock()
		runCleanups(expired)
		return Session{}, nil, ErrInvalidTicket
	}

	entry.connected = true
	entry.sess.ConnectedAt = now
	entry.ticketHash = [32]byte{}
	sessCtx, cancel := context.WithDeadline(context.Background(), entry.sess.ExpiresAt)
	entry.sess.Context = sessCtx
	entry.cancel = cancel
	out := entry.sess
	m.mu.Unlock()
	runCleanups(expired)

	release := func() { m.Release(in.ID, "client_close") }
	return out, release, nil
}

// Release closes session id (if still active) with reason and cleans up its JIT credentials.
func (m *Manager) Release(id, reason string) {
	if reason == "" {
		reason = "client_close"
	}
	m.mu.Lock()
	entry, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	it := m.makeCleanupItemLocked(entry, reason)
	delete(m.sessions, id)
	m.mu.Unlock()
	cleanupOne(it)
}

// Revoke forcibly closes session id with reason, kills open DB connections, and drops its JIT login.
func (m *Manager) Revoke(id, reason string) (Info, error) {
	if reason == "" {
		reason = "revoked"
	}
	m.mu.Lock()
	entry, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return Info{}, ErrSessionNotFound
	}
	info := entry.sess.Info(entry.connected)
	it := m.makeCleanupItemLocked(entry, reason)
	delete(m.sessions, id)
	m.mu.Unlock()
	cleanupOne(it)
	return info, nil
}

// Get returns secret-free metadata for a single tunnel session if active or pending.
func (m *Manager) Get(id string) (Info, bool) {
	m.Reap()
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.sessions[id]
	if !ok {
		return Info{}, false
	}
	return e.sess.Info(e.connected), true
}

// List returns secret-free metadata for all matching pending and active tunnel sessions.
func (m *Manager) List(filter ListFilter) []Info {
	m.Reap()
	m.mu.Lock()
	out := make([]Info, 0, len(m.sessions))
	for _, e := range m.sessions {
		if filter.Branch != "" && e.sess.BranchName != filter.Branch {
			continue
		}
		if filter.OwnerID != "" && e.sess.OwnerID != filter.OwnerID {
			continue
		}
		out = append(out, e.sess.Info(e.connected))
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (m *Manager) closeMatching(matchSession func(*sessionEntry) bool, matchCreating func(*creatingEntry) bool, reason string) int {
	m.mu.Lock()
	var items []cleanupItem
	for _, c := range m.creating {
		if matchCreating(c) {
			c.aborted = true
		}
	}
	for id, e := range m.sessions {
		if matchSession(e) {
			items = append(items, m.makeCleanupItemLocked(e, reason))
			delete(m.sessions, id)
		}
	}
	m.mu.Unlock()
	runCleanups(items)
	return len(items)
}

// CloseBranch cancels and removes all pending and active tunnels for branchName.
func (m *Manager) CloseBranch(branchName string) {
	m.CloseBranchWithReason(branchName, "branch_closed")
}

// CloseBranchWithReason terminates all tunnels for branchName with an explicit audit reason.
func (m *Manager) CloseBranchWithReason(branchName, reason string) int {
	return m.closeMatching(
		func(e *sessionEntry) bool { return e.sess.BranchName == branchName },
		func(c *creatingEntry) bool { return c.branchName == branchName },
		reason,
	)
}

// CloseOwner terminates all pending and active tunnels belonging to ownerID.
func (m *Manager) CloseOwner(ownerID, reason string) int {
	return m.closeMatching(
		func(e *sessionEntry) bool { return e.sess.OwnerID == ownerID },
		func(c *creatingEntry) bool { return c.ownerID == ownerID },
		reason,
	)
}

// CloseByAuthID terminates all pending and active tunnels tied to authID (session, token, or grant).
func (m *Manager) CloseByAuthID(authID, reason string) int {
	if authID == "" {
		return 0
	}
	return m.closeMatching(
		func(e *sessionEntry) bool { return e.sess.AuthID == authID },
		func(c *creatingEntry) bool { return c.authID == authID },
		reason,
	)
}

// CloseAll terminates all pending and active tunnel sessions on shutdown.
func (m *Manager) CloseAll() {
	m.closeMatching(
		func(*sessionEntry) bool { return true },
		func(*creatingEntry) bool { return true },
		"shutdown",
	)
}

// ActiveJITUsers returns the set of JIT DB usernames currently active, pending, or being provisioned for branchName.
func (m *Manager) ActiveJITUsers(branchName string) map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	active := map[string]bool{}
	for user, c := range m.creating {
		if c.branchName == branchName {
			active[user] = true
		}
	}
	for _, e := range m.sessions {
		if e.sess.JIT && e.sess.BranchName == branchName {
			active[e.sess.User] = true
		}
	}
	return active
}

// SweepBranch removes leftover JIT DB accounts on branch except those active, pending, or in-flight.
func (m *Manager) SweepBranch(ctx context.Context, branch domain.Branch) error {
	m.mu.Lock()
	prov := m.cfg.Provisioner
	m.mu.Unlock()
	if prov == nil {
		return nil
	}
	return prov.SweepJITUsers(ctx, branch, JITUserPrefix, m.ActiveJITUsers(branch.Name.String()))
}

// Stats returns active and pending tunnel session counts after reaping expired handshakes and TTLs.
func (m *Manager) Stats() (active, pending int) {
	m.Reap()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.sessions {
		if e.connected {
			active++
		} else {
			pending++
		}
	}
	return active, pending
}
