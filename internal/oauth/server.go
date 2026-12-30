package oauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"

	"github.com/krau/btts/internal/audit"
)

const (
	DefaultScope                 = "mcp:read"
	DefaultRefreshRotationLeeway = 3 * time.Minute
	defaultAccessTokenTTL        = time.Hour
	defaultRefreshTokenTTL       = 30 * 24 * time.Hour
	authCodeTTL                  = 2 * time.Minute
	maxDynamicClients            = 512
	maxPendingCodes              = 1024
	maxRefreshFamilies           = 4096
	csrfCookieName               = "btts_mcp_oauth_csrf"
	accessTokenPrefix            = "bttsmcp_at."
	refreshTokenPrefix           = "bttsmcp_rt."

	staticConfidentialAuthMethod = "client_secret_any"
)

var signingScryptSalt = []byte("btts-mcp-oauth-signing-v1-salt")

// Grant binds an OAuth session to a specific subject and chat access boundary.
type Grant struct {
	Subject        string  `json:"sub,omitempty"`
	Master         bool    `json:"master,omitempty"`
	APIKeyID       uint    `json:"api_key_id,omitempty"`
	AllowedChatIDs []int64 `json:"allowed_chat_ids,omitempty"`
}

func cloneGrant(g Grant) Grant {
	cp := g
	if len(g.AllowedChatIDs) > 0 {
		cp.AllowedChatIDs = append([]int64(nil), g.AllowedChatIDs...)
	}
	return cp
}

// VerifiedToken holds the verified claims of an OAuth access token.
type VerifiedToken struct {
	ClientID string
	Grant    Grant
	Scope    string
	Resource string
}

// Config configures the built-in MCP OAuth 2.1 authorization server.
type Config struct {
	// PublicURL is the external base URL (e.g. https://btts.example.com).
	// Strongly recommended in production behind reverse proxies. When empty,
	// the issuer is derived from the request Host (and proxy headers only when
	// TrustProxyHeaders is true).
	PublicURL string

	// TrustProxyHeaders permits deriving scheme/host/client IP from X-Forwarded-*
	// and Cloudflare headers when PublicURL is unset. Keep false unless strictly
	// behind a trusted reverse proxy that strips client-supplied forwarded headers.
	TrustProxyHeaders bool

	// AdminPassword protects the browser consent page and derives HMAC token signing keys
	// via scrypt when SigningSecret is empty. Required unless CredentialVerifier + SigningSecret are both set.
	AdminPassword string

	// AdminAllowedChats optionally restricts sessions authorized via AdminPassword
	// to a specific list of chat IDs. Empty grants master (all indexed chats) access.
	AdminAllowedChats []int64

	// CredentialVerifier optionally validates non-admin credentials (such as scoped
	// database sub-API keys or static scoped MCP tokens) entered on the consent page.
	CredentialVerifier func(ctx context.Context, secret string) (Grant, bool)

	// RefreshGrantResolver optionally re-validates a Grant during refresh_token exchange
	// (for example, checking that a database sub-API key still exists and picking up updated chat scopes).
	RefreshGrantResolver func(ctx context.Context, g Grant) (Grant, bool)

	// SigningSecret is an optional independent secret for HMAC token signing.
	// When empty, a 32-byte key is derived deterministically from AdminPassword via scrypt.
	SigningSecret string

	// StateFile optionally persists dynamically registered clients and refresh token
	// families to a 0600 JSON file so sessions survive restarts with strict rotation
	// and reuse detection.
	StateFile string

	// DisableDCR disables RFC 7591 Dynamic Client Registration (/oauth/register).
	DisableDCR bool

	// StaticClientID / StaticClientSecret optionally pre-register a client.
	// StaticRedirectURIs is required whenever StaticClientID is set.
	StaticClientID     string
	StaticClientSecret string
	StaticRedirectURIs []string

	AccessTokenTTL  time.Duration
	RefreshTokenTTL time.Duration
	// RefreshRotationLeeway permits idempotent replay of the immediately previous
	// refresh token generation (Gen == current-1) within this window after rotation
	// without revoking the family. Zero enforces strict single-use rotation;
	// negative values are rejected.
	RefreshRotationLeeway time.Duration
	Audit                 *audit.Logger
}

type registeredClient struct {
	ClientID                string
	ClientSecretHash        [32]byte
	HasSecret               bool
	ClientName              string
	RedirectURIs            []string
	TokenEndpointAuthMethod string
	Static                  bool
	Authorized              bool
	CreatedAt               time.Time
	LastUsedAt              time.Time
}

type authCodeRecord struct {
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	Resource            string
	Grant               Grant
	ExpiresAt           time.Time
}

type tokenPayload struct {
	Type           string  `json:"typ"`
	Subject        string  `json:"sub"`
	ClientID       string  `json:"cid"`
	Public         bool    `json:"pub,omitempty"`
	Master         bool    `json:"mst,omitempty"`
	APIKeyID       uint    `json:"kid,omitempty"`
	AllowedChatIDs []int64 `json:"chats,omitempty"`
	Scope          string  `json:"scp,omitempty"`
	Resource       string  `json:"aud,omitempty"`
	FamilyID       string  `json:"fid,omitempty"`
	Gen            int     `json:"gen,omitempty"`
	IssuedAt       int64   `json:"iat"`
	Expires        int64   `json:"exp"`
}

func (p *tokenPayload) grant() Grant {
	return Grant{
		Subject:        p.Subject,
		Master:         p.Master,
		APIKeyID:       p.APIKeyID,
		AllowedChatIDs: append([]int64(nil), p.AllowedChatIDs...),
	}
}

