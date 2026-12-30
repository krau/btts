package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"

	"github.com/krau/btts/database"
	"github.com/krau/btts/engine"
	"github.com/krau/btts/internal/audit"
	"github.com/krau/btts/types"
)

const (
	ServerName     = "btts-mcp"
	DefaultVersion = "dev"

	defaultSearchLimit    = 10
	defaultMaxSearchLimit = 50
	defaultSnippetRunes   = 240
	defaultContextBefore  = 2
	defaultContextAfter   = 2
	defaultMaxContextWin  = 10

	maxSearchOffset      = 500
	maxQueryRunes        = 1000
	maxSearchPayloadSize = 12000
	maxGetDocIDs         = 10
	maxRawMessageIDs     = 64
	maxDocMessageRunes   = 8000
	maxDocExtraRunes     = 4000
	maxGetDocsPayload    = 48000
	maxSummaryTags       = 8
	maxDetailTags        = 32
)

// Options tunes MCP tool response bounds and feature metadata.
type Options struct {
	DefaultSearchLimit   int
	MaxSearchLimit       int
	SnippetMaxRunes      int
	DefaultContextBefore int
	DefaultContextAfter  int
	MaxContextWindow     int
	MaxImageBytes        int64
	MaxTextBytes         int64
	OCREnabled           bool
}

func normalizeOptions(opts Options) Options {
	if opts.DefaultSearchLimit <= 0 {
		opts.DefaultSearchLimit = defaultSearchLimit
	}
	if opts.MaxSearchLimit <= 0 {
		opts.MaxSearchLimit = defaultMaxSearchLimit
	}
	if opts.MaxSearchLimit > 100 {
		opts.MaxSearchLimit = 100
	}
	if opts.DefaultSearchLimit > opts.MaxSearchLimit {
		opts.DefaultSearchLimit = opts.MaxSearchLimit
	}
	if opts.SnippetMaxRunes <= 0 {
		opts.SnippetMaxRunes = defaultSnippetRunes
	}
	if opts.MaxContextWindow <= 0 {
		opts.MaxContextWindow = defaultMaxContextWin
	}
	if opts.MaxContextWindow > 25 {
		opts.MaxContextWindow = 25
	}
	if opts.DefaultContextBefore < 0 {
		opts.DefaultContextBefore = 0
	}
	if opts.DefaultContextBefore > opts.MaxContextWindow {
		opts.DefaultContextBefore = opts.MaxContextWindow
	}
	if opts.DefaultContextAfter < 0 {
		opts.DefaultContextAfter = 0
	}
	if opts.DefaultContextAfter > opts.MaxContextWindow {
		opts.DefaultContextAfter = opts.MaxContextWindow
	}
	if opts.MaxImageBytes <= 0 {
		opts.MaxImageBytes = defaultMaxImageAttachmentBytes
	}
	if opts.MaxTextBytes <= 0 {
		opts.MaxTextBytes = defaultMaxTextAttachmentBytes
	}
	return opts
}

// Dependencies groups components wired into the read-only BTTS MCP server.
type Dependencies struct {
	Searcher         engine.Searcher
	Store            Store
	Attachments      AttachmentLoader
	AttachmentSigner *AttachmentURLSigner
	Audit            *audit.Logger
	Version          string
	Options          Options
}

type ListChatsInput struct{}

type ChatSummary struct {
	ChatID         int64  `json:"chat_id"`
	Title          string `json:"title,omitempty"`
	Username       string `json:"username,omitempty"`
	Type           string `json:"type"`
	Watching       bool   `json:"watching"`
	Public         bool   `json:"public"`
	OCRDisabled    bool   `json:"ocr_disabled,omitempty"`
	EnrichDisabled bool   `json:"enrich_disabled,omitempty"`
}

type ListChatsOutput struct {
	Count int           `json:"count"`
	Chats []ChatSummary `json:"chats"`
}

type GetIndexInfoInput struct {
	ChatID int64 `json:"chat_id" jsonschema:"Indexed Telegram chat ID from list_chats"`
}

type CapabilitiesInfo struct {
	Semantic    bool `json:"semantic"`
	TagFilters  bool `json:"tag_filters"`
	ImageSearch bool `json:"image_search"`
	AudioSearch bool `json:"audio_search"`
	Enrichment  bool `json:"enrichment"`
}

type EnrichmentInfo struct {
	Enabled        bool `json:"enabled"`
	ChatEnabled    bool `json:"chat_enabled"`
	Image          bool `json:"image"`
	Video          bool `json:"video"`
	Audio          bool `json:"audio"`
	PDF            bool `json:"pdf"`
	OCR            bool `json:"ocr"`
	SemanticSearch bool `json:"semantic_search"`
	TagSearch      bool `json:"tag_search"`
	ImageSearch    bool `json:"image_search"`
	AudioSearch    bool `json:"audio_search"`
}

type GetIndexInfoOutput struct {
	ChatID               int64            `json:"chat_id"`
	Title                string           `json:"title,omitempty"`
	Username             string           `json:"username,omitempty"`
	Type                 string           `json:"type"`
	Watching             bool             `json:"watching"`
	Public               bool             `json:"public"`
	NoDelete             bool             `json:"no_delete"`
	NoOCR                bool             `json:"no_ocr"`
	NoEnrich             bool             `json:"no_enrich"`
	EstimatedDocuments   *int64           `json:"estimated_documents,omitempty"`
	SupportedSearchModes []string         `json:"supported_search_modes"`
	Capabilities         CapabilitiesInfo `json:"capabilities"`
	Enrichment           EnrichmentInfo   `json:"enrichment"`
}

