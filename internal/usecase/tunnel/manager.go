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
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext"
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
}

// ConsumeInput authenticates a WebSocket upgrade for an existing tunnel session.
type ConsumeInput struct {
	ID         string
	BranchName string
	Ticket     string
	Principal  ext.Principal
}

// Session describes an active or pending tunnel session.
type Session struct {
	ID          string
	Ticket      string
	BranchName  string
	Node        string
	OwnerID     string
	TargetHost  string
	TargetPort  int
	Engine      string
	Database    string
	User        string
	Password    string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	IdleTimeout time.Duration
	MaxStreams  int
	Context     context.Context
	cancel      context.CancelFunc

	ticketHash   [32]byte
	pendingUntil time.Time
	connected    bool
}

// TargetAddr returns the local host:port of the branch DB process.
func (s Session) TargetAddr() string {
	return net.JoinHostPort(s.TargetHost, strconv.Itoa(s.TargetPort))
}

// Manager holds in-memory pending and active tunnel sessions on this node.
type Manager struct {
	mu       sync.Mutex
	cfg      Config
	sessions map[string]*Session
}

// NewManager creates a Manager with normalized defaults.
func NewManager(cfg Config) *Manager {
	return &Manager{
		cfg:      normalizeConfig(cfg),
		sessions: map[string]*Session{},
	}
}

// SetConfig replaces active limits and timeouts for subsequent tunnels.
func (m *Manager) SetConfig(cfg Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.LocalHost != "" && strings.TrimSpace(cfg.LocalHost) == "" {
		cfg.LocalHost = m.cfg.LocalHost
	}
	if m.cfg.Clock != nil && cfg.Clock == nil {
		cfg.Clock = m.cfg.Clock
	}
	m.cfg = normalizeConfig(cfg)
}

// Config returns a copy of the active tunnel configuration.
func (m *Manager) Config() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

func (m *Manager) reapLocked(now time.Time) {
	for id, s := range m.sessions {
		if !s.connected && now.After(s.pendingUntil) {
			delete(m.sessions, id)
		}
	}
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

func randomTicket() (raw string, digest [32]byte, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", digest, err
	}
	raw = base64.RawURLEncoding.EncodeToString(buf)
	digest = sha256.Sum256([]byte(raw))
	return raw, digest, nil
}

// Create allocates a single-use tunnel session and ticket for a ready branch.
func (m *Manager) Create(ctx context.Context, in CreateInput) (Session, error) {
	if err := ctx.Err(); err != nil {
		return Session{}, err
	}
	if in.Branch.Status != domain.BranchReady || in.Branch.Port <= 0 {
		return Session{}, ErrBranchNotRunning
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.cfg.Clock()
	m.reapLocked(now)

	if len(m.sessions) >= m.cfg.MaxPerNode {
		return Session{}, fmt.Errorf("%w: max tunnels per node (%d) reached", ErrLimitExceeded, m.cfg.MaxPerNode)
	}
	userCount := 0
	for _, s := range m.sessions {
		if s.OwnerID == in.Principal.ID {
			userCount++
		}
	}
	if userCount >= m.cfg.MaxPerUser {
		return Session{}, fmt.Errorf("%w: max tunnels per user (%d) reached", ErrLimitExceeded, m.cfg.MaxPerUser)
	}

	id, err := randomTunnelID()
	if err != nil {
		return Session{}, err
	}
	ticket, digest, err := randomTicket()
	if err != nil {
		return Session{}, err
	}

	sess := &Session{
		ID:          id,
		BranchName:  in.Branch.Name.String(),
		Node:        in.Branch.Node,
		OwnerID:     in.Principal.ID,
		TargetHost:  m.cfg.LocalHost,
		TargetPort:  in.Branch.Port,
		Engine:      string(in.Branch.Runtime.Engine),
		Database:    defaultDBForEngine(string(in.Branch.Runtime.Engine)),
		User:        in.Branch.User,
		Password:    in.Branch.Password,
		CreatedAt:   now,
		ExpiresAt:   now.Add(m.cfg.MaxTTL),
		IdleTimeout: m.cfg.IdleTimeout,
		MaxStreams:  m.cfg.MaxStreams,
		ticketHash:  digest,
		pendingUntil: now.Add(m.cfg.HandshakeTimeout),
	}
	m.sessions[id] = sess
	out := *sess
	out.Ticket = ticket
	return out, nil
}

// Consume validates a pending session and ticket once, returning a live session context and cleanup release func.
func (m *Manager) Consume(in ConsumeInput) (Session, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.cfg.Clock()
	sess, ok := m.sessions[in.ID]
	if !ok {
		m.reapLocked(now)
		return Session{}, nil, ErrSessionNotFound
	}
	if !sess.connected && now.After(sess.pendingUntil) {
		delete(m.sessions, in.ID)
		m.reapLocked(now)
		return Session{}, nil, ErrHandshakeExpired
	}
	m.reapLocked(now)

	if sess.BranchName != in.BranchName || sess.OwnerID != in.Principal.ID {
		return Session{}, nil, fmt.Errorf("%w: tunnel belongs to another branch or user", ext.ErrForbidden)
	}
	if sess.connected {
		return Session{}, nil, ErrTicketUsed
	}
	gotDigest := sha256.Sum256([]byte(in.Ticket))
	if subtle.ConstantTimeCompare(gotDigest[:], sess.ticketHash[:]) != 1 {
		return Session{}, nil, ErrInvalidTicket
	}

	sess.connected = true
	sess.ticketHash = [32]byte{}
	sessCtx, cancel := context.WithDeadline(context.Background(), sess.ExpiresAt)
	sess.Context = sessCtx
	sess.cancel = cancel

	out := *sess
	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			m.mu.Lock()
			delete(m.sessions, in.ID)
			m.mu.Unlock()
		})
	}
	return out, release, nil
}

// CloseBranch cancels and removes all pending and active tunnels for branchName.
func (m *Manager) CloseBranch(branchName string) {
	m.mu.Lock()
	var cancels []context.CancelFunc
	for id, s := range m.sessions {
		if s.BranchName == branchName {
			if s.cancel != nil {
				cancels = append(cancels, s.cancel)
			}
			delete(m.sessions, id)
		}
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// CloseAll terminates all pending and active tunnel sessions on shutdown.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	var cancels []context.CancelFunc
	for id, s := range m.sessions {
		if s.cancel != nil {
			cancels = append(cancels, s.cancel)
		}
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// Stats returns active and pending tunnel session counts after reaping expired handshakes.
func (m *Manager) Stats() (active, pending int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reapLocked(m.cfg.Clock())
	for _, s := range m.sessions {
		if s.connected {
			active++
		} else {
			pending++
		}
	}
	return active, pending
}
