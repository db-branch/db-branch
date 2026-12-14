// Package auth implements the OSS console login: built-in "admin" and
// unlimited email-identified console users, password change, and a reset path
// for root on the node.
package auth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

var (
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrNoSession          = errors.New("no valid session")
	ErrNoCredentials      = errors.New("admin password not set")
	ErrWeakPassword       = errors.New("password must be 12 to 256 bytes")
)

// RateLimitedError is returned while logins are locked out after repeated failures.
type RateLimitedError struct{ RetryAfter time.Duration }

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("too many failed logins; retry in %s", e.RetryAfter.Round(time.Second))
}

// AdminUser is the only user in the OSS edition.
const AdminUser = "admin"

// DefaultSessionTTL is how long a console session lasts without use.
const DefaultSessionTTL = 7 * 24 * time.Hour

const (
	maxFailures    = 5
	lockout        = time.Minute
	minPasswordLen = 12
	// MaxPasswordLen bounds what is hashed: argon2 cost grows with input.
	MaxPasswordLen = 256
	// MaxHashing caps the password hashes running at once (each is slow and
	// memory-hungry), so a flood of logins cannot exhaust the agent.
	MaxHashing = 4
	// MaxTrackedClients bounds the failure records kept per client address.
	MaxTrackedClients = 4096
)

type clientKey struct{}

// WithClient names the caller (its address) for login rate limiting.
func WithClient(ctx context.Context, client string) context.Context {
	return context.WithValue(ctx, clientKey{}, client)
}

// ClientFrom returns the caller named by WithClient ("" if none).
func ClientFrom(ctx context.Context) string {
	c, _ := ctx.Value(clientKey{}).(string)
	return c
}

// failure is one client's run of wrong passwords.
type failure struct {
	count       int
	last        time.Time
	lockedUntil time.Time
}

// Credentials is the stored admin password. Generation increases on every
// change so sessions created before it stop working on every node.
type Credentials struct {
	Salt       []byte    `json:"salt"`
	Hash       []byte    `json:"hash"`
	Generation int       `json:"generation"`
	UpdatedAt  time.Time `json:"updated_at"`
	// SessionKey signs session tokens. Stored with the password (in a
	// cluster: replicated), so sessions survive agent restarts and work on
	// every node.
	SessionKey []byte `json:"session_key,omitempty"`
	// MustChange is set for a known initial password (`init --evaluation`): the
	// console asks for a new one before anything else. An older node ignores it.
	MustChange bool `json:"must_change,omitempty"`
}

// Store persists Credentials.
type Store interface {
	Load() (Credentials, error)
	Save(Credentials) error
}

// StampStore is an optional Store extension returning a cheap change stamp
// (such as file stat metadata or an FSM sequence number) so Service can cache
// Credentials while preserving immediate revocation when the store changes.
type StampStore interface {
	Store
	Stamp() (string, error)
}

// Hasher derives a password hash (argon2id in production).
type Hasher interface {
	Hash(password string, salt []byte) []byte
}

// Verifier is an optional Hasher extension that verifies self-contained
// password hashes (such as PHC strings) as well as legacy raw hashes.
type Verifier interface {
	Verify(password string, salt, hash []byte) bool
}

// RehashChecker is an optional Hasher extension that reports whether a stored
// hash should be re-hashed with current parameters on the next login.
type RehashChecker interface {
	NeedsRehash(hash []byte) bool
}

// LegacyHasher is an optional Hasher extension used during a rolling cluster
// upgrade before all nodes speak ProtocolPHCPassword.
type LegacyHasher interface {
	HashLegacy(password string, salt []byte) []byte
}

// Revocations remembers the sessions that were logged out, so that every node
// (and every restart) refuses their cookies until they would have expired
// anyway. In a cluster it is replicated; on a single node it is a file.
type Revocations interface {
	// Revoke records session id as ended; the record may be dropped once
	// expires has passed (now is the caller's clock, used to tidy old records).
	Revoke(id string, expires, now time.Time) error
	// Revoked reports whether session id was logged out.
	Revoked(id string) bool
}