type SearchMessagesInput struct {
	Query             string   `json:"query,omitempty" jsonschema:"Search query text. Can be empty only for keyword mode (e.g., listing newest/oldest messages by type or sender)."`
	ChatIDs           []int64  `json:"chat_ids,omitempty" jsonschema:"Optional chat IDs to search. Omit to search all chats allowed by your credential."`
	Users             []int64  `json:"users,omitempty" jsonschema:"Optional sender user IDs to filter by."`
	Types             []string `json:"types,omitempty" jsonschema:"Optional message types: text, photo, video, document, voice, audio, poll, story."`
	Tags              []string `json:"tags,omitempty" jsonschema:"Optional enrichment tags filter (requires tag_filters capability)."`
	TagMatch          string   `json:"tag_match,omitempty" jsonschema:"Tag matching mode: any (default) or all."`
	Mode              string   `json:"mode,omitempty" jsonschema:"Search mode: hybrid (default), keyword, or media."`
	Modality          string   `json:"modality,omitempty" jsonschema:"Semantic target modality for hybrid/media search: all (default), text, image, audio, or video."`
	Sort              string   `json:"sort,omitempty" jsonschema:"Ordering: relevance (default), newest, or oldest."`
	Limit             int      `json:"limit,omitempty" jsonschema:"Maximum hits to return (default 10, clamped to server limit)."`
	Offset            int      `json:"offset,omitempty" jsonschema:"Pagination offset (default 0, max 500)."`
	DisableOcred      bool     `json:"disable_ocred,omitempty" jsonschema:"Exclude OCR text from keyword search."`
	EnableAIGenerated bool     `json:"enable_aigenerated,omitempty" jsonschema:"Include AI-generated text in keyword search."`
}

type SearchHitSummary struct {
	MessageID  int64    `json:"msg_id"`
	ChatID     int64    `json:"chat_id"`
	ChatTitle  string   `json:"chat_title,omitempty"`
	SenderID   int64    `json:"sender_id"`
	SenderName string   `json:"sender_name,omitempty"`
	Type       string   `json:"type"`
	Timestamp  string   `json:"timestamp"`
	Snippet    string   `json:"snippet,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Link       string   `json:"link,omitempty"`
}

type SearchMessagesOutput struct {
	Count              int                `json:"count"`
	EstimatedTotalHits int64              `json:"estimated_total_hits"`
	SemanticHitCount   int64              `json:"semantic_hit_count,omitempty"`
	EffectiveMode      string             `json:"effective_mode,omitempty"`
	Offset             int64              `json:"offset"`
	Limit              int64              `json:"limit"`
	ProcessingTimeMs   int64              `json:"processing_time_ms,omitempty"`
	Hits               []SearchHitSummary `json:"hits"`
	Truncated          bool               `json:"truncated,omitempty"`
	Note               string             `json:"note,omitempty"`
}

type GetDocumentsInput struct {
	ChatID        int64 `json:"chat_id" jsonschema:"Indexed chat ID (must be within allowed scope)."`
	MessageIDs    []int `json:"message_ids" jsonschema:"Target Telegram message IDs to fetch (1 to 10 IDs)."`
	ContextBefore *int  `json:"context_before,omitempty" jsonschema:"Number of preceding indexed messages to include before each target message (default 2, max 10, set 0 to disable)."`
	ContextAfter  *int  `json:"context_after,omitempty" jsonschema:"Number of following indexed messages to include after each target message (default 2, max 10, set 0 to disable)."`
}

type DocumentDetail struct {
	MessageID   int64    `json:"msg_id"`
	ChatID      int64    `json:"chat_id"`
	ChatTitle   string   `json:"chat_title,omitempty"`
	SenderID    int64    `json:"sender_id"`
	SenderName  string   `json:"sender_name,omitempty"`
	Type        string   `json:"type"`
	Timestamp   string   `json:"timestamp"`
	IsTarget    bool     `json:"is_target"`
	Message     string   `json:"message,omitempty"`
	Ocred       string   `json:"ocred,omitempty"`
	Extracted   string   `json:"extracted,omitempty"`
	AIGenerated string   `json:"aigenerated,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Link        string   `json:"link,omitempty"`
	Truncated   bool     `json:"truncated,omitempty"`
}

type GetDocumentsOutput struct {
	ChatID        int64            `json:"chat_id"`
	ChatTitle     string           `json:"chat_title,omitempty"`
	TargetIDs     []int            `json:"target_ids"`
	MissingIDs    []int            `json:"missing_ids,omitempty"`
	ContextBefore int              `json:"context_before"`
	ContextAfter  int              `json:"context_after"`
	Documents     []DocumentDetail `json:"documents"`
	Truncated     bool             `json:"truncated,omitempty"`
	Note          string           `json:"note,omitempty"`
}

// New creates a read-only BTTS MCP Server with the 4 retrieval tools registered.
func New(deps Dependencies) *mcp.Server {
	version := strings.TrimSpace(deps.Version)
	if version == "" {
		version = DefaultVersion
	}
	if deps.Store == nil {
		deps.Store = DatabaseStore{}
	}
	deps.Options = normalizeOptions(deps.Options)

	s := mcp.NewServer(&mcp.Implementation{
		Name:    ServerName,
		Version: version,
	}, nil)

	registerTools(s, deps)
	registerAttachmentTool(s, deps)
	return s
}

func readOnlyAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: new(false),
		IdempotentHint:  true,
		OpenWorldHint:   new(false),
	}
}

