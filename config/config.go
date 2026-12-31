package config

import (
	"reflect"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/go-viper/mapstructure/v2"

	"github.com/spf13/viper"
)

type AppConfig struct {
	AppID          int     `toml:"app_id" mapstructure:"app_id"`
	AppHash        string  `toml:"app_hash" mapstructure:"app_hash"`
	BotToken       string  `toml:"bot_token" mapstructure:"bot_token"`
	Admins         []int64 `toml:"admins" mapstructure:"admins"`
	ClientLogLevel string  `toml:"client_log_level" mapstructure:"client_log_level"`
	Plugin         struct {
		Enable   bool     `toml:"enable" mapstructure:"enable"`
		Prefixes []string `toml:"prefixes" mapstructure:"prefixes"`
		Dir      string   `toml:"dir" mapstructure:"dir"` // directory of JavaScript plugins
	} `toml:"plugin" mapstructure:"plugin"`
	Engine struct {
		Type     string `toml:"type" mapstructure:"type"` // "meilisearch" or "bleve"
		Url      string `toml:"url" mapstructure:"url"`
		Index    string `toml:"index" mapstructure:"index"` // For meilisearch: index uid
		Key      string `toml:"key" mapstructure:"key"`
		Embedder struct {
			Name             string `toml:"name" mapstructure:"name"`
			Source           string `toml:"source" mapstructure:"source"`
			Model            string `toml:"model" mapstructure:"model"`
			ApiKey           string `toml:"api_key" mapstructure:"api_key"`
			DocumentTemplate string `toml:"document_template" mapstructure:"document_template"`
			Dimensions       int    `toml:"dimensions" mapstructure:"dimensions"`
			URL              string `toml:"url" mapstructure:"url"`
		} `toml:"embedder" mapstructure:"embedder"`
	} `toml:"engine" mapstructure:"engine"`
	Ocr struct {
		Enable bool   `toml:"enable" mapstructure:"enable"`
		Type   string `toml:"type" mapstructure:"type"` // "paddle"
		Paddle struct {
			Url       string  `toml:"url" mapstructure:"url"`
			Threshold float64 `toml:"threshold" mapstructure:"threshold"`
		}
	}
	Api struct {
		Enable     bool   `toml:"enable" mapstructure:"enable"`
		Addr       string `toml:"addr" mapstructure:"addr"`
		Key        string `toml:"key" mapstructure:"key"`
		EnableDocs bool   `toml:"enable_docs" mapstructure:"enable_docs"`
	} `toml:"api" mapstructure:"api"`
	MCP struct {
		Enable                     bool             `toml:"enable" mapstructure:"enable"`
		Addr                       string           `toml:"addr" mapstructure:"addr"`
		AuthToken                  string           `toml:"auth_token" mapstructure:"auth_token"`
		AllowAPIKey                bool             `toml:"allow_api_key" mapstructure:"allow_api_key"`
		Tokens                     []MCPTokenConfig `toml:"tokens" mapstructure:"tokens"`
		TrustProxyHeaders          bool             `toml:"trust_proxy_headers" mapstructure:"trust_proxy_headers"`
		Stateless                  bool             `toml:"stateless" mapstructure:"stateless"`
		DisableLocalhostProtection bool             `toml:"disable_localhost_protection" mapstructure:"disable_localhost_protection"`
		AuditLog                   string           `toml:"audit_log" mapstructure:"audit_log"`
		DefaultSearchLimit         int              `toml:"default_search_limit" mapstructure:"default_search_limit"`
		MaxSearchLimit             int              `toml:"max_search_limit" mapstructure:"max_search_limit"`
		SnippetMaxRunes            int              `toml:"snippet_max_runes" mapstructure:"snippet_max_runes"`
		DefaultContextBefore       int              `toml:"default_context_before" mapstructure:"default_context_before"`
		DefaultContextAfter        int              `toml:"default_context_after" mapstructure:"default_context_after"`
		MaxContextWindow           int              `toml:"max_context_window" mapstructure:"max_context_window"`
		AttachmentSignedURL        bool             `toml:"attachment_signed_url" mapstructure:"attachment_signed_url"`
		AttachmentSignedURLTTL     time.Duration    `toml:"attachment_signed_url_ttl" mapstructure:"attachment_signed_url_ttl"`
		OAuth                      MCPOAuthConfig   `toml:"oauth" mapstructure:"oauth"`
	} `toml:"mcp" mapstructure:"mcp"`
	FileCache struct {
		Disable bool   `toml:"disable" mapstructure:"disable"`
		Dir     string `toml:"dir" mapstructure:"dir"`
		TTL     string `toml:"ttl" mapstructure:"ttl"`
	} `toml:"file_cache" mapstructure:"file_cache"`
	// Import controls cold-history import, independent of enrichment.
	Import struct {
		BatchDelay time.Duration `toml:"batch_delay" mapstructure:"batch_delay"`
		Background bool          `toml:"background" mapstructure:"background"`
	} `toml:"import" mapstructure:"import"`
	Enrich struct {
		Enable                 bool          `toml:"enable" mapstructure:"enable"`
		Workers                int           `toml:"workers" mapstructure:"workers"`
		MaxDownloadMB          int           `toml:"max_download_mb" mapstructure:"max_download_mb"`
		MaxAttempts            int           `toml:"max_attempts" mapstructure:"max_attempts"`
		RetryBackoff           time.Duration `toml:"retry_backoff" mapstructure:"retry_backoff"`
		WaitIndexTasks         bool          `toml:"wait_index_tasks" mapstructure:"wait_index_tasks"`
		MediaFetchPerSec       float64       `toml:"media_fetch_per_second" mapstructure:"media_fetch_per_second"`
		MediaFetchConcurrency  int           `toml:"media_fetch_concurrency" mapstructure:"media_fetch_concurrency"`
		MediaEnrichPerSec      float64       `toml:"media_enrich_per_second" mapstructure:"media_enrich_per_second"`
		MediaEnrichConcurrency int           `toml:"media_enrich_concurrency" mapstructure:"media_enrich_concurrency"`
		MediaQueryPerSec       float64       `toml:"media_query_per_second" mapstructure:"media_query_per_second"`
		MediaQueryConcurrency  int           `toml:"media_query_concurrency" mapstructure:"media_query_concurrency"`
		MediaFetchRetries      int           `toml:"media_fetch_retries" mapstructure:"media_fetch_retries"`
		FloodWaitExtra         time.Duration `toml:"flood_wait_extra" mapstructure:"flood_wait_extra"`
		Embedder               struct {
			Enable        bool          `toml:"enable" mapstructure:"enable"`
			MediaName     string        `toml:"media_name" mapstructure:"media_name"`
			URL           string        `toml:"url" mapstructure:"url"`
			Model         string        `toml:"model" mapstructure:"model"`
			Dimensions    int           `toml:"dimensions" mapstructure:"dimensions"`
			Timeout       time.Duration `toml:"timeout" mapstructure:"timeout"`
			QueryTimeout  time.Duration `toml:"query_timeout" mapstructure:"query_timeout"`
			MediaEnable   bool          `toml:"media_enable" mapstructure:"media_enable"`
			MediaMinScore float64       `toml:"media_min_score" mapstructure:"media_min_score"`
			AudioEnable   bool          `toml:"audio_enable" mapstructure:"audio_enable"`
			VideoEnable   bool          `toml:"video_enable" mapstructure:"video_enable"`
			VideoFrames   int           `toml:"video_frames" mapstructure:"video_frames"`
			Warmup        bool          `toml:"warmup" mapstructure:"warmup"`
			NumCtx        int           `toml:"num_ctx" mapstructure:"num_ctx"`
		} `toml:"embedder" mapstructure:"embedder"`
		Tagger struct {
			Enable    bool          `toml:"enable" mapstructure:"enable"`
			URL       string        `toml:"url" mapstructure:"url"`
			Token     string        `toml:"token" mapstructure:"token"`
			Threshold float64       `toml:"threshold" mapstructure:"threshold"`
			MaxTags   int           `toml:"max_tags" mapstructure:"max_tags"`
			Timeout   time.Duration `toml:"timeout" mapstructure:"timeout"`
		} `toml:"tagger" mapstructure:"tagger"`
		Documents struct {
			Enable    bool   `toml:"enable" mapstructure:"enable"`
			PDFToText string `toml:"pdftotext" mapstructure:"pdftotext"`
			MaxSizeMB int    `toml:"max_size_mb" mapstructure:"max_size_mb"`
			MaxChars  int    `toml:"max_chars" mapstructure:"max_chars"`
		} `toml:"documents" mapstructure:"documents"`
	} `toml:"enrich" mapstructure:"enrich"`
	Agent struct {
		Enable           bool          `toml:"enable" mapstructure:"enable"`
		Provider         string        `toml:"provider" mapstructure:"provider"` // gemini, openai, or ollama
		Model            string        `toml:"model" mapstructure:"model"`
		APIKey           string        `toml:"api_key" mapstructure:"api_key"`
		BaseURL          string        `toml:"base_url" mapstructure:"base_url"`
		API              string        `toml:"api" mapstructure:"api"` // responses or chat_completions
		InputModalities  []string      `toml:"input_modalities" mapstructure:"input_modalities"`
		MaxLLMCalls      int           `toml:"max_llm_calls" mapstructure:"max_llm_calls"`
		MaxResults       int           `toml:"max_results" mapstructure:"max_results"`
		MaxConcurrency   int           `toml:"max_concurrency" mapstructure:"max_concurrency"`
		MaxOutputTokens  int           `toml:"max_output_tokens" mapstructure:"max_output_tokens"`
		MaxContextTokens int           `toml:"max_context_tokens" mapstructure:"max_context_tokens"`
		MaxAnswerChars   int           `toml:"max_answer_chars" mapstructure:"max_answer_chars"`
		ReasoningLevel   string        `toml:"reasoning_level" mapstructure:"reasoning_level"`
		Timeout          time.Duration `toml:"timeout" mapstructure:"timeout"`
	} `toml:"agent" mapstructure:"agent"`
}