// Server implements OAuth 2.1 + PKCE + RFC 9728 + RFC 8414 + RFC 7591 for BTTS MCP.
type Server struct {
	publicURL             string
	trustProxyHeaders     bool
	disableDCR            bool
	stateFile             string
	hasAdminPassword      bool
	passwordHash          [32]byte
	adminAllowedChats     []int64
	credentialVerifier    func(ctx context.Context, secret string) (Grant, bool)
	refreshGrantResolver  func(ctx context.Context, g Grant) (Grant, bool)
	signingKey            [32]byte
	accessTokenTTL        time.Duration
	refreshTokenTTL       time.Duration
	refreshRotationLeeway time.Duration
	audit                 *audit.Logger
	now                   func() time.Time

	registerLimiter  *IPRateLimiter
	authorizeLimiter *IPRateLimiter
	tokenLimiter     *IPRateLimiter

	mu              sync.Mutex
	clients         map[string]*registeredClient
	dynamicOrder    []string
	codes           map[string]*authCodeRecord
	refreshFamilies map[string]*refreshFamily
	staticClientID  string
}

// New creates an OAuth Server after validating Config.
func New(cfg Config) (*Server, error) {
	hasAdminPass := strings.TrimSpace(cfg.AdminPassword) != ""
	hasSigningSecret := strings.TrimSpace(cfg.SigningSecret) != ""
	if !hasAdminPass && (cfg.CredentialVerifier == nil || !hasSigningSecret) {
		return nil, errors.New("oauth requires a non-empty admin_password (or mcp.auth_token / api.key) to authenticate and sign tokens")
	}

	pubURL := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if pubURL != "" {
		u, err := url.Parse(pubURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("invalid oauth public_url %q (expected scheme://host[:port])", cfg.PublicURL)
		}
	}

	stateFile, err := expandHomePath(cfg.StateFile)
	if err != nil {
		return nil, err
	}

	accessTTL := cfg.AccessTokenTTL
	if accessTTL <= 0 {
		accessTTL = defaultAccessTokenTTL
	}
	refreshTTL := cfg.RefreshTokenTTL
	if refreshTTL <= 0 {
		refreshTTL = defaultRefreshTokenTTL
	}
	if cfg.RefreshRotationLeeway < 0 {
		return nil, fmt.Errorf("invalid oauth refresh_rotation_leeway %v (must be >= 0)", cfg.RefreshRotationLeeway)
	}

	var signingKey [32]byte
	if hasSigningSecret {
		signingKey = sha256.Sum256([]byte("btts-mcp-oauth-signing-v1:" + cfg.SigningSecret))
	} else {
		derived, err := scrypt.Key([]byte(cfg.AdminPassword), signingScryptSalt, 32768, 8, 1, 32)
		if err != nil {
			return nil, fmt.Errorf("derive oauth signing key: %w", err)
		}
		copy(signingKey[:], derived)
	}

	var passHash [32]byte
	if hasAdminPass {
		passHash = sha256.Sum256([]byte(cfg.AdminPassword))
	}

	s := &Server{
		publicURL:             pubURL,
		trustProxyHeaders:     cfg.TrustProxyHeaders,
		disableDCR:            cfg.DisableDCR,
		stateFile:             stateFile,
		hasAdminPassword:      hasAdminPass,
		passwordHash:          passHash,
		adminAllowedChats:     append([]int64(nil), cfg.AdminAllowedChats...),
		credentialVerifier:    cfg.CredentialVerifier,
		refreshGrantResolver:  cfg.RefreshGrantResolver,
		signingKey:            signingKey,
		accessTokenTTL:        accessTTL,
		refreshTokenTTL:       refreshTTL,
		refreshRotationLeeway: cfg.RefreshRotationLeeway,
		audit:                 cfg.Audit,
		now:                   time.Now,
		registerLimiter:       NewIPRateLimiter(10, 10.0/60.0),
		authorizeLimiter:      NewIPRateLimiter(10, 10.0/60.0),
		tokenLimiter:          NewIPRateLimiter(30, 30.0/60.0),
		clients:               make(map[string]*registeredClient),
		codes:                 make(map[string]*authCodeRecord),
		refreshFamilies:       make(map[string]*refreshFamily),
	}

	if cid := strings.TrimSpace(cfg.StaticClientID); cid != "" {
		redirects := cleanNonEmpty(cfg.StaticRedirectURIs)
		if len(redirects) == 0 {
			return nil, errors.New("static OAuth client requires at least one redirect URI (mcp.oauth.static_redirect_uris)")
		}
		rc := &registeredClient{
			ClientID:     cid,
			ClientName:   cid,
			RedirectURIs: redirects,
			Static:       true,
			Authorized:   true,
			CreatedAt:    time.Now(),
		}
		if secret := strings.TrimSpace(cfg.StaticClientSecret); secret != "" {
			rc.ClientSecretHash = sha256.Sum256([]byte(secret))
			rc.HasSecret = true
			rc.TokenEndpointAuthMethod = staticConfidentialAuthMethod
		} else {
			rc.TokenEndpointAuthMethod = "none"
		}
		for _, ru := range rc.RedirectURIs {
			if err := validateRedirectURI(ru); err != nil {
				return nil, fmt.Errorf("invalid static redirect URI %q: %w", ru, err)
			}
		}
		s.clients[cid] = rc
		s.staticClientID = cid
	}

	if err := s.loadState(); err != nil {
		return nil, err
	}

	return s, nil
}

// TrustProxyHeaders reports whether proxy headers are trusted for client IP / issuer extraction.
func (s *Server) TrustProxyHeaders() bool {
	return s.trustProxyHeaders
}

// ClientIP returns the caller IP address for r respecting TrustProxyHeaders.
func (s *Server) ClientIP(r *http.Request) string {
	return ClientIP(r, s.trustProxyHeaders)
}