func registerTools(s *mcp.Server, deps Dependencies) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_chats",
		Description: "List indexed Telegram chats accessible to the current credential. Read-only.",
		Annotations: readOnlyAnnotations("List Indexed Chats"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ ListChatsInput) (*mcp.CallToolResult, ListChatsOutput, error) {
		start := time.Now()
		principal, ctx, ok := principalFromCall(ctx, req)
		if !ok {
			err := errors.New("unauthorized: missing authentication scope")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "list_chats",
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, ListChatsOutput{}, err
		}

		allChats, err := deps.Store.GetAllIndexChats(ctx)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "list_chats",
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, ListChatsOutput{}, fmt.Errorf("list indexed chats: %w", err)
		}

		visible := principal.FilterIndexChats(allChats)
		summaries := make([]ChatSummary, 0, len(visible))
		for _, ch := range visible {
			summaries = append(summaries, ChatSummary{
				ChatID:         ch.ChatID,
				Title:          ch.Title,
				Username:       ch.Username,
				Type:           chatTypeString(ch.Type),
				Watching:       ch.Watching,
				Public:         ch.Public,
				OCRDisabled:    ch.NoOcr,
				EnrichDisabled: ch.NoEnrich,
			})
		}
		sort.Slice(summaries, func(i, j int) bool {
			return summaries[i].ChatID < summaries[j].ChatID
		})

		count := len(summaries)
		deps.Audit.Log(ctx, audit.Event{
			Tool:        "list_chats",
			ResultCount: &count,
			DurationMS:  time.Since(start).Milliseconds(),
			Allowed:     true,
		})
		return nil, ListChatsOutput{
			Count: count,
			Chats: summaries,
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_index_info",
		Description: "Return index metadata, estimated document count, engine Capabilities(), and per-chat Enrichment() support (semantic, tag, image, audio, video, PDF, OCR) for one allowed chat.",
		Annotations: readOnlyAnnotations("Get Chat Index Info"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in GetIndexInfoInput) (*mcp.CallToolResult, GetIndexInfoOutput, error) {
		start := time.Now()
		principal, ctx, ok := principalFromCall(ctx, req)
		if !ok {
			err := errors.New("unauthorized: missing authentication scope")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_index_info",
				ChatIDs:    optionalChatIDs(in.ChatID),
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, GetIndexInfoOutput{}, err
		}
		if in.ChatID == 0 {
			err := errors.New("chat_id is required")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_index_info",
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, GetIndexInfoOutput{}, err
		}
		if !principal.AllowsChat(in.ChatID) {
			err := fmt.Errorf("chat_id %d is outside the allowed scope", in.ChatID)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_index_info",
				ChatIDs:    []int64{in.ChatID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, GetIndexInfoOutput{}, err
		}

		chat, err := deps.Store.GetIndexChat(ctx, in.ChatID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				err = fmt.Errorf("index not found for chat_id %d", in.ChatID)
			}
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_index_info",
				ChatIDs:    []int64{in.ChatID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, GetIndexInfoOutput{}, err
		}
		if chat == nil {
			err := fmt.Errorf("index not found for chat_id %d", in.ChatID)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_index_info",
				ChatIDs:    []int64{in.ChatID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, GetIndexInfoOutput{}, err
		}

		var caps types.Capabilities
		var enricher types.MediaEnricher
		var estDocs *int64
		if deps.Searcher != nil {
			caps = deps.Searcher.Capabilities()
			enricher = deps.Searcher.Enrichment()
			if resp, sErr := deps.Searcher.Search(ctx, types.SearchRequest{
				ChatID: in.ChatID,
				Mode:   "keyword",
				Limit:  1,
			}); sErr == nil && resp != nil {
				total := resp.EstimatedTotalHits
				estDocs = &total
			}
		}

		enrichInfo := buildEnrichmentInfo(chat, caps, enricher, deps.Options.OCREnabled)
		modes := []string{"keyword"}
		if enrichInfo.SemanticSearch {
			modes = append(modes, "hybrid", "media")
		}

		out := GetIndexInfoOutput{
			ChatID:               chat.ChatID,
			Title:                chat.Title,
			Username:             chat.Username,
			Type:                 chatTypeString(chat.Type),
			Watching:             chat.Watching,
			Public:               chat.Public,
			NoDelete:             chat.NoDelete,
			NoOCR:                chat.NoOcr,
			NoEnrich:             chat.NoEnrich,
			EstimatedDocuments:   estDocs,
			SupportedSearchModes: modes,
			Capabilities: CapabilitiesInfo{
				Semantic:    caps.Semantic,
				TagFilters:  caps.TagFilters,
				ImageSearch: caps.ImageSearch,
				AudioSearch: caps.AudioSearch,
				Enrichment:  caps.Enrichment,
			},
			Enrichment: enrichInfo,
		}
		deps.Audit.Log(ctx, audit.Event{
			Tool:       "get_index_info",
			ChatIDs:    []int64{in.ChatID},
			DurationMS: time.Since(start).Milliseconds(),
			Allowed:    true,
		})
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_messages",
		Description: "Search indexed Telegram messages within allowed chats. Returns compact summaries (msg_id, sender, timestamp, short matched snippet) to preserve context; call get_documents with chat_id and msg_id(s) for full text and surrounding messages.",
		Annotations: readOnlyAnnotations("Search Indexed Messages"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in SearchMessagesInput) (*mcp.CallToolResult, SearchMessagesOutput, error) {
		start := time.Now()
		principal, ctx, ok := principalFromCall(ctx, req)
		if !ok {
			err := errors.New("unauthorized: missing authentication scope")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "search_messages",
				ChatIDs:    in.ChatIDs,
				Query:      in.Query,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, SearchMessagesOutput{}, err
		}
		if deps.Searcher == nil {
			err := errors.New("search engine is not initialized")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "search_messages",
				ChatIDs:    in.ChatIDs,
				Query:      in.Query,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, SearchMessagesOutput{}, err
		}

		chatID, chatIDs, allChats, err := principal.ResolveSearchChats(in.ChatIDs)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "search_messages",
				ChatIDs:    in.ChatIDs,
				Query:      in.Query,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, SearchMessagesOutput{}, err
		}
		auditChats := chatIDs
		if chatID != 0 {
			auditChats = []int64{chatID}
		}

		caps := deps.Searcher.Capabilities()
		searchReq, err := buildSearchRequest(in, chatID, chatIDs, allChats, caps, deps.Options)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "search_messages",
				ChatIDs:    auditChats,
				Query:      in.Query,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, SearchMessagesOutput{}, err
		}

		effectiveMode, modeNote, err := resolveEffectiveSearchMode(ctx, deps.Store, &searchReq, caps)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "search_messages",
				ChatIDs:    auditChats,
				Query:      searchReq.Query,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, SearchMessagesOutput{}, err
		}

		resp, err := deps.Searcher.Search(ctx, searchReq)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "search_messages",
				ChatIDs:    auditChats,
				Query:      searchReq.Query,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, SearchMessagesOutput{}, fmt.Errorf("search failed: %w", err)
		}
		if resp == nil {
			err := errors.New("search engine returned nil response")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "search_messages",
				ChatIDs:    auditChats,
				Query:      searchReq.Query,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, SearchMessagesOutput{}, err
		}

		resolver := newNameResolver(deps.Store)
		hits := make([]SearchHitSummary, 0, len(resp.Hits))
		payloadRunes := 0
		truncated := false
		for _, hit := range resp.Hits {
			snippet, clipped := buildSnippet(hit, deps.Options.SnippetMaxRunes)
			if clipped {
				truncated = true
			}
			item := SearchHitSummary{
				MessageID:  hit.ID,
				ChatID:     hit.ChatID,
				ChatTitle:  truncateRunes(resolver.chatTitle(ctx, hit.ChatID), 120),
				SenderID:   hit.UserID,
				SenderName: truncateRunes(resolver.userName(ctx, hit.UserID), 120),
				Type:       messageTypeString(hit.Type),
				Timestamp:  formatTimestamp(hit.Timestamp),
				Snippet:    snippet,
				Tags:       clampStringSlice(hit.Tags, maxSummaryTags),
				Link:       hit.MessageLink(),
			}
			itemRunes := len([]rune(item.Snippet)) + len([]rune(item.ChatTitle)) + len([]rune(item.SenderName)) + 32*len(item.Tags) + 64
			if len(hits) > 0 && payloadRunes+itemRunes > maxSearchPayloadSize {
				truncated = true
				break
			}
			hits = append(hits, item)
			payloadRunes += itemRunes
		}

		out := SearchMessagesOutput{
			Count:              len(hits),
			EstimatedTotalHits: resp.EstimatedTotalHits,
			SemanticHitCount:   resp.SemanticHitCount,
			EffectiveMode:      effectiveMode,
			Offset:             resp.Offset,
			Limit:              resp.Limit,
			ProcessingTimeMs:   resp.ProcessingTimeMs,
			Hits:               hits,
			Truncated:          truncated,
		}
		var notes []string
		if modeNote != "" {
			notes = append(notes, modeNote)
		}
		if len(hits) == 0 {
			notes = append(notes, "No matching messages found.")
		} else if len(hits) < len(resp.Hits) {
			notes = append(notes, "Additional hits omitted to stay within context budget; narrow your query or reduce limit.")
		}
		out.Note = strings.Join(notes, " ")

		count := len(hits)
		deps.Audit.Log(ctx, audit.Event{
			Tool:        "search_messages",
			ChatIDs:     auditChats,
			Query:       searchReq.Query,
			ResultCount: &count,
			DurationMS:  time.Since(start).Milliseconds(),
			Allowed:     true,
			Truncated:   truncated,
		})
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_documents",
		Description: "Fetch full indexed text and surrounding context messages for specific message IDs in one allowed chat. Designed for two-stage reading after search_messages.",
		Annotations: readOnlyAnnotations("Get Messages With Context"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in GetDocumentsInput) (*mcp.CallToolResult, GetDocumentsOutput, error) {
		start := time.Now()
		principal, ctx, ok := principalFromCall(ctx, req)
		if !ok {
			err := errors.New("unauthorized: missing authentication scope")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_documents",
				ChatIDs:    optionalChatIDs(in.ChatID),
				MessageIDs: in.MessageIDs,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, GetDocumentsOutput{}, err
		}
		if in.ChatID == 0 {
			err := errors.New("chat_id is required")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_documents",
				MessageIDs: in.MessageIDs,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, GetDocumentsOutput{}, err
		}
		if !principal.AllowsChat(in.ChatID) {
			err := fmt.Errorf("chat_id %d is outside the allowed scope", in.ChatID)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_documents",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: in.MessageIDs,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, GetDocumentsOutput{}, err
		}
		if deps.Searcher == nil {
			err := errors.New("search engine is not initialized")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_documents",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: in.MessageIDs,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, GetDocumentsOutput{}, err
		}

		targetIDs, err := validateTargetMessageIDs(in.MessageIDs)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_documents",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: in.MessageIDs,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, GetDocumentsOutput{}, err
		}

		before, after, err := resolveContextWindow(in.ContextBefore, in.ContextAfter, deps.Options)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_documents",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: targetIDs,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, GetDocumentsOutput{}, err
		}

		candidateIDs := buildContextProbeIDs(targetIDs, before, after)
		rawDocs, err := deps.Searcher.GetDocuments(ctx, in.ChatID, candidateIDs)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_documents",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: targetIDs,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, GetDocumentsOutput{}, fmt.Errorf("fetch documents: %w", err)
		}

		selected, targetSet, missingIDs := selectDocumentsWithContext(rawDocs, targetIDs, before, after)
		resolver := newNameResolver(deps.Store)
		chatTitle := truncateRunes(resolver.chatTitle(ctx, in.ChatID), 120)

		details, truncated := buildBoundedDocumentDetails(ctx, selected, targetIDs, targetSet, chatTitle, resolver)

		out := GetDocumentsOutput{
			ChatID:        in.ChatID,
			ChatTitle:     chatTitle,
			TargetIDs:     targetIDs,
			MissingIDs:    missingIDs,
			ContextBefore: before,
			ContextAfter:  after,
			Documents:     details,
			Truncated:     truncated,
		}
		if len(details) == 0 {
			out.Note = "No indexed messages found for the requested message IDs."
		} else if truncated {
			out.Note = "Some content or context messages were truncated to fit within the response budget."
		}

		count := len(details)
		deps.Audit.Log(ctx, audit.Event{
			Tool:        "get_documents",
			ChatIDs:     []int64{in.ChatID},
			MessageIDs:  targetIDs,
			ResultCount: &count,
			DurationMS:  time.Since(start).Milliseconds(),
			Allowed:     true,
			Truncated:   truncated,
		})
		return nil, out, nil
	})
}