// Session is a logged-in console session.
type Session struct {
	ID        string
	Token     string
	CSRF      string
	User      string
	Name      string
	Roles     []string
	ExpiresAt time.Time
	// Renewed is set when Session issued a fresh Token (same session, later
	// expiry) that the caller should hand back to the client.
	Renewed bool
	// MustChange: the admin signed in with an initial password and has to set a
	// new one first (only the session and password calls work until then).
	MustChange bool
	id         string
}

// Service checks passwords and issues signed session tokens. Nothing about
// sessions is stored but logouts (see Revocations).
type Service struct {
	Store        Store
	Users        domain.UserStore
	Hasher       Hasher
	Clock        func() time.Time
	Protocol     func() int
	RevokeTokens func(ctx context.Context, owner string) error
	// TTL is how long a session lasts without use (default DefaultSessionTTL).
	TTL func() time.Duration
	// Revocations is the shared list of logged-out sessions. Optional: without
	// it a logout only holds on this node, until it restarts.
	Revocations Revocations
	// AdmitNewUser is asked before an account is created; an error (the
	// licence's seats are used up) refuses it. Optional.
	// ReleaseSeat is called after a user is deleted or disabled, so the person
	// no longer counts against the licence. Its error is only logged by the
	// caller's wiring: the change has happened.
	ReleaseSeat func(ctx context.Context, id string) error
	AdmitNewUser func(ctx context.Context, email string) error

	mu            sync.Mutex
	writeMu       sync.Mutex // serializes credential/user password updates and rehashes
	revoked       map[string]time.Time // session id -> expiry, after logout
	pendingRevoke map[string]time.Time // session id -> expiry, awaiting cluster protocol >= 24
	clients       map[string]*failure  // by client address
	credCached    bool
	credStamp     string
	credCache     Credentials
	hashing       chan struct{} // semaphore for password hashes
	hashingOnce   sync.Once
}

func cloneCredentials(c Credentials) Credentials {
	c.Salt = append([]byte(nil), c.Salt...)
	c.Hash = append([]byte(nil), c.Hash...)
	c.SessionKey = append([]byte(nil), c.SessionKey...)
	return c
}

func (s *Service) invalidateCredentialsCache() {
	s.mu.Lock()
	s.credCached = false
	s.credStamp = ""
	s.credCache = Credentials{}
	s.mu.Unlock()
}

func (s *Service) loadCredentials() (Credentials, error) {
	st, ok := s.Store.(StampStore)
	if !ok {
		return s.Store.Load()
	}
	stamp, err := st.Stamp()
	if err != nil {
		s.invalidateCredentialsCache()
		return Credentials{}, err
	}
	s.mu.Lock()
	if s.credCached && s.credStamp == stamp {
		c := cloneCredentials(s.credCache)
		s.mu.Unlock()
		return c, nil
	}
	s.mu.Unlock()
	c, err := s.Store.Load()
	if err != nil {
		s.invalidateCredentialsCache()
		return Credentials{}, err
	}
	afterStamp, serr := st.Stamp()
	s.mu.Lock()
	if serr == nil && afterStamp == stamp {
		s.credCached = true
		s.credStamp = stamp
		s.credCache = cloneCredentials(c)
	} else {
		s.credCached = false
		s.credStamp = ""
		s.credCache = Credentials{}
	}
	s.mu.Unlock()
	return cloneCredentials(c), nil
}

func (s *Service) saveCredentials(c Credentials) error {
	s.invalidateCredentialsCache()
	err := s.Store.Save(c)
	s.invalidateCredentialsCache()
	return err
}

