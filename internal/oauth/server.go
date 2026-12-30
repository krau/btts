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
	defaultMaxSessionTTL         = 90 * 24 * time.Hour
	authCodeTTL                  = 2 * time.Minute
	maxDynamicClients            = 512
	maxPendingCodes              = 1024
	maxRefreshFamilies           = 4096
	csrfCookieName               = "btts_mcp_oauth_csrf"
	accessTokenPrefix            = "bttsmcp_at."
	refreshTokenPrefix           = "bttsmcp_rt."

	staticConfidentialAuthMethod = "client_secret_any"
)

var (
	signingScryptSalt = []byte("btts-mcp-oauth-signing-v1-salt")
	supportedScopes   = []string{DefaultScope}
)

// Grant binds an OAuth session to a specific subject and chat access boundary.
type Grant struct {
	Subject          string  `json:"sub,omitempty"`
	Master           bool    `json:"master,omitempty"`
	APIKeyID         uint    `json:"api_key_id,omitempty"`
	StaticTokenName  string  `json:"static_token_name,omitempty"`
	TokenFingerprint string  `json:"token_fp,omitempty"`
	AllowedChatIDs   []int64 `json:"allowed_chat_ids,omitempty"`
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

// HasScope reports whether space-delimited scopeStr contains requiredScope.
func HasScope(scopeStr, requiredScope string) bool {
	for _, s := range strings.Fields(scopeStr) {
		if s == requiredScope {
			return true
		}
	}
	return false
}

func normalizeAndValidateScope(raw string) (string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return DefaultScope, nil
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if !slices.Contains(supportedScopes, f) {
			return "", fmt.Errorf("unsupported scope %q (supported: %s)", f, strings.Join(supportedScopes, " "))
		}
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return strings.Join(out, " "), nil
}

// Config configures the built-in MCP OAuth 2.1 authorization server.
type Config struct {
	PublicURL            string
	TrustProxyHeaders    bool
	AdminPassword        string
	AdminAllowedChats    []int64
	CredentialVerifier   func(ctx context.Context, secret string) (Grant, bool)
	RefreshGrantResolver func(ctx context.Context, g Grant) (Grant, bool)
	SigningSecret        string
	StateFile            string
	DisableDCR           bool
	StaticClientID       string
	StaticClientSecret   string
	StaticRedirectURIs   []string

	AccessTokenTTL        time.Duration
	RefreshTokenTTL       time.Duration
	MaxSessionTTL         time.Duration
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
	Type             string  `json:"typ"`
	Subject          string  `json:"sub"`
	ClientID         string  `json:"cid"`
	Public           bool    `json:"pub,omitempty"`
	Master           bool    `json:"mst,omitempty"`
	APIKeyID         uint    `json:"kid,omitempty"`
	StaticTokenName  string  `json:"stn,omitempty"`
	TokenFingerprint string  `json:"tfp,omitempty"`
	AllowedChatIDs   []int64 `json:"chats,omitempty"`
	Scope            string  `json:"scp,omitempty"`
	Resource         string  `json:"aud,omitempty"`
	FamilyID         string  `json:"fid,omitempty"`
	Gen              int     `json:"gen,omitempty"`
	IssuedAt         int64   `json:"iat"`
	Expires          int64   `json:"exp"`
}

func (p *tokenPayload) grant() Grant {
	return Grant{
		Subject:          p.Subject,
		Master:           p.Master,
		APIKeyID:         p.APIKeyID,
		StaticTokenName:  p.StaticTokenName,
		TokenFingerprint: p.TokenFingerprint,
		AllowedChatIDs:   append([]int64(nil), p.AllowedChatIDs...),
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
	adminPasswordFP       string
	adminAllowedChats     []int64
	credentialVerifier    func(ctx context.Context, secret string) (Grant, bool)
	refreshGrantResolver  func(ctx context.Context, g Grant) (Grant, bool)
	signingKey            [32]byte
	accessTokenTTL        time.Duration
	refreshTokenTTL       time.Duration
	maxSessionTTL         time.Duration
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
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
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
	maxSessionTTL := cfg.MaxSessionTTL
	if maxSessionTTL <= 0 {
		maxSessionTTL = max(defaultMaxSessionTTL, refreshTTL)
	}
	if maxSessionTTL < refreshTTL {
		maxSessionTTL = refreshTTL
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
	var adminFP string
	if hasAdminPass {
		passHash = sha256.Sum256([]byte(cfg.AdminPassword))
		adminFP = keyedFingerprint(signingKey[:], "admin", hex.EncodeToString(passHash[:]))
	}

	s := &Server{
		publicURL:             pubURL,
		trustProxyHeaders:     cfg.TrustProxyHeaders,
		disableDCR:            cfg.DisableDCR,
		stateFile:             stateFile,
		hasAdminPassword:      hasAdminPass,
		passwordHash:          passHash,
		adminPasswordFP:       adminFP,
		adminAllowedChats:     append([]int64(nil), cfg.AdminAllowedChats...),
		credentialVerifier:    cfg.CredentialVerifier,
		refreshGrantResolver:  cfg.RefreshGrantResolver,
		signingKey:            signingKey,
		accessTokenTTL:        accessTTL,
		refreshTokenTTL:       refreshTTL,
		maxSessionTTL:         maxSessionTTL,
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

// Fingerprint returns a keyed HMAC-SHA256 fingerprint (16 bytes hex) derived with
// the server's signing key so token payload fingerprints cannot be offline brute-forced.
func (s *Server) Fingerprint(domain, material string) string {
	return keyedFingerprint(s.signingKey[:], domain, material)
}

func keyedFingerprint(key []byte, domain, material string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(domain))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(material))
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

// RevalidateAdminGrant checks an admin-originated OAuth grant against current admin password
// and AdminAllowedChats settings. Grants with an empty or mismatched fingerprint are rejected.
func (s *Server) RevalidateAdminGrant(g Grant) (Grant, bool) {
	if g.Subject != "admin" {
		return g, true
	}
	if !s.hasAdminPassword || g.TokenFingerprint == "" {
		return Grant{}, false
	}
	if subtle.ConstantTimeCompare([]byte(g.TokenFingerprint), []byte(s.adminPasswordFP)) != 1 {
		return Grant{}, false
	}
	if len(s.adminAllowedChats) > 0 {
		g.Master = false
		g.AllowedChatIDs = append([]int64(nil), s.adminAllowedChats...)
		return g, true
	}
	g.Master = true
	g.AllowedChatIDs = nil
	return g, true
}

// RegisterRoutes mounts all OAuth discovery and protocol endpoints onto mux.
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/.well-known/oauth-protected-resource", s.handleProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", s.handleProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-authorization-server", s.handleAuthServerMetadata)
	mux.HandleFunc("/.well-known/openid-configuration", s.handleAuthServerMetadata)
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
	return fmt.Sprintf(`Bearer realm="btts-mcp", resource_metadata=%q, scope=%q`, s.ResourceMetadataURL(r), DefaultScope)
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
	if !HasScope(payload.Scope, DefaultScope) {
		return nil, false
	}
	grant, ok := s.RevalidateAdminGrant(payload.grant())
	if !ok {
		return nil, false
	}
	return &VerifiedToken{
		ClientID: payload.ClientID,
		Grant:    grant,
		Scope:    payload.Scope,
		Resource: payload.Resource,
	}, true
}

func (s *Server) issuerForRequest(r *http.Request) string {
	return RequestOrigin(r, s.publicURL, s.trustProxyHeaders)
}

// RequestOrigin resolves the external scheme://host for r, preferring configured publicURL
// and otherwise falling back to trusted proxy headers (when from a trusted proxy peer) or r.Host.
func RequestOrigin(r *http.Request, publicURL string, trustProxyHeaders bool) string {
	if cleaned := strings.TrimRight(strings.TrimSpace(publicURL), "/"); cleaned != "" {
		return cleaned
	}
	if r == nil {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	trustedPeer := trustProxyHeaders && isTrustedProxyPeer(r.RemoteAddr)
	if trustedPeer {
		if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
			parts := strings.Split(proto, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				p := strings.ToLower(strings.TrimSpace(parts[i]))
				if p == "https" || p == "http" {
					scheme = p
					break
				}
			}
		} else if strings.Contains(r.Header.Get("CF-Visitor"), `"https"`) {
			scheme = "https"
		}
	}

	host := ""
	if trustedPeer {
		if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
			parts := strings.Split(xfh, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if clean, ok := sanitizeHostHeader(parts[i]); ok {
					host = clean
					break
				}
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
	if err != nil || u.Host != h || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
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
	if s.publicURL == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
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
		ScopesSupported:        append([]string(nil), supportedScopes...),
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w, "GET, OPTIONS")
	if s.publicURL == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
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
		ScopesSupported:                            append([]string(nil), supportedScopes...),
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
	ClientSecretExpiresAt   *int64   `json:"client_secret_expires_at,omitempty"`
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
		w.Header().Set("Retry-After", strconv.Itoa(RetryAfterSeconds(retryAfter)))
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
	if strings.TrimSpace(req.Scope) != "" {
		if _, err := normalizeAndValidateScope(req.Scope); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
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
	var evictedClient *registeredClient
	var evictedIndex int
	if len(s.dynamicOrder) >= maxDynamicClients {
		var evicted bool
		evictedClient, evictedIndex, evicted = s.evictOldestUnauthorizedClientLocked()
		if !evicted {
			s.mu.Unlock()
			s.logAudit(r, "oauth_register", "", false, "dynamic client capacity full")
			writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "registered client capacity reached")
			return
		}
	}
	s.clients[clientID] = rc
	s.dynamicOrder = append(s.dynamicOrder, clientID)
	if err := s.saveStateLocked(); err != nil {
		delete(s.clients, clientID)
		s.dynamicOrder = s.dynamicOrder[:len(s.dynamicOrder)-1]
		if evictedClient != nil {
			s.clients[evictedClient.ClientID] = evictedClient
			s.dynamicOrder = slices.Insert(s.dynamicOrder, evictedIndex, evictedClient.ClientID)
		}
		s.mu.Unlock()
		s.logAudit(r, "oauth_register", clientID, false, "persist oauth state: "+err.Error())
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to persist client registration")
		return
	}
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
	if clientSecret != "" {
		resp.ClientSecretExpiresAt = new(int64(0))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) evictOldestUnauthorizedClientLocked() (*registeredClient, int, bool) {
	for i, cid := range s.dynamicOrder {
		c, ok := s.clients[cid]
		if !ok {
			s.dynamicOrder = append(s.dynamicOrder[:i], s.dynamicOrder[i+1:]...)
			return nil, i, true
		}
		if !c.Static && !c.Authorized {
			delete(s.clients, cid)
			s.dynamicOrder = append(s.dynamicOrder[:i], s.dynamicOrder[i+1:]...)
			return c, i, true
		}
	}
	return nil, -1, false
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

type authorizeRedirectError struct {
	RedirectURI string
	State       string
	Code        string
	Description string
}

func (e *authorizeRedirectError) Error() string {
	return e.Code + ": " + e.Description
}

func (s *Server) validateAuthorizeRequest(r *http.Request, q url.Values) (*authorizeParams, *registeredClient, error) {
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

	// Once client_id and redirect_uri are verified, protocol errors may be redirected per OAuth 2.1.
	state := q.Get("state")
	responseType := strings.TrimSpace(q.Get("response_type"))
	if responseType != "code" {
		return nil, nil, &authorizeRedirectError{
			RedirectURI: redirectURI,
			State:       state,
			Code:        "unsupported_response_type",
			Description: "unsupported response_type (expected code)",
		}
	}

	challenge := strings.TrimSpace(q.Get("code_challenge"))
	method := strings.TrimSpace(q.Get("code_challenge_method"))
	if !client.HasSecret && challenge == "" {
		return nil, nil, &authorizeRedirectError{
			RedirectURI: redirectURI,
			State:       state,
			Code:        "invalid_request",
			Description: "PKCE code_challenge is required for public clients",
		}
	}
	if challenge != "" && method != "S256" {
		return nil, nil, &authorizeRedirectError{
			RedirectURI: redirectURI,
			State:       state,
			Code:        "invalid_request",
			Description: "unsupported code_challenge_method (only S256 is supported)",
		}
	}

	resource := strings.TrimSpace(q.Get("resource"))
	if resource != "" && !resourceMatchesIssuer(resource, s.issuerForRequest(r)) {
		return nil, nil, &authorizeRedirectError{
			RedirectURI: redirectURI,
			State:       state,
			Code:        "invalid_target",
			Description: "invalid resource target",
		}
	}

	scope, err := normalizeAndValidateScope(q.Get("scope"))
	if err != nil {
		return nil, nil, &authorizeRedirectError{
			RedirectURI: redirectURI,
			State:       state,
			Code:        "invalid_scope",
			Description: err.Error(),
		}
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
		State:               state,
		Scope:               scope,
		Resource:            resource,
		CodeChallenge:       challenge,
		CodeChallengeMethod: method,
		AllowScopedKeys:     s.credentialVerifier != nil,
	}, client, nil
}

func (s *Server) writeAuthorizeValidationError(w http.ResponseWriter, r *http.Request, err error) {
	var redirErr *authorizeRedirectError
	if errors.As(err, &redirErr) {
		redirectWithQuery(w, r, redirErr.RedirectURI, url.Values{
			"error":             {redirErr.Code},
			"error_description": {redirErr.Description},
			"state":             optionalSlice(redirErr.State),
			"iss":               {s.issuerForRequest(r)},
		})
		return
	}
	http.Error(w, "OAuth authorization error: "+err.Error(), http.StatusBadRequest)
}

func (s *Server) handleAuthorizeGET(w http.ResponseWriter, r *http.Request) {
	params, _, err := s.validateAuthorizeRequest(r, r.URL.Query())
	if err != nil {
		s.writeAuthorizeValidationError(w, r, err)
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
					Subject:          "admin",
					Master:           false,
					TokenFingerprint: s.adminPasswordFP,
					AllowedChatIDs:   append([]int64(nil), s.adminAllowedChats...),
				}, true
			}
			return Grant{
				Subject:          "admin",
				Master:           true,
				TokenFingerprint: s.adminPasswordFP,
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
		w.Header().Set("Retry-After", strconv.Itoa(RetryAfterSeconds(retryAfter)))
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
		s.writeAuthorizeValidationError(w, r, err)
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
		prevAuth, prevUsed := c.Authorized, c.LastUsedAt
		c.Authorized = true
		c.LastUsedAt = now
		if err := s.saveStateLocked(); err != nil {
			delete(s.codes, code)
			c.Authorized = prevAuth
			c.LastUsedAt = prevUsed
			s.mu.Unlock()
			s.logAudit(r, "oauth_authorize", params.ClientID, false, "persist oauth state: "+err.Error())
			redirectWithQuery(w, r, params.RedirectURI, url.Values{
				"error":             {"server_error"},
				"error_description": {"failed to persist authorization state"},
				"state":             optionalSlice(params.State),
				"iss":               {issuer},
			})
			return
		}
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
		w.Header().Set("Retry-After", strconv.Itoa(RetryAfterSeconds(retryAfter)))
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
		writeOAuthInvalidClient(w, creds.UsedBasic, "missing client_id")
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
		writeOAuthInvalidClient(w, creds.UsedBasic, "unknown client")
		return
	}
	if err := verifyClientAuth(client, creds); err != nil {
		s.logAudit(r, "oauth_token", creds.ClientID, false, err.Error())
		writeOAuthInvalidClient(w, creds.UsedBasic, err.Error())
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
	maxExp := now.Add(s.maxSessionTTL)
	refreshExp := now.Add(s.refreshTokenTTL)
	if refreshExp.After(maxExp) {
		refreshExp = maxExp
	}
	s.mu.Lock()
	s.pruneExpiredFamiliesLocked(now)
	var evictedFamily *refreshFamily
	if len(s.refreshFamilies) >= maxRefreshFamilies {
		evictedFamily = s.evictOldestFamilyLocked()
	}
	s.refreshFamilies[familyID] = &refreshFamily{
		FamilyID:     familyID,
		ClientID:     client.ClientID,
		Public:       !client.HasSecret,
		Scope:        rec.Scope,
		Resource:     resource,
		Grant:        cloneGrant(rec.Grant),
		Generation:   1,
		CreatedAt:    now,
		ExpiresAt:    refreshExp,
		MaxExpiresAt: maxExp,
	}
	prevAuth, prevUsed := client.Authorized, client.LastUsedAt
	client.Authorized = true
	client.LastUsedAt = now
	if err := s.saveStateLocked(); err != nil {
		delete(s.refreshFamilies, familyID)
		if evictedFamily != nil {
			s.refreshFamilies[evictedFamily.FamilyID] = evictedFamily
		}
		client.Authorized = prevAuth
		client.LastUsedAt = prevUsed
		s.mu.Unlock()
		s.logAudit(r, "oauth_token", client.ClientID, false, "persist oauth state: "+err.Error())
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to persist session state")
		return
	}
	s.mu.Unlock()

	resp, err := s.issueTokenPair(client.ClientID, !client.HasSecret, rec.Grant, rec.Scope, resource, familyID, 1, refreshExp)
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
	if !HasScope(payload.Scope, DefaultScope) {
		s.logAudit(r, "oauth_refresh", creds.ClientID, false, "invalid refresh_token scope")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token scope is not valid")
		return
	}
	if reqScope := strings.TrimSpace(r.PostForm.Get("scope")); reqScope != "" {
		if _, err := normalizeAndValidateScope(reqScope); err != nil {
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "invalid requested refresh scope")
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope", err.Error())
			return
		}
	}

	grant, ok := s.RevalidateAdminGrant(payload.grant())
	if !ok {
		s.logAudit(r, "oauth_refresh", creds.ClientID, false, "admin grant revoked")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization grant is no longer valid")
		return
	}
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
			writeOAuthInvalidClient(w, creds.UsedBasic, err.Error())
			return
		}
	} else {
		if s.stateFile != "" || !payload.Public || s.disableDCR {
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "unknown client")
			writeOAuthInvalidClient(w, creds.UsedBasic, "unknown client")
			return
		}
		if creds.UsedBasic || creds.ClientSecret != "" {
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "unexpected credentials for public client")
			writeOAuthInvalidClient(w, creds.UsedBasic, "public client must not send client_secret")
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
	var prevFamily refreshFamily
	var evictedFamily *refreshFamily
	var prevLastUsed time.Time
	if ok {
		prevLastUsed = client.LastUsedAt
	}

	var refreshExp time.Time
	if hasFamily {
		if rf.Revoked || rf.ClientID != creds.ClientID || now.After(rf.ExpiresAt) || (!rf.MaxExpiresAt.IsZero() && now.After(rf.MaxExpiresAt)) {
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
				refreshExp = rf.ExpiresAt
				graceReplay = true
			} else {
				rf.Revoked = true
				saveErr := s.saveStateLocked()
				s.mu.Unlock()
				errMsg := "refresh_token reuse detected; family revoked"
				if saveErr != nil {
					errMsg += "; state persist failed: " + saveErr.Error()
				}
				s.logAudit(r, "oauth_refresh", creds.ClientID, false, errMsg)
				writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token reuse detected; session revoked")
				return
			}
		} else {
			prevFamily = *rf
			prevFamily.Grant = cloneGrant(rf.Grant)
			nextExp := now.Add(s.refreshTokenTTL)
			if !rf.MaxExpiresAt.IsZero() && nextExp.After(rf.MaxExpiresAt) {
				nextExp = rf.MaxExpiresAt
			}
			rf.Generation++
			rf.RotatedAt = now
			rf.ExpiresAt = nextExp
			rf.Grant = cloneGrant(grant)
			nextGen = rf.Generation
			refreshExp = nextExp
		}
	} else {
		if s.stateFile != "" || ok {
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "unknown refresh_token family")
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or revoked refresh_token")
			return
		}
		nextGen = payload.Gen + 1
		// Cap adopted ephemeral family at the incoming token's expiration so restart adoption cannot extend TTL infinitely.
		maxExp := time.Unix(payload.Expires, 0)
		refreshExp = now.Add(s.refreshTokenTTL)
		if refreshExp.After(maxExp) {
			refreshExp = maxExp
		}
		s.pruneExpiredFamiliesLocked(now)
		if len(s.refreshFamilies) >= maxRefreshFamilies {
			evictedFamily = s.evictOldestFamilyLocked()
		}
		s.refreshFamilies[familyID] = &refreshFamily{
			FamilyID:     familyID,
			ClientID:     payload.ClientID,
			Public:       payload.Public,
			Scope:        payload.Scope,
			Resource:     payload.Resource,
			Grant:        cloneGrant(grant),
			Generation:   nextGen,
			CreatedAt:    now,
			RotatedAt:    now,
			ExpiresAt:    refreshExp,
			MaxExpiresAt: maxExp,
		}
	}

	if ok {
		client.LastUsedAt = now
	}
	if !graceReplay {
		if err := s.saveStateLocked(); err != nil {
			if hasFamily {
				*rf = prevFamily
			} else {
				delete(s.refreshFamilies, familyID)
				if evictedFamily != nil {
					s.refreshFamilies[evictedFamily.FamilyID] = evictedFamily
				}
			}
			if ok {
				client.LastUsedAt = prevLastUsed
			}
			s.mu.Unlock()
			s.logAudit(r, "oauth_refresh", creds.ClientID, false, "persist oauth state: "+err.Error())
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to persist refresh state")
			return
		}
	}
	s.mu.Unlock()

	resp, err := s.issueTokenPair(payload.ClientID, payload.Public, grant, payload.Scope, payload.Resource, familyID, nextGen, refreshExp)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	s.logAudit(r, "oauth_refresh", payload.ClientID, true, "")
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) evictOldestFamilyLocked() *refreshFamily {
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
	if oldestID == "" {
		return nil
	}
	evicted := s.refreshFamilies[oldestID]
	delete(s.refreshFamilies, oldestID)
	return evicted
}

func (s *Server) issueTokenPair(clientID string, isPublic bool, grant Grant, scope, resource, familyID string, gen int, refreshExp time.Time) (*tokenResponse, error) {
	now := s.now()
	subject := grant.Subject
	if subject == "" {
		subject = "owner"
	}
	if refreshExp.IsZero() {
		refreshExp = now.Add(s.refreshTokenTTL)
	}
	at, err := s.signToken(tokenPayload{
		Type:             "at",
		Subject:          subject,
		ClientID:         clientID,
		Public:           isPublic,
		Master:           grant.Master,
		APIKeyID:         grant.APIKeyID,
		StaticTokenName:  grant.StaticTokenName,
		TokenFingerprint: grant.TokenFingerprint,
		AllowedChatIDs:   append([]int64(nil), grant.AllowedChatIDs...),
		Scope:            scope,
		Resource:         resource,
		IssuedAt:         now.Unix(),
		Expires:          now.Add(s.accessTokenTTL).Unix(),
	})
	if err != nil {
		return nil, err
	}
	rt, err := s.signToken(tokenPayload{
		Type:             "rt",
		Subject:          subject,
		ClientID:         clientID,
		Public:           isPublic,
		Master:           grant.Master,
		APIKeyID:         grant.APIKeyID,
		StaticTokenName:  grant.StaticTokenName,
		TokenFingerprint: grant.TokenFingerprint,
		AllowedChatIDs:   append([]int64(nil), grant.AllowedChatIDs...),
		Scope:            scope,
		Resource:         resource,
		FamilyID:         familyID,
		Gen:              gen,
		IssuedAt:         now.Unix(),
		Expires:          refreshExp.Unix(),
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
	if err != nil || u.Host == "" || u.Hostname() == "" || u.Fragment != "" {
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

func writeOAuthInvalidClient(w http.ResponseWriter, usedBasic bool, desc string) {
	if usedBasic {
		w.Header().Set("WWW-Authenticate", `Basic realm="btts-mcp"`)
	}
	writeOAuthError(w, http.StatusUnauthorized, "invalid_client", desc)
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
