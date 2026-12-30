package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"

	"github.com/krau/btts/config"
	"github.com/krau/btts/database"
	"github.com/krau/btts/internal/audit"
	"github.com/krau/btts/internal/oauth"
	"github.com/krau/btts/service/agent"
	"github.com/krau/btts/types"
)

type fakeEnricher struct {
	allowImage bool
	allowVideo bool
	allowAudio bool
	allowPDF   bool
	noEnrich   map[int64]bool
}

func (f *fakeEnricher) EnrichableMedia(mime, name string, msgType types.MessageType) bool {
	switch {
	case strings.HasPrefix(mime, "image/") || msgType == types.MessageTypePhoto:
		return f.allowImage
	case strings.HasPrefix(mime, "video/") || msgType == types.MessageTypeVideo:
		return f.allowVideo
	case strings.HasPrefix(mime, "audio/") || msgType == types.MessageTypeVoice || msgType == types.MessageTypeAudio:
		return f.allowAudio
	case mime == "application/pdf" || strings.HasSuffix(name, ".pdf"):
		return f.allowPDF
	default:
		return false
	}
}

func (f *fakeEnricher) EnrichableMediaForChat(chatID int64, mime, name string, msgType types.MessageType) bool {
	if f.noEnrich[chatID] {
		return false
	}
	return f.EnrichableMedia(mime, name, msgType)
}

func (f *fakeEnricher) NeedsEnrichment(int64, *types.MessageDocument) bool { return false }
func (f *fakeEnricher) EnqueueDocument(context.Context, int64, *types.MessageDocument) error {
	return nil
}
func (f *fakeEnricher) EnrichNow(context.Context, int64, *types.MessageDocument, []byte, string) error {
	return nil
}
func (f *fakeEnricher) AddDocumentsOnly(context.Context, int64, []*types.MessageDocument) error {
	return nil
}

type fakeSearcher struct {
	mu           sync.Mutex
	caps         types.Capabilities
	enricher     types.MediaEnricher
	docsByChat   map[int64]map[int]*types.MessageDocument
	searchHits   []types.SearchHit
	searchCalls  int
	lastSearch   types.SearchRequest
	getDocCalls  int
	lastGetChat  int64
	lastGetIDs   []int
}

func (f *fakeSearcher) CreateIndex(context.Context, int64) error                        { return nil }
func (f *fakeSearcher) DeleteIndex(context.Context, int64) error                        { return nil }
func (f *fakeSearcher) AddDocuments(context.Context, int64, []*types.MessageDocument) error    { return nil }
func (f *fakeSearcher) UpdateDocuments(context.Context, int64, []*types.MessageDocument) error { return nil }
func (f *fakeSearcher) DeleteDocuments(context.Context, int64, []int) error             { return nil }
func (f *fakeSearcher) SearchImage(context.Context, types.SearchRequest, []byte) (*types.SearchResponse, error) {
	return nil, nil
}
func (f *fakeSearcher) SearchAudio(context.Context, types.SearchRequest, []byte) (*types.SearchResponse, error) {
	return nil, nil
}
func (f *fakeSearcher) Capabilities() types.Capabilities  { return f.caps }
func (f *fakeSearcher) Enrichment() types.MediaEnricher { return f.enricher }

func (f *fakeSearcher) Search(_ context.Context, req types.SearchRequest) (*types.SearchResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searchCalls++
	f.lastSearch = req

	var hits []types.SearchHit
	for _, h := range f.searchHits {
		if !req.AllChats {
			if req.ChatID != 0 && h.ChatID != req.ChatID {
				continue
			}
			if len(req.ChatIDs) > 0 && !slices.Contains(req.ChatIDs, h.ChatID) {
				continue
			}
		}
		hits = append(hits, h)
	}
	est := int64(len(hits))
	if req.ChatID != 0 && f.docsByChat[req.ChatID] != nil && req.Query == "" {
		est = int64(len(f.docsByChat[req.ChatID]))
	}
	return &types.SearchResponse{
		Hits:               hits,
		EstimatedTotalHits: est,
		ProcessingTimeMs:   4,
		Offset:             req.Offset,
		Limit:              req.Limit,
	}, nil
}

func (f *fakeSearcher) GetDocuments(_ context.Context, chatID int64, messageIds []int) ([]*types.MessageDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getDocCalls++
	f.lastGetChat = chatID
	f.lastGetIDs = append([]int(nil), messageIds...)

	chatDocs := f.docsByChat[chatID]
	var out []*types.MessageDocument
	for _, id := range messageIds {
		if doc, ok := chatDocs[id]; ok {
			cp := *doc
			out = append(out, &cp)
		}
	}
	return out, nil
}

type fakeStore struct {
	mu      sync.Mutex
	chats   map[int64]*database.IndexChat
	users   map[int64]*database.UserInfo
	apiKeys map[string]*database.ApiKey // hex hash -> ApiKey
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		chats: map[int64]*database.IndexChat{
			100: {
				ChatID:   100,
				Title:    "Dev Group",
				Username: "devgroup",
				Type:     int(database.ChatTypeChannel),
				Watching: true,
				Public:   false,
				Members:  []database.UserInfo{{ChatID: 999, FirstName: "SecretMember"}},
			},
			200: {
				ChatID:   200,
				Title:    "Text Only Group",
				Type:     int(database.ChatTypeGroup),
				Watching: true,
				NoOcr:    true,
				NoEnrich: true,
			},
		},
		users: map[int64]*database.UserInfo{
			10: {ChatID: 10, FirstName: "Alice", LastName: "Smith"},
			20: {ChatID: 20, FirstName: "Bob"},
		},
		apiKeys: make(map[string]*database.ApiKey),
	}
}