func (s *Service) ttl() time.Duration {
	if s.TTL != nil {
		if d := s.TTL(); d > 0 {
			return d
		}
	}
	return DefaultSessionTTL
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// GeneratePassword returns a random initial password.
func GeneratePassword() string { return randomToken()[:24] }

// SetPassword replaces the admin password and ends every session.
func (s *Service) SetPassword(password string) error { return s.setPassword(password, false) }

// SetInitialPassword is SetPassword for a password everyone knows (such as
// "admin" on an evaluation VM): the next sign-in must change it.
func (s *Service) SetInitialPassword(password string) error { return s.setPassword(password, true) }

func (s *Service) phcReady() bool {
	return s.Protocol == nil || s.Protocol() >= domain.ProtocolPHCPassword
}

func (s *Service) hashPassword(password string) (salt, hash []byte) {
	rawSalt := make([]byte, 16)
	_, _ = rand.Read(rawSalt)
	if !s.phcReady() {
		if lh, ok := s.Hasher.(LegacyHasher); ok {
			return rawSalt, lh.HashLegacy(password, rawSalt)
		}
	}
	h := s.Hasher.Hash(password, rawSalt)
	if bytes.HasPrefix(h, []byte("$argon2id$")) {
		return nil, h
	}
	return rawSalt, h
}

func (s *Service) hashPasswordBounded(password string) (salt, hash []byte) {
	s.hashingOnce.Do(func() { s.hashing = make(chan struct{}, MaxHashing) })
	s.hashing <- struct{}{}
	defer func() { <-s.hashing }()
	return s.hashPassword(password)
}

func (s *Service) needsRehash(hash []byte) bool {
	if !s.phcReady() {
		return false
	}
	rc, ok := s.Hasher.(RehashChecker)
	return ok && rc.NeedsRehash(hash)
}

func (s *Service) setPassword(password string, mustChange bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	c, loadErr := s.loadCredentials()
	if loadErr != nil && !errors.Is(loadErr, ErrNoCredentials) {
		return loadErr
	}
	key := c.SessionKey
	if len(key) == 0 {
		key = newKey()
	}
	salt, hash := s.hashPassword(password)
	now := s.Clock().UTC()
	if s.Users == nil {
		return s.saveCredentials(Credentials{
			Salt: salt, Hash: hash, Generation: c.Generation + 1, UpdatedAt: now, SessionKey: key, MustChange: mustChange,
		})
	}
	return s.setAdminUserPassword(c, loadErr, salt, hash, key, now, mustChange)
}

func (s *Service) verify(c Credentials, password string) bool {
	return s.verifyHash(c.Salt, c.Hash, password)
}

func (s *Service) verifyHash(salt, hash []byte, password string) bool {
	if len(hash) == 0 || len(password) > MaxPasswordLen {
		return false
	}
	s.hashingOnce.Do(func() { s.hashing = make(chan struct{}, MaxHashing) })
	s.hashing <- struct{}{}
	defer func() { <-s.hashing }()
	if v, ok := s.Hasher.(Verifier); ok {
		return v.Verify(password, salt, hash)
	}
	return subtle.ConstantTimeCompare(s.Hasher.Hash(password, salt), hash) == 1
}

// Login checks the user password and starts a session.
func (s *Service) Login(user, password string) (Session, error) {
	return s.LoginFrom("", user, password)
}

// LoginFrom is Login with failures counted against client.
func (s *Service) LoginFrom(client, user, password string) (Session, error) {
	u, err := s.VerifyUserFrom(client, user, password)
	if err != nil {
		return Session{}, err
	}
	return s.Begin(u.ID, u.DisplayName(), nil)
}

// Verify is VerifyFrom for a caller with no address (the node itself).
func (s *Service) Verify(user, password string) error { return s.VerifyFrom("", user, password) }

// TrackedClients is how many clients have failure records (for tests).
func (s *Service) TrackedClients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

// VerifyFrom checks user credentials, locking out the calling client for a
// while after repeated failures.
func (s *Service) VerifyFrom(client, user, password string) error {
	_, err := s.VerifyUserFrom(client, user, password)
	return err
}

// VerifyUserFrom validates user ("admin" or an email/user:<email>) and
// password with per-client rate limiting, returning the matched domain.User.
func (s *Service) VerifyUserFrom(client, user, password string) (domain.User, error) {
	c, loadErr := s.loadCredentials()
	if loadErr != nil && !errors.Is(loadErr, ErrNoCredentials) {
		return domain.User{}, loadErr
	}
	if s.Users == nil {
		if errors.Is(loadErr, ErrNoCredentials) {
			return domain.User{}, ErrInvalidCredentials
		}
		if retry := s.reserve(client); retry > 0 {
			return domain.User{}, &RateLimitedError{RetryAfter: retry}
		}
		if user != AdminUser || !s.verify(c, password) {
			return domain.User{}, ErrInvalidCredentials
		}
		s.clearExpiredLock(client)
		if s.needsRehash(c.Hash) {
			s.rehashCredentials(c, password)
		}
		return domain.User{ID: AdminUser, Name: AdminUser, MustChange: c.MustChange}, nil
	}
	if retry := s.reserve(client); retry > 0 {
		return domain.User{}, &RateLimitedError{RetryAfter: retry}
	}
	id, err := domain.ResolveUserID(user)
	if err != nil {
		return domain.User{}, ErrInvalidCredentials
	}
	u, uerr := s.Users.GetUser(context.Background(), id)
	if errors.Is(uerr, domain.ErrNotFound) && id == AdminUser && loadErr == nil && len(c.Hash) > 0 {
		legacyAllowed := s.Protocol != nil && s.Protocol() < domain.ProtocolUsers
		if !legacyAllowed {
			if list, lerr := s.Users.ListUsers(context.Background()); lerr == nil && len(list) == 0 {
				legacyAllowed = true
			}
		}
		if legacyAllowed {
			if !s.verify(c, password) {
				return domain.User{}, ErrInvalidCredentials
			}
			s.clearExpiredLock(client)
			if s.needsRehash(c.Hash) {
				s.rehashCredentials(c, password)
			}
			return domain.User{ID: AdminUser, Name: AdminUser, MustChange: c.MustChange}, nil
		}
	}
	if errors.Is(uerr, domain.ErrNotFound) {
		return domain.User{}, ErrInvalidCredentials
	}
	if uerr != nil {
		return domain.User{}, uerr
	}
	if !u.ActiveWithPassword() || !s.verifyHash(u.Salt, u.Hash, password) {
		return domain.User{}, ErrInvalidCredentials
	}
	s.clearExpiredLock(client)
	if s.needsRehash(u.Hash) {
		s.rehashUser(u, password)
	}
	return u, nil
}

func (s *Service) rehashCredentials(seen Credentials, password string) {
	salt, hash := s.hashPasswordBounded(password)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	cur, err := s.loadCredentials()
	if err != nil || cur.Generation != seen.Generation || !bytes.Equal(cur.Hash, seen.Hash) || !bytes.Equal(cur.Salt, seen.Salt) {
		return
	}
	cur.Salt, cur.Hash, cur.UpdatedAt = salt, hash, s.Clock().UTC()
	_ = s.saveCredentials(cur)
}

func (s *Service) rehashUser(seen domain.User, password string) {
	salt, hash := s.hashPasswordBounded(password)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	cur, err := s.Users.GetUser(context.Background(), seen.ID)
	if err != nil || cur.Disabled || cur.SessionGen != seen.SessionGen || !bytes.Equal(cur.Hash, seen.Hash) || !bytes.Equal(cur.Salt, seen.Salt) {
		return
	}
	cur.Salt, cur.Hash, cur.UpdatedAt = salt, hash, s.Clock().UTC()
	_ = s.Users.PutUser(context.Background(), cur)
}

func (s *Service) clearExpiredLock(client string) {
	s.mu.Lock()
	if f := s.clients[client]; f != nil && !s.Clock().Before(f.lockedUntil) {
		delete(s.clients, client)
	}
	s.mu.Unlock()
}

// overflowClient is the shared record for clients beyond MaxTrackedClients
// when nothing can be dropped: better a shared limit than unbounded memory.
const overflowClient = "\x00overflow"

// reserve counts one attempt for client. It returns how long the client is
// locked out (0 if the attempt may go on).
func (s *Service) reserve(client string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Clock()
	if s.clients == nil {
		s.clients = map[string]*failure{}
	}
	f := s.clients[client]
	if f == nil {
		if len(s.clients) >= MaxTrackedClients {
			s.pruneClients(now)
		}
		if len(s.clients) >= MaxTrackedClients {
			client = overflowClient
			f = s.clients[client]
		}
		if f == nil {
			f = &failure{}
			s.clients[client] = f
		}
	}
	f.last = now
	if now.Before(f.lockedUntil) {
		return f.lockedUntil.Sub(now)
	}
	if f.count >= maxFailures {
		f.count, f.lockedUntil = 0, now.Add(lockout)
		return lockout
	}
	f.count++
	return 0
}

// pruneClients drops records that no longer matter; if that frees nothing it
// drops the oldest quarter that are not locked out, so the map stays bounded.
func (s *Service) pruneClients(now time.Time) {
	type kv struct {
		k string
		t time.Time
	}
	var open []kv
	for k, f := range s.clients {
		switch {
		case now.Before(f.lockedUntil):
		case now.Sub(f.last) > lockout:
			delete(s.clients, k)
		default:
			open = append(open, kv{k, f.last})
		}
	}
	if len(s.clients) < MaxTrackedClients {
		return
	}
	sort.Slice(open, func(i, j int) bool { return open[i].t.Before(open[j].t) })
	for _, e := range open[:(len(open)+3)/4] {
		delete(s.clients, e.k)
	}
}

// Begin starts a session for someone already authenticated (by Verify or a
// module). Changing the admin password ends it like any other session.
func (s *Service) Begin(user, name string, roles []string) (Session, error) {
	return s.buildSession(randomToken()[:22], user, name, roles, false)
}

// Reissue returns a refreshed session keeping sess's ID/CSRF while picking up
// the user's latest SessionGen and MustChange from storage.
func (s *Service) Reissue(sess Session) (Session, error) {
	return s.buildSession(sess.id, sess.User, sess.Name, sess.Roles, true)
}

func (s *Service) buildSession(id, user, name string, roles []string, renewed bool) (Session, error) {
	c, err := s.credentialsWithKey()
	if err != nil {
		return Session{}, err
	}
	p := payload{ID: id, User: user, Name: name, Roles: roles}
	mustChange := c.MustChange && p.User == AdminUser
	if s.Users != nil {
		u, uerr := s.Users.GetUser(context.Background(), user)
		switch {
		case uerr == nil:
			if u.Disabled {
				return Session{}, ErrNoSession
			}
			gen := u.SessionGen
			p.UGen = &gen
			mustChange = u.MustChange
			if p.Name == "" || p.Name == p.User {
				p.Name = u.DisplayName()
			}
		case errors.Is(uerr, domain.ErrNotFound):
			if user != AdminUser {
				mustChange = false
			}
		default:
			return Session{}, uerr
		}
	}
	out := s.issueWithMustChange(c, p, mustChange)
	out.Renewed = renewed
	return out, nil
}

// SigningKey returns the cluster-shared session signing key (creating it if needed).
func (s *Service) SigningKey() ([]byte, error) {
	c, err := s.credentialsWithKey()
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), c.SessionKey...), nil
}

