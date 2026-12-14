package httpapi

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/oauth"
	"github.com/db-branch/db-branch/pkg/ext"
)

// OAuth is the OAuth 2.1 authorization server use case the HTTP layer needs.
type OAuth interface {
	RegisterClient(ctx context.Context, in oauth.RegisterClientInput) (domain.OAuthClient, error)
	GetClient(ctx context.Context, clientID string) (domain.OAuthClient, error)
	IssueCode(ctx context.Context, in oauth.IssueCodeInput) (string, domain.OAuthCode, error)
	ExchangeCode(ctx context.Context, in oauth.ExchangeCodeInput) (oauth.TokenPair, domain.OAuthGrant, error)
	Refresh(ctx context.Context, in oauth.RefreshInput) (oauth.TokenPair, domain.OAuthGrant, error)
	AuthenticateAccessToken(ctx context.Context, rawToken string) (ext.Principal, domain.OAuthGrant, error)
	RevokeToken(ctx context.Context, rawToken string) (grantID, owner string, revoked bool, err error)
	ListOwnedGrants(ctx context.Context, owner string) ([]domain.OAuthGrant, error)
	RevokeOwnedGrant(ctx context.Context, owner, id string) error
	RevokeByOwner(ctx context.Context, owner string) error
}

const (
	pathOAuthProtectedResource    = "/.well-known/oauth-protected-resource"
	pathOAuthProtectedResourceMCP = "/.well-known/oauth-protected-resource/v1/mcp"
	pathOAuthProtectedResourceV1  = "/.well-known/oauth-protected-resource/v1"
	pathOAuthAuthServer           = "/.well-known/oauth-authorization-server"
	pathOAuthRegister             = "/oauth/register"
	pathOAuthAuthorize            = "/oauth/authorize"
	pathOAuthToken                = "/oauth/token"
	pathOAuthRevoke               = "/oauth/revoke"

	oauthFlowCookiePrefix = "dbb_oauth_"
	oauthFlowTTL          = 10 * time.Minute
)

type oauthFlow struct {
	ID            string `json:"id"`
	ClientID      string `json:"cid"`
	ClientName    string `json:"cname"`
	RedirectURI   string `json:"ruri"`
	RedirectHost  string `json:"rhost"`
	CodeChallenge string `json:"cc"`
	State         string `json:"st,omitempty"`
	Scope         string `json:"sc"`
	Resource      string `json:"res"`
	Issuer        string `json:"iss"`
	ExpiresAt     int64  `json:"exp"`
}

func (s *Server) handleOAuthPublic(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case pathOAuthProtectedResource, pathOAuthProtectedResourceMCP, pathOAuthProtectedResourceV1:
		if r.Method == http.MethodGet {
			s.oauthProtectedResource(w, r)
			return true
		}
	case pathOAuthAuthServer:
		if r.Method == http.MethodGet {
			s.oauthAuthServer(w, r)
			return true
		}
	case pathOAuthRegister:
		if r.Method == http.MethodPost {
			s.oauthRegister(w, r)
			return true
		}
	case pathOAuthAuthorize:
		if r.Method == http.MethodGet {
			s.oauthAuthorize(w, r)
			return true
		}
	case pathOAuthToken:
		if r.Method == http.MethodPost {
			s.oauthToken(w, r)
			return true
		}
	case pathOAuthRevoke:
		if r.Method == http.MethodPost {
			s.oauthRevoke(w, r)
			return true
		}
	}
	return false
}

func (s *Server) setMCPAuthenticateHeader(w http.ResponseWriter, r *http.Request, invalidToken bool) {
	if s.OAuth == nil {
		return
	}
	origin, err := s.oauthOrigin(r)
	if err != nil {
		return
	}
	meta := origin + pathOAuthProtectedResourceMCP
	if invalidToken {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="invalid_token", resource_metadata=%q, scope="branches"`, meta))
		return
	}
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="branches"`, meta))
}