func (s *fakeStore) putAPIKey(id uint, name, plainKey string, chatIDs []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := sha256.Sum256([]byte(plainKey))
	hash := hex.EncodeToString(sum[:])
	chats := make([]database.IndexChat, 0, len(chatIDs))
	for _, cid := range chatIDs {
		chats = append(chats, database.IndexChat{ChatID: cid})
	}
	s.apiKeys[hash] = &database.ApiKey{
		ID:      id,
		Name:    name,
		KeyHash: hash,
		Chats:   chats,
	}
}

func (s *fakeStore) deleteAPIKey(id uint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for h, k := range s.apiKeys {
		if k.ID == id {
			delete(s.apiKeys, h)
		}
	}
}

func (s *fakeStore) GetAllIndexChats(context.Context) ([]*database.IndexChat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*database.IndexChat, 0, len(s.chats))
	for _, ch := range s.chats {
		cp := *ch
		out = append(out, &cp)
	}
	return out, nil
}

func (s *fakeStore) GetIndexChat(_ context.Context, chatID int64) (*database.IndexChat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.chats[chatID]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *ch
	return &cp, nil
}

func (s *fakeStore) GetUserInfo(_ context.Context, userID int64) (*database.UserInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[userID]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *u
	return &cp, nil
}

func (s *fakeStore) GetApiKeyByHash(_ context.Context, hash string) (*database.ApiKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.apiKeys[hash]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *k
	cp.Chats = append([]database.IndexChat(nil), k.Chats...)
	return &cp, nil
}