// RegisterRoutes mounts all OAuth discovery and protocol endpoints onto mux.
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	// RFC 9728 Protected Resource Metadata (both root and resource-path forms).
	mux.HandleFunc("/.well-known/oauth-protected-resource", s.handleProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", s.handleProtectedResourceMetadata)

	// RFC 8414 Authorization Server Metadata (+ OIDC discovery fallback).
	mux.HandleFunc("/.well-known/oauth-authorization-server", s.handleAuthServerMetadata)
	mux.HandleFunc("/.well-known/openid-configuration", s.handleAuthServerMetadata)

	// OAuth 2.1 + RFC 7591 Dynamic Client Registration endpoints.
	mux.HandleFunc("/oauth/register", s.handleRegister)
	mux.HandleFunc("/oauth/authorize", s.handleAuthorize)
	mux.HandleFunc("/oauth/token", s.handleToken)
}

// ResourceMetadataURL returns the RFC 9728 metadata URL for r.
func (s *Server) ResourceMetadataURL(r *http.Request) string {
	return s.issuerForRequest(r) + "/.well-known/oauth-protected-resource/mcp"
}

// WWWAuthenticateHeader returns an RFC 9728 Bearer challenge header for /mcp.
func (s *Server) WWWAuthenticateHeader(r *http.Request) string {
	return fmt.Sprintf(`Bearer realm="btts-mcp", resource_metadata=%q`, s.ResourceMetadataURL(r))
}

// VerifyAccessToken validates a signed OAuth access token and returns its verified claims.
func (s *Server) VerifyAccessToken(token string) (*VerifiedToken, bool) {
	return s.verifyAccessTokenWithIssuer(token, s.publicURL)
}

// VerifyAccessTokenForRequest validates a signed OAuth access token against the request's resource URI.
func (s *Server) VerifyAccessTokenForRequest(r *http.Request, token string) (*VerifiedToken, bool) {
	return s.verifyAccessTokenWithIssuer(token, s.issuerForRequest(r))
}

func (s *Server) verifyAccessTokenWithIssuer(token, issuer string) (*VerifiedToken, bool) {
	if !strings.HasPrefix(token, accessTokenPrefix) {
		return nil, false
	}
	payload, err := s.parseSignedToken(strings.TrimPrefix(token, accessTokenPrefix), "at")
	if err != nil {
		return nil, false
	}
	if payload.Resource != "" && issuer != "" && !resourceMatchesIssuer(payload.Resource, issuer) {
		return nil, false
	}
	return &VerifiedToken{
		ClientID: payload.ClientID,
		Grant:    payload.grant(),
		Scope:    payload.Scope,
		Resource: payload.Resource,
	}, true
}

func (s *Server) issuerForRequest(r *http.Request) string {
	if s.publicURL != "" {
		return s.publicURL
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if s.trustProxyHeaders {
		if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
			first, _, _ := strings.Cut(proto, ",")
			first = strings.ToLower(strings.TrimSpace(first))
			if first == "https" || first == "http" {
				scheme = first
			}
		} else if strings.Contains(r.Header.Get("CF-Visitor"), `"https"`) {
			scheme = "https"
		}
	}

	host := ""
	if s.trustProxyHeaders {
		if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
			first, _, _ := strings.Cut(xfh, ",")
			if clean, ok := sanitizeHostHeader(first); ok {
				host = clean
			}
		}
	}
	if host == "" {
		if clean, ok := sanitizeHostHeader(r.Host); ok {
			host = clean
		} else {
			host = "localhost"
		}
	}
	return scheme + "://" + host
}

func sanitizeHostHeader(raw string) (string, bool) {
	h := strings.TrimSpace(raw)
	if h == "" || strings.ContainsAny(h, " \t\r\n/@\\?#") {
		return "", false
	}
	u, err := url.Parse("http://" + h)
	if err != nil || u.Host != h || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return h, true
}

func resourceMatchesIssuer(resource, issuer string) bool {
	res := normalizeResourceURI(resource)
	iss := normalizeResourceURI(issuer)
	return res == iss+"/mcp" || res == iss
}

func normalizeResourceURI(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.Fragment = ""
	return u.String()
}

type protectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported,omitempty"`
	BearerMethodsSupported []string `json:"bearer_methods_supported,omitempty"`
}

type authServerMetadata struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	RegistrationEndpoint                       string   `json:"registration_endpoint,omitempty"`
	ScopesSupported                            []string `json:"scopes_supported,omitempty"`
	ResponseTypesSupported                     []string `json:"response_types_supported"`
	ResponseModesSupported                     []string `json:"response_modes_supported,omitempty"`
	GrantTypesSupported                        []string `json:"grant_types_supported,omitempty"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported,omitempty"`
	AuthorizationResponseIssParameterSupported bool     `json:"authorization_response_iss_parameter_supported,omitempty"`
}

func (s *Server) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w, "GET, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	issuer := s.issuerForRequest(r)
	meta := protectedResourceMetadata{
		Resource:               issuer + "/mcp",
		AuthorizationServers:   []string{issuer},
		BearerMethodsSupported: []string{"header"},
		ScopesSupported:        []string{DefaultScope},
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w, "GET, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	issuer := s.issuerForRequest(r)
	meta := authServerMetadata{
		Issuer:                                     issuer,
		AuthorizationEndpoint:                      issuer + "/oauth/authorize",
		TokenEndpoint:                              issuer + "/oauth/token",
		ResponseTypesSupported:                     []string{"code"},
		ResponseModesSupported:                     []string{"query"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported:          []string{"none", "client_secret_post", "client_secret_basic"},
		CodeChallengeMethodsSupported:              []string{"S256"},
		ScopesSupported:                            []string{DefaultScope},
		AuthorizationResponseIssParameterSupported: true,
	}
	if !s.IsDCRDisabled() {
		meta.RegistrationEndpoint = issuer + "/oauth/register"
	}
	writeJSON(w, http.StatusOK, meta)
}

// IsDCRDisabled reports whether Dynamic Client Registration is currently disabled.
func (s *Server) IsDCRDisabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disableDCR
}

type registerRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

type registerResponse struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientSecretExpiresAt   int64    `json:"client_secret_expires_at,omitempty"`
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w, "POST, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST required")
		return
	}
	if s.IsDCRDisabled() {
		s.logAudit(r, "oauth_register", "", false, "dynamic client registration disabled")
		writeOAuthError(w, http.StatusForbidden, "access_denied", "dynamic client registration is disabled")
		return
	}
	if ok, retryAfter := s.registerLimiter.Allow(s.ClientIP(r)); !ok {
		s.logAudit(r, "oauth_register", "", false, "rate limit exceeded")
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter.Seconds()))))
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many registration requests; try again later")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var req registerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON payload")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 10 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "between 1 and 10 redirect_uris are required")
		return
	}
	for _, ru := range req.RedirectURIs {
		if err := validateRedirectURI(ru); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}

	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}

	clientID, err := randomHex(16)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_id")
		return
	}
	clientID = "bttsmcp_c_" + clientID

	var clientSecret string
	rc := &registeredClient{
		ClientID:                clientID,
		ClientName:              clampString(strings.TrimSpace(req.ClientName), 128),
		RedirectURIs:            append([]string(nil), req.RedirectURIs...),
		TokenEndpointAuthMethod: authMethod,
		CreatedAt:               time.Now(),
	}
	if authMethod != "none" {
		clientSecret, err = randomHex(32)
		if err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_secret")
			return
		}
		rc.ClientSecretHash = sha256.Sum256([]byte(clientSecret))
		rc.HasSecret = true
	}

	s.mu.Lock()
	if len(s.dynamicOrder) >= maxDynamicClients {
		if !s.evictOldestUnauthorizedClientLocked() {
			s.mu.Unlock()
			s.logAudit(r, "oauth_register", "", false, "dynamic client capacity full")
			writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "registered client capacity reached")
			return
		}
	}
	s.clients[clientID] = rc
	s.dynamicOrder = append(s.dynamicOrder, clientID)
	_ = s.saveStateLocked()
	s.mu.Unlock()

	s.logAudit(r, "oauth_register", clientID, true, "")

	now := time.Now().Unix()
	resp := registerResponse{
		ClientID:                clientID,
		ClientSecret:            clientSecret,
		ClientIDIssuedAt:        now,
		ClientName:              rc.ClientName,
		RedirectURIs:            rc.RedirectURIs,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: authMethod,
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) evictOldestUnauthorizedClientLocked() bool {
	for i, cid := range s.dynamicOrder {
		c, ok := s.clients[cid]
		if !ok {
			s.dynamicOrder = append(s.dynamicOrder[:i], s.dynamicOrder[i+1:]...)
			return true
		}
		if !c.Static && !c.Authorized {
			delete(s.clients, cid)
			s.dynamicOrder = append(s.dynamicOrder[:i], s.dynamicOrder[i+1:]...)
			return true
		}
	}
	return false
}

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Frame-Options", "DENY")
	// Do not set form-action 'self': Chromium enforces form-action on 302 redirect targets
	// of form submissions, which blocks OAuth callbacks to external redirect_uri origins.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")

	switch r.Method {
	case http.MethodGet:
		s.handleAuthorizeGET(w, r)
	case http.MethodPost:
		s.handleAuthorizePOST(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

type authorizeParams struct {
	ClientID            string
	ClientName          string
	RedirectURI         string
	RedirectHost        string
	State               string
	Scope               string
	Resource            string
	CodeChallenge       string
	CodeChallengeMethod string
	CSRFToken           string
	AllowScopedKeys     bool
	ErrorMsg            string
}

func (s *Server) validateAuthorizeRequest(r *http.Request, q url.Values) (*authorizeParams, *registeredClient, error) {
	responseType := strings.TrimSpace(q.Get("response_type"))
	if responseType != "code" {
		return nil, nil, errors.New("unsupported response_type (expected code)")
	}
	clientID := strings.TrimSpace(q.Get("client_id"))
	if clientID == "" {
		return nil, nil, errors.New("missing client_id")
	}
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	if err := validateRedirectURI(redirectURI); err != nil {
		return nil, nil, fmt.Errorf("invalid redirect_uri: %w", err)
	}

	s.mu.Lock()
	client, ok := s.clients[clientID]
	s.mu.Unlock()
	if !ok {
		return nil, nil, errors.New("unknown client_id")
	}

	if !slices.Contains(client.RedirectURIs, redirectURI) {
		return nil, nil, errors.New("redirect_uri is not registered for this client")
	}

	challenge := strings.TrimSpace(q.Get("code_challenge"))
	method := strings.TrimSpace(q.Get("code_challenge_method"))
	if !client.HasSecret && challenge == "" {
		return nil, nil, errors.New("PKCE code_challenge is required for public clients")
	}
	if challenge != "" && method != "S256" {
		return nil, nil, errors.New("unsupported code_challenge_method (only S256 is supported)")
	}

	resource := strings.TrimSpace(q.Get("resource"))
	if resource != "" && !resourceMatchesIssuer(resource, s.issuerForRequest(r)) {
		return nil, nil, errors.New("invalid resource target")
	}

	scope := strings.TrimSpace(q.Get("scope"))
	if scope == "" {
		scope = DefaultScope
	}

	parsedRedirect, _ := url.Parse(redirectURI)
	clientName := client.ClientName
	if clientName == "" {
		clientName = client.ClientID
	}
	return &authorizeParams{
		ClientID:            clientID,
		ClientName:          clientName,
		RedirectURI:         redirectURI,
		RedirectHost:        parsedRedirect.Host,
		State:               q.Get("state"),
		Scope:               scope,
		Resource:            resource,
		CodeChallenge:       challenge,
		CodeChallengeMethod: method,
		AllowScopedKeys:     s.credentialVerifier != nil,
	}, client, nil
}

func (s *Server) handleAuthorizeGET(w http.ResponseWriter, r *http.Request) {
	params, _, err := s.validateAuthorizeRequest(r, r.URL.Query())
	if err != nil {
		http.Error(w, "OAuth authorization error: "+err.Error(), http.StatusBadRequest)
		return
	}

	csrfToken, err := randomHex(24)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	params.CSRFToken = csrfToken

	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    csrfToken,
		Path:     "/oauth/authorize",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.issuerForRequest(r), "https://"),
		MaxAge:   600,
	})

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = consentTmpl.Execute(w, params)
}