func (s *Server) oauthOrigin(r *http.Request) (string, error) {
	if s.PublicURL != nil {
		if pub := strings.TrimSpace(s.PublicURL()); pub != "" {
			return domain.ValidatePublicOrigin(pub)
		}
	}
	host, port, err := parseRequestHost(r.Host)
	if err != nil {
		return "", err
	}
	if !s.isAllowedOAuthHost(r.Context(), host, port) {
		return "", fmt.Errorf("unrecognized host %q", r.Host)
	}
	return "https://" + strings.ToLower(r.Host), nil
}

func parseRequestHost(raw string) (host, port string, err error) {
	if raw == "" || len(raw) > 255 {
		return "", "", errors.New("empty or oversized host")
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '@' || r == '?' || r == '#' || r == '\\' {
			return "", "", errors.New("invalid host character")
		}
	}
	u, err := url.Parse("https://" + raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return "", "", errors.New("malformed host")
	}
	if p := u.Port(); p != "" {
		n, perr := strconv.Atoi(p)
		if perr != nil || n < 1 || n > 65535 {
			return "", "", errors.New("invalid host port")
		}
		return u.Hostname(), p, nil
	}
	return u.Hostname(), "", nil
}

func (s *Server) isAllowedOAuthHost(ctx context.Context, host, port string) bool {
	if s.ConsolePort > 0 && port != strconv.Itoa(s.ConsolePort) && !(port == "" && s.ConsolePort == 443) {
		return false
	}
	return slices.Contains(s.allowedHostnames(ctx), strings.ToLower(host))
}

func (s *Server) allowedHostnames(ctx context.Context) []string {
	var out []string
	add := func(raw string) {
		if raw == "" {
			return
		}
		h, _, err := parseRequestHost(raw)
		if err == nil {
			out = append(out, strings.ToLower(h))
		}
	}
	add(s.Node)
	add(s.Host)
	out = append(out, "localhost", "127.0.0.1", "::1")
	for _, addr := range s.LocalAddrs {
		add(addr)
	}
	if s.Cluster != nil {
		if st, err := s.Cluster.Status(ctx); err == nil {
			for _, n := range st.Nodes {
				add(n.Name)
				add(n.Host)
				add(n.Address)
			}
		}
	}
	return out
}

func (s *Server) oauthProtectedResource(w http.ResponseWriter, r *http.Request) {
	if s.OAuth == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "OAuth is not available on this node")
		return
	}
	origin, err := s.oauthOrigin(r)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	resource := origin + "/v1/mcp"
	resourceName := "db-branch MCP"
	if r.URL.Path == pathOAuthProtectedResourceV1 {
		resource = origin + "/v1"
		resourceName = "db-branch CLI"
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 resource,
		"authorization_servers":    []string{origin},
		"scopes_supported":         []string{domain.ScopeBranches},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            resourceName,
	})
}

func (s *Server) oauthAuthServer(w http.ResponseWriter, r *http.Request) {
	if s.OAuth == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "OAuth is not available on this node")
		return
	}
	origin, err := s.oauthOrigin(r)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                     origin,
		"authorization_endpoint":                     origin + pathOAuthAuthorize,
		"token_endpoint":                             origin + pathOAuthToken,
		"registration_endpoint":                      origin + pathOAuthRegister,
		"revocation_endpoint":                        origin + pathOAuthRevoke,
		"scopes_supported":                           []string{domain.ScopeBranches},
		"response_types_supported":                   []string{"code"},
		"response_modes_supported":                   []string{"query"},
		"grant_types_supported":                      []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":      []string{"none"},
		"revocation_endpoint_auth_methods_supported": []string{"none"},
		"code_challenge_methods_supported":           []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	})
}

