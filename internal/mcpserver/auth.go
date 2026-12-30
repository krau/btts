package mcpserver

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"

	"github.com/krau/btts/config"
	"github.com/krau/btts/internal/audit"
	"github.com/krau/btts/internal/oauth"
	"github.com/krau/btts/service/agent"
)

const (
	DefaultSessionTimeout  = 30 * time.Minute
	tokenInfoPrincipalKey  = "btts_principal"
	tokenInfoRemoteAddrKey = "btts_remote_addr"
)

type hashedStaticToken struct {
	name    string
	hash    [32]byte
	hashHex string
	master  bool
	chatIDs []int64
}

// AuthConfig configures fail-closed authentication for the MCP endpoint.
type AuthConfig struct {
	MCPMasterToken    string
	APIMasterKey      string
	AllowAPIKey       bool
	StaticTokens      []config.MCPTokenConfig
	OAuth             *oauth.Server
	Store             Store
	TrustProxyHeaders bool
	Audit             *audit.Logger
}

// Authenticator validates MCP Bearer tokens and OAuth credentials strictly fail-closed.
type Authenticator struct {
	hasMCPMaster  bool
	mcpMasterHash [32]byte
	hasAPIMaster  bool
	apiMasterHash [32]byte
	allowAPIKey   bool
	staticTokens  []hashedStaticToken
	oauth         *oauth.Server
	store         Store
	trustProxy    bool
	audit         *audit.Logger
}

func validateBearerTokenValue(field, token string) error {
	if strings.IndexFunc(token, unicode.IsSpace) != -1 {
		return fmt.Errorf("%s must not contain whitespace", field)
	}
	return nil
}

// NewAuthenticator builds a fail-closed Authenticator after validating token configuration.
func NewAuthenticator(cfg AuthConfig) (*Authenticator, error) {
	if cfg.MCPMasterToken != "" {
		if err := validateBearerTokenValue("mcp.auth_token", cfg.MCPMasterToken); err != nil {
			return nil, err
		}
	}

	a := &Authenticator{
		allowAPIKey: cfg.AllowAPIKey,
		oauth:       cfg.OAuth,
		store:       cfg.Store,
		trustProxy:  cfg.TrustProxyHeaders || (cfg.OAuth != nil && cfg.OAuth.TrustProxyHeaders()),
		audit:       cfg.Audit,
	}
	if a.store == nil {
		a.store = DatabaseStore{}
	}
	if cfg.MCPMasterToken != "" {
		a.hasMCPMaster = true
		a.mcpMasterHash = sha256.Sum256([]byte(cfg.MCPMasterToken))
	}
	if cfg.AllowAPIKey && cfg.APIMasterKey != "" {
		if err := validateBearerTokenValue("api.key", cfg.APIMasterKey); err != nil {
			return nil, err
		}
		a.hasAPIMaster = true
		a.apiMasterHash = sha256.Sum256([]byte(cfg.APIMasterKey))
	}

	seenNames := make(map[string]struct{}, len(cfg.StaticTokens))
	for i, tc := range cfg.StaticTokens {
		if tc.Token == "" {
			return nil, fmt.Errorf("mcp.tokens[%d] has an empty token", i)
		}
		if err := validateBearerTokenValue(fmt.Sprintf("mcp.tokens[%d].token", i), tc.Token); err != nil {
			return nil, err
		}
		chats := dedupeNonZeroInt64(tc.ChatIDs)
		if !tc.Master && len(chats) == 0 {
			return nil, fmt.Errorf("mcp.tokens[%d] (%q) must specify chat_ids or set master=true", i, tc.Name)
		}
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			name = fmt.Sprintf("token-%d", i+1)
		}
		if _, dup := seenNames[name]; dup {
			return nil, fmt.Errorf("mcp.tokens[%d] duplicates token name %q", i, name)
		}
		seenNames[name] = struct{}{}
		sum := sha256.Sum256([]byte(tc.Token))
		a.staticTokens = append(a.staticTokens, hashedStaticToken{
			name:    name,
			hash:    sum,
			hashHex: hex.EncodeToString(sum[:]),
			master:  tc.Master,
			chatIDs: chats,
		})
	}
	return a, nil
}

// SetOAuth attaches an OAuth server to the Authenticator.
func (a *Authenticator) SetOAuth(srv *oauth.Server) {
	a.oauth = srv
	if srv != nil && srv.TrustProxyHeaders() {
		a.trustProxy = true
	}
}

