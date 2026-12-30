package config

import (
	"os"
	"slices"
	"testing"
	"time"
)

func TestInitDecodesDurationsAndNormalizes(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := `
app_id = 1
app_hash = "x"
bot_token = "x"
[import]
batch_delay = "2s"
background = false
[enrich]
enable = true
retry_backoff = "45s"
flood_wait_extra = "6s"
max_attempts = 0
[enrich.embedder]
enable = true
url = "http://127.0.0.1:11434"
model = "m"
dimensions = 8
timeout = "60s"
query_timeout = "7s"
[enrich.tagger]
timeout = "8s"
[agent]
input_modalities = ["text", "image"]
`
	if err := os.WriteFile("config", []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	Init()
	if C.Import.BatchDelay != 2*time.Second || C.Import.Background {
		t.Fatalf("import config not decoded: %+v", C.Import)
	}
	if C.Enrich.RetryBackoff != 45*time.Second || C.Enrich.FloodWaitExtra != 6*time.Second {
		t.Fatalf("enrich durations not decoded: %+v", C.Enrich)
	}
	if C.Enrich.Embedder.Timeout != 60*time.Second || C.Enrich.Embedder.QueryTimeout != 7*time.Second {
		t.Fatalf("embedder durations not decoded: %+v", C.Enrich.Embedder)
	}
	if C.Enrich.Tagger.Timeout != 8*time.Second {
		t.Fatalf("tagger duration not decoded: %+v", C.Enrich.Tagger)
	}
	if C.Enrich.MaxAttempts != 5 {
		t.Fatalf("max attempts not normalized: %d", C.Enrich.MaxAttempts)
	}
	if !slices.Equal(C.Agent.InputModalities, []string{"text", "image"}) {
		t.Fatalf("agent input modalities not decoded: %v", C.Agent.InputModalities)
	}
}

func TestNormalizeDefaults(t *testing.T) {
	old := C
	t.Cleanup(func() { C = old })
	C = AppConfig{}
	normalize()
	if C.Enrich.Workers != 1 ||
		C.Enrich.MaxDownloadMB != 20 ||
		C.Enrich.MaxAttempts != 5 ||
		C.Enrich.RetryBackoff != 30*time.Second ||
		C.Enrich.MediaFetchConcurrency != 1 ||
		C.Enrich.MediaFetchRetries != 3 ||
		C.Enrich.Embedder.Timeout != 30*time.Second ||
		C.Enrich.Embedder.QueryTimeout != 10*time.Second ||
		C.Enrich.Embedder.VideoEnable ||
		C.Enrich.Embedder.VideoFrames != 3 ||
		C.Enrich.Tagger.Timeout != 5*time.Second ||
		C.Enrich.Documents.PDFToText != "pdftotext" ||
		C.Enrich.Documents.MaxSizeMB != 20 ||
		C.Enrich.Documents.MaxChars != 12000 ||
		C.MCP.DefaultSearchLimit != 10 ||
		C.MCP.MaxSearchLimit != 50 ||
		C.MCP.SnippetMaxRunes != 240 ||
		C.MCP.MaxContextWindow != 10 ||
		C.MCP.AttachmentSignedURL ||
		C.MCP.AttachmentSignedURLTTL != 5*time.Minute ||
		C.MCP.OAuth.AccessTokenTTL != time.Hour ||
		C.MCP.OAuth.RefreshTokenTTL != 30*24*time.Hour {
		t.Fatalf("unexpected defaults: enrich=%+v mcp=%+v", C.Enrich, C.MCP)
	}
}

func TestInitDecodesMCPAndDocsConfig(t *testing.T) {
	old := C
	t.Cleanup(func() { C = old })
	t.Chdir(t.TempDir())
	cfg := `
app_id = 1
app_hash = "x"
bot_token = "x"
[api]
enable = true
addr = "127.0.0.1:39415"
key = "secret"
[mcp]
enable = true
audit_log = "data/logs/mcp_audit.jsonl"
default_search_limit = 15
max_search_limit = 40
snippet_max_runes = 180
default_context_before = 3
default_context_after = 4
[[mcp.tokens]]
name = "group-a"
token = "tok-a"
chat_ids = [100, 200]
[mcp.oauth]
enable = true
public_url = "https://btts.example.com"
refresh_rotation_leeway = "5m"
`
	if err := os.WriteFile("config.toml", []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	Init()
	if C.Api.EnableDocs {
		t.Fatal("api.enable_docs should default to false")
	}
	if C.MCP.AttachmentSignedURL || C.MCP.AttachmentSignedURLTTL != 5*time.Minute {
		t.Fatalf("mcp.attachment_signed_url should default to false (ttl=5m), got %+v", C.MCP)
	}
	if !C.MCP.Enable || !C.MCP.AllowAPIKey || C.MCP.AuditLog != "data/logs/mcp_audit.jsonl" {
		t.Fatalf("unexpected mcp config: %+v", C.MCP)
	}
	if C.MCP.DefaultSearchLimit != 15 || C.MCP.MaxSearchLimit != 40 || C.MCP.SnippetMaxRunes != 180 ||
		C.MCP.DefaultContextBefore != 3 || C.MCP.DefaultContextAfter != 4 {
		t.Fatalf("unexpected mcp limits: %+v", C.MCP)
	}
	if len(C.MCP.Tokens) != 1 || C.MCP.Tokens[0].Name != "group-a" || !slices.Equal(C.MCP.Tokens[0].ChatIDs, []int64{100, 200}) {
		t.Fatalf("unexpected mcp.tokens: %+v", C.MCP.Tokens)
	}
	if !C.MCP.OAuth.Enable || !C.MCP.OAuth.AllowAPIKeyLogin || C.MCP.OAuth.PublicURL != "https://btts.example.com" || C.MCP.OAuth.RefreshRotationLeeway != 5*time.Minute {
		t.Fatalf("unexpected mcp.oauth: %+v", C.MCP.OAuth)
	}
}

func TestInitRespectsEnvOverridesWhenOmittedFromTOML(t *testing.T) {
	old := C
	t.Cleanup(func() { C = old })
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.toml", []byte("app_id = 1\napp_hash = \"x\"\nbot_token = \"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BTTS_API_ENABLE_DOCS", "true")
	t.Setenv("BTTS_MCP_ENABLE", "true")
	t.Setenv("BTTS_MCP_ADDR", "127.0.0.1:41234")
	t.Setenv("BTTS_MCP_AUTH_TOKEN", "env-master-tok")
	t.Setenv("BTTS_MCP_AUDIT_LOG", "data/logs/env_audit.jsonl")
	t.Setenv("BTTS_MCP_OAUTH_SIGNING_SECRET", "env-signing-sec")
	t.Setenv("BTTS_MCP_OAUTH_PUBLIC_URL", "https://env.example.com")
	t.Setenv("BTTS_MCP_OAUTH_ALLOWED_CHATS", "100, 200")
	t.Setenv("BTTS_MCP_OAUTH_STATIC_REDIRECT_URIS", "https://a.example/cb,https://b.example/cb")
	t.Setenv("BTTS_MCP_ATTACHMENT_SIGNED_URL", "true")
	t.Setenv("BTTS_MCP_ATTACHMENT_SIGNED_URL_TTL", "2m")

	Init()
	if !C.Api.EnableDocs || !C.MCP.Enable || C.MCP.Addr != "127.0.0.1:41234" ||
		C.MCP.AuthToken != "env-master-tok" || C.MCP.AuditLog != "data/logs/env_audit.jsonl" ||
		!C.MCP.AttachmentSignedURL || C.MCP.AttachmentSignedURLTTL != 2*time.Minute ||
		C.MCP.OAuth.SigningSecret != "env-signing-sec" || C.MCP.OAuth.PublicURL != "https://env.example.com" ||
		C.MCP.OAuth.StateFile != "data/mcp_oauth_state.json" {
		t.Fatalf("env overrides were not applied: api=%+v mcp=%+v", C.Api, C.MCP)
	}
	if !slices.Equal(C.MCP.OAuth.AllowedChats, []int64{100, 200}) {
		t.Fatalf("BTTS_MCP_OAUTH_ALLOWED_CHATS decoded=%v, want [100 200]", C.MCP.OAuth.AllowedChats)
	}
	if !slices.Equal(C.MCP.OAuth.StaticRedirectURIs, []string{"https://a.example/cb", "https://b.example/cb"}) {
		t.Fatalf("BTTS_MCP_OAUTH_STATIC_REDIRECT_URIS decoded=%v", C.MCP.OAuth.StaticRedirectURIs)
	}
}
