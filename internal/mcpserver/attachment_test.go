package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/krau/btts/config"
	"github.com/krau/btts/internal/audit"
	"github.com/krau/btts/service/agent"
	"github.com/krau/btts/types"
	"github.com/krau/btts/utils"
)

func decodeAttachmentText(t *testing.T, res *mcp.CallToolResult) GetAttachmentOutput {
	t.Helper()
	if res.StructuredContent != nil {
		t.Fatalf("get_attachment must not set structuredContent (would shadow ImageContent in some MCP clients): %#v", res.StructuredContent)
	}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			var out GetAttachmentOutput
			if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
				t.Fatalf("unmarshal text content: %v (raw=%s)", err, tc.Text)
			}
			return out
		}
	}
	t.Fatalf("missing TextContent in CallToolResult: %#v", res.Content)
	return GetAttachmentOutput{}
}

type fakeAttachmentEntry struct {
	meta *AttachmentMeta
	data []byte
}

type fakeAttachmentLoader struct {
	mu            sync.Mutex
	entries       map[string]fakeAttachmentEntry
	inspectCalls  int
	downloadCalls int
}

func (f *fakeAttachmentLoader) key(chatID int64, msgID int) string {
	return fmt.Sprintf("%d:%d", chatID, msgID)
}

func (f *fakeAttachmentLoader) Inspect(_ context.Context, chatID int64, messageID int) (*AttachmentMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspectCalls++
	entry, ok := f.entries[f.key(chatID, messageID)]
	if !ok || entry.meta == nil {
		return nil, fmt.Errorf("attachment not found for %d:%d", chatID, messageID)
	}
	cp := *entry.meta
	return &cp, nil
}

func (f *fakeAttachmentLoader) Download(_ context.Context, chatID int64, messageID int, maxBytes int64) ([]byte, string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downloadCalls++
	entry, ok := f.entries[f.key(chatID, messageID)]
	if !ok || entry.meta == nil {
		return nil, "", "", fmt.Errorf("attachment not found for %d:%d", chatID, messageID)
	}
	if maxBytes > 0 && int64(len(entry.data)) > maxBytes {
		return nil, "", "", fmt.Errorf("%w: %d bytes", utils.ErrMediaTooLarge, len(entry.data))
	}
	return append([]byte(nil), entry.data...), entry.meta.MIMEType, entry.meta.FileName, nil
}

