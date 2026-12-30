package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/charmbracelet/log"
	"github.com/go-playground/validator/v10"
	swagger "github.com/gofiber/contrib/v3/swaggo"
	"github.com/gofiber/fiber/v3"
	_ "github.com/krau/btts/api/docs"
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
	apiKey, err := database.GetApiKeyByHash(ctx.RequestCtx(), hexHash)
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

// NewApp builds the configured Fiber application for BTTS HTTP API and Web UI.
func NewApp() *fiber.App {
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

	if config.C.Api.EnableDocs {
		docsGroup := app.Group("/docs")
		if config.C.Api.Key != "" {
			docsGroup.Use(keyauth.New(keyauth.Config{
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
		rg.Use(keyauth.New(keyauth.Config{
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
	rg.Use("/client/filestream", keyauth.New(keyauth.Config{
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

// ServeWithMux serves native net/http routes (such as MCP Streamable HTTP and OAuth 2.1)
// alongside the Fiber API/Web UI on the same listener.
func ServeWithMux(ctx context.Context, addr string, register func(mux *http.ServeMux)) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen http server on %s: %w", addr, err)
	}
	app := NewApp()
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
	mux.Handle("/", adaptor.FiberApp(app))

	baseCtx, cancelBase := context.WithCancel(context.Background())
	httpSrv := &http.Server{
		Handler:           mux,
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
			log.FromContext(ctx).Errorf("HTTP server exited with error: %v", err)
		}
	}()
	return nil
}