// credentialsWithKey loads the credentials, adding a session key to ones
// stored before sessions were signed.
func (s *Service) credentialsWithKey() (Credentials, error) {
	c, err := s.loadCredentials()
	if errors.Is(err, ErrNoCredentials) {
		return c, ErrNoSession
	}
	if err != nil {
		return c, err
	}
	if len(c.SessionKey) == 0 {
		c.SessionKey = newKey()
		if err := s.saveCredentials(c); err != nil {
			return c, err
		}
	}
	return c, nil
}

func newKey() []byte {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return k
}

// payload is what a session token carries.
type payload struct {
	ID      string   `json:"i"`
	User    string   `json:"u"`
	Name    string   `json:"n,omitempty"`
	Roles   []string `json:"r,omitempty"`
	Gen     int      `json:"g"`
	UGen    *int     `json:"ug,omitempty"`
	Expires int64    `json:"e"`
}

func mac(key []byte, parts ...string) []byte {
	h := hmac.New(sha256.New, key)
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return h.Sum(nil)
}

func (s *Service) issue(c Credentials, p payload) Session {
	return s.issueWithMustChange(c, p, c.MustChange && p.User == AdminUser)
}

func (s *Service) issueWithMustChange(c Credentials, p payload, mustChange bool) Session {
	exp := s.Clock().Add(s.ttl())
	p.Gen, p.Expires = c.Generation, exp.Unix()
	b, _ := json.Marshal(p)
	body := base64.RawURLEncoding.EncodeToString(b)
	token := body + "." + base64.RawURLEncoding.EncodeToString(mac(c.SessionKey, "session", body))
	csrf := base64.RawURLEncoding.EncodeToString(mac(c.SessionKey, "csrf", p.ID))[:32]
	return Session{ID: p.ID, Token: token, CSRF: csrf, User: p.User, Name: p.Name, Roles: p.Roles, ExpiresAt: time.Unix(p.Expires, 0).UTC(), MustChange: mustChange, id: p.ID}
}