func (s *fakeStore) GetApiKeyByID(_ context.Context, id uint) (*database.ApiKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.apiKeys {
		if k.ID == id {
			cp := *k
			cp.Chats = append([]database.IndexChat(nil), k.Chats...)
			return &cp, nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}

func newTestFixtures() (*fakeSearcher, *fakeStore) {
	store := newFakeStore()
	longBody := "prefix " + strings.Repeat("verbose-content ", 60) + "target-keyword suffix"
	searcher := &fakeSearcher{
		caps: types.Capabilities{
			Semantic:    true,
			TagFilters:  true,
			ImageSearch: true,
			AudioSearch: false,
			Enrichment:  true,
		},
		enricher: &fakeEnricher{
			allowImage: true,
			allowVideo: true,
			allowPDF:   true,
			noEnrich:   map[int64]bool{200: true},
		},
		docsByChat: map[int64]map[int]*types.MessageDocument{
			100: {
				95:  {ID: 95, ChatID: 100, UserID: 20, Type: int(types.MessageTypeText), Message: "msg 95 context", Timestamp: 1700000095},
				98:  {ID: 98, ChatID: 100, UserID: 10, Type: int(types.MessageTypeText), Message: "msg 98 context", Timestamp: 1700000098},
				100: {ID: 100, ChatID: 100, UserID: 10, Type: int(types.MessageTypePhoto), Message: longBody, Ocred: "ocr text here", Tags: []string{"diagram", "server"}, Timestamp: 1700000100},
				102: {ID: 102, ChatID: 100, UserID: 20, Type: int(types.MessageTypeText), Message: "msg 102 reply", Timestamp: 1700000102},
				105: {ID: 105, ChatID: 100, UserID: 10, Type: int(types.MessageTypeText), Message: "msg 105 follow-up", Timestamp: 1700000105},
			},
			200: {
				10: {ID: 10, ChatID: 200, UserID: 20, Type: int(types.MessageTypeText), Message: "secret chat 200 message", Timestamp: 1700000200},
			},
		},
		searchHits: []types.SearchHit{
			{
				MessageDocument: types.MessageDocument{
					ID:          100,
					ChatID:      100,
					UserID:      10,
					Type:        int(types.MessageTypePhoto),
					Message:     longBody,
					Ocred:       strings.Repeat("HUGE-OCR-TEXT ", 100),
					Extracted:   strings.Repeat("HUGE-PDF-TEXT ", 100),
					Tags:        []string{"diagram", "server"},
					Timestamp:   1700000100,
				},
				Formatted: types.SearchHitFormatted{
					Message: "…short matched snippet around target-keyword…",
				},
			},
			{
				MessageDocument: types.MessageDocument{
					ID:        10,
					ChatID:    200,
					UserID:    20,
					Type:      int(types.MessageTypeText),
					Message:   "secret chat 200 message",
					Timestamp: 1700000200,
				},
			},
		},
	}
	return searcher, store
}

func decodeStructured[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	var out T
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal structured content: %v\nraw: %s", err, raw)
	}
	return out
}

func TestReadOnlyToolsAndTwoStageLookup(t *testing.T) {
	searcher, store := newTestFixtures()
	var auditBuf bytes.Buffer

	srv := New(Dependencies{
		Searcher: searcher,
		Store:    store,
		Audit:    audit.New(&auditBuf),
		Version:  "test-1.0",
		Options: Options{
			SnippetMaxRunes:      80,
			DefaultContextBefore: 2,
			DefaultContextAfter:  2,
			OCREnabled:           true,
		},
	})

	ctx := WithPrincipal(context.Background(), Principal{
		ClientID: "apikey:1:dev-only",
		AuthType: "bearer-apikey",
		Master:   false,
		Scope: agent.Scope{
			UserID:         "apikey:1:dev-only",
			AllowedChatIDs: []int64{100},
		},
	})

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	// 0. Verify strictly read-only tool inventory.
	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	wantTools := []string{"get_attachment", "get_documents", "get_index_info", "list_chats", "search_messages"}
	var gotTools []string
	for _, tool := range toolsRes.Tools {
		gotTools = append(gotTools, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("tool %s must declare ReadOnlyHint=true", tool.Name)
		}
		if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Fatalf("tool %s must declare DestructiveHint=false", tool.Name)
		}
	}
	slices.Sort(gotTools)
	if !slices.Equal(gotTools, wantTools) {
		t.Fatalf("tools=%v, want %v", gotTools, wantTools)
	}

	// 1. list_chats must return only scoped chat 100 and never leak Members.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_chats"})
	if err != nil || res.IsError {
		t.Fatalf("list_chats failed: err=%v res=%+v", err, res)
	}
	rawJSON, _ := json.Marshal(res.StructuredContent)
	if strings.Contains(string(rawJSON), "SecretMember") {
		t.Fatalf("list_chats leaked group members: %s", rawJSON)
	}
	chatsOut := decodeStructured[ListChatsOutput](t, res)
	if chatsOut.Count != 1 || chatsOut.Chats[0].ChatID != 100 {
		t.Fatalf("unexpected scoped list_chats: %+v", chatsOut)
	}

	// 2. get_index_info on allowed chat 100 exposes Capabilities() & Enrichment().
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_index_info",
		Arguments: map[string]any{"chat_id": 100},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_index_info failed: err=%v res=%+v", err, res)
	}
	infoOut := decodeStructured[GetIndexInfoOutput](t, res)
	if !infoOut.Capabilities.Semantic || !infoOut.Capabilities.TagFilters || !infoOut.Capabilities.ImageSearch {
		t.Fatalf("missing capabilities: %+v", infoOut.Capabilities)
	}
	if !infoOut.Enrichment.Enabled || !infoOut.Enrichment.ChatEnabled || !infoOut.Enrichment.Image || !infoOut.Enrichment.PDF || !infoOut.Enrichment.OCR {
		t.Fatalf("unexpected enrichment info: %+v", infoOut.Enrichment)
	}
	if infoOut.EstimatedDocuments == nil || *infoOut.EstimatedDocuments != 5 {
		t.Fatalf("unexpected estimated_documents: %v", infoOut.EstimatedDocuments)
	}

	// 2b. get_index_info on unauthorized chat 200 must be rejected.
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_index_info",
		Arguments: map[string]any{"chat_id": 200},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected out-of-scope get_index_info to fail: err=%v res=%+v", err, res)
	}

	// 3. search_messages without chat_ids defaults to allowed scope (never AllChats) and trims fields.
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_messages",
		Arguments: map[string]any{"query": "target-keyword"},
	})
	if err != nil || res.IsError {
		t.Fatalf("search_messages failed: err=%v res=%+v", err, res)
	}
	if searcher.lastSearch.AllChats || searcher.lastSearch.ChatID != 100 {
		t.Fatalf("expected scoped search on chat 100 only, got %+v", searcher.lastSearch)
	}
	searchJSON, _ := json.Marshal(res.StructuredContent)
	if strings.Contains(string(searchJSON), "HUGE-OCR-TEXT") || strings.Contains(string(searchJSON), "HUGE-PDF-TEXT") {
		t.Fatalf("search_messages leaked uncropped full fields: %s", searchJSON)
	}
	searchOut := decodeStructured[SearchMessagesOutput](t, res)
	if searchOut.Count != 1 || searchOut.Hits[0].MessageID != 100 || searchOut.Hits[0].SenderName != "Alice Smith" {
		t.Fatalf("unexpected search output: %+v", searchOut)
	}
	if !strings.Contains(searchOut.Hits[0].Snippet, "target-keyword") {
		t.Fatalf("expected formatted snippet, got %q", searchOut.Hits[0].Snippet)
	}

	// 3b. search_messages requesting out-of-scope chat 200 must fail and NOT invoke searcher.
	callsBefore := searcher.searchCalls
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_messages",
		Arguments: map[string]any{"query": "secret", "chat_ids": []int64{200}},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected out-of-scope search_messages to fail: err=%v res=%+v", err, res)
	}
	if searcher.searchCalls != callsBefore {
		t.Fatalf("out-of-scope search must not invoke engine.Search")
	}

	// 4. get_documents fetches target 100 plus 2 before (95, 98 across ID gaps!) and 2 after (102, 105).
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_documents",
		Arguments: map[string]any{
			"chat_id":     100,
			"message_ids": []int{100, 999},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_documents failed: err=%v res=%+v", err, res)
	}
	docsOut := decodeStructured[GetDocumentsOutput](t, res)
	if !slices.Equal(docsOut.MissingIDs, []int{999}) {
		t.Fatalf("missing_ids=%v, want [999]", docsOut.MissingIDs)
	}
	var gotIDs []int64
	var targetCount int
	for _, d := range docsOut.Documents {
		gotIDs = append(gotIDs, d.MessageID)
		if d.IsTarget {
			targetCount++
			if !strings.Contains(d.Message, "target-keyword") || d.Ocred != "ocr text here" {
				t.Fatalf("target document missing full fields: %+v", d)
			}
		}
	}
	if !slices.Equal(gotIDs, []int64{95, 98, 100, 102, 105}) || targetCount != 1 {
		t.Fatalf("unexpected context docs: ids=%v targetCount=%d", gotIDs, targetCount)
	}

	// 4b. get_documents with explicit context_before=0, context_after=0 returns only target.
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_documents",
		Arguments: map[string]any{
			"chat_id":        100,
			"message_ids":    []int{100},
			"context_before": 0,
			"context_after":  0,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_documents zero context failed: err=%v res=%+v", err, res)
	}
	docsZero := decodeStructured[GetDocumentsOutput](t, res)
	if len(docsZero.Documents) != 1 || docsZero.Documents[0].MessageID != 100 {
		t.Fatalf("expected only target doc, got %+v", docsZero.Documents)
	}

	// 4c. get_documents on unauthorized chat 200 fails before hitting engine.
	getCallsBefore := searcher.getDocCalls
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_documents",
		Arguments: map[string]any{"chat_id": 200, "message_ids": []int{10}},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected out-of-scope get_documents to fail: err=%v res=%+v", err, res)
	}
	if searcher.getDocCalls != getCallsBefore {
		t.Fatal("out-of-scope get_documents must not invoke engine.GetDocuments")
	}
}