func (s *Server) oauthRegister(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.OAuth == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "OAuth is not available on this node")
		return
	}
	if _, err := s.oauthOrigin(r); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if ok, retry := s.oauthRegLimiter.Allow(ClientKey(s.ClientIP(r)), 20, time.Hour); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		s.audit(r, Anonymous, "oauth.client.register", ext.Resource{Kind: "oauth"}, ext.OutcomeDenied, http.StatusTooManyRequests)
		writeOAuthError(w, http.StatusTooManyRequests, "too_many_requests", "too many client registrations; try again later")
		return
	}
	var in struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		Scope                   string   `json:"scope"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		s.audit(r, Anonymous, "oauth.client.register", ext.Resource{Kind: "oauth"}, ext.OutcomeFailed, http.StatusBadRequest)
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}
	c, err := s.OAuth.RegisterClient(r.Context(), oauth.RegisterClientInput{
		ClientName:              in.ClientName,
		RedirectURIs:            in.RedirectURIs,
		TokenEndpointAuthMethod: in.TokenEndpointAuthMethod,
		GrantTypes:              in.GrantTypes,
		ResponseTypes:           in.ResponseTypes,
		Scope:                   in.Scope,
	})
	if err != nil {
		status := http.StatusBadRequest
		code := "invalid_client_metadata"
		if errors.Is(err, domain.ErrClusterUpgrading) {
			status, code = http.StatusServiceUnavailable, "temporarily_unavailable"
		} else if errors.Is(err, domain.ErrOAuthTooManyClients) {
			status, code = http.StatusTooManyRequests, "too_many_requests"
		}
		s.audit(r, Anonymous, "oauth.client.register", ext.Resource{Kind: "oauth"}, ext.OutcomeFailed, status)
		writeOAuthError(w, status, code, err.Error())
		return
	}
	s.audit(r, Anonymous, "oauth.client.register", ext.Resource{Kind: "oauth", Name: c.ID}, ext.OutcomeOK, http.StatusCreated)
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        c.CreatedAt.Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

func (s *Server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.OAuth == nil || s.Auth == nil {
		http.Error(w, "OAuth is not available on this node", http.StatusServiceUnavailable)
		return
	}
	origin, err := s.oauthOrigin(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	client, err := s.OAuth.GetClient(r.Context(), q.Get("client_id"))
	if err != nil {
		http.Error(w, "invalid client_id", http.StatusBadRequest)
		return
	}
	redirectURI := q.Get("redirect_uri")
	if !slices.Contains(client.RedirectURIs, redirectURI) {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	redirectHost, err := domain.ValidateOAuthRedirectURI(redirectURI)
	if err != nil {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	state := q.Get("state")
	redirectErr := func(code, desc string) {
		http.Redirect(w, r, oauthRedirectURL(redirectURI, url.Values{
			"error":             {code},
			"error_description": {desc},
			"state":             {state},
			"iss":               {origin},
		}), http.StatusFound)
	}
	if q.Get("response_type") != "code" {
		redirectErr("unsupported_response_type", "response_type must be code")
		return
	}
	if q.Get("code_challenge_method") != "S256" || !domain.ValidateOAuthPKCEChallenge(q.Get("code_challenge")) {
		redirectErr("invalid_request", "PKCE S256 code_challenge is required")
		return
	}
	scope, err := oauth.NormalizeScope(q.Get("scope"))
	if err != nil {
		redirectErr("invalid_scope", err.Error())
		return
	}
	resource, ok := validateOAuthTargetResource(origin, q.Get("resource"), true)
	if !ok {
		redirectErr("invalid_target", "resource must be "+origin+"/v1/mcp or "+origin+"/v1")
		return
	}

	flowID := randomHex(12)
	flow := oauthFlow{
		ID:            flowID,
		ClientID:      client.ID,
		ClientName:    client.Name,
		RedirectURI:   redirectURI,
		RedirectHost:  redirectHost,
		CodeChallenge: q.Get("code_challenge"),
		State:         state,
		Scope:         scope,
		Resource:      resource,
		Issuer:        origin,
		ExpiresAt:     s.oauthNow().Add(oauthFlowTTL).Unix(),
	}
	sealed, err := s.sealOAuthFlow(flow)
	if err != nil {
		http.Error(w, "OAuth authorization is temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: oauthFlowCookiePrefix + flowID, Value: sealed, Path: "/", MaxAge: int(oauthFlowTTL.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/oauth/consent?flow="+url.QueryEscape(flowID), http.StatusFound)
}

func (s *Server) getOAuthConsent(w http.ResponseWriter, r *http.Request) {
	if s.OAuth == nil || s.Auth == nil {
		writeError(w, http.StatusServiceUnavailable, "not_initialized", "OAuth is not available on this node")
		return
	}
	if !s.requireConsentSession(w, r) {
		return
	}
	flow, err := s.readOAuthFlow(r, r.URL.Query().Get("flow"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	p := principalOf(r)
	name := p.Name
	if name == "" {
		name = p.ID
	}
	roles := p.Roles
	if roles == nil {
		roles = []string{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"flow":            flow.ID,
		"client_id":       flow.ClientID,
		"client_name":     flow.ClientName,
		"client_verified": false,
		"redirect_uri":    flow.RedirectURI,
		"redirect_host":   flow.RedirectHost,
		"scope":           flow.Scope,
		"resource":        flow.Resource,
		"user":            map[string]any{"id": p.ID, "name": name, "roles": roles},
	})
}

func (s *Server) postOAuthConsent(w http.ResponseWriter, r *http.Request) {
	if s.OAuth == nil || s.Auth == nil {
		writeError(w, http.StatusServiceUnavailable, "not_initialized", "OAuth is not available on this node")
		return
	}
	if !s.requireConsentSession(w, r) {
		return
	}
	var in struct {
		Flow     string `json:"flow"`
		Decision string `json:"decision"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Decision != "approve" && in.Decision != "deny" {
		writeError(w, http.StatusBadRequest, "invalid_request", "decision must be approve or deny")
		return
	}
	flow, err := s.readOAuthFlow(r, in.Flow)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: oauthFlowCookiePrefix + flow.ID, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	auditAs(r, "oauth:"+flow.ClientID)
	p := principalOf(r)
	if in.Decision == "deny" {
		s.audit(r, p, "oauth.authorize", ext.Resource{Kind: "oauth", Name: flow.ClientID}, ext.OutcomeDenied, http.StatusOK)
		writeJSON(w, http.StatusOK, map[string]string{
			"redirect_to": oauthRedirectURL(flow.RedirectURI, url.Values{
				"error": {"access_denied"},
				"state": {flow.State},
				"iss":   {flow.Issuer},
			}),
		})
		return
	}
	code, _, err := s.OAuth.IssueCode(r.Context(), oauth.IssueCodeInput{
		Principal:     p,
		ClientID:      flow.ClientID,
		RedirectURI:   flow.RedirectURI,
		CodeChallenge: flow.CodeChallenge,
		Scope:         flow.Scope,
		Resource:      flow.Resource,
	})
	if err != nil {
		s.audit(r, p, "oauth.authorize", ext.Resource{Kind: "oauth", Name: flow.ClientID}, ext.OutcomeFailed, http.StatusBadRequest)
		fail(w, err)
		return
	}
	s.audit(r, p, "oauth.authorize", ext.Resource{Kind: "oauth", Name: flow.ClientID}, ext.OutcomeOK, http.StatusOK)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{
		"redirect_to": oauthRedirectURL(flow.RedirectURI, url.Values{
			"code":  {code},
			"state": {flow.State},
			"iss":   {flow.Issuer},
		}),
	})
}

