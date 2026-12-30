package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/log"
	"github.com/krau/btts/api"
	"github.com/krau/btts/bot"
	"github.com/krau/btts/cmd/migrate"
	"github.com/krau/btts/config"
	"github.com/krau/btts/database"
	"github.com/krau/btts/engine"
	"github.com/krau/btts/internal/mcpserver"
	"github.com/krau/btts/service/agent"
	"github.com/krau/btts/service/enrich"
	"github.com/krau/btts/userclient"
)

func run() error {
	config.Init()
	logger := log.NewWithOptions(os.Stdout, log.Options{
		Level:           log.DebugLevel,
		ReportTimestamp: true,
		TimeFormat:      time.TimeOnly,
		ReportCaller:    true,
	})
	if err := os.MkdirAll("data", os.ModePerm); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx = log.WithContext(ctx, logger)

	if err := database.InitDatabase(ctx); err != nil {
		return fmt.Errorf("initialize database: %w", err)
	}
	// Only the serving process may clear import leases; the offline takeout
	// command must not disturb an import running in the bot process.
	if err := database.ResetIncompleteImports(ctx); err != nil {
		logger.Warn("Failed to reset incomplete import leases", "error", err)
	}

	userClient, err := userclient.NewUserClient(ctx)
	if err != nil {
		return fmt.Errorf("create user client: %w", err)
	}
	defer func() {
		if err := userClient.Close(); err != nil {
			logger.Errorf("Failed to close user client: %v", err)
		}
	}()

	searcher, err := engine.NewEngine(ctx)
	if err != nil {
		return fmt.Errorf("create engine: %w", err)
	}

	fetcher := newTelegramMediaFetcher(userClient, config.C)
	searcher, err = enrich.Wrap(ctx, searcher, fetcher)
	if err != nil {
		return fmt.Errorf("initialize enrichment: %w", err)
	}
	engine.SetEngine(searcher)

	agentService, err := agent.New(ctx, searcher)
	if err != nil {
		return fmt.Errorf("initialize search agent: %w", err)
	}
	if agentService != nil {
		agentService.SetMediaLoader(agentMediaLoader{})
	}
	agent.SetDefault(agentService)

	bot, err := bot.NewBot(ctx, userClient, searcher)
	if err != nil {
		return fmt.Errorf("create bot: %w", err)
	}
	if backgroundMigrate || backgroundMigrateDropOld {
		go func() {
			logger.Info("Starting smooth migration in background")
			if err := migrate.MigrateToV1(ctx, backgroundMigrateDropOld); err != nil {
				logger.Error("Smooth migration failed", "error", err)
			} else {
				logger.Info("Smooth migration completed successfully")
			}
		}()
	}

	mcpRuntime, err := mcpserver.BuildRuntime(config.C, searcher, mcpserver.DatabaseStore{}, mcpAttachmentLoader{}, Version)
	if err != nil {
		return fmt.Errorf("initialize mcp server: %w", err)
	}
	if mcpRuntime != nil {
		defer func() {
			if err := mcpRuntime.Close(); err != nil {
				logger.Errorf("Failed to close MCP audit log: %v", err)
			}
		}()
		if !mcpRuntime.Auth.HasStaticOrOAuthCredentials() {
			logger.Warn("MCP enabled with database sub-API keys only; requests without a valid scoped Bearer API key will be rejected with 401")
		}
		if mcpRuntime.OAuth != nil && strings.TrimSpace(config.C.MCP.OAuth.PublicURL) == "" {
			logger.Warn("MCP OAuth enabled without mcp.oauth.public_url; set public_url in production behind reverse proxies")
		}
		if mcpRuntime.OAuth != nil && strings.TrimSpace(config.C.MCP.OAuth.StateFile) == "" {
			logger.Warn("MCP OAuth state_file is empty; registered clients and revoked refresh families will not persist across restarts")
		}
	}

	var httpShutdowns []func(context.Context) error
	serveErrCh := make(chan error, 2)
	watchErr := func(ch <-chan error) {
		if ch == nil {
			return
		}
		go func() {
			if err, ok := <-ch; ok && err != nil {
				serveErrCh <- fmt.Errorf("http server failed: %w", err)
				logger.Errorf("HTTP server exited unexpectedly: %v", err)
				cancel()
			}
		}()
	}

	switch {
	case config.C.Api.Enable && mcpRuntime != nil && strings.TrimSpace(config.C.MCP.Addr) == "":
		srv, err := api.ServeWithMux(config.C.Api.Addr, mcpRuntime.RegisterRoutes)
		if err != nil {
			return fmt.Errorf("start API+MCP server: %w", err)
		}
		httpShutdowns = append(httpShutdowns, srv.Shutdown)
		watchErr(srv.Err())
		log.Infof("API + MCP server started at %s (mcp=/mcp, auth=%s, docs=%t)", config.C.Api.Addr, mcpRuntime.AuthSummary(), config.C.Api.EnableDocs)
	default:
		if config.C.Api.Enable {
			srv, err := api.ServeWithMux(config.C.Api.Addr, nil)
			if err != nil {
				return fmt.Errorf("start API server: %w", err)
			}
			httpShutdowns = append(httpShutdowns, srv.Shutdown)
			watchErr(srv.Err())
			log.Infof("API server started at %s (docs=%t)", config.C.Api.Addr, config.C.Api.EnableDocs)
		}
		if mcpRuntime != nil {
			srv, err := mcpRuntime.ServeStandalone(config.C.MCP.Addr)
			if err != nil {
				return fmt.Errorf("start MCP server: %w", err)
			}
			httpShutdowns = append(httpShutdowns, srv.Shutdown)
			watchErr(srv.Err())
			log.Infof("MCP server started at %s (endpoint=/mcp, auth=%s)", config.C.MCP.Addr, mcpRuntime.AuthSummary())
		}
	}

	// LIFO defer order: drain and stop HTTP server(s) completely BEFORE mcpRuntime.Close()
	// closes the audit log file.
	if len(httpShutdowns) > 0 {
		defer func() {
			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancelShutdown()
			for _, shutdown := range httpShutdowns {
				if err := shutdown(shutdownCtx); err != nil {
					logger.Errorf("Failed to shut down HTTP server cleanly: %v", err)
				}
			}
		}()
	}

	err = bot.Start(ctx)
	select {
	case sErr := <-serveErrCh:
		return sErr
	default:
		return err
	}
}