func TestGetIndexInfoPerChatNoEnrich(t *testing.T) {
	searcher, store := newTestFixtures()
	srv := New(Dependencies{
		Searcher: searcher,
		Store:    store,
		Options:  Options{OCREnabled: true},
	})

	ctx := WithPrincipal(context.Background(), Principal{
		ClientID: "mcp-master",
		AuthType: "bearer-master",
		Master:   true,
	})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, _ := srv.Connect(ctx, serverTransport, nil)
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0"}, nil)
	session, _ := client.Connect(ctx, clientTransport, nil)
	defer session.Close()

	// Chat 200 has NoEnrich=true and NoOcr=true even though engine globally supports enrichment.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_index_info",
		Arguments: map[string]any{"chat_id": 200},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_index_info chat 200 failed: err=%v res=%+v", err, res)
	}
	info := decodeStructured[GetIndexInfoOutput](t, res)
	if !info.Enrichment.Enabled || info.Enrichment.ChatEnabled {
		t.Fatalf("expected enabled=true chat_enabled=false, got %+v", info.Enrichment)
	}
	if info.Enrichment.SemanticSearch || info.Enrichment.TagSearch || info.Enrichment.ImageSearch || info.Enrichment.OCR {
		t.Fatalf("chat 200 should report disabled enrichment/ocr flags, got %+v", info.Enrichment)
	}
	if !slices.Equal(info.SupportedSearchModes, []string{"keyword"}) {
		t.Fatalf("supported_search_modes=%v, want [keyword]", info.SupportedSearchModes)
	}
}

type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (b *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cp := req.Clone(req.Context())
	if b.token != "" {
		cp.Header.Set("Authorization", "Bearer "+b.token)
	}
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cp)
}