func (s *Server) authenticateConsent(ctx context.Context, secret string) (Grant, bool) {
	if secret == "" {
		return Grant{}, false
	}
	if s.hasAdminPassword {
		providedHash := sha256.Sum256([]byte(secret))
		if subtle.ConstantTimeCompare(providedHash[:], s.passwordHash[:]) == 1 {
			if len(s.adminAllowedChats) > 0 {
				return Grant{
					Subject:        "admin",
					Master:         false,
					AllowedChatIDs: append([]int64(nil), s.adminAllowedChats...),
				}, true
			}
			return Grant{
				Subject: "admin",
				Master:  true,
			}, true
		}
	}
	if s.credentialVerifier != nil {
		if grant, ok := s.credentialVerifier(ctx, secret); ok {
			if grant.Subject == "" {
				grant.Subject = "scoped"
			}
			if !grant.Master && len(grant.AllowedChatIDs) == 0 {
				return Grant{}, false
			}
			return cloneGrant(grant), true
		}
	}
	return Grant{}, false
}

func (s *Server) handleAuthorizePOST(w http.ResponseWriter, r *http.Request) {
	if ok, retryAfter := s.authorizeLimiter.Allow(s.ClientIP(r)); !ok {
		s.logAudit(r, "oauth_authorize", "", false, "rate limit exceeded")
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter.Seconds()))))
		http.Error(w, "too many authorization attempts; please try again later", http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}

	params, _, err := s.validateAuthorizeRequest(r, r.PostForm)
	if err != nil {
		http.Error(w, "OAuth authorization error: "+err.Error(), http.StatusBadRequest)
		return
	}

	csrfCookie, err := r.Cookie(csrfCookieName)
	formCSRF := r.PostForm.Get("csrf_token")
	if err != nil || formCSRF == "" || subtle.ConstantTimeCompare([]byte(csrfCookie.Value), []byte(formCSRF)) != 1 {
		http.Error(w, "invalid or expired CSRF token; please retry authorization", http.StatusForbidden)
		return
	}

	issuer := s.issuerForRequest(r)
	if r.PostForm.Get("decision") != "approve" {
		s.logAudit(r, "oauth_authorize", params.ClientID, false, "user denied authorization")
		redirectWithQuery(w, r, params.RedirectURI, url.Values{
			"error":             {"access_denied"},
			"error_description": {"user denied authorization"},
			"state":             optionalSlice(params.State),
			"iss":               {issuer},
		})
		return
	}

	password := r.PostForm.Get("password")
	grant, ok := s.authenticateConsent(r.Context(), password)
	if !ok {
		s.logAudit(r, "oauth_authorize", params.ClientID, false, "invalid credential")
		params.CSRFToken = csrfCookie.Value
		params.ErrorMsg = "Invalid password or API key."
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = consentTmpl.Execute(w, params)
		return
	}

	code, err := randomHex(32)
	if err != nil {
		http.Error(w, "failed to issue authorization code", http.StatusInternalServerError)
		return
	}

	now := s.now()
	s.mu.Lock()
	s.pruneExpiredCodesLocked(now)
	if len(s.codes) >= maxPendingCodes {
		s.mu.Unlock()
		http.Error(w, "too many pending authorizations", http.StatusTooManyRequests)
		return
	}
	s.codes[code] = &authCodeRecord{
		ClientID:            params.ClientID,
		RedirectURI:         params.RedirectURI,
		CodeChallenge:       params.CodeChallenge,
		CodeChallengeMethod: params.CodeChallengeMethod,
		Scope:               params.Scope,
		Resource:            params.Resource,
		Grant:               grant,
		ExpiresAt:           now.Add(authCodeTTL),
	}
	if c, ok := s.clients[params.ClientID]; ok {
		c.Authorized = true
		c.LastUsedAt = now
		_ = s.saveStateLocked()
	}
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    "",
		Path:     "/oauth/authorize",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(issuer, "https://"),
		MaxAge:   -1,
	})

	s.logAudit(r, "oauth_authorize", params.ClientID, true, "")
	redirectWithQuery(w, r, params.RedirectURI, url.Values{
		"code":  {code},
		"state": optionalSlice(params.State),
		"iss":   {issuer},
	})
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w, "POST, OPTIONS")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST required")
		return
	}
	if ok, retryAfter := s.tokenLimiter.Allow(s.ClientIP(r)); !ok {
		s.logAudit(r, "oauth_token", "", false, "rate limit exceeded")
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter.Seconds()))))
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many token requests; try again later")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	creds, err := extractClientCredentials(r)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if creds.ClientID == "" {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "missing client_id")
		return
	}

	grantType := strings.TrimSpace(r.PostForm.Get("grant_type"))
	if grantType == "refresh_token" {
		s.handleRefreshTokenGrant(w, r, creds)
		return
	}

	s.mu.Lock()
	client, ok := s.clients[creds.ClientID]
	s.mu.Unlock()
	if !ok {
		s.logAudit(r, "oauth_token", creds.ClientID, false, "unknown client_id")
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "unknown client")
		return
	}
	if err := verifyClientAuth(client, creds); err != nil {
		s.logAudit(r, "oauth_token", creds.ClientID, false, err.Error())
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", err.Error())
		return
	}

	switch grantType {
	case "authorization_code":
		s.handleAuthCodeGrant(w, r, client)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported grant types: authorization_code, refresh_token")
	}
}

