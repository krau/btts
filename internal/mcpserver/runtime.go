package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/krau/btts/config"
	"github.com/krau/btts/engine"
	"github.com/krau/btts/internal/audit"
	"github.com/krau/btts/internal/oauth"
)

// Runtime bundles the initialized MCP server, OAuth server, authenticator, and audit logger.
type Runtime struct {
	Server      *mcp.Server
	HTTPOptions HTTPOptions
	OAuth       *oauth.Server
	Audit       *audit.Logger
	Auth        *Authenticator
	closeAudit  func() error
}

// Close releases resources held by the MCP runtime (such as an open audit log file).
func (r *Runtime) Close() error {
	if r == nil || r.closeAudit == nil {
		return nil
	}
	return r.closeAudit()
}

// AuthSummary describes which authentication modes are active for startup logs.
func (r *Runtime) AuthSummary() string {
	var parts []string
	if r.OAuth != nil {
		parts = append(parts, "oauth2.1")
	}
	if r.Auth != nil {
		if r.Auth.hasMCPMaster {
			parts = append(parts, "mcp-token")
		}
		if len(r.Auth.staticTokens) > 0 {
			parts = append(parts, fmt.Sprintf("scoped-tokens(%d)", len(r.Auth.staticTokens)))
		}
		if r.Auth.allowAPIKey {
			if r.Auth.hasAPIMaster {
				parts = append(parts, "api-key+scoped-db-keys")
			} else {
				parts = append(parts, "scoped-db-keys")
			}
		}
	}
	if len(parts) == 0 {
		return "deny-all"
	}
	return strings.Join(parts, "+")
}

// RegisterRoutes mounts /mcp and OAuth 2.1 routes onto mux.
func (r *Runtime) RegisterRoutes(mux *http.ServeMux) {
	if r == nil {
		return
	}
	RegisterRoutes(mux, r.Server, r.HTTPOptions)
}

// BuildRuntime constructs a fail-closed MCP runtime from application config.
// Returns (nil, nil) when cfg.MCP.Enable is false.
func BuildRuntime(cfg config.AppConfig, searcher engine.Searcher, store Store, version string) (*Runtime, error) {
	if !cfg.MCP.Enable {
		return nil, nil
	}
	if !cfg.Api.Enable && strings.TrimSpace(cfg.MCP.Addr) == "" {
		return nil, errors.New("mcp.addr is required when mcp.enable is true and api.enable is false")
	}

	auditLogger, closeAudit, err := audit.NewFromPath(cfg.MCP.AuditLog)
	if err != nil {
		return nil, fmt.Errorf("initialize mcp audit log: %w", err)
	}

	auth, err := NewAuthenticator(AuthConfig{
		MCPMasterToken:    cfg.MCP.AuthToken,
		APIMasterKey:      cfg.Api.Key,
		AllowAPIKey:       cfg.MCP.AllowAPIKey,
		StaticTokens:      cfg.MCP.Tokens,
		Store:             store,
		TrustProxyHeaders: cfg.MCP.TrustProxyHeaders,
		Audit:             auditLogger,
	})
	if err != nil {
		_ = closeAudit()
		return nil, fmt.Errorf("initialize mcp authenticator: %w", err)
	}

	var oauthSrv *oauth.Server
	useOAuth := cfg.MCP.OAuth.Enable ||
		strings.TrimSpace(cfg.MCP.OAuth.StaticClientID) != "" ||
		strings.TrimSpace(cfg.MCP.OAuth.AdminPassword) != ""
	if useOAuth {
		adminPass := cfg.MCP.OAuth.AdminPassword
		if adminPass == "" {
			adminPass = cfg.MCP.AuthToken
		}
		if adminPass == "" && cfg.MCP.AllowAPIKey {
			adminPass = cfg.Api.Key
		}

		var verifier func(context.Context, string) (oauth.Grant, bool)
		if cfg.MCP.OAuth.AllowAPIKeyLogin {
			verifier = auth.VerifySecretForOAuth
		}

		oauthSrv, err = oauth.New(oauth.Config{
			PublicURL:             cfg.MCP.OAuth.PublicURL,
			TrustProxyHeaders:     cfg.MCP.TrustProxyHeaders,
			AdminPassword:         adminPass,
			AdminAllowedChats:     cfg.MCP.OAuth.AllowedChats,
			CredentialVerifier:    verifier,
			RefreshGrantResolver:  auth.ResolveOAuthRefreshGrant,
			SigningSecret:         cfg.MCP.OAuth.SigningSecret,
			StateFile:             cfg.MCP.OAuth.StateFile,
			DisableDCR:            cfg.MCP.OAuth.DisableDCR,
			StaticClientID:        cfg.MCP.OAuth.StaticClientID,
			StaticClientSecret:    cfg.MCP.OAuth.StaticClientSecret,
			StaticRedirectURIs:    cfg.MCP.OAuth.StaticRedirectURIs,
			AccessTokenTTL:        cfg.MCP.OAuth.AccessTokenTTL,
			RefreshTokenTTL:       cfg.MCP.OAuth.RefreshTokenTTL,
			RefreshRotationLeeway: cfg.MCP.OAuth.RefreshRotationLeeway,
			Audit:                 auditLogger,
		})
		if err != nil {
			_ = closeAudit()
			return nil, fmt.Errorf("initialize mcp oauth server: %w", err)
		}
		auth.SetOAuth(oauthSrv)
	}

	if !auth.HasStaticOrOAuthCredentials() && !cfg.MCP.AllowAPIKey {
		_ = closeAudit()
		return nil, errors.New("mcp requires at least one authentication method (configure mcp.auth_token, mcp.tokens, mcp.oauth, or enable mcp.allow_api_key)")
	}

	srv := New(Dependencies{
		Searcher: searcher,
		Store:    store,
		Audit:    auditLogger,
		Version:  version,
		Options: Options{
			DefaultSearchLimit:   cfg.MCP.DefaultSearchLimit,
			MaxSearchLimit:       cfg.MCP.MaxSearchLimit,
			SnippetMaxRunes:      cfg.MCP.SnippetMaxRunes,
			DefaultContextBefore: cfg.MCP.DefaultContextBefore,
			DefaultContextAfter:  cfg.MCP.DefaultContextAfter,
			MaxContextWindow:     cfg.MCP.MaxContextWindow,
			OCREnabled:           cfg.Ocr.Enable,
		},
	})

	return &Runtime{
		Server: srv,
		HTTPOptions: HTTPOptions{
			Authenticator:              auth,
			OAuth:                      oauthSrv,
			TrustProxyHeaders:          cfg.MCP.TrustProxyHeaders,
			Stateless:                  cfg.MCP.Stateless,
			DisableLocalhostProtection: cfg.MCP.DisableLocalhostProtection,
			Audit:                      auditLogger,
		},
		OAuth:      oauthSrv,
		Audit:      auditLogger,
		Auth:       auth,
		closeAudit: closeAudit,
	}, nil
}

// ServeStandalone runs the MCP runtime on its own net/http.Server and shuts down cleanly when ctx is canceled.
func (r *Runtime) ServeStandalone(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen mcp server on %s: %w", addr, err)
	}
	baseCtx, cancelBase := context.WithCancel(context.Background())
	httpSrv := &http.Server{
		Handler:           NewHTTPHandler(r.Server, r.HTTPOptions),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return baseCtx
		},
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		cancelBase()
	}()

	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.FromContext(ctx).Errorf("MCP HTTP server exited with error: %v", err)
		}
	}()
	return nil
}
