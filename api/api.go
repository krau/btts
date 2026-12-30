package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-playground/validator/v10"
	swagger "github.com/gofiber/contrib/v3/swaggo"
	"github.com/gofiber/fiber/v3"
	_ "github.com/krau/btts/api/docs"
	"github.com/krau/btts/internal/oauth"
	"github.com/krau/btts/webembed"

	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/fiber/v3/middleware/static"
	"github.com/krau/btts/config"
	"github.com/krau/btts/database"
	"gorm.io/gorm"
)

var storedKeyHash []byte
var validate = validator.New()
var lookupApiKeyByHash = database.GetApiKeyByHash

func validateApiKey(ctx fiber.Ctx, key string) (bool, error) {
	// 未配置主 API key 时，保持原有行为：不要求鉴权
	if config.C.Api.Key == "" {
		return true, nil
	}
	if key == "" {
		return false, keyauth.ErrMissingOrMalformedAPIKey
	}
	inputsum := sha256.Sum256([]byte(key))
	inputHash := inputsum[:]
	// 先校验是否为超级管理 key
	if storedKeyHash != nil && subtle.ConstantTimeCompare(inputHash, storedKeyHash) == 1 {
		ctx.Locals("api_master", true)
		return true, nil
	}
	// 再尝试匹配子 API key（按哈希查询）
	hexHash := hex.EncodeToString(inputHash)
	apiKey, err := lookupApiKeyByHash(ctx.Context(), hexHash)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, keyauth.ErrMissingOrMalformedAPIKey
		}
		return false, err
	}
	ctx.Locals("api_master", false)
	ctx.Locals("api_key_id", apiKey.ID)
	ctx.Locals("api_key_chats", apiKey.ChatIDs())
	return true, nil
}

const internalReqCtxHeader = "X-BTTS-Internal-Req-Ctx"

type reqCtxBridge struct {
	pool sync.Map
}

func (b *reqCtxBridge) bind(ctx context.Context) (string, func()) {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	b.pool.Store(token, ctx)
	return token, func() { b.pool.Delete(token) }
}

func (b *reqCtxBridge) take(token string) (context.Context, bool) {
	v, ok := b.pool.LoadAndDelete(token)
	if !ok {
		return nil, false
	}
	httpCtx, ok := v.(context.Context)
	return httpCtx, ok
}

func apiClientIP(c fiber.Ctx) string {
	if c.IsProxyTrusted() {
		if ip := parseValidIP(c.Get("CF-Connecting-IP")); ip != "" {
			return ip
		}
		if xff := c.Get(fiber.HeaderXForwardedFor); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if ip := parseValidIP(parts[i]); ip != "" {
					return ip
				}
			}
		}
	}
	return c.RequestCtx().RemoteIP().String()
}

func parseValidIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}

// rateLimitedKeyAuth wraps Fiber keyauth with a pre-verification per-IP failure limiter
// (IPv6 /64 normalized) so exhausted callers are rejected with 429 before any key check.
func rateLimitedKeyAuth(limiter *oauth.IPRateLimiter, cfg keyauth.Config) fiber.Handler {
	origNext := cfg.Next
	cfg.ErrorHandler = func(c fiber.Ctx, err error) error {
		clientIP := apiClientIP(c)
		if allowed, retryAfter := limiter.Allow(clientIP); !allowed {
			c.Set(fiber.HeaderRetryAfter, strconv.Itoa(oauth.RetryAfterSeconds(retryAfter)))
			return &fiber.Error{Code: fiber.StatusTooManyRequests, Message: "Too many failed authentication attempts"}
		}
		if errors.Is(err, keyauth.ErrMissingOrMalformedAPIKey) {
			return &fiber.Error{Code: fiber.StatusUnauthorized, Message: err.Error()}
		}
		return err
	}
	authMiddleware := keyauth.New(cfg)
	return func(c fiber.Ctx) error {
		if origNext != nil && origNext(c) {
			return c.Next()
		}
		clientIP := apiClientIP(c)
		if limited, retryAfter := limiter.IsLimited(clientIP); limited {
			c.Set(fiber.HeaderRetryAfter, strconv.Itoa(oauth.RetryAfterSeconds(retryAfter)))
			return &fiber.Error{Code: fiber.StatusTooManyRequests, Message: "Too many failed authentication attempts"}
		}
		return authMiddleware(c)
	}
}

// NewApp builds the configured Fiber application for BTTS HTTP API and Web UI.
func NewApp() *fiber.App {
	return newApp(nil)
}

