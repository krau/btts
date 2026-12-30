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
	master  bool
	chatIDs []int64
}

// AuthConfig configures fail-closed authentication for the MCP endpoint.
type AuthConfig struct {
	// MCPMasterToken is an optional dedicated master Bearer token for MCP (mcp.auth_token).
	MCPMasterToken string
	// APIMasterKey is the existing BTTS api.key (used only when AllowAPIKey is true and non-empty).
	// Unlike api/api.go's validateApiKey, an empty APIMasterKey NEVER allows unauthenticated access.
	APIMasterKey string
	// AllowAPIKey allows authenticating with APIMasterKey (if non-empty) and scoped DB sub-API keys.
	AllowAPIKey bool
	// StaticTokens are optional static scoped Bearer tokens defined in config.toml ([mcp.tokens]).
	StaticTokens []config.MCPTokenConfig
	// OAuth is the optional built-in OAuth 2.1 server.
	OAuth *oauth.Server
	// Store provides DB sub-API key lookups (defaults to DatabaseStore when nil).
	Store Store
	// TrustProxyHeaders controls whether proxy headers are consulted for client IP extraction.
	TrustProxyHeaders bool
	// Audit writes structured JSON audit entries for auth failures.
	Audit *audit.Logger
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

// NewAuthenticator builds a fail-closed Authenticator after validating token configuration.
func NewAuthenticator(cfg AuthConfig) (*Authenticator, error) {
	if cfg.MCPMasterToken != "" && strings.TrimSpace(cfg.MCPMasterToken) == "" {
		return nil, errors.New("mcp.auth_token cannot be whitespace-only")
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
	if cfg.AllowAPIKey && strings.TrimSpace(cfg.APIMasterKey) != "" {
		a.hasAPIMaster = true
		a.apiMasterHash = sha256.Sum256([]byte(cfg.APIMasterKey))
	}

	for i, tc := range cfg.StaticTokens {
		if strings.TrimSpace(tc.Token) == "" {
			return nil, fmt.Errorf("mcp.tokens[%d] has an empty token", i)
		}
		chats := dedupeNonZeroInt64(tc.ChatIDs)
		if !tc.Master && len(chats) == 0 {
			return nil, fmt.Errorf("mcp.tokens[%d] (%q) must specify chat_ids or set master=true", i, tc.Name)
		}
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			name = fmt.Sprintf("token-%d", i+1)
		}
		a.staticTokens = append(a.staticTokens, hashedStaticToken{
			name:    name,
			hash:    sha256.Sum256([]byte(tc.Token)),
			master:  tc.Master,
			chatIDs: chats,
		})
	}
	return a, nil
}

// SetOAuth attaches an OAuth server to the Authenticator (useful when the OAuth server
// itself uses Authenticator.VerifySecretForOAuth during construction).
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
func (a *Authenticator) AuthenticateRequest(r *http.Request, token string) (Principal, bool) {
	if token == "" {
		return Principal{}, false
	}

	// 1. OAuth 2.1 access token.
	if a.oauth != nil {
		if vt, ok := a.oauth.VerifyAccessTokenForRequest(r, token); ok {
			p, valid := a.principalFromOAuth(r.Context(), vt)
			if valid {
				return p, true
			}
			return Principal{}, false
		}
	}

	// 2. Bearer secret (static tokens, master token, or DB sub-API key).
	return a.authenticateSecret(r.Context(), token)
}

func (a *Authenticator) principalFromOAuth(ctx context.Context, vt *oauth.VerifiedToken) (Principal, bool) {
	if vt == nil {
		return Principal{}, false
	}
	grant := vt.Grant
	// Live re-validation for DB-backed sub-API key grants so /delapikey and /setapikey take effect immediately.
	if grant.APIKeyID > 0 {
		resolved, ok := a.ResolveOAuthRefreshGrant(ctx, grant)
		if !ok {
			return Principal{}, false
		}
		grant = resolved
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
	if a.allowAPIKey && a.store != nil {
		hexHash := hex.EncodeToString(sum[:])
		apiKey, err := a.store.GetApiKeyByHash(ctx, hexHash)
		if err == nil && apiKey != nil {
			cid := fmt.Sprintf("apikey:%d:%s", apiKey.ID, apiKey.Name)
			return Principal{
				ClientID: cid,
				AuthType: "bearer-apikey",
				Master:   false,
				APIKeyID: apiKey.ID,
				Scope: agent.Scope{
					UserID:         cid,
					AllowedChatIDs: dedupeNonZeroInt64(apiKey.ChatIDs()),
				},
			}, true
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return Principal{}, false
		}
	}

	return Principal{}, false
}

// VerifySecretForOAuth validates a non-admin credential entered on the OAuth consent page
// (such as a scoped DB sub-API key or static scoped MCP token) and returns its Grant.
func (a *Authenticator) VerifySecretForOAuth(ctx context.Context, secret string) (oauth.Grant, bool) {
	p, ok := a.authenticateSecret(ctx, secret)
	if !ok {
		return oauth.Grant{}, false
	}
	if !p.Master && len(p.Scope.AllowedChatIDs) == 0 {
		return oauth.Grant{}, false
	}
	return oauth.Grant{
		Subject:        p.ClientID,
		Master:         p.Master,
		APIKeyID:       p.APIKeyID,
		AllowedChatIDs: append([]int64(nil), p.Scope.AllowedChatIDs...),
	}, true
}

// ResolveOAuthRefreshGrant re-validates DB sub-API key grants on access/refresh so
// /delapikey revocations and /setapikey scope edits take effect immediately.
func (a *Authenticator) ResolveOAuthRefreshGrant(ctx context.Context, g oauth.Grant) (oauth.Grant, bool) {
	if g.APIKeyID == 0 {
		if !g.Master && len(dedupeNonZeroInt64(g.AllowedChatIDs)) == 0 {
			return oauth.Grant{}, false
		}
		return g, true
	}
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

// HTTPOptions configures the Streamable HTTP MCP endpoint and middleware.
type HTTPOptions struct {
	Authenticator              *Authenticator
	OAuth                      *oauth.Server
	TrustProxyHeaders          bool
	Stateless                  bool
	DisableLocalhostProtection bool
	SessionTimeout             time.Duration
	Audit                      *audit.Logger
}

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

	// Bridge our verified Principal into go-sdk's TokenInfo so stateful sessions enforce
	// per-user session binding (preventing session hijacking across credentials) and carry
	// the per-HTTP-request Principal into every tool call.
	sdkTokenBridge := sdkauth.RequireBearerToken(
		func(ctx context.Context, _ string, _ *http.Request) (*sdkauth.TokenInfo, error) {
			p, ok := PrincipalFromContext(ctx)
			if !ok {
				return nil, sdkauth.ErrInvalidToken
			}
			meta := audit.RequestMetaFromContext(ctx)
			return &sdkauth.TokenInfo{
				UserID: p.ClientID,
				Extra: map[string]any{
					tokenInfoPrincipalKey:  p,
					tokenInfoRemoteAddrKey: meta.RemoteAddr,
				},
			}, nil
		},
		&sdkauth.RequireBearerTokenOptions{
			AllowMissingExpiration: true,
		},
	)

	protected := failClosedAuthMiddleware(opts, sdkTokenBridge(mcpHandler))
	mux.Handle("/mcp", protected)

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

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setMCPCORSHeaders(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		clientIP := oauth.ClientIP(r, trustProxy)

		// Strictly fail-closed: nil authenticator denies every request.
		if authenticator == nil {
			logAuthFailure(r, auditLogger, clientIP, "mcp authenticator not configured")
			writeUnauthorized(w, r, oauthSrv)
			return
		}

		provided, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			if allowed, retryAfter := failLimiter.Allow(clientIP); !allowed {
				logAuthFailure(r, auditLogger, clientIP, "auth failure rate limit exceeded")
				writeTooManyRequests(w, retryAfter)
				return
			}
			logAuthFailure(r, auditLogger, clientIP, "missing or malformed bearer token")
			writeUnauthorized(w, r, oauthSrv)
			return
		}

		principal, authorized := authenticator.AuthenticateRequest(r, provided)
		if !authorized {
			if allowed, retryAfter := failLimiter.Allow(clientIP); !allowed {
				logAuthFailure(r, auditLogger, clientIP, "auth failure rate limit exceeded")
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
	if tok == "" {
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
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter.Seconds()))))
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