func (s *Server) handleAuthCodeGrant(w http.ResponseWriter, r *http.Request, client *registeredClient) {
	code := strings.TrimSpace(r.PostForm.Get("code"))
	redirectURI := strings.TrimSpace(r.PostForm.Get("redirect_uri"))
	verifier := strings.TrimSpace(r.PostForm.Get("code_verifier"))
	resource := strings.TrimSpace(r.PostForm.Get("resource"))

	if code == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing code")
		return
	}

	s.mu.Lock()
	rec, exists := s.codes[code]
	delete(s.codes, code)
	s.mu.Unlock()

	if !exists || s.now().After(rec.ExpiresAt) {
		s.logAudit(r, "oauth_token", client.ClientID, false, "invalid or expired authorization code")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or expired authorization code")
		return
	}
	if rec.ClientID != client.ClientID {
		s.logAudit(r, "oauth_token", client.ClientID, false, "client_id mismatch")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code was issued to another client")
		return
	}
	if rec.RedirectURI != redirectURI {
		s.logAudit(r, "oauth_token", client.ClientID, false, "redirect_uri mismatch")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		return
	}
	if rec.CodeChallenge != "" {
		if !verifyPKCES256(verifier, rec.CodeChallenge) {
			s.logAudit(r, "oauth_token", client.ClientID, false, "PKCE verification failed")
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid code_verifier")
			return
		}
	}
	if resource != "" && !resourceMatchesIssuer(resource, s.issuerForRequest(r)) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "invalid resource target")
		return
	}
	if rec.Resource != "" && resource != "" && normalizeResourceURI(rec.Resource) != normalizeResourceURI(resource) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource mismatch")
		return
	}
	if resource == "" {
		resource = rec.Resource
	}
	if resource == "" {
		resource = s.issuerForRequest(r) + "/mcp"
	}

	familyID, err := randomHex(16)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to allocate refresh family")
		return
	}

	now := s.now()
	s.mu.Lock()
	s.pruneExpiredFamiliesLocked(now)
	if len(s.refreshFamilies) >= maxRefreshFamilies {
		s.evictOldestFamilyLocked()
	}
	s.refreshFamilies[familyID] = &refreshFamily{
		FamilyID:   familyID,
		ClientID:   client.ClientID,
		Public:     !client.HasSecret,
		Scope:      rec.Scope,
		Resource:   resource,
		Grant:      cloneGrant(rec.Grant),
		Generation: 1,
		ExpiresAt:  now.Add(s.refreshTokenTTL),
	}
	client.Authorized = true
	client.LastUsedAt = now
	_ = s.saveStateLocked()
	s.mu.Unlock()

	resp, err := s.issueTokenPair(client.ClientID, !client.HasSecret, rec.Grant, rec.Scope, resource, familyID, 1)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	s.logAudit(r, "oauth_token", client.ClientID, true, "")
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request, creds clientCredentials) {
	rt := strings.TrimSpace(r.PostForm.Get("refresh_token"))
	if !strings.HasPrefix(rt, refreshTokenPrefix) {
		s.logAudit(r, "oauth_refresh", creds.ClientID, false, "invalid refresh_token")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid refresh_token")
		return
	}
	payload, err := s.parseSignedToken(strings.TrimPrefix(rt, refreshTokenPrefix), "rt")
	if err != nil {
		s.logAudit(r, "oauth_refresh", creds.ClientID, false, "expired or invalid refresh_token")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or expired refresh_token")
		return
	}
	if payload.ClientID != creds.ClientID {
		s.logAudit(r, "oauth_refresh", creds.ClientID, false, "refresh_token client_id mismatch")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token was issued to another client")
		return
	}
	if payload.Resource != "" && !resourceMatchesIssuer(payload.Resource, s.issuerForRequest(r)) {
		s.logAudit(r, "oauth_refresh", creds.ClientID, false, "refresh_token resource mismatch")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token audience mismatch")
		return
	}

	grant := payload.grant()
	if s.refreshGrantResolver != nil {
		resolved, ok := s.refreshGrantResolver(r.Context(), grant)
		if !ok {
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "underlying grant revoked")
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization grant is no longer valid")
			return
		}
		grant = resolved
	}

	now := s.now()
	s.mu.Lock()
	client, ok := s.clients[creds.ClientID]
	if ok {
		if err := verifyClientAuth(client, creds); err != nil {
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, err.Error())
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", err.Error())
			return
		}
	} else {
		if s.stateFile != "" || !payload.Public || s.disableDCR {
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "unknown client")
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "unknown client")
			return
		}
		if creds.UsedBasic || creds.ClientSecret != "" {
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "unexpected credentials for public client")
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "public client must not send client_secret")
			return
		}
	}

	familyID := payload.FamilyID
	var nextGen int
	if familyID == "" || payload.Gen <= 0 {
		s.mu.Unlock()
		s.logAudit(r, "oauth_refresh", creds.ClientID, false, "refresh_token missing rotation metadata")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid refresh_token")
		return
	}

	rf, hasFamily := s.refreshFamilies[familyID]
	graceReplay := false
	if hasFamily {
		if rf.Revoked || rf.ClientID != creds.ClientID || now.After(rf.ExpiresAt) {
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "refresh_token family revoked or expired")
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token revoked or expired")
			return
		}
		if payload.Gen != rf.Generation {
			inGraceWindow := s.refreshRotationLeeway > 0 &&
				payload.Gen == rf.Generation-1 &&
				!rf.RotatedAt.IsZero() &&
				!now.After(rf.RotatedAt.Add(s.refreshRotationLeeway))
			if inGraceWindow {
				nextGen = rf.Generation
				graceReplay = true
			} else {
				rf.Revoked = true
				_ = s.saveStateLocked()
				s.mu.Unlock()
				s.logAudit(r, "oauth_refresh", creds.ClientID, false, "refresh_token reuse detected; family revoked")
				writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token reuse detected; session revoked")
				return
			}
		} else {
			rf.Generation++
			rf.RotatedAt = now
			rf.ExpiresAt = now.Add(s.refreshTokenTTL)
			rf.Grant = cloneGrant(grant)
			nextGen = rf.Generation
		}
	} else {
		if s.stateFile != "" || ok {
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "unknown refresh_token family")
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or revoked refresh_token")
			return
		}
		nextGen = payload.Gen + 1
		s.pruneExpiredFamiliesLocked(now)
		if len(s.refreshFamilies) >= maxRefreshFamilies {
			s.evictOldestFamilyLocked()
		}
		s.refreshFamilies[familyID] = &refreshFamily{
			FamilyID:   familyID,
			ClientID:   payload.ClientID,
			Public:     payload.Public,
			Scope:      payload.Scope,
			Resource:   payload.Resource,
			Grant:      cloneGrant(grant),
			Generation: nextGen,
			RotatedAt:  now,
			ExpiresAt:  now.Add(s.refreshTokenTTL),
		}
	}

	if ok {
		client.LastUsedAt = now
	}
	if !graceReplay {
		_ = s.saveStateLocked()
	}
	s.mu.Unlock()

	resp, err := s.issueTokenPair(payload.ClientID, payload.Public, grant, payload.Scope, payload.Resource, familyID, nextGen)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	s.logAudit(r, "oauth_refresh", payload.ClientID, true, "")
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) evictOldestFamilyLocked() {
	var oldestID string
	var oldestExp time.Time
	first := true
	for fid, rf := range s.refreshFamilies {
		if first || rf.ExpiresAt.Before(oldestExp) {
			oldestID = fid
			oldestExp = rf.ExpiresAt
			first = false
		}
	}
	if oldestID != "" {
		delete(s.refreshFamilies, oldestID)
	}
}