func TestFailClosedHTTPAuthLiveRevocationAndOAuth(t *testing.T) {
	searcher, store := newTestFixtures()
	store.putAPIKey(7, "team-a", "db-sub-key-secret", []int64{100})

	var auditBuf bytes.Buffer
	auditLogger := audit.New(&auditBuf)

	// Explicitly leave APIMasterKey empty to verify fail-closed behavior (NEVER bypasses auth like api.go!).
	auth, err := NewAuthenticator(AuthConfig{
		APIMasterKey: "",
		AllowAPIKey:  true,
		StaticTokens: []config.MCPTokenConfig{
			{Name: "static-200", Token: "static-scoped-token", ChatIDs: []int64{200}},
		},
		Store: store,
		Audit: auditLogger,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	oauthSrv, err := oauth.New(oauth.Config{
		AdminPassword:        "oauth-admin-pass",
		SigningSecret:        "test-signing-secret",
		CredentialVerifier:   auth.VerifySecretForOAuth,
		RefreshGrantResolver: auth.ResolveOAuthRefreshGrant,
		Audit:                auditLogger,
	})
	if err != nil {
		t.Fatalf("oauth.New: %v", err)
	}
	auth.SetOAuth(oauthSrv)

	srv := New(Dependencies{
		Searcher: searcher,
		Store:    store,
		Audit:    auditLogger,
	})
	handler := NewHTTPHandler(srv, HTTPOptions{
		Authenticator:              auth,
		OAuth:                      oauthSrv,
		Stateless:                  false, // stateful mode tests live per-request scope & session binding!
		DisableLocalhostProtection: true,
		Audit:                      auditLogger,
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// 1. Unauthenticated /mcp MUST fail closed (401 + RFC 9728 WWW-Authenticate).
	resp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("unauth POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /mcp status=%d, want 401", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("WWW-Authenticate"), `resource_metadata=`) {
		t.Fatalf("expected RFC 9728 WWW-Authenticate header, got %q", resp.Header.Get("WWW-Authenticate"))
	}

	// 2. Arbitrary Bearer token when api.key is empty MUST fail closed (401).
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
	badReq.Header.Set("Authorization", "Bearer anything-random")
	badResp, _ := http.DefaultClient.Do(badReq)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid bearer status=%d, want 401", badResp.StatusCode)
	}

	// 3. Connect stateful MCP client with DB sub-API key scoped to chat [100].
	ctx := context.Background()
	subClient := mcp.NewClient(&mcp.Implementation{Name: "sub-client", Version: "1.0"}, nil)
	subSession, err := subClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &bearerRoundTripper{token: "db-sub-key-secret"}},
	}, nil)
	if err != nil {
		t.Fatalf("connect with db sub-API key: %v", err)
	}
	defer subSession.Close()

	res, err := subSession.CallTool(ctx, &mcp.CallToolParams{Name: "list_chats"})
	if err != nil || res.IsError {
		t.Fatalf("sub-key list_chats failed: err=%v res=%+v", err, res)
	}
	chats := decodeStructured[ListChatsOutput](t, res)
	if chats.Count != 1 || chats.Chats[0].ChatID != 100 {
		t.Fatalf("expected only chat 100, got %+v", chats)
	}

	// 4. Live scope update in DB (/setapikey): next tool call in the SAME stateful session sees [200] only!
	store.putAPIKey(7, "team-a", "db-sub-key-secret", []int64{200})
	res, err = subSession.CallTool(ctx, &mcp.CallToolParams{Name: "list_chats"})
	if err != nil || res.IsError {
		t.Fatalf("updated sub-key list_chats failed: err=%v res=%+v", err, res)
	}
	chats = decodeStructured[ListChatsOutput](t, res)
	if chats.Count != 1 || chats.Chats[0].ChatID != 200 {
		t.Fatalf("expected live updated chat 200, got %+v", chats)
	}

	// 5. Live revocation in DB (/delapikey): next call in the SAME session must be rejected!
	store.deleteAPIKey(7)
	if _, err := subSession.CallTool(ctx, &mcp.CallToolParams{Name: "list_chats"}); err == nil {
		t.Fatal("expected revoked DB sub-API key to fail immediately")
	}

	// 6. End-to-end OAuth 2.1 login with static scoped token ("static-scoped-token" -> chat 200 only).
	accessToken := performOAuthPKCELogin(t, ts.URL, "static-scoped-token")
	oauthClient := mcp.NewClient(&mcp.Implementation{Name: "oauth-client", Version: "1.0"}, nil)
	oauthSession, err := oauthClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &bearerRoundTripper{token: accessToken}},
	}, nil)
	if err != nil {
		t.Fatalf("connect with oauth access token: %v", err)
	}
	defer oauthSession.Close()

	res, err = oauthSession.CallTool(ctx, &mcp.CallToolParams{Name: "list_chats"})
	if err != nil || res.IsError {
		t.Fatalf("oauth list_chats failed: err=%v res=%+v", err, res)
	}
	chats = decodeStructured[ListChatsOutput](t, res)
	if chats.Count != 1 || chats.Chats[0].ChatID != 200 {
		t.Fatalf("expected OAuth scoped token to only see chat 200, got %+v", chats)
	}

	// 7. Verify structured JSON audit log never leaks any secret token or password.
	auditText := auditBuf.String()
	for _, secret := range []string{"db-sub-key-secret", "static-scoped-token", "oauth-admin-pass", accessToken} {
		if strings.Contains(auditText, secret) {
			t.Fatalf("audit log leaked secret %q", secret)
		}
	}
	if !strings.Contains(auditText, `"tool":"list_chats"`) || !strings.Contains(auditText, `"tool":"http_auth"`) {
		t.Fatalf("audit log missing expected entries: %s", auditText)
	}
}

func TestBuildRuntimeFailClosedValidation(t *testing.T) {
	cfg := config.AppConfig{}
	cfg.MCP.Enable = true
	cfg.Api.Enable = false
	cfg.MCP.Addr = ""
	if _, err := BuildRuntime(cfg, nil, newFakeStore(), nil, "test"); err == nil {
		t.Fatal("expected error when api.enable=false and mcp.addr is empty")
	}

	cfg.MCP.Addr = "127.0.0.1:0"
	cfg.MCP.AllowAPIKey = false
	if _, err := BuildRuntime(cfg, nil, newFakeStore(), nil, "test"); err == nil {
		t.Fatal("expected error when zero auth mechanisms are configured")
	}

	cfg.MCP.Tokens = []config.MCPTokenConfig{{Name: "bad", Token: "tok"}}
	if _, err := BuildRuntime(cfg, nil, newFakeStore(), nil, "test"); err == nil {
		t.Fatal("expected error for non-master static token with empty chat_ids")
	}

	// Whitespace in bearer tokens must be rejected at startup.
	cfg.MCP.Tokens = []config.MCPTokenConfig{{Name: "ws", Token: "bad token", ChatIDs: []int64{100}}}
	if _, err := BuildRuntime(cfg, nil, newFakeStore(), nil, "test"); err == nil {
		t.Fatal("expected error for token containing whitespace")
	}

	// mcp.oauth.enable=false must NOT enable OAuth even when admin_password is set.
	cfg.MCP.Tokens = nil
	cfg.MCP.AuthToken = "valid-master"
	cfg.MCP.OAuth.Enable = false
	cfg.MCP.OAuth.AdminPassword = "leftover-password"
	rt, err := BuildRuntime(cfg, nil, newFakeStore(), nil, "test")
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}
	defer rt.Close()
	if rt.OAuth != nil {
		t.Fatal("expected OAuth to stay disabled when mcp.oauth.enable=false")
	}
}