// HasStaticOrOAuthCredentials reports whether at least one non-DB credential source is configured.
func (a *Authenticator) HasStaticOrOAuthCredentials() bool {
	return a.hasMCPMaster || a.hasAPIMaster || len(a.staticTokens) > 0 || a.oauth != nil
}

// AuthenticateRequest verifies an HTTP Bearer token strictly fail-closed.
func (a *Authenticator) AuthenticateRequest(r *http.Request, token string) (Principal, []string, bool) {
	if token == "" {
		return Principal{}, nil, false
	}

	// 1. OAuth 2.1 access token.
	if a.oauth != nil {
		if vt, ok := a.oauth.VerifyAccessTokenForRequest(r, token); ok {
			p, valid := a.principalFromOAuth(r.Context(), vt)
			if valid {
				return p, strings.Fields(vt.Scope), true
			}
			return Principal{}, nil, false
		}
	}

	// 2. Bearer secret (static tokens, master token, or DB sub-API key).
	p, ok := a.authenticateSecret(r.Context(), token)
	if !ok {
		return Principal{}, nil, false
	}
	return p, []string{oauth.DefaultScope}, true
}

func (a *Authenticator) principalFromOAuth(ctx context.Context, vt *oauth.VerifiedToken) (Principal, bool) {
	if vt == nil || !oauth.HasScope(vt.Scope, oauth.DefaultScope) {
		return Principal{}, false
	}
	grant, ok := a.ResolveOAuthRefreshGrant(ctx, vt.Grant)
	if !ok {
		return Principal{}, false
	}
	if !grant.Master && len(dedupeNonZeroInt64(grant.AllowedChatIDs)) == 0 {
		return Principal{}, false
	}
	clientID := "oauth:" + vt.ClientID
	if grant.Subject != "" {
		clientID = fmt.Sprintf("oauth:%s(%s)", vt.ClientID, grant.Subject)
	}
	return Principal{
		ClientID: clientID,
		AuthType: "oauth",
		Master:   grant.Master,
		APIKeyID: grant.APIKeyID,
		Scope: agent.Scope{
			UserID:         clientID,
			AllowedChatIDs: dedupeNonZeroInt64(grant.AllowedChatIDs),
		},
	}, true
}

func (a *Authenticator) authenticateSecret(ctx context.Context, secret string) (Principal, bool) {
	if secret == "" {
		return Principal{}, false
	}
	sum := sha256.Sum256([]byte(secret))

	// 1. Dedicated MCP master token.
	if a.hasMCPMaster && subtle.ConstantTimeCompare(sum[:], a.mcpMasterHash[:]) == 1 {
		return Principal{
			ClientID: "mcp-master",
			AuthType: "bearer-master",
			Master:   true,
			Scope:    agent.Scope{UserID: "mcp-master"},
		}, true
	}

	// 2. Static scoped MCP tokens from config.toml.
	for _, st := range a.staticTokens {
		if subtle.ConstantTimeCompare(sum[:], st.hash[:]) == 1 {
			if !st.master && len(st.chatIDs) == 0 {
				return Principal{}, false
			}
			cid := "token:" + st.name
			return Principal{
				ClientID: cid,
				AuthType: "bearer-token",
				Master:   st.master,
				Scope: agent.Scope{
					UserID:         cid,
					AllowedChatIDs: append([]int64(nil), st.chatIDs...),
				},
			}, true
		}
	}

	// 3. Existing BTTS master api.key (only if explicitly non-empty and AllowAPIKey=true).
	if a.allowAPIKey && a.hasAPIMaster && subtle.ConstantTimeCompare(sum[:], a.apiMasterHash[:]) == 1 {
		return Principal{
			ClientID: "api-master",
			AuthType: "bearer-master",
			Master:   true,
			Scope:    agent.Scope{UserID: "api-master"},
		}, true
	}

	// 4. Existing BTTS scoped sub-API keys in SQLite (/addapikey).
	// Fail-closed at HTTP layer when a sub-API key has no allowed chats.
	if a.allowAPIKey && a.store != nil {
		hexHash := hex.EncodeToString(sum[:])
		apiKey, err := a.store.GetApiKeyByHash(ctx, hexHash)
		if err == nil && apiKey != nil {
			chats := dedupeNonZeroInt64(apiKey.ChatIDs())
			if len(chats) == 0 {
				return Principal{}, false
			}
			cid := fmt.Sprintf("apikey:%d:%s", apiKey.ID, apiKey.Name)
			return Principal{
				ClientID: cid,
				AuthType: "bearer-apikey",
				Master:   false,
				APIKeyID: apiKey.ID,
				Scope: agent.Scope{
					UserID:         cid,
					AllowedChatIDs: chats,
				},
			}, true
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return Principal{}, false
		}
	}

	return Principal{}, false
}