type MCPTokenConfig struct {
	Name    string  `toml:"name" mapstructure:"name"`
	Token   string  `toml:"token" mapstructure:"token"`
	ChatIDs []int64 `toml:"chat_ids" mapstructure:"chat_ids"`
	Master  bool    `toml:"master" mapstructure:"master"`
}

type MCPOAuthConfig struct {
	Enable                bool          `toml:"enable" mapstructure:"enable"`
	PublicURL             string        `toml:"public_url" mapstructure:"public_url"`
	AdminPassword         string        `toml:"admin_password" mapstructure:"admin_password"`
	SigningSecret         string        `toml:"signing_secret" mapstructure:"signing_secret"`
	StateFile             string        `toml:"state_file" mapstructure:"state_file"`
	DisableDCR            bool          `toml:"disable_dcr" mapstructure:"disable_dcr"`
	AllowedChats          []int64       `toml:"allowed_chats" mapstructure:"allowed_chats"`
	AllowAPIKeyLogin      bool          `toml:"allow_api_key_login" mapstructure:"allow_api_key_login"`
	AccessTokenTTL        time.Duration `toml:"access_token_ttl" mapstructure:"access_token_ttl"`
	RefreshTokenTTL       time.Duration `toml:"refresh_token_ttl" mapstructure:"refresh_token_ttl"`
	RefreshRotationLeeway time.Duration `toml:"refresh_rotation_leeway" mapstructure:"refresh_rotation_leeway"`
	StaticClientID        string        `toml:"static_client_id" mapstructure:"static_client_id"`
	StaticClientSecret    string        `toml:"static_client_secret" mapstructure:"static_client_secret"`
	StaticRedirectURIs    []string      `toml:"static_redirect_uris" mapstructure:"static_redirect_uris"`
}