func (s *Server) requireConsentSession(w http.ResponseWriter, r *http.Request) bool {
	p := principalOf(r)
	if slices.ContainsFunc(p.Roles, func(role string) bool { return strings.HasPrefix(role, "scope:") }) {
		writeError(w, http.StatusForbidden, "forbidden", "sign in to the console to authorize MCP")
		return false
	}
	if _, ok := s.current(r); !ok {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "sign in to the console to authorize MCP")
		return false
	}
	return true
}

func (s *Server) oauthToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	if s.OAuth == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "OAuth is not available on this node")
		return
	}
	origin, err := s.oauthOrigin(r)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if ok, retry := s.oauthTokLimiter.Allow(ClientKey(s.ClientIP(r)), 120, time.Minute); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeOAuthError(w, http.StatusTooManyRequests, "too_many_requests", "too many token requests")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}
	resource, ok := validateOAuthTargetResource(origin, r.PostForm.Get("resource"), false)
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+origin+"/v1/mcp or "+origin+"/v1")
		return
	}

	grantType := r.PostForm.Get("grant_type")
	switch grantType {
	case "authorization_code":
		clientID := r.PostForm.Get("client_id")
		pair, grant, err := s.OAuth.ExchangeCode(r.Context(), oauth.ExchangeCodeInput{
			Code:         r.PostForm.Get("code"),
			ClientID:     clientID,
			RedirectURI:  r.PostForm.Get("redirect_uri"),
			CodeVerifier: r.PostForm.Get("code_verifier"),
			Resource:     resource,
		})
		if err != nil {
			s.failOAuthToken(w, r, Anonymous, clientID, err)
			return
		}
		if _, err := s.resolvePrincipal(r.Context(), ext.Principal{ID: grant.Owner, Name: grant.OwnerName, Roles: grant.OwnerRoles}); err != nil {
			_ = s.OAuth.RevokeOwnedGrant(r.Context(), grant.Owner, grant.ID)
			s.audit(r, ext.Principal{ID: grant.Owner, Name: grant.OwnerName}, "oauth.token.issue", ext.Resource{Kind: "oauth", Name: grant.ID}, ext.OutcomeDenied, http.StatusBadRequest)
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "account is disabled or removed")
			return
		}
		s.audit(r, ext.Principal{ID: grant.Owner, Name: grant.OwnerName}, "oauth.token.issue", ext.Resource{Kind: "oauth", Name: grant.ID}, ext.OutcomeOK, http.StatusOK)
		writeJSON(w, http.StatusOK, pair)
	case "refresh_token":
		clientID := r.PostForm.Get("client_id")
		pair, grant, err := s.OAuth.Refresh(r.Context(), oauth.RefreshInput{
			RefreshToken: r.PostForm.Get("refresh_token"),
			ClientID:     clientID,
			Resource:     resource,
		})
		if err != nil {
			if errors.Is(err, domain.ErrOAuthTokenReuse) {
				s.audit(r, Anonymous, "oauth.token.reuse", ext.Resource{Kind: "oauth", Name: clientID}, ext.OutcomeDenied, http.StatusBadRequest)
				s.audit(r, Anonymous, "oauth.token.revoke", ext.Resource{Kind: "oauth", Name: clientID}, ext.OutcomeOK, http.StatusBadRequest)
			} else {
				s.audit(r, Anonymous, "oauth.token.issue", ext.Resource{Kind: "oauth", Name: clientID}, ext.OutcomeFailed, http.StatusBadRequest)
			}
			s.failOAuthToken(w, r, Anonymous, clientID, err)
			return
		}
		if _, err := s.resolvePrincipal(r.Context(), ext.Principal{ID: grant.Owner, Name: grant.OwnerName, Roles: grant.OwnerRoles}); err != nil {
			_ = s.OAuth.RevokeOwnedGrant(r.Context(), grant.Owner, grant.ID)
			s.audit(r, ext.Principal{ID: grant.Owner, Name: grant.OwnerName}, "oauth.token.revoke", ext.Resource{Kind: "oauth", Name: grant.ID}, ext.OutcomeOK, http.StatusBadRequest)
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "account is disabled or removed")
			return
		}
		s.audit(r, ext.Principal{ID: grant.Owner, Name: grant.OwnerName}, "oauth.token.issue", ext.Resource{Kind: "oauth", Name: grant.ID}, ext.OutcomeOK, http.StatusOK)
		writeJSON(w, http.StatusOK, pair)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