func TestGetDocumentsOverflowGuardAndTargetBudgetPriority(t *testing.T) {
	// 1. Overflow guard: message IDs near math.MaxInt must be rejected immediately.
	if _, err := validateTargetMessageIDs([]int{math.MaxInt}); err == nil {
		t.Fatal("expected error for math.MaxInt message_id")
	}
	if _, err := validateTargetMessageIDs(make([]int, 100)); err == nil {
		t.Fatal("expected error for oversized raw message_ids array")
	}
	// Edge valid ID math.MaxInt32 must terminate cleanly without overflowing.
	probe := buildContextProbeIDs([]int{math.MaxInt32}, 2, 2)
	if len(probe) == 0 || probe[len(probe)-1] != math.MaxInt32 {
		t.Fatalf("unexpected probe near MaxInt32: %v", probe)
	}

	// 2. Target budget priority: huge preceding context messages must NOT evict the requested target.
	searcher, store := newTestFixtures()
	huge := strings.Repeat("X", 15000)
	searcher.docsByChat[100] = map[int]*types.MessageDocument{
		95:  {ID: 95, ChatID: 100, UserID: 10, Message: huge, Ocred: huge, Extracted: huge, Timestamp: 1700000095},
		96:  {ID: 96, ChatID: 100, UserID: 10, Message: huge, Ocred: huge, Extracted: huge, Timestamp: 1700000096},
		97:  {ID: 97, ChatID: 100, UserID: 10, Message: huge, Ocred: huge, Extracted: huge, Timestamp: 1700000097},
		100: {ID: 100, ChatID: 100, UserID: 10, Message: "requested-target-body", Timestamp: 1700000100},
	}
	srv := New(Dependencies{Searcher: searcher, Store: store})
	ctx := WithPrincipal(context.Background(), Principal{ClientID: "m", Master: true})
	ct, st := mcp.NewInMemoryTransports()
	ss, _ := srv.Connect(ctx, st, nil)
	defer ss.Close()
	c := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	sess, _ := c.Connect(ctx, ct, nil)
	defer sess.Close()

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_documents",
		Arguments: map[string]any{
			"chat_id":        100,
			"message_ids":    []int{100},
			"context_before": 3,
			"context_after":  0,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_documents failed: err=%v res=%+v", err, res)
	}
	out := decodeStructured[GetDocumentsOutput](t, res)
	foundTarget := false
	for _, d := range out.Documents {
		if d.MessageID == 100 && d.IsTarget && d.Message == "requested-target-body" {
			foundTarget = true
		}
	}
	if !foundTarget {
		t.Fatalf("requested target 100 was dropped by huge preceding context: %+v", out)
	}
}

func TestRateLimiterBlocksEvenValidTokenAndEmptySubKeyRejected(t *testing.T) {
	searcher, store := newTestFixtures()
	store.putAPIKey(9, "empty-scope", "empty-scope-key", nil)

	auth, err := NewAuthenticator(AuthConfig{
		MCPMasterToken: "real-master-token",
		AllowAPIKey:    true,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Dependencies{Searcher: searcher, Store: store})
	ts := httptest.NewServer(NewHTTPHandler(srv, HTTPOptions{
		Authenticator:              auth,
		Stateless:                  true,
		DisableLocalhostProtection: true,
	}))
	defer ts.Close()

	// Empty-scope DB sub-API key must be rejected at HTTP auth layer (401).
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer empty-scope-key")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("empty-scope sub-key status=%d, want 401", resp.StatusCode)
	}

	// Exhaust the 20-burst auth-failure limiter with bad guesses.
	for range 20 {
		badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
		badReq.Header.Set("Authorization", "Bearer wrong-guess")
		r, _ := http.DefaultClient.Do(badReq)
		r.Body.Close()
	}

	// Now even the VALID master token from the same IP must be blocked with 429 before verification.
	goodReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
	goodReq.Header.Set("Authorization", "Bearer real-master-token")
	goodResp, _ := http.DefaultClient.Do(goodReq)
	goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for throttled IP even with valid token, got %d", goodResp.StatusCode)
	}
}