func (a *Authenticator) staticTokenFingerprint(st hashedStaticToken) (string, bool) {
	if a.oauth == nil {
		return "", false
	}
	return a.oauth.Fingerprint("static:"+st.name, st.hashHex), true
}

// VerifySecretForOAuth validates ONLY scoped non-master credentials (non-master [[mcp.tokens]]
// and DB sub-API keys) entered on the OAuth consent page, preventing master credentials from
// bypassing mcp.oauth.allowed_chats restrictions.
func (a *Authenticator) VerifySecretForOAuth(ctx context.Context, secret string) (oauth.Grant, bool) {
	if secret == "" {
		return oauth.Grant{}, false
	}
	sum := sha256.Sum256([]byte(secret))

	// 1. Scoped (non-master) static MCP tokens.
	for _, st := range a.staticTokens {
		if subtle.ConstantTimeCompare(sum[:], st.hash[:]) == 1 {
			if st.master || len(st.chatIDs) == 0 {
				return oauth.Grant{}, false
			}
			fp, ok := a.staticTokenFingerprint(st)
			if !ok {
				return oauth.Grant{}, false
			}
			return oauth.Grant{
				Subject:          "token:" + st.name,
				Master:           false,
				StaticTokenName:  st.name,
				TokenFingerprint: fp,
				AllowedChatIDs:   append([]int64(nil), st.chatIDs...),
			}, true
		}
	}

	// 2. Scoped DB sub-API keys (/addapikey).
	if a.allowAPIKey && a.store != nil {
		hexHash := hex.EncodeToString(sum[:])
		apiKey, err := a.store.GetApiKeyByHash(ctx, hexHash)
		if err == nil && apiKey != nil {
			chats := dedupeNonZeroInt64(apiKey.ChatIDs())
			if len(chats) == 0 {
				return oauth.Grant{}, false
			}
			return oauth.Grant{
				Subject:        fmt.Sprintf("apikey:%d:%s", apiKey.ID, apiKey.Name),
				Master:         false,
				APIKeyID:       apiKey.ID,
				AllowedChatIDs: chats,
			}, true
		}
	}
	return oauth.Grant{}, false
}

// ResolveOAuthRefreshGrant re-validates OAuth grants on EVERY access and refresh:
// - DB sub-API keys are re-read from SQLite so /delapikey and /setapikey take effect immediately.
// - Static [[mcp.tokens]] grants are checked against current config name + secret fingerprint so
//   removed, rotated, or narrowed static tokens cannot keep issuing or using stale grants.
// - Admin grants are revalidated against current admin password & mcp.oauth.allowed_chats.
func (a *Authenticator) ResolveOAuthRefreshGrant(ctx context.Context, g oauth.Grant) (oauth.Grant, bool) {
	if g.APIKeyID > 0 {
		if !a.allowAPIKey || a.store == nil {
			return oauth.Grant{}, false
		}
		apiKey, err := a.store.GetApiKeyByID(ctx, g.APIKeyID)
		if err != nil || apiKey == nil {
			return oauth.Grant{}, false
		}
		chats := dedupeNonZeroInt64(apiKey.ChatIDs())
		if len(chats) == 0 {
			return oauth.Grant{}, false
		}
		g.Master = false
		g.AllowedChatIDs = chats
		g.Subject = fmt.Sprintf("apikey:%d:%s", apiKey.ID, apiKey.Name)
		return g, true
	}

	if g.StaticTokenName != "" || strings.HasPrefix(g.Subject, "token:") {
		if g.TokenFingerprint == "" {
			return oauth.Grant{}, false
		}
		name := g.StaticTokenName
		if name == "" {
			name = strings.TrimPrefix(g.Subject, "token:")
		}
		for _, st := range a.staticTokens {
			if st.name != name {
				continue
			}
			expectedFP, ok := a.staticTokenFingerprint(st)
			if !ok || subtle.ConstantTimeCompare([]byte(g.TokenFingerprint), []byte(expectedFP)) != 1 {
				return oauth.Grant{}, false
			}
			if !st.master && len(st.chatIDs) == 0 {
				return oauth.Grant{}, false
			}
			g.Subject = "token:" + st.name
			g.StaticTokenName = st.name
			g.TokenFingerprint = expectedFP
			g.Master = st.master
			g.AllowedChatIDs = append([]int64(nil), st.chatIDs...)
			return g, true
		}
		return oauth.Grant{}, false
	}

	if g.Subject == "admin" {
		if a.oauth != nil {
			return a.oauth.RevalidateAdminGrant(g)
		}
		if !g.Master && len(dedupeNonZeroInt64(g.AllowedChatIDs)) == 0 {
			return oauth.Grant{}, false
		}
		return g, true
	}

	// Unknown grant source: fail closed.
	return oauth.Grant{}, false
}