func (s *Server) failOAuthToken(w http.ResponseWriter, r *http.Request, p ext.Principal, target string, err error) {
	if errors.Is(err, domain.ErrClusterUpgrading) {
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", err.Error())
		return
	}
	if errors.Is(err, domain.ErrOAuthInvalidClient) {
		s.audit(r, p, "oauth.token.issue", ext.Resource{Kind: "oauth", Name: target}, ext.OutcomeFailed, http.StatusBadRequest)
		writeOAuthError(w, http.StatusBadRequest, "invalid_client", err.Error())
		return
	}
	if errors.Is(err, domain.ErrOAuthInvalidGrant) || errors.Is(err, domain.ErrOAuthTokenReuse) {
		if !errors.Is(err, domain.ErrOAuthTokenReuse) {
			s.audit(r, p, "oauth.token.issue", ext.Resource{Kind: "oauth", Name: target}, ext.OutcomeFailed, http.StatusBadRequest)
		}
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", err.Error())
		return
	}
	internalError(w, err)
}

func (s *Server) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.OAuth == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "OAuth is not available on this node")
		return
	}
	if _, err := s.oauthOrigin(r); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}
	tok := r.PostForm.Get("token")
	if tok == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	grantID, owner, revoked, err := s.OAuth.RevokeToken(r.Context(), tok)
	if err != nil {
		if errors.Is(err, domain.ErrClusterUpgrading) {
			writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", err.Error())
			return
		}
		internalError(w, err)
		return
	}
	if revoked {
		if grantID != "" {
			s.revokeTunnels(r.Context(), "auth:oauth:"+grantID, "token_revoked")
		}
		s.audit(r, ext.Principal{ID: owner}, "oauth.token.revoke", ext.Resource{Kind: "oauth", Name: grantID}, ext.OutcomeOK, http.StatusOK)
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) authenticateOAuthBearer(ctx context.Context, r *http.Request, raw string) (ext.Principal, string, error) {
	if s.OAuth == nil {
		return ext.Principal{}, "", ext.ErrUnauthenticated
	}
	p, grant, err := s.OAuth.AuthenticateAccessToken(ctx, raw)
	if err != nil {
		return ext.Principal{}, "", err
	}
	if !s.oauthResourceAllowed(ctx, r, grant.Resource) {
		return ext.Principal{}, "", ext.ErrUnauthenticated
	}
	resolved, err := s.resolvePrincipal(ctx, p)
	if err != nil {
		return ext.Principal{}, "", err
	}
	return resolved, "oauth:" + grant.ID, nil
}