func (s *Service) parse(c Credentials, token string) (payload, error) {
	var p payload
	body, sig, ok := strings.Cut(token, ".")
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if !ok || err != nil || !hmac.Equal(got, mac(c.SessionKey, "session", body)) {
		return p, ErrNoSession
	}
	b, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || json.Unmarshal(b, &p) != nil {
		return p, ErrNoSession
	}
	return p, nil
}

// Session validates a token. Past half its lifetime it is renewed (same
// session and CSRF token, later expiry; Renewed is set).
func (s *Service) Session(token string) (Session, error) {
	sess, revokedLocal, pending, err := s.inspect(token)
	if err != nil {
		return Session{}, err
	}
	if revokedLocal || pending {
		return Session{}, ErrNoSession
	}
	return sess, nil
}

// PendingSession validates a token that was only revoked in this node's memory
// during a cluster upgrade (ErrClusterUpgrading), so a retry of Logout on the
// same node can still record the revocation cluster-wide once nodes upgrade.
func (s *Service) PendingSession(token string) (Session, error) {
	sess, _, pending, err := s.inspect(token)
	if err != nil || !pending {
		return Session{}, ErrNoSession
	}
	sess.Renewed = false
	return sess, nil
}

func (s *Service) inspect(token string) (sess Session, revokedLocal, pending bool, err error) {
	c, err := s.loadCredentials()
	if errors.Is(err, ErrNoCredentials) {
		return Session{}, false, false, ErrNoSession
	}
	if err != nil {
		return Session{}, false, false, err
	}
	p, err := s.parse(c, token)
	if err != nil {
		return Session{}, false, false, err
	}
	now := s.Clock()
	exp := time.Unix(p.Expires, 0)
	s.mu.Lock()
	_, revokedLocal = s.revoked[p.ID]
	_, pending = s.pendingRevoke[p.ID]
	s.mu.Unlock()
	revokedShared := s.Revocations != nil && s.Revocations.Revoked(p.ID)
	if !now.Before(exp) || revokedShared {
		return Session{}, false, false, ErrNoSession
	}
	mustChange, valid, err := s.validatePayloadUser(c, p)
	if err != nil {
		return Session{}, false, false, err
	}
	if !valid {
		return Session{}, false, false, ErrNoSession
	}
	if exp.Sub(now) < s.ttl()/2 {
		sess = s.issueWithMustChange(c, p, mustChange)
		sess.Renewed = true
		return sess, revokedLocal, pending, nil
	}
	return Session{ID: p.ID, Token: token, CSRF: s.issueWithMustChange(c, p, mustChange).CSRF, User: p.User, Name: p.Name, Roles: p.Roles, ExpiresAt: exp.UTC(), MustChange: mustChange, id: p.ID}, revokedLocal, pending, nil
}