func buildEnrichmentInfo(chat *database.IndexChat, caps types.Capabilities, enricher types.MediaEnricher, ocrEnabled bool) EnrichmentInfo {
	info := EnrichmentInfo{
		Enabled:     enricher != nil,
		ChatEnabled: enricher != nil && !chat.NoEnrich,
		OCR:         ocrEnabled && !chat.NoOcr,
	}
	if enricher != nil && !chat.NoEnrich {
		check := func(mime, name string, msgType types.MessageType) bool {
			if perChat, ok := enricher.(types.PerChatMediaEnricher); ok {
				return perChat.EnrichableMediaForChat(chat.ChatID, mime, name, msgType)
			}
			return enricher.EnrichableMedia(mime, name, msgType)
		}
		info.Image = check("image/jpeg", "", types.MessageTypePhoto)
		info.Video = check("video/mp4", "", types.MessageTypeVideo)
		info.Audio = check("audio/ogg", "", types.MessageTypeVoice)
		info.PDF = check("application/pdf", "document.pdf", types.MessageTypeDocument)
	}
	info.SemanticSearch = caps.Semantic && !chat.NoEnrich
	info.TagSearch = caps.TagFilters && !chat.NoEnrich
	info.ImageSearch = caps.ImageSearch && !chat.NoEnrich
	info.AudioSearch = caps.AudioSearch && !chat.NoEnrich
	return info
}