func validateOAuthTargetResource(origin, raw string, defaultToMCP bool) (string, bool) {
	wantMCP := origin + "/v1/mcp"
	wantV1 := origin + "/v1"
	switch raw {
	case "":
		if defaultToMCP {
			return wantMCP, true
		}
		return "", true
	case wantMCP, wantV1:
		return raw, true
	default:
		return "", false
	}
}

func oauthResourcePathMatches(reqPath, resPath string) bool {
	if resPath == "/v1/mcp" {
		return reqPath == "/v1/mcp"
	}
	if resPath == "/v1" {
		return (reqPath == "/v1" || strings.HasPrefix(reqPath, "/v1/")) && reqPath != "/v1/mcp" && !strings.HasPrefix(reqPath, "/v1/mcp/")
	}
	return false
}

func (s *Server) oauthResourceAllowed(ctx context.Context, r *http.Request, grantResource string) bool {
	origin, err := s.oauthOrigin(r)
	if err != nil {
		return false
	}
	switch grantResource {
	case origin + "/v1/mcp":
		return oauthResourcePathMatches(r.URL.Path, "/v1/mcp")
	case origin + "/v1":
		return oauthResourcePathMatches(r.URL.Path, "/v1")
	}
	// In multi-node cluster mode without an explicit PublicURL, allow a grant
	// minted on another member node's /v1/mcp or /v1 endpoint.
	if s.Cluster != nil && (s.PublicURL == nil || strings.TrimSpace(s.PublicURL()) == "") {
		u, uerr := url.Parse(grantResource)
		if uerr == nil && strings.EqualFold(u.Scheme, "https") && oauthResourcePathMatches(r.URL.Path, u.Path) && u.RawQuery == "" && u.Fragment == "" {
			if s.isAllowedOAuthHost(ctx, u.Hostname(), u.Port()) {
				return true
			}
		}
	}
	return false
}