var C AppConfig

const maxConfiguredVideoFrames = 8

func Init() {
	viper.SetConfigName("config")
	viper.SetConfigType("toml")
	viper.AddConfigPath(".")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.SetEnvPrefix("btts")
	viper.AutomaticEnv()

	viper.SetDefault("engine.index", "btts")
	viper.SetDefault("engine.type", "meilisearch")
	viper.SetDefault("file_cache.disable", false)
	viper.SetDefault("file_cache.dir", "data/file_cache")
	viper.SetDefault("file_cache.ttl", "24h")
	viper.SetDefault("client_log_level", "info")

	viper.SetDefault("plugin.prefixes", []string{","})
	viper.SetDefault("plugin.dir", "plugins")

	viper.SetDefault("import.batch_delay", "1s")
	viper.SetDefault("import.background", true)

	viper.SetDefault("enrich.workers", 2)
	viper.SetDefault("enrich.max_download_mb", 20)
	viper.SetDefault("enrich.max_attempts", 5)
	viper.SetDefault("enrich.retry_backoff", "30s")
	viper.SetDefault("enrich.wait_index_tasks", true)
	viper.SetDefault("enrich.media_fetch_per_second", 1.0)
	viper.SetDefault("enrich.media_fetch_concurrency", 1)
	viper.SetDefault("enrich.media_enrich_per_second", 1.0)
	viper.SetDefault("enrich.media_enrich_concurrency", 1)
	viper.SetDefault("enrich.media_query_per_second", 1.0)
	viper.SetDefault("enrich.media_query_concurrency", 1)
	viper.SetDefault("enrich.media_fetch_retries", 3)
	viper.SetDefault("enrich.flood_wait_extra", "5s")
	viper.SetDefault("enrich.embedder.media_name", "btts_media")
	viper.SetDefault("enrich.embedder.url", "http://127.0.0.1:11434")
	viper.SetDefault("enrich.embedder.model", "embeddinggemma-2:latest")
	viper.SetDefault("enrich.embedder.dimensions", 768)
	viper.SetDefault("enrich.embedder.timeout", "30s")
	viper.SetDefault("enrich.embedder.query_timeout", "10s")
	viper.SetDefault("enrich.embedder.media_enable", true)
	viper.SetDefault("enrich.embedder.media_min_score", 0.8)
	viper.SetDefault("enrich.embedder.audio_enable", false)
	viper.SetDefault("enrich.embedder.video_enable", true)
	viper.SetDefault("enrich.embedder.video_frames", 3)
	viper.SetDefault("enrich.embedder.num_ctx", 8192)
	viper.SetDefault("enrich.tagger.threshold", 0.4)
	viper.SetDefault("enrich.tagger.max_tags", 32)
	viper.SetDefault("enrich.tagger.timeout", "5s")
	viper.SetDefault("enrich.documents.pdftotext", "pdftotext")
	viper.SetDefault("enrich.documents.max_size_mb", 20)
	viper.SetDefault("enrich.documents.max_chars", 12000)
	viper.SetDefault("api.enable", false)
	viper.SetDefault("api.addr", "")
	viper.SetDefault("api.key", "")
	viper.SetDefault("api.enable_docs", false)

	viper.SetDefault("mcp.enable", false)
	viper.SetDefault("mcp.addr", "")
	viper.SetDefault("mcp.auth_token", "")
	viper.SetDefault("mcp.allow_api_key", true)
	viper.SetDefault("mcp.trust_proxy_headers", false)
	viper.SetDefault("mcp.stateless", false)
	viper.SetDefault("mcp.disable_localhost_protection", false)
	viper.SetDefault("mcp.audit_log", "")
	viper.SetDefault("mcp.default_search_limit", 10)
	viper.SetDefault("mcp.max_search_limit", 50)
	viper.SetDefault("mcp.snippet_max_runes", 240)
	viper.SetDefault("mcp.default_context_before", 2)
	viper.SetDefault("mcp.default_context_after", 2)
	viper.SetDefault("mcp.max_context_window", 10)
	viper.SetDefault("mcp.attachment_signed_url", false)
	viper.SetDefault("mcp.attachment_signed_url_ttl", "5m")
	viper.SetDefault("mcp.oauth.enable", false)
	viper.SetDefault("mcp.oauth.public_url", "")
	viper.SetDefault("mcp.oauth.admin_password", "")
	viper.SetDefault("mcp.oauth.signing_secret", "")
	viper.SetDefault("mcp.oauth.state_file", "data/mcp_oauth_state.json")
	viper.SetDefault("mcp.oauth.disable_dcr", false)
	viper.SetDefault("mcp.oauth.allowed_chats", []int64{})
	viper.SetDefault("mcp.oauth.allow_api_key_login", true)
	viper.SetDefault("mcp.oauth.access_token_ttl", "1h")
	viper.SetDefault("mcp.oauth.refresh_token_ttl", "720h")
	viper.SetDefault("mcp.oauth.refresh_rotation_leeway", "3m")
	viper.SetDefault("mcp.oauth.static_client_id", "")
	viper.SetDefault("mcp.oauth.static_client_secret", "")
	viper.SetDefault("mcp.oauth.static_redirect_uris", []string{})

	viper.SetDefault("agent.enable", false)
	viper.SetDefault("agent.provider", "gemini")
	viper.SetDefault("agent.model", "gemini-flash-latest")
	viper.SetDefault("agent.input_modalities", []string{})
	viper.SetDefault("agent.max_llm_calls", 8)
	viper.SetDefault("agent.max_results", 8)
	viper.SetDefault("agent.max_concurrency", 2)
	viper.SetDefault("agent.max_output_tokens", 2048)
	viper.SetDefault("agent.max_context_tokens", 131072)
	viper.SetDefault("agent.max_answer_chars", 4000)
	viper.SetDefault("agent.reasoning_level", "low")
	viper.SetDefault("agent.timeout", "90s")

	if err := viper.ReadInConfig(); err != nil {
		log.Fatalf("Error reading config file, %s", err)
	}
	if err := viper.Unmarshal(&C, viper.DecodeHook(mapstructure.ComposeDecodeHookFunc(
		mapstructure.StringToTimeDurationHookFunc(),
		trimmedStringToSliceHookFunc(),
	))); err != nil {
		log.Fatalf("Unable to decode into struct, %v", err)
	}
	if C.Api.Enable && C.Api.Key == "" {
		log.Warn("API is enabled but API key is not set!\nThis should only be used for testing purposes!")
	}
	normalize()
}