func TestStaticTokenOAuthRevocationAndMasterBlockedOnScopedConsent(t *testing.T) {
	searcher, store := newTestFixtures()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "oauth_state.json")
	const pubURL = "https://btts.example.com"

	// Boot 1: static token "team-x" allowed on [100, 200]; master token also configured.
	auth1, err := NewAuthenticator(AuthConfig{
		MCPMasterToken: "master-secret-key",
		StaticTokens: []config.MCPTokenConfig{
			{Name: "team-x", Token: "team-x-secret", ChatIDs: []int64{100, 200}},
		},
		Store: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	oauth1, err := oauth.New(oauth.Config{
		PublicURL:            pubURL,
		AdminPassword:        "admin-pw",
		AdminAllowedChats:    []int64{100},
		SigningSecret:        "shared-signing-secret",
		StateFile:            statePath,
		CredentialVerifier:   auth1.VerifySecretForOAuth,
		RefreshGrantResolver: auth1.ResolveOAuthRefreshGrant,
	})
	if err != nil {
		t.Fatal(err)
	}
	auth1.SetOAuth(oauth1)

	// Master bearer token must NOT be accepted by VerifySecretForOAuth (prevents bypassing AdminAllowedChats).
	if _, ok := auth1.VerifySecretForOAuth(context.Background(), "master-secret-key"); ok {
		t.Fatal("VerifySecretForOAuth must not accept master credentials")
	}

	ts1 := httptest.NewServer(NewHTTPHandler(New(Dependencies{Searcher: searcher, Store: store}), HTTPOptions{
		Authenticator:              auth1,
		OAuth:                      oauth1,
		Stateless:                  true,
		DisableLocalhostProtection: true,
	}))
	accessTok := performOAuthPKCELoginWithResource(t, ts1.URL, "team-x-secret", pubURL+"/mcp")
	ts1.Close()

	// Boot 2: static token "team-x" narrowed to [100] only -> existing access token immediately narrowed!
	auth2, err := NewAuthenticator(AuthConfig{
		StaticTokens: []config.MCPTokenConfig{
			{Name: "team-x", Token: "team-x-secret", ChatIDs: []int64{100}},
		},
		Store: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	oauth2, err := oauth.New(oauth.Config{
		PublicURL:            pubURL,
		AdminPassword:        "admin-pw",
		SigningSecret:        "shared-signing-secret",
		StateFile:            statePath,
		CredentialVerifier:   auth2.VerifySecretForOAuth,
		RefreshGrantResolver: auth2.ResolveOAuthRefreshGrant,
	})
	if err != nil {
		t.Fatal(err)
	}
	auth2.SetOAuth(oauth2)

	req := httptest.NewRequest(http.MethodPost, pubURL+"/mcp", nil)
	p, _, ok := auth2.AuthenticateRequest(req, accessTok)
	if !ok || !slices.Equal(p.Scope.AllowedChatIDs, []int64{100}) {
		t.Fatalf("expected narrowed static OAuth grant [100], got ok=%v scope=%v", ok, p.Scope.AllowedChatIDs)
	}

	// Boot 3: static token "team-x" removed (or rotated) -> existing access token immediately rejected!
	auth3, err := NewAuthenticator(AuthConfig{
		StaticTokens: []config.MCPTokenConfig{
			{Name: "team-x", Token: "rotated-new-secret", ChatIDs: []int64{100}},
		},
		Store: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	oauth3, err := oauth.New(oauth.Config{
		PublicURL:            pubURL,
		AdminPassword:        "admin-pw",
		SigningSecret:        "shared-signing-secret",
		StateFile:            statePath,
		CredentialVerifier:   auth3.VerifySecretForOAuth,
		RefreshGrantResolver: auth3.ResolveOAuthRefreshGrant,
	})
	if err != nil {
		t.Fatal(err)
	}
	auth3.SetOAuth(oauth3)

	if _, _, ok := auth3.AuthenticateRequest(req, accessTok); ok {
		t.Fatal("expected rotated/revoked static OAuth token to be rejected immediately")
	}

	// Empty-fingerprint legacy static token grant must be rejected.
	if _, ok := auth2.ResolveOAuthRefreshGrant(context.Background(), oauth.Grant{
		Subject:         "token:team-x",
		StaticTokenName: "team-x",
		AllowedChatIDs:  []int64{100},
	}); ok {
		t.Fatal("expected empty-fingerprint static token grant to be rejected")
	}
}

func TestSearchModeEmptyQueryAndKeywordOnlyChatHandling(t *testing.T) {
	searcher, store := newTestFixtures()
	srv := New(Dependencies{Searcher: searcher, Store: store})
	ctx := WithPrincipal(context.Background(), Principal{ClientID: "master", Master: true})

	ct, st := mcp.NewInMemoryTransports()
	ss, _ := srv.Connect(ctx, st, nil)
	defer ss.Close()
	c := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	sess, _ := c.Connect(ctx, ct, nil)
	defer sess.Close()

	// 1. mode="hybrid" + empty query must be rejected.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_messages",
		Arguments: map[string]any{"chat_ids": []int64{100}, "mode": "hybrid", "query": ""},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected mode=hybrid with empty query to fail: err=%v res=%+v", err, res)
	}

	// 2. default mode="" + empty query must be rejected.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_messages",
		Arguments: map[string]any{"chat_ids": []int64{100}, "query": "   "},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected default mode with empty query to fail: err=%v res=%+v", err, res)
	}

	// 3. mode="keyword" + empty query must succeed.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_messages",
		Arguments: map[string]any{"chat_ids": []int64{200}, "mode": "keyword", "query": "", "sort": "newest"},
	})
	if err != nil || res.IsError {
		t.Fatalf("expected mode=keyword with empty query to succeed: err=%v res=%+v", err, res)
	}
	outKw := decodeStructured[SearchMessagesOutput](t, res)
	if outKw.EffectiveMode != "keyword" {
		t.Fatalf("effective_mode=%q, want keyword", outKw.EffectiveMode)
	}

	// 4. mode="hybrid" + non-empty query on keyword-only chat 200 (NoEnrich=true) downgrades to keyword with clear note.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_messages",
		Arguments: map[string]any{"chat_ids": []int64{200}, "mode": "hybrid", "query": "secret"},
	})
	if err != nil || res.IsError {
		t.Fatalf("expected mode=hybrid on keyword-only chat to downgrade cleanly: err=%v res=%+v", err, res)
	}
	if searcher.lastSearch.Mode != "keyword" {
		t.Fatalf("expected downgraded engine request mode=keyword, got %q", searcher.lastSearch.Mode)
	}
	outDowngraded := decodeStructured[SearchMessagesOutput](t, res)
	if outDowngraded.EffectiveMode != "keyword" || !strings.Contains(outDowngraded.Note, "mode=hybrid is not supported") {
		t.Fatalf("expected effective_mode=keyword and unsupported note, got %+v", outDowngraded)
	}

	// 5. mode="media" + non-empty query on keyword-only chat 200 must be rejected.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_messages",
		Arguments: map[string]any{"chat_ids": []int64{200}, "mode": "media", "query": "cat"},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected mode=media on keyword-only chat 200 to fail: err=%v res=%+v", err, res)
	}
}