func (s *Server) oauthFlowKey() ([]byte, error) {
	if s.Auth == nil {
		return nil, errors.New("auth service not initialized")
	}
	k, err := s.Auth.SigningKey()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte("db-branch-oauth-flow-v1:"), k...))
	return sum[:], nil
}

func (s *Server) sealOAuthFlow(flow oauthFlow) (string, error) {
	key, err := s.oauthFlowKey()
	if err != nil {
		return "", err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	plain, _ := json.Marshal(flow)
	ct := gcm.Seal(nonce, nonce, plain, []byte("dbb-oauth-flow:"+flow.ID))
	return base64.RawURLEncoding.EncodeToString(ct), nil
}

func (s *Server) readOAuthFlow(r *http.Request, flowID string) (oauthFlow, error) {
	if flowID == "" || len(flowID) > 64 {
		return oauthFlow{}, errors.New("missing OAuth authorization flow")
	}
	c, err := r.Cookie(oauthFlowCookiePrefix + flowID)
	if err != nil {
		return oauthFlow{}, errors.New("OAuth authorization session expired; start again from your client")
	}
	key, err := s.oauthFlowKey()
	if err != nil {
		return oauthFlow{}, errors.New("OAuth authorization is temporarily unavailable")
	}
	buf, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return oauthFlow{}, errors.New("invalid OAuth authorization session")
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return oauthFlow{}, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return oauthFlow{}, err
	}
	ns := gcm.NonceSize()
	if len(buf) < ns+gcm.Overhead() {
		return oauthFlow{}, errors.New("invalid OAuth authorization session")
	}
	plain, err := gcm.Open(nil, buf[:ns], buf[ns:], []byte("dbb-oauth-flow:"+flowID))
	if err != nil {
		return oauthFlow{}, errors.New("invalid OAuth authorization session")
	}
	var flow oauthFlow
	if err := json.Unmarshal(plain, &flow); err != nil || flow.ID != flowID {
		return oauthFlow{}, errors.New("invalid OAuth authorization session")
	}
	if s.oauthNow().Unix() >= flow.ExpiresAt {
		return oauthFlow{}, errors.New("OAuth authorization request expired; start again from your client")
	}
	return flow, nil
}

func oauthRedirectURL(base string, params url.Values) string {
	u, _ := url.Parse(base)
	q := u.Query()
	for k, vs := range params {
		for _, v := range vs {
			if v != "" {
				q.Set(k, v)
			}
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func (s *Server) oauthNow() time.Time {
	if s.Auth != nil && s.Auth.Clock != nil {
		return s.Auth.Clock()
	}
	return time.Now()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// LocalInterfaceAddrs returns non-unspecified IP strings on this host for host validation.
func LocalInterfaceAddrs() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && !ipNet.IP.IsUnspecified() {
			out = append(out, ipNet.IP.String())
		}
	}
	return out
}