// Logout ends a session. It is recorded in Revocations so that every node
// refuses the cookie, and the record outlives any renewed copy of the token
// (a renewal keeps the session id and moves the expiry out by at most one TTL).
//
// If the shared record cannot be written the error is returned. On
// domain.ErrClusterUpgrading (a node below protocol 24), the session is also
// ended in this node's memory and queued for FlushRevocations once the upgrade
// finishes, while returning ErrClusterUpgrading so callers do not treat the
// cluster-wide logout as complete. For any other error the session is left open
// on this node so the caller can retry.
func (s *Service) Logout(token string) error {
	sess, revokedLocal, pending, err := s.inspect(token)
	if err != nil || (revokedLocal && !pending) {
		return nil
	}
	now := s.Clock()
	until := sess.ExpiresAt
	if renewed := now.Add(s.ttl()); renewed.After(until) {
		until = renewed
	}
	if pending {
		s.mu.Lock()
		if prev := s.pendingRevoke[sess.id]; prev.After(until) {
			until = prev
		}
		s.mu.Unlock()
	}
	var shared error
	if s.Revocations != nil { // outside the lock: this may wait for the cluster
		if shared = s.Revocations.Revoke(sess.id, until, now); shared != nil && !errors.Is(shared, domain.ErrClusterUpgrading) {
			return shared
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revoked == nil {
		s.revoked = map[string]time.Time{}
	}
	for id, exp := range s.revoked {
		if !now.Before(exp) {
			delete(s.revoked, id)
		}
	}
	s.revoked[sess.id] = until
	if errors.Is(shared, domain.ErrClusterUpgrading) {
		if s.pendingRevoke == nil {
			s.pendingRevoke = map[string]time.Time{}
		}
		for id, exp := range s.pendingRevoke {
			if !now.Before(exp) {
				delete(s.pendingRevoke, id)
			}
		}
		s.pendingRevoke[sess.id] = until
	} else if s.pendingRevoke != nil {
		delete(s.pendingRevoke, sess.id)
	}
	return shared
}

// FlushRevocations retries session logouts that were only kept in memory while
// the cluster was upgrading (ErrClusterUpgrading). Once every node supports
// session revocation, calling this replicates them across the cluster.
func (s *Service) FlushRevocations() error {
	if s.Revocations == nil {
		return nil
	}
	now := s.Clock()
	type pending struct {
		id  string
		exp time.Time
	}
	s.mu.Lock()
	var list []pending
	for id, exp := range s.pendingRevoke {
		if !now.Before(exp) {
			delete(s.pendingRevoke, id)
			continue
		}
		list = append(list, pending{id: id, exp: exp})
	}
	s.mu.Unlock()
	for _, p := range list {
		if err := s.Revocations.Revoke(p.id, p.exp, now); err != nil {
			return err
		}
		s.mu.Lock()
		if s.pendingRevoke[p.id].Equal(p.exp) {
			delete(s.pendingRevoke, p.id)
		}
		s.mu.Unlock()
	}
	return nil
}

// ChangePassword sets a new password, which ends every session; the caller
// gets a fresh token for the same session.
func (s *Service) ChangePassword(token, current, next string) (Session, error) {
	sess, err := s.Session(token)
	if err != nil {
		return Session{}, err
	}
	c, err := s.loadCredentials()
	if err != nil {
		return Session{}, err
	}
	if s.Users != nil {
		u, uerr := s.Users.GetUser(context.Background(), sess.User)
		switch {
		case uerr == nil:
			if !s.verifyHash(u.Salt, u.Hash, current) {
				return Session{}, ErrInvalidCredentials
			}
			if len(next) < minPasswordLen || len(next) > MaxPasswordLen {
				return Session{}, ErrWeakPassword
			}
			mustChange := false
			updated, perr := s.UpdateUser(context.Background(), u.ID, UpdateUserInput{Password: &next, MustChange: &mustChange})
			if perr != nil {
				return Session{}, perr
			}
			gen := updated.SessionGen
			fresh := s.issueWithMustChange(c, payload{ID: sess.id, User: updated.ID, Name: updated.DisplayName(), Roles: sess.Roles, UGen: &gen}, false)
			fresh.Renewed = true
			return fresh, nil
		case errors.Is(uerr, domain.ErrNotFound):
			if sess.User != AdminUser {
				return Session{}, ErrNoSession
			}
		default:
			return Session{}, uerr
		}
	}
	if !s.verify(c, current) {
		return Session{}, ErrInvalidCredentials
	}
	if len(next) < minPasswordLen || len(next) > MaxPasswordLen {
		return Session{}, ErrWeakPassword
	}
	if err := s.SetPassword(next); err != nil {
		return Session{}, err
	}
	if c, err = s.loadCredentials(); err != nil {
		return Session{}, err
	}
	fresh := s.issue(c, payload{ID: sess.id, User: sess.User, Name: sess.Name, Roles: sess.Roles})
	fresh.Renewed = true
	return fresh, nil
}