func newApp(bridge *reqCtxBridge) *fiber.App {
	app := fiber.New(
		fiber.Config{
			TrustProxy: true,
			TrustProxyConfig: fiber.TrustProxyConfig{
				LinkLocal: true,
				Private:   true,
				Loopback:  true,
			},
			ProxyHeader:        fiber.HeaderXForwardedFor,
			EnableIPValidation: true,
		},
	)
	// Always strip any client-supplied internal header; only restore net/http request
	// context when served through a MuxHandler backed by an instance-scoped bridge.
	app.Use(func(c fiber.Ctx) error {
		token := c.Get(internalReqCtxHeader)
		if token != "" {
			c.Request().Header.Del(internalReqCtxHeader)
			if bridge != nil {
				if httpCtx, ok := bridge.take(token); ok {
					c.SetContext(httpCtx)
				}
			}
		}
		return c.Next()
	})
	loggerCfg := logger.ConfigDefault
	loggerCfg.Format = "${time} | ${status} | ${latency} | ${ip} | ${method} | ${path} | ${queryParams} | ${error}\n"
	app.Use(logger.New(loggerCfg))
	app.Use(cors.New())

	if config.C.Api.Key != "" {
		sum := sha256.Sum256([]byte(config.C.Api.Key))
		storedKeyHash = sum[:]
	} else {
		storedKeyHash = nil
	}

	authFailLimiter := oauth.NewIPRateLimiter(20, 20.0/60.0)

	if config.C.Api.EnableDocs {
		docsGroup := app.Group("/docs")
		if config.C.Api.Key != "" {
			docsGroup.Use(rateLimitedKeyAuth(authFailLimiter, keyauth.Config{
				Validator: validateApiKey,
			}))
			docsGroup.Use(func(c fiber.Ctx) error {
				if !isMasterAPIKey(c) {
					return &fiber.Error{Code: fiber.StatusForbidden, Message: "Swagger docs require master API key"}
				}
				return c.Next()
			})
		}
		docsGroup.Get("/*", swagger.HandlerDefault)
	}

	rg := app.Group("/api")
	if config.C.Api.Key != "" {
		rg.Use(rateLimitedKeyAuth(authFailLimiter, keyauth.Config{
			Validator: validateApiKey,
			Next: func(c fiber.Ctx) bool {
				return c.Path() == "/api/client/filestream"
			},
		}))
	}
	rg.Get("/indexed", GetIndexed)
	rg.Get("/index/:chat_id<int>", GetIndexInfo)
	rg.Post("/index/multi-search", SearchOnMultiChatByPost)
	rg.Get("/index/:chat_id<int>/search", SearchOnChatByGet)
	rg.Post("/index/:chat_id<int>/search", SearchOnChatByPost)
	rg.Post("/index/:chat_id<int>/msgs/fetch", FetchMessages)
	rg.Post("/client/reply", ReplyMessage)
	rg.Post("/client/forward", ForwardMessages)
	rg.Use("/client/filestream", rateLimitedKeyAuth(authFailLimiter, keyauth.Config{
		Validator: func(c fiber.Ctx, s string) (bool, error) {
			if config.C.Api.Key == "" {
				return true, nil
			}
			if s == "" {
				return false, keyauth.ErrMissingOrMalformedAPIKey
			}
			if c.Query("chat_id", "") == "" || c.Query("message_id", "") == "" {
				return false, keyauth.ErrMissingOrMalformedAPIKey
			}
			validKeyStr := fmt.Sprintf("%s:%s:%s", config.C.Api.Key, c.Query("chat_id", "Hatsune"), c.Query("message_id", "Miku"))
			validKeyHash := sha256.Sum256([]byte(validKeyStr))
			hexValidKey := hex.EncodeToString(validKeyHash[:])
			if len(s) != len(hexValidKey) {
				return false, keyauth.ErrMissingOrMalformedAPIKey
			}
			if subtle.ConstantTimeCompare([]byte(s), []byte(hexValidKey)) != 1 {
				return false, keyauth.ErrMissingOrMalformedAPIKey
			}
			return true, nil
		},
		Extractor: extractors.FromQuery("reqtoken"),
	}))
	rg.Get("/client/filestream", StreamFile)
	rg.Post("/client/callexten/:exten<string>", CallClientExtension)

	app.Use("/", static.New("", static.Config{
		FS: webembed.Static,
		// TODO: Migrate to NotFoundHandler (fiber.Handler) - NotFoundFile is deprecated
		// NotFoundFile: "404.html",
	}))
	return app
}

// @title						BTTS API
// @version					1.0
// @description				Better Telegram Search API
// @BasePath					/api
// @securityDefinitions.apikey	ApiKeyAuth
// @in							header
// @name						Authorization
// @description				Type "Bearer" followed by a space and JWT token.
func Serve(addr string) {
	app := NewApp()
	go func() {
		if err := app.Listen(addr); err != nil {
			panic(err)
		}
	}()
}

// HTTPServer wraps a running net/http.Server with deterministic drain-before-close shutdown.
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

// NewMuxHandler builds a net/http handler combining registered native routes (such as MCP/OAuth)
// with the Fiber API/Web UI while propagating net/http request cancellation into Fiber.
func NewMuxHandler(register func(mux *http.ServeMux), customize ...func(app *fiber.App)) http.Handler {
	bridge := &reqCtxBridge{}
	app := newApp(bridge)
	for _, fn := range customize {
		if fn != nil {
			fn(app)
		}
	}
	return newMuxHandlerWithBridge(app, bridge, register)
}

func newMuxHandlerWithBridge(app *fiber.App, bridge *reqCtxBridge, register func(mux *http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	if register != nil {
		register(mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("HEAD /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	fiberHandler := adaptor.FiberApp(app)
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, release := bridge.bind(r.Context())
		defer release()
		cp := r.Clone(r.Context())
		cp.Header.Set(internalReqCtxHeader, token)
		fiberHandler.ServeHTTP(w, cp)
	}))
	return mux
}

// ServeWithMux serves native net/http routes (such as MCP Streamable HTTP and OAuth 2.1)
// alongside the Fiber API/Web UI on the same listener and returns an awaitable shutdown handle.
func ServeWithMux(addr string, register func(mux *http.ServeMux)) (*HTTPServer, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen http server on %s: %w", addr, err)
	}
	bridge := &reqCtxBridge{}
	handler := newMuxHandlerWithBridge(newApp(bridge), bridge, register)

	baseCtx, cancelBase := context.WithCancel(context.Background())
	httpSrv := &http.Server{
		Handler:           handler,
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