func (s *Server) issueTokenPair(clientID string, isPublic bool, grant Grant, scope, resource, familyID string, gen int) (*tokenResponse, error) {
	now := s.now()
	subject := grant.Subject
	if subject == "" {
		subject = "owner"
	}
	at, err := s.signToken(tokenPayload{
		Type:           "at",
		Subject:        subject,
		ClientID:       clientID,
		Public:         isPublic,
		Master:         grant.Master,
		APIKeyID:       grant.APIKeyID,
		AllowedChatIDs: append([]int64(nil), grant.AllowedChatIDs...),
		Scope:          scope,
		Resource:       resource,
		IssuedAt:       now.Unix(),
		Expires:        now.Add(s.accessTokenTTL).Unix(),
	})
	if err != nil {
		return nil, err
	}
	rt, err := s.signToken(tokenPayload{
		Type:           "rt",
		Subject:        subject,
		ClientID:       clientID,
		Public:         isPublic,
		Master:         grant.Master,
		APIKeyID:       grant.APIKeyID,
		AllowedChatIDs: append([]int64(nil), grant.AllowedChatIDs...),
		Scope:          scope,
		Resource:       resource,
		FamilyID:       familyID,
		Gen:            gen,
		IssuedAt:       now.Unix(),
		Expires:        now.Add(s.refreshTokenTTL).Unix(),
	})
	if err != nil {
		return nil, err
	}
	return &tokenResponse{
		AccessToken:  accessTokenPrefix + at,
		TokenType:    "Bearer",
		ExpiresIn:    int64(s.accessTokenTTL.Seconds()),
		RefreshToken: refreshTokenPrefix + rt,
		Scope:        scope,
	}, nil
}

func (s *Server) signToken(payload tokenPayload) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.signingKey[:])
	_, _ = mac.Write([]byte(enc))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return enc + "." + sig, nil
}

func (s *Server) parseSignedToken(body, expectedType string) (*tokenPayload, error) {
	enc, sigStr, ok := strings.Cut(body, ".")
	if !ok || enc == "" || sigStr == "" {
		return nil, errors.New("malformed token")
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigStr)
	if err != nil {
		return nil, errors.New("malformed signature")
	}
	mac := hmac.New(sha256.New, s.signingKey[:])
	_, _ = mac.Write([]byte(enc))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(sig, expectedSig) {
		return nil, errors.New("invalid signature")
	}

	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return nil, errors.New("malformed payload")
	}
	var payload tokenPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, errors.New("invalid payload")
	}
	if payload.Type != expectedType {
		return nil, errors.New("unexpected token type")
	}
	if s.now().Unix() >= payload.Expires {
		return nil, errors.New("token expired")
	}
	return &payload, nil
}

func (s *Server) pruneExpiredCodesLocked(now time.Time) {
	for k, v := range s.codes {
		if now.After(v.ExpiresAt) {
			delete(s.codes, k)
		}
	}
}

func (s *Server) logAudit(r *http.Request, tool, clientID string, allowed bool, errMsg string) {
	if s.audit == nil {
		return
	}
	s.audit.Log(r.Context(), audit.Event{
		Tool:       tool,
		ClientID:   clientID,
		AuthType:   "oauth",
		RemoteAddr: s.ClientIP(r),
		Path:       r.URL.Path,
		Allowed:    allowed,
		Error:      errMsg,
	})
}

func verifyPKCES256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

type clientCredentials struct {
	ClientID       string
	ClientSecret   string
	UsedBasic      bool
	UsedPostSecret bool
}