func buildSearchRequest(in SearchMessagesInput, chatID int64, chatIDs []int64, allChats bool, caps types.Capabilities, opts Options) (types.SearchRequest, error) {
	query := strings.TrimSpace(in.Query)
	if len([]rune(query)) > maxQueryRunes {
		return types.SearchRequest{}, fmt.Errorf("query exceeds %d characters", maxQueryRunes)
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	switch mode {
	case "", "hybrid", "keyword", "media":
	default:
		return types.SearchRequest{}, fmt.Errorf("invalid mode %q (use hybrid, keyword, or media)", in.Mode)
	}
	tagMatch := strings.ToLower(strings.TrimSpace(in.TagMatch))
	switch tagMatch {
	case "", "any", "all":
	default:
		return types.SearchRequest{}, fmt.Errorf("invalid tag_match %q (use any or all)", in.TagMatch)
	}
	modality := strings.ToLower(strings.TrimSpace(in.Modality))
	switch modality {
	case "", "all", "text", "image", "audio", "video":
	default:
		return types.SearchRequest{}, fmt.Errorf("invalid modality %q (use all, text, image, audio, or video)", in.Modality)
	}

	var sortExpr []string
	switch strings.ToLower(strings.TrimSpace(in.Sort)) {
	case "", "relevance", "relevant":
	case "newest", "new", "latest":
		sortExpr = []string{"timestamp:desc"}
	case "oldest", "old":
		sortExpr = []string{"timestamp:asc"}
	default:
		return types.SearchRequest{}, fmt.Errorf("invalid sort %q (use relevance, newest, or oldest)", in.Sort)
	}

	var tags []string
	for _, raw := range in.Tags {
		if t := strings.TrimSpace(raw); t != "" {
			tags = append(tags, t)
		}
	}
	if len(tags) > 0 {
		if !caps.TagFilters {
			return types.SearchRequest{}, errors.New("tag filters require enrichment to be enabled")
		}
		if mode == "media" {
			return types.SearchRequest{}, errors.New("tags filter is not supported with mode=media")
		}
	}
	if mode == "media" {
		if !caps.Semantic {
			return types.SearchRequest{}, errors.New("media semantic search is not enabled")
		}
		if query == "" {
			return types.SearchRequest{}, errors.New("query is required with mode=media")
		}
	}
	if query == "" && mode != "keyword" {
		return types.SearchRequest{}, errors.New("query is required unless mode=keyword")
	}

	typeFilters := make([]types.MessageType, 0, len(in.Types))
	for _, raw := range in.Types {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		mt, ok := types.MessageTypeFromString[key]
		if !ok {
			return types.SearchRequest{}, fmt.Errorf("unknown message type %q", raw)
		}
		if !slices.Contains(typeFilters, mt) {
			typeFilters = append(typeFilters, mt)
		}
	}

	if in.Limit < 0 {
		return types.SearchRequest{}, fmt.Errorf("limit must be >= 0, got %d", in.Limit)
	}
	limit := in.Limit
	if limit == 0 {
		limit = opts.DefaultSearchLimit
	}
	if limit > opts.MaxSearchLimit {
		limit = opts.MaxSearchLimit
	}
	if in.Offset < 0 {
		return types.SearchRequest{}, fmt.Errorf("offset must be >= 0, got %d", in.Offset)
	}
	if in.Offset > maxSearchOffset {
		return types.SearchRequest{}, fmt.Errorf("offset exceeds maximum %d", maxSearchOffset)
	}

	return types.SearchRequest{
		ChatID:            chatID,
		ChatIDs:           chatIDs,
		AllChats:          allChats,
		Query:             query,
		UserFilters:       dedupeNonZeroInt64(in.Users),
		TypeFilters:       typeFilters,
		Tags:              tags,
		TagMatch:          tagMatch,
		Mode:              mode,
		Modality:          modality,
		Sort:              sortExpr,
		DisableOcred:      in.DisableOcred,
		EnableAIGenerated: in.EnableAIGenerated,
		Limit:             int64(limit),
		Offset:            int64(in.Offset),
	}, nil
}

// resolveEffectiveSearchMode inspects per-chat enrichment settings for targeted chats so:
//   - explicit mode=media targeting only keyword-only (NoEnrich) chats is rejected,
//   - explicit mode=hybrid on keyword-only chats or a non-semantic engine downgrades to
//     keyword search and returns a clear warning note,
//   - default mode="" on keyword-only chats avoids unnecessary embedding calls.
func resolveEffectiveSearchMode(ctx context.Context, store Store, req *types.SearchRequest, caps types.Capabilities) (effectiveMode string, note string, err error) {
	if req.Mode == "keyword" || len(req.Tags) > 0 {
		return "keyword", "", nil
	}

	var targetChats []*database.IndexChat
	if store != nil {
		switch {
		case req.ChatID != 0:
			if ch, gErr := store.GetIndexChat(ctx, req.ChatID); gErr == nil && ch != nil {
				targetChats = []*database.IndexChat{ch}
			}
		case len(req.ChatIDs) > 0:
			for _, id := range req.ChatIDs {
				if ch, gErr := store.GetIndexChat(ctx, id); gErr == nil && ch != nil {
					targetChats = append(targetChats, ch)
				}
			}
		case req.AllChats:
			if all, gErr := store.GetAllIndexChats(ctx); gErr == nil {
				targetChats = all
			}
		}
	}

	var keywordOnlyIDs []int64
	semanticCapable := 0
	for _, ch := range targetChats {
		if ch == nil {
			continue
		}
		if caps.Semantic && !ch.NoEnrich {
			semanticCapable++
		} else {
			keywordOnlyIDs = append(keywordOnlyIDs, ch.ChatID)
		}
	}
	allKnownKeywordOnly := len(targetChats) > 0 && semanticCapable == 0

	if req.Mode == "media" {
		if allKnownKeywordOnly {
			return "", "", fmt.Errorf("mode=media is not supported for keyword-only chat(s) %v (enrichment disabled)", keywordOnlyIDs)
		}
		if len(keywordOnlyIDs) > 0 {
			return "media", fmt.Sprintf("Chat(s) %v have enrichment disabled and only support keyword search.", keywordOnlyIDs), nil
		}
		return "media", "", nil
	}

	// req.Mode is "" (default) or explicit "hybrid".
	if !caps.Semantic {
		explicitHybrid := req.Mode == "hybrid"
		req.Mode = "keyword"
		if explicitHybrid {
			return "keyword", "mode=hybrid is not supported because semantic search is disabled; fell back to keyword search.", nil
		}
		return "keyword", "", nil
	}
	if allKnownKeywordOnly {
		explicitHybrid := req.Mode == "hybrid"
		req.Mode = "keyword"
		if explicitHybrid {
			return "keyword", fmt.Sprintf("mode=hybrid is not supported for keyword-only chat(s) %v (enrichment disabled); fell back to keyword search.", keywordOnlyIDs), nil
		}
		return "keyword", "", nil
	}
	if req.Mode == "hybrid" && len(keywordOnlyIDs) > 0 {
		return "hybrid", fmt.Sprintf("Chat(s) %v have enrichment disabled and are searched in keyword mode only.", keywordOnlyIDs), nil
	}
	return "hybrid", "", nil
}

func validateTargetMessageIDs(ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, errors.New("message_ids must contain at least 1 message ID")
	}
	if len(ids) > maxRawMessageIDs {
		return nil, fmt.Errorf("message_ids contains too many entries (max %d)", maxRawMessageIDs)
	}
	capHint := min(len(ids), maxGetDocIDs)
	seen := make(map[int]struct{}, capHint)
	out := make([]int, 0, capHint)
	for _, id := range ids {
		if id <= 0 || id > math.MaxInt32 {
			return nil, fmt.Errorf("invalid message_id %d (must be between 1 and %d)", id, math.MaxInt32)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		if len(out) >= maxGetDocIDs {
			return nil, fmt.Errorf("message_ids may contain at most %d unique IDs", maxGetDocIDs)
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Ints(out)
	return out, nil
}

func resolveContextWindow(beforePtr, afterPtr *int, opts Options) (int, int, error) {
	before := opts.DefaultContextBefore
	if beforePtr != nil {
		if *beforePtr < 0 {
			return 0, 0, fmt.Errorf("context_before must be >= 0, got %d", *beforePtr)
		}
		before = min(*beforePtr, opts.MaxContextWindow)
	}
	after := opts.DefaultContextAfter
	if afterPtr != nil {
		if *afterPtr < 0 {
			return 0, 0, fmt.Errorf("context_after must be >= 0, got %d", *afterPtr)
		}
		after = min(*afterPtr, opts.MaxContextWindow)
	}
	return before, after, nil
}

// buildContextProbeIDs generates a bounded set of nearby message IDs around each target
// so gaps from deleted/service/unindexed Telegram messages still yield surrounding context.
func buildContextProbeIDs(targetIDs []int, before, after int) []int {
	probeSpan := func(n int) int {
		if n <= 0 {
			return 0
		}
		return min(n*3, n+15)
	}
	beforeSpan := probeSpan(before)
	afterSpan := probeSpan(after)

	seen := make(map[int]struct{}, len(targetIDs)*(1+beforeSpan+afterSpan))
	for _, mid := range targetIDs {
		start := 1
		if mid > beforeSpan+1 {
			start = mid - beforeSpan
		}
		end := math.MaxInt32
		if mid <= math.MaxInt32-afterSpan {
			end = mid + afterSpan
		}
		if start > end {
			continue
		}
		for id := start; ; id++ {
			seen[id] = struct{}{}
			if id == end {
				break
			}
		}
	}
	ids := make([]int, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

// buildBoundedDocumentDetails reserves payload budget for requested target documents first
// (so preceding context messages can never evict a requested target), then fills remaining
// budget with surrounding context ordered by proximity to the nearest target, and returns
// the result sorted chronologically by msg_id.
func buildBoundedDocumentDetails(
	ctx context.Context,
	selected []*types.MessageDocument,
	targetIDs []int,
	targetSet map[int]struct{},
	chatTitle string,
	resolver *nameResolver,
) ([]DocumentDetail, bool) {
	makeDetail := func(doc *types.MessageDocument, isTarget bool, msgLimit, extraLimit int) (DocumentDetail, int, bool) {
		msg, c1 := truncateRunesFlag(doc.Message, msgLimit)
		ocred, c2 := truncateRunesFlag(doc.Ocred, extraLimit)
		extracted, c3 := truncateRunesFlag(doc.Extracted, extraLimit)
		aiGen, c4 := truncateRunesFlag(doc.AIGenerated, extraLimit)
		clipped := c1 || c2 || c3 || c4
		d := DocumentDetail{
			MessageID:   doc.ID,
			ChatID:      doc.ChatID,
			ChatTitle:   chatTitle,
			SenderID:    doc.UserID,
			SenderName:  truncateRunes(resolver.userName(ctx, doc.UserID), 120),
			Type:        messageTypeString(doc.Type),
			Timestamp:   formatTimestamp(doc.Timestamp),
			IsTarget:    isTarget,
			Message:     msg,
			Ocred:       ocred,
			Extracted:   extracted,
			AIGenerated: aiGen,
			Tags:        clampStringSlice(doc.Tags, maxDetailTags),
			Link:        types.SearchHit{MessageDocument: *doc}.MessageLink(),
			Truncated:   clipped,
		}
		cost := len([]rune(d.Message)) + len([]rune(d.Ocred)) + len([]rune(d.Extracted)) + len([]rune(d.AIGenerated)) + 128
		return d, cost, clipped
	}

	var targetDocs, contextDocs []*types.MessageDocument
	for _, doc := range selected {
		if _, ok := targetSet[int(doc.ID)]; ok {
			targetDocs = append(targetDocs, doc)
		} else {
			contextDocs = append(contextDocs, doc)
		}
	}

	// Pass 1: allocate budget to every target document first.
	// If multiple huge targets would exceed the total payload cap, tighten per-target
	// field budgets proportionally so no requested target is silently dropped.
	perTargetBudget := maxGetDocsPayload
	if len(targetDocs) > 0 {
		perTargetBudget = max(1024, maxGetDocsPayload/len(targetDocs))
	}
	details := make([]DocumentDetail, 0, len(selected))
	totalRunes := 0
	truncated := false
	for _, doc := range targetDocs {
		d, cost, clipped := makeDetail(doc, true, maxDocMessageRunes, maxDocExtraRunes)
		if totalRunes+cost > maxGetDocsPayload {
			msgCap := min(maxDocMessageRunes, max(512, perTargetBudget/2))
			extraCap := min(maxDocExtraRunes, max(256, perTargetBudget/6))
			d, cost, clipped = makeDetail(doc, true, msgCap, extraCap)
			clipped = true
		}
		if clipped {
			truncated = true
		}
		details = append(details, d)
		totalRunes += cost
	}

	// Pass 2: fill remaining budget with context documents closest to any target ID.
	nearestDist := func(id int64) int64 {
		best := int64(math.MaxInt64)
		for _, tid := range targetIDs {
			diff := id - int64(tid)
			if diff < 0 {
				diff = -diff
			}
			if diff < best {
				best = diff
			}
		}
		return best
	}
	sort.SliceStable(contextDocs, func(i, j int) bool {
		di, dj := nearestDist(contextDocs[i].ID), nearestDist(contextDocs[j].ID)
		if di != dj {
			return di < dj
		}
		return contextDocs[i].ID < contextDocs[j].ID
	})
	for _, doc := range contextDocs {
		d, cost, clipped := makeDetail(doc, false, maxDocMessageRunes, maxDocExtraRunes)
		if totalRunes+cost > maxGetDocsPayload {
			truncated = true
			continue
		}
		if clipped {
			truncated = true
		}
		details = append(details, d)
		totalRunes += cost
	}

	sort.Slice(details, func(i, j int) bool {
		return details[i].MessageID < details[j].MessageID
	})
	return details, truncated
}

func selectDocumentsWithContext(rawDocs []*types.MessageDocument, targetIDs []int, before, after int) ([]*types.MessageDocument, map[int]struct{}, []int) {
	byID := make(map[int]*types.MessageDocument, len(rawDocs))
	sortedIDs := make([]int, 0, len(rawDocs))
	for _, doc := range rawDocs {
		if doc == nil || doc.ID <= 0 {
			continue
		}
		id := int(doc.ID)
		if _, exists := byID[id]; !exists {
			byID[id] = doc
			sortedIDs = append(sortedIDs, id)
		}
	}
	sort.Ints(sortedIDs)

	targetSet := make(map[int]struct{}, len(targetIDs))
	for _, tid := range targetIDs {
		targetSet[tid] = struct{}{}
	}

	selectedIDs := make(map[int]struct{})
	var missingIDs []int
	for _, tid := range targetIDs {
		if _, found := byID[tid]; found {
			selectedIDs[tid] = struct{}{}
		} else {
			missingIDs = append(missingIDs, tid)
		}

		// Find insertion point of tid in sortedIDs.
		idx := sort.SearchInts(sortedIDs, tid)
		// Preceding indexed docs: indices < idx.
		for taken, i := 0, idx-1; i >= 0 && taken < before; i-- {
			selectedIDs[sortedIDs[i]] = struct{}{}
			taken++
		}
		// Following indexed docs: indices > idx (or >= idx if tid itself was missing).
		startAfter := idx
		if idx < len(sortedIDs) && sortedIDs[idx] == tid {
			startAfter = idx + 1
		}
		for taken, i := 0, startAfter; i < len(sortedIDs) && taken < after; i++ {
			selectedIDs[sortedIDs[i]] = struct{}{}
			taken++
		}
	}

	finalIDs := make([]int, 0, len(selectedIDs))
	for id := range selectedIDs {
		finalIDs = append(finalIDs, id)
	}
	sort.Ints(finalIDs)

	out := make([]*types.MessageDocument, 0, len(finalIDs))
	for _, id := range finalIDs {
		out = append(out, byID[id])
	}
	return out, targetSet, missingIDs
}

type nameResolver struct {
	store Store
	chats map[int64]string
	users map[int64]string
}

func newNameResolver(store Store) *nameResolver {
	return &nameResolver{
		store: store,
		chats: make(map[int64]string),
		users: make(map[int64]string),
	}
}

func (r *nameResolver) chatTitle(ctx context.Context, chatID int64) string {
	if chatID == 0 || r.store == nil {
		return ""
	}
	if title, ok := r.chats[chatID]; ok {
		return title
	}
	title := ""
	if chat, err := r.store.GetIndexChat(ctx, chatID); err == nil && chat != nil {
		title = strings.TrimSpace(chat.Title)
	}
	r.chats[chatID] = title
	return title
}

func (r *nameResolver) userName(ctx context.Context, userID int64) string {
	if userID == 0 || r.store == nil {
		return ""
	}
	if name, ok := r.users[userID]; ok {
		return name
	}
	name := strconv.FormatInt(userID, 10)
	if user, err := r.store.GetUserInfo(ctx, userID); err == nil && user != nil {
		if full := strings.TrimSpace(user.FullName()); full != "" {
			name = full
		} else if user.Username != "" {
			name = "@" + user.Username
		}
	}
	r.users[userID] = name
	return name
}

func buildSnippet(hit types.SearchHit, maxRunes int) (string, bool) {
	raw := strings.TrimSpace(hit.FullFormattedText())
	if raw == "" {
		for _, candidate := range []string{hit.Message, hit.Ocred, hit.Extracted, hit.AIGenerated} {
			if s := strings.TrimSpace(candidate); s != "" {
				raw = s
				break
			}
		}
	}
	if raw == "" {
		return "", false
	}
	compact := strings.Join(strings.Fields(raw), " ")
	return truncateRunesFlag(compact, maxRunes)
}

func truncateRunes(s string, limit int) string {
	out, _ := truncateRunesFlag(s, limit)
	return out
}

func truncateRunesFlag(s string, limit int) (string, bool) {
	if limit <= 0 {
		return s, false
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s, false
	}
	return string(runes[:limit]) + "…", true
}

func clampStringSlice(values []string, limit int) []string {
	if len(values) == 0 {
		return nil
	}
	if len(values) <= limit {
		return append([]string(nil), values...)
	}
	return append([]string(nil), values[:limit]...)
}

func chatTypeString(t int) string {
	switch database.ChatType(t) {
	case database.ChatTypePrivate:
		return "private"
	case database.ChatTypeChannel:
		return "channel"
	case database.ChatTypeGroup:
		return "group"
	default:
		return "unknown"
	}
}

func messageTypeString(t int) string {
	if s, ok := types.MessageTypeToString[types.MessageType(t)]; ok {
		return s
	}
	return "unknown"
}

func formatTimestamp(ts int64) string {
	if ts <= 0 {
		return ""
	}
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

func optionalChatIDs(chatID int64) []int64 {
	if chatID == 0 {
		return nil
	}
	return []int64{chatID}
}