func TestGetAttachmentImageTextPaginationAndRejections(t *testing.T) {
	searcher, store := newTestFixtures()
	// Minimal valid PNG header so http.DetectContentType identifies image/png.
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde")
	textBody := "\uFEFF" + strings.Repeat("line-中文-1234\n", 10) // 130 runes after BOM

	loader := &fakeAttachmentLoader{
		entries: map[string]fakeAttachmentEntry{
			"100:1": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   1,
					FileName:    "arch.png",
					MIMEType:    "image/png",
					Size:        int64(len(pngBytes)),
					MessageType: types.MessageTypePhoto,
					IsPhoto:     true,
					Width:       1280,
					Height:      720,
					Caption:     "system diagram",
				},
				data: pngBytes,
			},
			"100:2": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   2,
					FileName:    "main.go",
					MIMEType:    "application/octet-stream",
					Size:        int64(len(textBody)),
					MessageType: types.MessageTypeDocument,
				},
				data: []byte(textBody),
			},
			"100:3": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   3,
					FileName:    "backup.tar.gz",
					MIMEType:    "application/gzip",
					Size:        42 << 20,
					MessageType: types.MessageTypeDocument,
					Caption:     "nightly backup",
				},
				data: []byte("never-downloaded"),
			},
			"100:4": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   4,
					FileName:    "demo.mp4",
					MIMEType:    "video/mp4",
					Size:        15 << 20,
					MessageType: types.MessageTypeVideo,
					Width:       1920,
					Height:      1080,
					DurationSec: 95,
				},
				data: []byte("never-downloaded"),
			},
			"100:5": {
				meta: &AttachmentMeta{
					ChatID:         100,
					MessageID:      5,
					FileName:       "podcast.mp3",
					MIMEType:       "audio/mpeg",
					Size:           8 << 20,
					MessageType:    types.MessageTypeAudio,
					DurationSec:    310,
					AudioTitle:     "Episode 1",
					AudioPerformer: "Host",
				},
				data: []byte("never-downloaded"),
			},
			"100:6": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   6,
					FileName:    "huge.log",
					MIMEType:    "text/plain",
					Size:        2 << 20, // > 512 KiB limit
					MessageType: types.MessageTypeDocument,
				},
				data: []byte("never-downloaded"),
			},
			"100:7": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   7,
					FileName:    "fake.txt",
					MIMEType:    "text/plain",
					Size:        12,
					MessageType: types.MessageTypeDocument,
				},
				data: []byte{0x00, 0x01, 0xff, 0xfe, 0x00},
			},
			"100:8": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   8,
					FileName:    "spec.pdf",
					MIMEType:    "application/pdf",
					Size:        120000,
					MessageType: types.MessageTypeDocument,
				},
				data: []byte("never-downloaded"),
			},
			"100:9": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   9,
					FileName:    "huge.png",
					MIMEType:    "image/png",
					Size:        20 << 20, // > 8 MiB limit
					MessageType: types.MessageTypePhoto,
					IsPhoto:     true,
				},
				data: []byte("never-downloaded"),
			},
			"100:10": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   10,
					FileName:    "unknown_size_photo.jpg",
					MIMEType:    "image/jpeg",
					Size:        0, // unknown prior to download
					MessageType: types.MessageTypePhoto,
					IsPhoto:     true,
				},
				data: make([]byte, (8<<20)+16),
			},
			"100:11": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   11,
					FileName:    "spoofed.png",
					MIMEType:    "image/png",
					Size:        18,
					MessageType: types.MessageTypeDocument,
				},
				data: []byte("<html>not png</html>"),
			},
			"200:1": {
				meta: &AttachmentMeta{
					ChatID:      200,
					MessageID:   1,
					FileName:    "private.png",
					MIMEType:    "image/png",
					Size:        int64(len(pngBytes)),
					MessageType: types.MessageTypePhoto,
					IsPhoto:     true,
				},
				data: pngBytes,
			},
		},
	}

	var auditBuf bytes.Buffer
	srv := New(Dependencies{
		Searcher:    searcher,
		Store:       store,
		Attachments: loader,
		Audit:       audit.New(&auditBuf),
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

	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer ss.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer sess.Close()

	// 1. Static image returns ImageContent + TextContent metadata (no structuredContent), and aligns mismatched photo extension.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 1},
	})
	if err != nil || res.IsError {
		t.Fatalf("image get_attachment failed: err=%v res=%+v", err, res)
	}
	outImg := decodeAttachmentText(t, res)
	if outImg.Status != "ok" || outImg.Category != "image" || outImg.MIMEType != "image/png" || outImg.FileName != "arch.png" || outImg.Link != "https://t.me/devgroup/1" || outImg.Width != 1280 {
		t.Fatalf("unexpected image metadata: %+v", outImg)
	}
	if len(res.Content) < 2 {
		t.Fatalf("expected ImageContent + TextContent, got %d items", len(res.Content))
	}
	gotImage, ok := res.Content[0].(*mcp.ImageContent)
	if !ok || gotImage.MIMEType != "image/png" || !bytes.Equal(gotImage.Data, pngBytes) {
		t.Fatalf("expected ImageContent first with matching PNG bytes, got %+v", res.Content[0])
	}

	// Verify mismatched photo extension (.png -> .jpg when actual bytes are JPEG).
	jpegBytes := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00\xff\xd9")
	loader.entries["100:12"] = fakeAttachmentEntry{
		meta: &AttachmentMeta{
			ChatID:      100,
			MessageID:   12,
			FileName:    "5019533845572816051.png",
			MIMEType:    "image/jpeg",
			Size:        int64(len(jpegBytes)),
			MessageType: types.MessageTypePhoto,
			IsPhoto:     true,
		},
		data: jpegBytes,
	}
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 12},
	})
	if err != nil || res.IsError {
		t.Fatalf("jpeg photo failed: err=%v res=%+v", err, res)
	}
	outJpeg := decodeAttachmentText(t, res)
	if outJpeg.MIMEType != "image/jpeg" || outJpeg.FileName != "5019533845572816051.jpg" {
		t.Fatalf("expected .jpg extension aligned with image/jpeg, got %+v", outJpeg)
	}

	// 2. Small text/code file (.go with octet-stream MIME) returns paginated UTF-8 text.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 2, "page": 1, "page_size": 50},
	})
	if err != nil || res.IsError {
		t.Fatalf("text page 1 failed: err=%v res=%+v", err, res)
	}
	outP1 := decodeAttachmentText(t, res)
	if outP1.Status != "ok" || outP1.Category != "text" || outP1.Page != 1 || outP1.TotalPages != 3 || !outP1.HasMore || outP1.NextPage != 2 || len([]rune(outP1.Content)) != 50 {
		t.Fatalf("unexpected text page 1: %+v", outP1)
	}
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 2, "page": 3, "page_size": 50},
	})
	if err != nil || res.IsError {
		t.Fatalf("text page 3 failed: err=%v res=%+v", err, res)
	}
	outP3 := decodeAttachmentText(t, res)
	if outP3.HasMore || outP3.NextPage != 0 || len([]rune(outP3.Content)) != 30 {
		t.Fatalf("unexpected text page 3: %+v", outP3)
	}
	// Out-of-range page must return tool error.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 2, "page": 4, "page_size": 50},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected out-of-range page error: err=%v res=%+v", err, res)
	}

	// 3. Archive, video, audio, oversized text, and PDF must be rejected WITHOUT calling Download!
	downloadsBeforeRejects := loader.downloadCalls
	rejectCases := []struct {
		msgID        int
		wantCategory string
		wantFileName string
	}{
		{3, "archive", "backup.tar.gz"},
		{4, "video", "demo.mp4"},
		{5, "audio", "podcast.mp3"},
		{6, "text", "huge.log"},
		{8, "document", "spec.pdf"},
		{9, "image", "huge.png"},
	}
	for _, tc := range rejectCases {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_attachment",
			Arguments: map[string]any{"chat_id": 100, "msg_id": tc.msgID},
		})
		if err != nil || res.IsError {
			t.Fatalf("msg %d expected structured rejection, got err=%v res=%+v", tc.msgID, err, res)
		}
		out := decodeAttachmentText(t, res)
		if out.Status != "rejected" || out.Category != tc.wantCategory || out.FileName != tc.wantFileName || out.Reason == "" || out.SizeBytes == 0 || out.SizeHuman == "" || !strings.HasPrefix(out.Link, "https://t.me/") {
			t.Fatalf("msg %d unexpected rejection output: %+v", tc.msgID, out)
		}
		if tc.msgID == 5 && (out.DurationSec != 310 || out.AudioTitle != "Episode 1" || out.AudioPerformer != "Host") {
			t.Fatalf("audio metadata missing: %+v", out)
		}
	}
	if loader.downloadCalls != downloadsBeforeRejects {
		t.Fatalf("rejected attachments must not invoke Download: before=%d after=%d", downloadsBeforeRejects, loader.downloadCalls)
	}

	// 4. Binary bytes disguised as .txt and HTML disguised as .png must be rejected cleanly.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 7},
	})
	if err != nil || res.IsError {
		t.Fatalf("fake.txt expected structured rejection: err=%v res=%+v", err, res)
	}
	outBin := decodeAttachmentText(t, res)
	if outBin.Status != "rejected" || outBin.Category != "binary" {
		t.Fatalf("expected binary rejection for fake.txt, got %+v", outBin)
	}

	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 11},
	})
	if err != nil || res.IsError {
		t.Fatalf("spoofed.png expected structured rejection: err=%v res=%+v", err, res)
	}
	outSpoof := decodeAttachmentText(t, res)
	if outSpoof.Status != "rejected" || outSpoof.Category != "binary" {
		t.Fatalf("expected binary rejection for spoofed.png, got %+v", outSpoof)
	}

	// Unknown-size photo exceeding limit during download must return structured rejection.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 10},
	})
	if err != nil || res.IsError {
		t.Fatalf("oversized unknown-size photo expected structured rejection: err=%v res=%+v", err, res)
	}
	outTooLarge := decodeAttachmentText(t, res)
	if outTooLarge.Status != "rejected" || outTooLarge.Category != "image" || !strings.Contains(outTooLarge.Reason, "exceeds maximum size limit") {
		t.Fatalf("unexpected oversized photo rejection: %+v", outTooLarge)
	}

	// 5. Scope enforcement & invalid msg_id must fail BEFORE Inspect.
	inspectsBefore := loader.inspectCalls
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 200, "msg_id": 1},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected out-of-scope chat 200 to fail: err=%v res=%+v", err, res)
	}
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": math.MaxInt},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected oversized msg_id to fail: err=%v res=%+v", err, res)
	}
	if loader.inspectCalls != inspectsBefore {
		t.Fatal("out-of-scope or invalid msg_id must not invoke Inspect")
	}

	// 6. Master principal: private chat uses https://t.me/c/<chat_id>/<msg_id>, and unindexed chat is blocked BEFORE Inspect.
	masterCtx := WithPrincipal(context.Background(), Principal{
		ClientID: "master",
		AuthType: "bearer-static",
		Master:   true,
	})
	mct, mst := mcp.NewInMemoryTransports()
	mss, err := srv.Connect(masterCtx, mst, nil)
	if err != nil {
		t.Fatalf("master server connect: %v", err)
	}
	defer mss.Close()
	msess, err := client.Connect(masterCtx, mct, nil)
	if err != nil {
		t.Fatalf("master client connect: %v", err)
	}
	defer msess.Close()

	res, err = msess.CallTool(masterCtx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 200, "msg_id": 1},
	})
	if err != nil || res.IsError {
		t.Fatalf("private chat 200 image failed: err=%v res=%+v", err, res)
	}
	outPriv := decodeAttachmentText(t, res)
	if outPriv.Link != "https://t.me/c/200/1" || outPriv.ChatTitle != "Text Only Group" {
		t.Fatalf("unexpected private chat link/title: %+v", outPriv)
	}

	inspectsBeforeUnindexed := loader.inspectCalls
	res, err = msess.CallTool(masterCtx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 999999, "msg_id": 1},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected unindexed chat 999999 to fail even for master: err=%v res=%+v", err, res)
	}
	if loader.inspectCalls != inspectsBeforeUnindexed {
		t.Fatal("unindexed chat must not invoke Inspect")
	}

	if !strings.Contains(auditBuf.String(), `"tool":"get_attachment"`) {
		t.Fatalf("expected get_attachment entries in audit log: %s", auditBuf.String())
	}
}