// HTTPOptions configures the Streamable HTTP MCP endpoint and middleware.
type HTTPOptions struct {
	Authenticator              *Authenticator
	OAuth                      *oauth.Server
	PublicURL                  string
	AttachmentDownload         http.Handler
	TrustProxyHeaders          bool
	Stateless                  bool
	DisableLocalhostProtection bool
	SessionTimeout             time.Duration
	Audit                      *audit.Logger
}

type scopesContextKey struct{}

// RegisterRoutes mounts the fail-closed MCP Streamable HTTP endpoint at /mcp and
// optional OAuth 2.1 discovery & authorization routes onto mux.
func RegisterRoutes(mux *http.ServeMux, server *mcp.Server, opts HTTPOptions) {
	sessionTimeout := opts.SessionTimeout
	if !opts.Stateless && sessionTimeout == 0 {
		sessionTimeout = DefaultSessionTimeout
	}

	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			Stateless:                  opts.Stateless,
			SessionTimeout:             sessionTimeout,
			DisableLocalhostProtection: opts.DisableLocalhostProtection,
		},
	)

	// Bridge our verified Principal & scopes into go-sdk's TokenInfo so stateful sessions enforce
	// per-user session binding and required mcp:read scope on every request.
	sdkTokenBridge := sdkauth.RequireBearerToken(
		func(ctx context.Context, _ string, _ *http.Request) (*sdkauth.TokenInfo, error) {
			p, ok := PrincipalFromContext(ctx)
			if !ok {
				return nil, sdkauth.ErrInvalidToken
			}
			scopes, _ := ctx.Value(scopesContextKey{}).([]string)
			meta := audit.RequestMetaFromContext(ctx)
			origin, _ := ctx.Value(requestOriginContextKey{}).(string)
			return &sdkauth.TokenInfo{
				UserID: p.ClientID,
				Scopes: scopes,
				Extra: map[string]any{
					tokenInfoPrincipalKey:     p,
					tokenInfoRemoteAddrKey:    meta.RemoteAddr,
					tokenInfoRequestOriginKey: origin,
				},
			}, nil
		},
		&sdkauth.RequireBearerTokenOptions{
			Scopes:                 []string{oauth.DefaultScope},
			AllowMissingExpiration: true,
		},
	)

	protected := failClosedAuthMiddleware(opts, sdkTokenBridge(mcpHandler))
	mux.Handle("/mcp", protected)
	if opts.AttachmentDownload != nil {
		mux.Handle("GET "+attachmentSignedPath, opts.AttachmentDownload)
	}

	oauthSrv := opts.OAuth
	if oauthSrv == nil && opts.Authenticator != nil {
		oauthSrv = opts.Authenticator.oauth
	}
	if oauthSrv != nil {
		oauthSrv.RegisterRoutes(mux)
	}
}