func extractClientCredentials(r *http.Request) (clientCredentials, error) {
	basicID, basicSecret, hasBasic := r.BasicAuth()
	formID := strings.TrimSpace(r.PostForm.Get("client_id"))
	formSecret := r.PostForm.Get("client_secret")

	if hasBasic && formSecret != "" {
		return clientCredentials{}, errors.New("must not use multiple client authentication methods")
	}
	if hasBasic {
		basicID = strings.TrimSpace(basicID)
		if formID != "" && formID != basicID {
			return clientCredentials{}, errors.New("client_id mismatch between Authorization header and form body")
		}
		return clientCredentials{
			ClientID:     basicID,
			ClientSecret: basicSecret,
			UsedBasic:    true,
		}, nil
	}
	return clientCredentials{
		ClientID:       formID,
		ClientSecret:   formSecret,
		UsedPostSecret: formSecret != "",
	}, nil
}

func verifyClientAuth(client *registeredClient, creds clientCredentials) error {
	switch client.TokenEndpointAuthMethod {
	case "none":
		if creds.UsedBasic || creds.ClientSecret != "" {
			return errors.New("public client must not send client_secret")
		}
		return nil
	case "client_secret_basic":
		if !creds.UsedBasic {
			return errors.New("client requires HTTP Basic authentication")
		}
	case "client_secret_post":
		if creds.UsedBasic || !creds.UsedPostSecret {
			return errors.New("client requires client_secret_post authentication")
		}
	case staticConfidentialAuthMethod:
		if !creds.UsedBasic && !creds.UsedPostSecret {
			return errors.New("missing client_secret")
		}
	default:
		return errors.New("unsupported client auth method")
	}

	providedHash := sha256.Sum256([]byte(creds.ClientSecret))
	if creds.ClientSecret == "" || subtle.ConstantTimeCompare(providedHash[:], client.ClientSecretHash[:]) != 1 {
		return errors.New("invalid client credentials")
	}
	return nil
}

func validateRedirectURI(raw string) error {
	if raw == "" {
		return errors.New("redirect_uri is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" {
		return errors.New("redirect_uri must be a valid absolute URI without fragment")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return errors.New("http redirect_uri is only allowed for loopback hosts")
	default:
		return errors.New("redirect_uri scheme must be https (or http for loopback)")
	}
}

func redirectWithQuery(w http.ResponseWriter, r *http.Request, target string, params url.Values) {
	u, err := url.Parse(target)
	if err != nil {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	q := u.Query()
	for k, vals := range params {
		for _, v := range vals {
			if v != "" {
				q.Set(k, v)
			}
		}
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func setCORSHeaders(w http.ResponseWriter, methods string) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", methods)
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func optionalSlice(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func cleanNonEmpty(items []string) []string {
	var out []string
	for _, s := range items {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func clampString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

var consentTmpl = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>Authorize btts-mcp</title>
  <style>
    body { font-family: system-ui, -apple-system, sans-serif; background: #0f172a; color: #e2e8f0; display: flex; align-items: center; justify-content: center; min-height: 100vh; margin: 0; padding: 16px; }
    .card { background: #1e293b; border: 1px solid #334155; border-radius: 12px; max-width: 420px; width: 100%; padding: 24px; box-shadow: 0 20px 40px rgba(0,0,0,.4); }
    h1 { font-size: 20px; margin: 0 0 8px; }
    p { color: #94a3b8; font-size: 14px; line-height: 1.5; margin: 0 0 16px; }
    .meta { background: #0f172a; border: 1px solid #334155; border-radius: 8px; padding: 12px; font-size: 13px; margin-bottom: 16px; }
    .meta div { margin: 4px 0; word-break: break-all; }
    .meta span { color: #94a3b8; }
    label { display: block; font-size: 13px; margin-bottom: 6px; color: #cbd5e1; }
    input[type=password] { width: 100%; box-sizing: border-box; padding: 10px 12px; border-radius: 8px; border: 1px solid #475569; background: #0f172a; color: #f8fafc; font-size: 14px; margin-bottom: 16px; }
    .err { background: #450a0a; border: 1px solid #dc2626; color: #fecaca; border-radius: 8px; padding: 10px 12px; font-size: 13px; margin-bottom: 14px; }
    .actions { display: flex; gap: 10px; }
    button { flex: 1; padding: 10px 14px; border-radius: 8px; border: 0; font-weight: 600; font-size: 14px; cursor: pointer; }
    .approve { background: #2563eb; color: #fff; }
    .deny { background: #334155; color: #e2e8f0; }
  </style>
</head>
<body>
  <div class="card">
    <h1>Authorize btts-mcp</h1>
    <p>An MCP client is requesting <strong>read-only</strong> search access to your indexed Telegram chats in BTTS.</p>
    <div class="meta">
      <div><span>Client:</span> {{.ClientName}}</div>
      <div><span>Redirect Host:</span> {{.RedirectHost}}</div>
      <div><span>Scope:</span> {{.Scope}}</div>
    </div>
    {{if .ErrorMsg}}<div class="err">{{.ErrorMsg}}</div>{{end}}
    <form method="POST" action="/oauth/authorize">
      <input type="hidden" name="response_type" value="code">
      <input type="hidden" name="client_id" value="{{.ClientID}}">
      <input type="hidden" name="redirect_uri" value="{{.RedirectURI}}">
      <input type="hidden" name="state" value="{{.State}}">
      <input type="hidden" name="scope" value="{{.Scope}}">
      <input type="hidden" name="resource" value="{{.Resource}}">
      <input type="hidden" name="code_challenge" value="{{.CodeChallenge}}">
      <input type="hidden" name="code_challenge_method" value="{{.CodeChallengeMethod}}">
      <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
      <label for="password">{{if .AllowScopedKeys}}Admin Password or Scoped API Key{{else}}Admin Password / Token{{end}}</label>
      <input id="password" name="password" type="password" autocomplete="current-password" required autofocus>
      <div class="actions">
        <button class="deny" type="submit" name="decision" value="deny" formnovalidate>Deny</button>
        <button class="approve" type="submit" name="decision" value="approve">Approve</button>
      </div>
    </form>
  </div>
</body>
</html>`))