func TestAttachmentSignedURLDisabledByDefaultAndEndToEndDownload(t *testing.T) {
	searcher, store := newTestFixtures()
	jpegBytes := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00\xff\xd9")
	htmlText := []byte("<html><script>alert(1)</script></html>")

	loader := &fakeAttachmentLoader{
		entries: map[string]fakeAttachmentEntry{
			"100:1": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   1,
					FileName:    "photo_1.jpg",
					MIMEType:    "image/jpeg",
					Size:        int64(len(jpegBytes)),
					MessageType: types.MessageTypePhoto,
					IsPhoto:     true,
				},
				data: jpegBytes,
			},
			"100:2": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   2,
					FileName:    `evil"name.html`,
					MIMEType:    "text/html",
					Size:        int64(len(htmlText)),
					MessageType: types.MessageTypeDocument,
				},
				data: htmlText,
			},
			"100:3": {
				meta: &AttachmentMeta{
					ChatID:      100,
					MessageID:   3,
					FileName:    "backup.zip",
					MIMEType:    "application/zip",
					Size:        10 << 20,
					MessageType: types.MessageTypeDocument,
				},
				data: []byte("never"),
			},
		},
	}

	// 1. Default-off: BuildRuntime must NOT expose /mcp/attachment or emit download_url.
	var cfgOff config.AppConfig
	cfgOff.MCP.Enable = true
	cfgOff.MCP.Addr = "127.0.0.1:0"
	cfgOff.MCP.AuthToken = "master-token-off"
	cfgOff.MCP.Stateless = true
	cfgOff.MCP.DisableLocalhostProtection = true
	rtOff, err := BuildRuntime(cfgOff, searcher, store, loader, "test")
	if err != nil {
		t.Fatalf("BuildRuntime off: %v", err)
	}
	defer rtOff.Close()
	if rtOff.HTTPOptions.AttachmentDownload != nil {
		t.Fatal("AttachmentDownload handler must be nil when attachment_signed_url is false")
	}
	tsOff := httptest.NewServer(NewHTTPHandler(rtOff.Server, rtOff.HTTPOptions))
	defer tsOff.Close()
	resp404, err := http.Get(tsOff.URL + "/mcp/attachment?token=anything")
	if err != nil {
		t.Fatalf("GET /mcp/attachment when disabled: %v", err)
	}
	resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when attachment_signed_url=false, got %d", resp404.StatusCode)
	}

	// 2. Enabled: mint signed URLs via get_attachment and verify download, headers, tampering, and expiry.
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var auditBuf bytes.Buffer
	signer := NewAttachmentURLSigner("https://btts.example.test", "test-signing-secret-0123456789abcdef", 5*time.Minute)
	signer.now = func() time.Time { return now }

	deps := Dependencies{
		Searcher:         searcher,
		Store:            store,
		Attachments:      loader,
		AttachmentSigner: signer,
		Audit:            audit.New(&auditBuf),
	}
	srv := New(deps)
	dlHandler := NewAttachmentDownloadHandler(deps, signer, false)
	mux := http.NewServeMux()
	mux.Handle("GET "+attachmentSignedPath, dlHandler)
	dlServer := httptest.NewServer(mux)
	defer dlServer.Close()

	// Point signer baseURL at test HTTP server so returned download_url can be fetched directly.
	signer.baseURL = dlServer.URL

	ctx := WithPrincipal(context.Background(), Principal{
		ClientID: "oauth:testclient(admin)",
		AuthType: "oauth",
		Master:   true,
	})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer sess.Close()

	// Image gets signed download_url + expires_at.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 1},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_attachment image failed: err=%v res=%+v", err, res)
	}
	outImg := decodeAttachmentText(t, res)
	if !strings.HasPrefix(outImg.DownloadURL, dlServer.URL+"/mcp/attachment?token=") || outImg.DownloadURLExpiresAt == "" {
		t.Fatalf("expected signed download_url and expires_at, got %+v", outImg)
	}

	// Fetch signed image URL without any Bearer header.
	resp, err := http.Get(outImg.DownloadURL)
	if err != nil {
		t.Fatalf("GET signed image URL: %v", err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for signed image, got %d (%s)", resp.StatusCode, string(gotBody))
	}
	if !bytes.Equal(gotBody, jpegBytes) {
		t.Fatalf("downloaded image bytes mismatch")
	}
	if resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("Content-Type = %q, want image/jpeg", resp.Header.Get("Content-Type"))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Disposition"), `inline; filename="photo_1.jpg"`) {
		t.Fatalf("unexpected Content-Disposition: %q", resp.Header.Get("Content-Disposition"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") || resp.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("missing security headers: %+v", resp.Header)
	}

	// HTML text file gets signed download_url, but is served safely as text/plain + attachment!
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 2},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_attachment html failed: err=%v res=%+v", err, res)
	}
	outHTML := decodeAttachmentText(t, res)
	if outHTML.DownloadURL == "" {
		t.Fatalf("expected download_url for small text file, got %+v", outHTML)
	}
	resp, err = http.Get(outHTML.DownloadURL)
	if err != nil {
		t.Fatalf("GET signed text URL: %v", err)
	}
	gotHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotHTML, htmlText) {
		t.Fatalf("signed text download failed: status=%d body=%q", resp.StatusCode, string(gotHTML))
	}
	if resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("HTML text attachment must be served as text/plain; charset=utf-8, got %q", resp.Header.Get("Content-Type"))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Disposition"), `attachment; filename="evilname.html"`) {
		t.Fatalf("unexpected Content-Disposition for HTML text: %q", resp.Header.Get("Content-Disposition"))
	}

	// Rejected archive must NOT get a download_url.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_attachment",
		Arguments: map[string]any{"chat_id": 100, "msg_id": 3},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_attachment zip failed: err=%v res=%+v", err, res)
	}
	outZip := decodeAttachmentText(t, res)
	if outZip.Status != "rejected" || outZip.DownloadURL != "" || outZip.DownloadURLExpiresAt != "" {
		t.Fatalf("rejected archive must not receive download_url: %+v", outZip)
	}

	// Tampered token must return 403.
	resp, err = http.Get(outImg.DownloadURL + "tampered")
	if err != nil {
		t.Fatalf("GET tampered URL: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for tampered token, got %d", resp.StatusCode)
	}

	// Expired token must return 403.
	now = now.Add(6 * time.Minute)
	resp, err = http.Get(outImg.DownloadURL)
	if err != nil {
		t.Fatalf("GET expired URL: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for expired token, got %d", resp.StatusCode)
	}

	// Audit log must record get_attachment_download with signed-url auth_type and original subject.
	auditText := auditBuf.String()
	if !strings.Contains(auditText, `"tool":"get_attachment_download"`) || !strings.Contains(auditText, `"auth_type":"signed-url"`) || !strings.Contains(auditText, `"client_id":"oauth:testclient(admin)"`) {
		t.Fatalf("missing expected audit fields: %s", auditText)
	}
}