// NewHTTPHandler creates a standalone HTTP handler with /mcp, optional OAuth 2.1 routes,
// and a liveness probe at /healthz.
func NewHTTPHandler(server *mcp.Server, opts HTTPOptions) http.Handler {
	mux := http.NewServeMux()
	RegisterRoutes(mux, server, opts)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("HEAD /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func failClosedAuthMiddleware(opts HTTPOptions, next http.Handler) http.Handler {
	authenticator := opts.Authenticator
	oauthSrv := opts.OAuth
	if oauthSrv == nil && authenticator != nil {
		oauthSrv = authenticator.oauth
	}
	auditLogger := opts.Audit
	if auditLogger == nil && authenticator != nil {
		auditLogger = authenticator.audit
	}
	trustProxy := opts.TrustProxyHeaders ||
		(authenticator != nil && authenticator.trustProxy) ||
		(oauthSrv != nil && oauthSrv.TrustProxyHeaders())

	failLimiter := oauth.NewIPRateLimiter(20, 20.0/60.0)
	// Throttle repeated 429 audit log lines per IP so unauthenticated floods cannot
	// churn through rotated audit logs and evict legitimate records.
	rateLimitAuditGate := oauth.NewIPRateLimiter(1, 1.0/60.0)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setMCPCORSHeaders(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		clientIP := oauth.ClientIP(r, trustProxy)

		// Gate on the auth-failure limiter BEFORE any token parsing, hashing, or DB lookup
		// so an exhausted caller cannot brute-force or burn CPU/SQLite cycles.
		if limited, retryAfter := failLimiter.IsLimited(clientIP); limited {
			if ok, _ := rateLimitAuditGate.Allow(clientIP); ok {
				logAuthFailure(r, auditLogger, clientIP, "auth failure rate limit exceeded")
			}
			writeTooManyRequests(w, retryAfter)
			return
		}

		// Strictly fail-closed: nil authenticator denies every request.
		if authenticator == nil {
			logAuthFailure(r, auditLogger, clientIP, "mcp authenticator not configured")
			writeUnauthorized(w, r, oauthSrv)
			return
		}

		provided, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			if allowed, retryAfter := failLimiter.Allow(clientIP); !allowed {
				if ok, _ := rateLimitAuditGate.Allow(clientIP); ok {
					logAuthFailure(r, auditLogger, clientIP, "auth failure rate limit exceeded")
				}
				writeTooManyRequests(w, retryAfter)
				return
			}
			logAuthFailure(r, auditLogger, clientIP, "missing or malformed bearer token")
			writeUnauthorized(w, r, oauthSrv)
			return
		}

		principal, scopes, authorized := authenticator.AuthenticateRequest(r, provided)
		if !authorized {
			if allowed, retryAfter := failLimiter.Allow(clientIP); !allowed {
				if ok, _ := rateLimitAuditGate.Allow(clientIP); ok {
					logAuthFailure(r, auditLogger, clientIP, "auth failure rate limit exceeded")
				}
				writeTooManyRequests(w, retryAfter)
				return
			}
			logAuthFailure(r, auditLogger, clientIP, "unauthorized bearer token")
			writeUnauthorized(w, r, oauthSrv)
			return
		}

		ctx := audit.WithRequestMeta(r.Context(), audit.RequestMeta{
			ClientID:   principal.ClientID,
			AuthType:   principal.AuthType,
			RemoteAddr: clientIP,
		})
		ctx = WithPrincipal(ctx, principal)
		ctx = WithRequestOrigin(ctx, oauth.RequestOrigin(r, opts.PublicURL, trustProxy))
		ctx = context.WithValue(ctx, scopesContextKey{}, scopes)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func setMCPCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, Mcp-Protocol-Version")
	w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")
}

func extractBearerToken(header string) (string, bool) {
	trimmed := strings.TrimSpace(header)
	scheme, rest, found := strings.Cut(trimmed, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(rest)
	if tok == "" || strings.IndexFunc(tok, unicode.IsSpace) != -1 {
		return "", false
	}
	return tok, true
}

func logAuthFailure(r *http.Request, logger *audit.Logger, clientIP, errMsg string) {
	if logger == nil {
		return
	}
	logger.Log(r.Context(), audit.Event{
		Tool:       "http_auth",
		RemoteAddr: clientIP,
		Path:       r.URL.Path,
		Allowed:    false,
		Error:      errMsg,
	})
}

func writeUnauthorized(w http.ResponseWriter, r *http.Request, oauthSrv *oauth.Server) {
	if oauthSrv != nil {
		w.Header().Set("WWW-Authenticate", oauthSrv.WWWAuthenticateHeader(r))
	} else {
		w.Header().Set("WWW-Authenticate", `Bearer realm="btts-mcp"`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
}

func writeTooManyRequests(w http.ResponseWriter, retryAfter time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(oauth.RetryAfterSeconds(retryAfter)))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"error":"too_many_requests"}`))
}

// principalFromCall resolves the live Principal for a tool invocation, preferring the
// per-request TokenInfo attached by StreamableHTTPHandler over the session context.
func principalFromCall(ctx context.Context, req *mcp.CallToolRequest) (Principal, context.Context, bool) {
	if req != nil && req.Extra != nil && req.Extra.TokenInfo != nil && req.Extra.TokenInfo.Extra != nil {
		if p, ok := req.Extra.TokenInfo.Extra[tokenInfoPrincipalKey].(Principal); ok {
			meta := audit.RequestMetaFromContext(ctx)
			meta.ClientID = p.ClientID
			meta.AuthType = p.AuthType
			if addr, ok := req.Extra.TokenInfo.Extra[tokenInfoRemoteAddrKey].(string); ok && addr != "" {
				meta.RemoteAddr = addr
			}
			return p, audit.WithRequestMeta(ctx, meta), true
		}
	}
	p, ok := PrincipalFromContext(ctx)
	return p, ctx, ok
}