// trimmedStringToSliceHookFunc splits comma-separated env strings into trimmed
// slice items so values like BTTS_MCP_OAUTH_ALLOWED_CHATS="100, 200" decode cleanly.
func trimmedStringToSliceHookFunc() mapstructure.DecodeHookFuncType {
	return func(f reflect.Type, t reflect.Type, data any) (any, error) {
		if f.Kind() != reflect.String || t.Kind() != reflect.Slice {
			return data, nil
		}
		raw, ok := data.(string)
		if !ok {
			return data, nil
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return []string{}, nil
		}
		parts := strings.Split(raw, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, nil
	}
}

// normalize fills in defaults once so constructors do not repeat them.
func normalize() {
	if C.Import.BatchDelay < 0 {
		C.Import.BatchDelay = 0
	}
	enrich := &C.Enrich
	if enrich.Workers <= 0 {
		enrich.Workers = 1
	}
	if enrich.MaxDownloadMB <= 0 {
		enrich.MaxDownloadMB = 20
	}
	if enrich.MaxAttempts <= 0 {
		enrich.MaxAttempts = 5
	}
	if enrich.RetryBackoff <= 0 {
		enrich.RetryBackoff = 30 * time.Second
	}
	if enrich.MediaFetchPerSec < 0 {
		enrich.MediaFetchPerSec = 0
	}
	if enrich.MediaFetchConcurrency <= 0 {
		enrich.MediaFetchConcurrency = 1
	}
	if enrich.MediaEnrichConcurrency <= 0 {
		enrich.MediaEnrichConcurrency = 1
	}
	if enrich.MediaEnrichPerSec < 0 {
		enrich.MediaEnrichPerSec = 0
	}
	if enrich.MediaQueryConcurrency <= 0 {
		enrich.MediaQueryConcurrency = 1
	}
	if enrich.MediaQueryPerSec < 0 {
		enrich.MediaQueryPerSec = 0
	}
	if enrich.MediaFetchRetries <= 0 {
		enrich.MediaFetchRetries = 3
	}
	if enrich.FloodWaitExtra < 0 {
		enrich.FloodWaitExtra = 0
	}
	if enrich.Embedder.Timeout <= 0 {
		enrich.Embedder.Timeout = 30 * time.Second
	}
	if enrich.Embedder.QueryTimeout <= 0 {
		enrich.Embedder.QueryTimeout = 10 * time.Second
	}
	if enrich.Embedder.NumCtx <= 0 {
		enrich.Embedder.NumCtx = 8192
	}
	if enrich.Embedder.VideoFrames <= 0 {
		enrich.Embedder.VideoFrames = 3
	}
	if enrich.Embedder.VideoFrames > maxConfiguredVideoFrames {
		enrich.Embedder.VideoFrames = maxConfiguredVideoFrames
	}
	if enrich.Tagger.MaxTags <= 0 {
		enrich.Tagger.MaxTags = 32
	}
	if enrich.Tagger.Timeout <= 0 {
		enrich.Tagger.Timeout = 5 * time.Second
	}
	if enrich.Documents.PDFToText == "" {
		enrich.Documents.PDFToText = "pdftotext"
	}
	if enrich.Documents.MaxSizeMB <= 0 {
		enrich.Documents.MaxSizeMB = 20
	}
	if enrich.Documents.MaxChars <= 0 {
		enrich.Documents.MaxChars = 12000
	}
	mcpCfg := &C.MCP
	if mcpCfg.DefaultSearchLimit <= 0 {
		mcpCfg.DefaultSearchLimit = 10
	}
	if mcpCfg.MaxSearchLimit <= 0 {
		mcpCfg.MaxSearchLimit = 50
	}
	if mcpCfg.MaxSearchLimit > 100 {
		mcpCfg.MaxSearchLimit = 100
	}
	if mcpCfg.DefaultSearchLimit > mcpCfg.MaxSearchLimit {
		mcpCfg.DefaultSearchLimit = mcpCfg.MaxSearchLimit
	}
	if mcpCfg.SnippetMaxRunes <= 0 {
		mcpCfg.SnippetMaxRunes = 240
	}
	if mcpCfg.MaxContextWindow <= 0 {
		mcpCfg.MaxContextWindow = 10
	}
	if mcpCfg.MaxContextWindow > 25 {
		mcpCfg.MaxContextWindow = 25
	}
	if mcpCfg.DefaultContextBefore < 0 {
		mcpCfg.DefaultContextBefore = 0
	}
	if mcpCfg.DefaultContextBefore > mcpCfg.MaxContextWindow {
		mcpCfg.DefaultContextBefore = mcpCfg.MaxContextWindow
	}
	if mcpCfg.DefaultContextAfter < 0 {
		mcpCfg.DefaultContextAfter = 0
	}
	if mcpCfg.DefaultContextAfter > mcpCfg.MaxContextWindow {
		mcpCfg.DefaultContextAfter = mcpCfg.MaxContextWindow
	}
	if mcpCfg.AttachmentSignedURLTTL <= 0 {
		mcpCfg.AttachmentSignedURLTTL = 5 * time.Minute
	}
	if mcpCfg.AttachmentSignedURLTTL < 10*time.Second {
		mcpCfg.AttachmentSignedURLTTL = 10 * time.Second
	}
	if mcpCfg.AttachmentSignedURLTTL > time.Hour {
		mcpCfg.AttachmentSignedURLTTL = time.Hour
	}
	if mcpCfg.OAuth.AccessTokenTTL <= 0 {
		mcpCfg.OAuth.AccessTokenTTL = time.Hour
	}
	if mcpCfg.OAuth.RefreshTokenTTL <= 0 {
		mcpCfg.OAuth.RefreshTokenTTL = 30 * 24 * time.Hour
	}
	if mcpCfg.OAuth.RefreshRotationLeeway < 0 {
		log.Fatal("mcp.oauth.refresh_rotation_leeway must be >= 0")
	}
	agent := &C.Agent
	if agent.Provider == "" {
		agent.Provider = "gemini"
	}
	if agent.Model == "" {
		if strings.EqualFold(agent.Provider, "gemini") {
			agent.Model = "gemini-flash-latest"
		}
	}
	if agent.API == "" {
		agent.API = "responses"
	}
	if agent.MaxLLMCalls <= 0 {
		agent.MaxLLMCalls = 8
	}
	if agent.MaxResults <= 0 {
		agent.MaxResults = 8
	}
	if agent.MaxResults > 50 {
		agent.MaxResults = 50
	}
	if agent.MaxConcurrency <= 0 {
		agent.MaxConcurrency = 1
	}
	if agent.MaxOutputTokens <= 0 {
		agent.MaxOutputTokens = 2048
	}
	if agent.MaxContextTokens <= 0 {
		agent.MaxContextTokens = 131072
	}
	if agent.MaxAnswerChars <= 0 {
		agent.MaxAnswerChars = 4000
	}
	if agent.ReasoningLevel == "" {
		agent.ReasoningLevel = "low"
	}
	if agent.Timeout <= 0 {
		agent.Timeout = 90 * time.Second
	}
	if agent.Enable && agent.Model == "" {
		log.Fatal("agent.model is required when agent is enabled")
	}
	if agent.Enable && agent.Provider == "" {
		log.Fatal("agent.provider is required when agent is enabled")
	}
	if C.Enrich.Enable && C.Enrich.Embedder.Enable {
		if C.Enrich.Embedder.URL == "" {
			log.Fatal("enrich.embedder.url is required when the embedder is enabled")
		}
		if C.Enrich.Embedder.Model == "" {
			log.Fatal("enrich.embedder.model is required when the embedder is enabled")
		}
		if C.Enrich.Embedder.Dimensions <= 0 {
			log.Fatal("enrich.embedder.dimensions must be positive")
		}
		if C.Enrich.Embedder.MediaMinScore < 0 || C.Enrich.Embedder.MediaMinScore > 1 {
			log.Fatal("enrich.embedder.media_min_score must be between 0 and 1")
		}
	}
}
