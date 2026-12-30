package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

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
// Callers must stop and drain any HTTP server using this Runtime before calling Close.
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
func BuildRuntime(cfg config.AppConfig, searcher engine.Searcher, store Store, attachments AttachmentLoader, version string) (*Runtime, error) {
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
	if cfg.MCP.OAuth.Enable {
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

	deps := Dependencies{
		Searcher:    searcher,
		Store:       store,
		Attachments: attachments,
		Audit:       auditLogger,
		Version:     version,
		Options: Options{
			DefaultSearchLimit:   cfg.MCP.DefaultSearchLimit,
			MaxSearchLimit:       cfg.MCP.MaxSearchLimit,
			SnippetMaxRunes:      cfg.MCP.SnippetMaxRunes,
			DefaultContextBefore: cfg.MCP.DefaultContextBefore,
			DefaultContextAfter:  cfg.MCP.DefaultContextAfter,
			MaxContextWindow:     cfg.MCP.MaxContextWindow,
			OCREnabled:           cfg.Ocr.Enable,
		},
	}

	var attachmentDownloadHandler http.Handler
	if cfg.MCP.AttachmentSignedURL {
		signSecret := strings.TrimSpace(cfg.MCP.OAuth.SigningSecret)
		if signSecret == "" {
			signSecret = strings.TrimSpace(cfg.MCP.AuthToken)
		}
		if signSecret == "" && cfg.MCP.AllowAPIKey {
			signSecret = strings.TrimSpace(cfg.Api.Key)
		}
		signer := NewAttachmentURLSigner(cfg.MCP.OAuth.PublicURL, signSecret, cfg.MCP.AttachmentSignedURLTTL)
		deps.AttachmentSigner = signer
		attachmentDownloadHandler = NewAttachmentDownloadHandler(deps, signer, cfg.MCP.TrustProxyHeaders)
	}

	srv := New(deps)

	return &Runtime{
		Server: srv,
		HTTPOptions: HTTPOptions{
			Authenticator:              auth,
			OAuth:                      oauthSrv,
			PublicURL:                  cfg.MCP.OAuth.PublicURL,
			AttachmentDownload:         attachmentDownloadHandler,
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

// HTTPServer wraps a running net/http.Server with deterministic drain-before-close lifecycle.
type HTTPServer struct {
	srv        *http.Server
	cancelBase context.CancelFunc
	done       chan struct{}
	errCh      chan error
	once       sync.Once
	shutErr    error
}

// Err returns a channel that receives a non-nil error if Serve exits unexpectedly.
func (s *HTTPServer) Err() <-chan error {
	return s.errCh
}

// Shutdown drains in-flight requests first, then cancels long-lived stream contexts
// (such as SSE) if shutdown has not completed within a brief grace period, and waits
// for Serve to exit before returning.
func (s *HTTPServer) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.once.Do(func() {
		drainGrace := 2 * time.Second
		if deadline, ok := ctx.Deadline(); ok {
			if half := time.Until(deadline) / 2; half < drainGrace {
				drainGrace = max(half, 100*time.Millisecond)
			}
		}
		timer := time.AfterFunc(drainGrace, s.cancelBase)
		defer timer.Stop()

		s.shutErr = s.srv.Shutdown(ctx)
		s.cancelBase()
		<-s.done
	})
	return s.shutErr
}

// ServeStandalone runs the MCP runtime on its own net/http.Server and returns an awaitable handle.
func (r *Runtime) ServeStandalone(addr string) (*HTTPServer, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen mcp server on %s: %w", addr, err)
	}
	baseCtx, cancelBase := context.WithCancel(context.Background())
	httpSrv := &http.Server{
		Handler:           NewHTTPHandler(r.Server, r.HTTPOptions),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return baseCtx
		},
	}

	h := &HTTPServer{
		srv:        httpSrv,
		cancelBase: cancelBase,
		done:       make(chan struct{}),
		errCh:      make(chan error, 1),
	}
	go func() {
		defer close(h.done)
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.errCh <- err
		}
		close(h.errCh)
	}()
	return h, nil
}