func performOAuthPKCELoginWithResource(t *testing.T, baseURL, secret, resource string) string {
	t.Helper()
	hc := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	redirectURI := "http://127.0.0.1:4567/cb"
	regBody, _ := json.Marshal(map[string]any{
		"client_name":                "E2E MCP Client",
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "none",
	})
	resp, err := hc.Post(baseURL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("register failed: err=%v resp=%v", err, resp)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	resp.Body.Close()

	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"st1"},
		"resource":              {resource},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	getResp, err := hc.Get(baseURL + "/oauth/authorize?" + q.Encode())
	if err != nil || getResp.StatusCode != http.StatusOK {
		t.Fatalf("authorize GET failed: err=%v resp=%v", err, getResp)
	}
	getResp.Body.Close()
	var csrf *http.Cookie
	for _, c := range getResp.Cookies() {
		if c.Name == "btts_mcp_oauth_csrf" {
			csrf = c
		}
	}
	if csrf == nil {
		t.Fatal("missing csrf cookie")
	}

	form := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"st1"},
		"resource":              {resource},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf_token":            {csrf.Value},
		"password":              {secret},
		"decision":              {"approve"},
	}
	postReq, _ := http.NewRequest(http.MethodPost, baseURL+"/oauth/authorize", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.AddCookie(csrf)
	postResp, err := hc.Do(postReq)
	if err != nil || postResp.StatusCode != http.StatusFound {
		t.Fatalf("authorize POST failed: err=%v resp=%v", err, postResp)
	}
	postResp.Body.Close()
	loc, _ := url.Parse(postResp.Header.Get("Location"))
	code := loc.Query().Get("code")

	tokResp, err := hc.PostForm(baseURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {reg.ClientID},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resource},
	})
	if err != nil || tokResp.StatusCode != http.StatusOK {
		t.Fatalf("token exchange failed: err=%v resp=%v", err, tokResp)
	}
	defer tokResp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&tok); err != nil {
		t.Fatalf("decode token: %v", err)
	}
	return tok.AccessToken
}

func performOAuthPKCELogin(t *testing.T, baseURL, secret string) string {
	t.Helper()
	hc := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	redirectURI := "http://127.0.0.1:4567/cb"
	regBody, _ := json.Marshal(map[string]any{
		"client_name":                "E2E MCP Client",
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "none",
	})
	resp, err := hc.Post(baseURL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("register failed: err=%v resp=%v", err, resp)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	resp.Body.Close()

	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"st1"},
		"resource":              {baseURL + "/mcp"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	getResp, err := hc.Get(baseURL + "/oauth/authorize?" + q.Encode())
	if err != nil || getResp.StatusCode != http.StatusOK {
		t.Fatalf("authorize GET failed: err=%v resp=%v", err, getResp)
	}
	getResp.Body.Close()
	var csrf *http.Cookie
	for _, c := range getResp.Cookies() {
		if c.Name == "btts_mcp_oauth_csrf" {
			csrf = c
		}
	}
	if csrf == nil {
		t.Fatal("missing csrf cookie")
	}

	form := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"st1"},
		"resource":              {baseURL + "/mcp"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf_token":            {csrf.Value},
		"password":              {secret},
		"decision":              {"approve"},
	}
	postReq, _ := http.NewRequest(http.MethodPost, baseURL+"/oauth/authorize", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.AddCookie(csrf)
	postResp, err := hc.Do(postReq)
	if err != nil || postResp.StatusCode != http.StatusFound {
		t.Fatalf("authorize POST failed: err=%v resp=%v", err, postResp)
	}
	postResp.Body.Close()
	loc, _ := url.Parse(postResp.Header.Get("Location"))
	code := loc.Query().Get("code")

	tokResp, err := hc.PostForm(baseURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {reg.ClientID},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {baseURL + "/mcp"},
	})
	if err != nil || tokResp.StatusCode != http.StatusOK {
		t.Fatalf("token exchange failed: err=%v resp=%v", err, tokResp)
	}
	defer tokResp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&tok); err != nil {
		t.Fatalf("decode token: %v", err)
	}
	if tok.AccessToken == "" {
		t.Fatal(fmt.Errorf("empty access token"))
	}
	return tok.AccessToken
}
