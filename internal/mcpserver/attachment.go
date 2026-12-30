package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/krau/btts/internal/audit"
	"github.com/krau/btts/types"
	"github.com/krau/btts/utils"
)

const (
	defaultMaxImageAttachmentBytes int64 = 8 << 20   // 8 MiB
	defaultMaxTextAttachmentBytes  int64 = 512 << 10 // 512 KiB
	defaultTextPageSize                  = 4000      // runes per page
	maxTextPageSize                      = 16000     // runes per page
)

// AttachmentMeta describes a Telegram message attachment before downloading its payload.
type AttachmentMeta struct {
	ChatID         int64
	MessageID      int
	FileName       string
	MIMEType       string
	Size           int64 // 0 when unknown prior to download
	MessageType    types.MessageType
	IsPhoto        bool
	IsAnimated     bool
	IsSticker      bool
	IsVoice        bool
	IsRoundVideo   bool
	Width          int
	Height         int
	DurationSec    int
	AudioTitle     string
	AudioPerformer string
	Caption        string
}

// AttachmentLoader inspects and downloads a Telegram message's media attachment.
type AttachmentLoader interface {
	Inspect(ctx context.Context, chatID int64, messageID int) (*AttachmentMeta, error)
	Download(ctx context.Context, chatID int64, messageID int, maxBytes int64) (data []byte, mimeType string, fileName string, err error)
}

type GetAttachmentInput struct {
	ChatID   int64 `json:"chat_id" jsonschema:"Indexed chat ID (must be within allowed scope)."`
	MsgID    int   `json:"msg_id" jsonschema:"Telegram message ID containing the attachment."`
	Page     int   `json:"page,omitempty" jsonschema:"1-indexed page number for small text files (default 1). Ignored for images."`
	PageSize int   `json:"page_size,omitempty" jsonschema:"Maximum characters per page for small text files (default 4000, max 16000). Ignored for images."`
}

type GetAttachmentOutput struct {
	Status         string `json:"status"`
	Category       string `json:"category"`
	ChatID         int64  `json:"chat_id"`
	ChatTitle      string `json:"chat_title,omitempty"`
	MsgID          int    `json:"msg_id"`
	FileName       string `json:"file_name,omitempty"`
	MIMEType       string `json:"mime_type,omitempty"`
	MessageType    string `json:"message_type,omitempty"`
	SizeBytes      int64  `json:"size_bytes,omitempty"`
	SizeHuman      string `json:"size_human,omitempty"`
	Width          int    `json:"width,omitempty"`
	Height         int    `json:"height,omitempty"`
	DurationSec    int    `json:"duration_sec,omitempty"`
	AudioTitle     string `json:"audio_title,omitempty"`
	AudioPerformer string `json:"audio_performer,omitempty"`
	Caption              string `json:"caption,omitempty"`
	Link                 string `json:"link"`
	DownloadURL          string `json:"download_url,omitempty"`
	DownloadURLExpiresAt string `json:"download_url_expires_at,omitempty"`
	Reason               string `json:"reason,omitempty"`
	Note                 string `json:"note,omitempty"`

	Content    string `json:"content,omitempty"`
	Page       int    `json:"page,omitempty"`
	PageSize   int    `json:"page_size,omitempty"`
	TotalPages int    `json:"total_pages,omitempty"`
	TotalChars int    `json:"total_chars,omitempty"`
	HasMore    bool   `json:"has_more,omitempty"`
	NextPage   int    `json:"next_page,omitempty"`
}

func registerAttachmentTool(s *mcp.Server, deps Dependencies) {
	// Use Out=any so go-sdk does not emit outputSchema / structuredContent on get_attachment.
	// Several MCP clients ignore result.content (including ImageContent) whenever structuredContent is set.
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_attachment",
		Description: "Read a message's media attachment from an allowed chat. Returns static images via ImageContent and small UTF-8 text/code files with pagination; rejects archives, audio/video, and large or binary files without downloading them while returning rich metadata (filename, size, MIME, dimensions/duration, and t.me link).",
		Annotations: readOnlyAnnotations("Get Message Attachment"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in GetAttachmentInput) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		principal, ctx, ok := principalFromCall(ctx, req)
		if !ok {
			err := errors.New("unauthorized: missing authentication scope")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    optionalChatIDs(in.ChatID),
				MessageIDs: optionalMsgIDs(in.MsgID),
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, nil, err
		}
		if in.ChatID <= 0 {
			err := errors.New("chat_id must be a positive indexed chat ID")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    optionalChatIDs(in.ChatID),
				MessageIDs: optionalMsgIDs(in.MsgID),
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, nil, err
		}
		if in.MsgID <= 0 || in.MsgID > math.MaxInt32 {
			err := fmt.Errorf("invalid msg_id %d (must be between 1 and %d)", in.MsgID, math.MaxInt32)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: optionalMsgIDs(in.MsgID),
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, nil, err
		}
		if !principal.AllowsChat(in.ChatID) {
			err := fmt.Errorf("chat_id %d is outside the allowed scope", in.ChatID)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, nil, err
		}
		if deps.Attachments == nil {
			err := errors.New("attachment fetching is not available")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, nil, err
		}

		page := in.Page
		if page == 0 {
			page = 1
		}
		if page < 1 {
			err := fmt.Errorf("page must be >= 1, got %d", in.Page)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, nil, err
		}
		pageSize := in.PageSize
		if pageSize == 0 {
			pageSize = defaultTextPageSize
		}
		if pageSize < 1 {
			err := fmt.Errorf("page_size must be >= 1, got %d", in.PageSize)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, nil, err
		}
		if pageSize > maxTextPageSize {
			pageSize = maxTextPageSize
		}

		if deps.Store == nil {
			err := errors.New("index store is not available")
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, nil, err
		}
		chat, err := deps.Store.GetIndexChat(ctx, in.ChatID)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, nil, fmt.Errorf("lookup chat: %w", err)
		}
		if chat == nil {
			err := fmt.Errorf("chat_id %d is not an indexed chat", in.ChatID)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			return nil, nil, err
		}

		meta, err := deps.Attachments.Inspect(ctx, in.ChatID, in.MsgID)
		if err != nil {
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, nil, fmt.Errorf("inspect attachment: %w", err)
		}
		if meta == nil {
			err := fmt.Errorf("message %d in chat %d has no attachment", in.MsgID, in.ChatID)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			return nil, nil, err
		}

		chatTitle, msgLink := formatChatTitleAndLink(chat.Title, chat.Username, in.ChatID, in.MsgID)
		out := baseAttachmentOutput(meta, chatTitle, msgLink)
		category, rejectReason, rejectNote := classifyAttachment(meta, deps.Options.MaxImageBytes, deps.Options.MaxTextBytes)
		out.Category = category

		if rejectReason != "" {
			out.Status = "rejected"
			out.Reason = rejectReason
			out.Note = rejectNote
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
			})
			return attachmentTextResult(out), nil, nil
		}

		switch category {
		case "image":
			data, _, dlName, err := deps.Attachments.Download(ctx, in.ChatID, in.MsgID, deps.Options.MaxImageBytes)
			if err != nil {
				if errors.Is(err, utils.ErrMediaTooLarge) {
					out.Status = "rejected"
					out.Reason = fmt.Sprintf("image exceeds maximum size limit (%s)", formatByteSize(deps.Options.MaxImageBytes))
					out.Note = "Open the original image via the Telegram link."
					deps.Audit.Log(ctx, audit.Event{
						Tool:       "get_attachment",
						ChatIDs:    []int64{in.ChatID},
						MessageIDs: []int{in.MsgID},
						DurationMS: time.Since(start).Milliseconds(),
						Allowed:    true,
					})
					return attachmentTextResult(out), nil, nil
				}
				deps.Audit.Log(ctx, audit.Event{
					Tool:       "get_attachment",
					ChatIDs:    []int64{in.ChatID},
					MessageIDs: []int{in.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    true,
					Error:      err.Error(),
				})
				return nil, nil, fmt.Errorf("download image attachment: %w", err)
			}
			if int64(len(data)) > deps.Options.MaxImageBytes {
				out.Status = "rejected"
				out.SizeBytes = int64(len(data))
				out.SizeHuman = formatByteSize(out.SizeBytes)
				out.Reason = fmt.Sprintf("image exceeds maximum size limit (%s)", formatByteSize(deps.Options.MaxImageBytes))
				out.Note = "Open the original image via the Telegram link."
				deps.Audit.Log(ctx, audit.Event{
					Tool:       "get_attachment",
					ChatIDs:    []int64{in.ChatID},
					MessageIDs: []int{in.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    true,
				})
				return attachmentTextResult(out), nil, nil
			}
			if dlName != "" && out.FileName == "" {
				out.FileName = dlName
			}
			out.SizeBytes = int64(len(data))
			out.SizeHuman = formatByteSize(out.SizeBytes)

			detectedMIME := sniffStaticImageMIME(data)
			if detectedMIME == "" {
				out.Status = "rejected"
				out.Category = "binary"
				out.Reason = "attachment content is not a supported static raster image (jpeg, png, or webp)"
				out.Note = "Open the original attachment via the Telegram link."
				deps.Audit.Log(ctx, audit.Event{
					Tool:       "get_attachment",
					ChatIDs:    []int64{in.ChatID},
					MessageIDs: []int{in.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    true,
				})
				return attachmentTextResult(out), nil, nil
			}
			out.MIMEType = detectedMIME
			if meta.IsPhoto {
				out.FileName = alignPhotoExtension(out.FileName, detectedMIME)
			}
			out.Status = "ok"
			attachSignedDownloadURL(ctx, req, deps.AttachmentSigner, principal.ClientID, in.ChatID, in.MsgID, "image", deps.Options.MaxImageBytes, &out)

			metaJSON, _ := json.Marshal(out)
			res := &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.ImageContent{
						Data:     data,
						MIMEType: detectedMIME,
					},
					&mcp.TextContent{Text: string(metaJSON)},
				},
			}
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
			})
			return res, nil, nil

		case "text":
			data, dlMIME, dlName, err := deps.Attachments.Download(ctx, in.ChatID, in.MsgID, deps.Options.MaxTextBytes)
			if err != nil {
				if errors.Is(err, utils.ErrMediaTooLarge) {
					out.Status = "rejected"
					out.Reason = fmt.Sprintf("text file exceeds maximum size limit (%s)", formatByteSize(deps.Options.MaxTextBytes))
					out.Note = "Download the full file via the Telegram link."
					deps.Audit.Log(ctx, audit.Event{
						Tool:       "get_attachment",
						ChatIDs:    []int64{in.ChatID},
						MessageIDs: []int{in.MsgID},
						DurationMS: time.Since(start).Milliseconds(),
						Allowed:    true,
					})
					return attachmentTextResult(out), nil, nil
				}
				deps.Audit.Log(ctx, audit.Event{
					Tool:       "get_attachment",
					ChatIDs:    []int64{in.ChatID},
					MessageIDs: []int{in.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    true,
					Error:      err.Error(),
				})
				return nil, nil, fmt.Errorf("download text attachment: %w", err)
			}
			if int64(len(data)) > deps.Options.MaxTextBytes {
				out.Status = "rejected"
				out.SizeBytes = int64(len(data))
				out.SizeHuman = formatByteSize(out.SizeBytes)
				out.Reason = fmt.Sprintf("text file exceeds maximum size limit (%s)", formatByteSize(deps.Options.MaxTextBytes))
				out.Note = "Download the full file via the Telegram link."
				deps.Audit.Log(ctx, audit.Event{
					Tool:       "get_attachment",
					ChatIDs:    []int64{in.ChatID},
					MessageIDs: []int{in.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    true,
				})
				return attachmentTextResult(out), nil, nil
			}
			if dlName != "" && out.FileName == "" {
				out.FileName = dlName
			}
			if out.MIMEType == "" && dlMIME != "" {
				out.MIMEType = dlMIME
			}
			out.SizeBytes = int64(len(data))
			out.SizeHuman = formatByteSize(out.SizeBytes)

			// Reject binary payloads masquerading as text extensions.
			if bytes.IndexByte(data, 0) != -1 || !utf8.Valid(data) {
				out.Status = "rejected"
				out.Category = "binary"
				out.Reason = "file content is binary or not valid UTF-8 text"
				out.Note = "Download the original file via the Telegram link."
				deps.Audit.Log(ctx, audit.Event{
					Tool:       "get_attachment",
					ChatIDs:    []int64{in.ChatID},
					MessageIDs: []int{in.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    true,
				})
				return attachmentTextResult(out), nil, nil
			}

			// Strip UTF-8 BOM if present.
			text := strings.TrimPrefix(string(data), "\uFEFF")
			runes := []rune(text)
			totalChars := len(runes)
			totalPages := 1
			if totalChars > 0 {
				totalPages = (totalChars + pageSize - 1) / pageSize
			}
			if page > totalPages {
				err := fmt.Errorf("page %d is out of range (total_pages=%d, total_chars=%d)", page, totalPages, totalChars)
				deps.Audit.Log(ctx, audit.Event{
					Tool:       "get_attachment",
					ChatIDs:    []int64{in.ChatID},
					MessageIDs: []int{in.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    false,
					Error:      err.Error(),
				})
				return nil, nil, err
			}

			startIdx := (page - 1) * pageSize
			endIdx := min(startIdx+pageSize, totalChars)
			out.Status = "ok"
			out.Content = string(runes[startIdx:endIdx])
			out.Page = page
			out.PageSize = pageSize
			out.TotalPages = totalPages
			out.TotalChars = totalChars
			out.HasMore = page < totalPages
			if out.HasMore {
				out.NextPage = page + 1
			}
			attachSignedDownloadURL(ctx, req, deps.AttachmentSigner, principal.ClientID, in.ChatID, in.MsgID, "text", deps.Options.MaxTextBytes, &out)
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Truncated:  out.HasMore,
			})
			return attachmentTextResult(out), nil, nil

		default:
			out.Status = "rejected"
			out.Reason = "unsupported attachment type"
			out.Note = "Open the original attachment via the Telegram link."
			deps.Audit.Log(ctx, audit.Event{
				Tool:       "get_attachment",
				ChatIDs:    []int64{in.ChatID},
				MessageIDs: []int{in.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
			})
			return attachmentTextResult(out), nil, nil
		}
	})
}

func attachmentTextResult(out GetAttachmentOutput) *mcp.CallToolResult {
	b, _ := json.Marshal(out)
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(b)},
		},
	}
}

func attachSignedDownloadURL(ctx context.Context, req *mcp.CallToolRequest, signer *AttachmentURLSigner, subject string, chatID int64, msgID int, category string, maxBytes int64, out *GetAttachmentOutput) {
	if signer == nil || out == nil {
		return
	}
	signedURL, expiresAt, err := signer.Sign(requestOriginFromCall(ctx, req), chatID, msgID, category, maxBytes, subject)
	if err != nil || signedURL == "" {
		return
	}
	out.DownloadURL = signedURL
	out.DownloadURLExpiresAt = expiresAt.UTC().Format(time.RFC3339)
}

func alignPhotoExtension(name, mimeType string) string {
	var wantExt string
	switch mimeType {
	case "image/jpeg":
		wantExt = ".jpg"
	case "image/png":
		wantExt = ".png"
	case "image/webp":
		wantExt = ".webp"
	default:
		return name
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "photo" + wantExt
	}
	ext := strings.ToLower(path.Ext(name))
	if ext == wantExt || (wantExt == ".jpg" && ext == ".jpeg") {
		return name
	}
	if ext != "" {
		return strings.TrimSuffix(name, path.Ext(name)) + wantExt
	}
	return name + wantExt
}

func baseAttachmentOutput(meta *AttachmentMeta, chatTitle, link string) GetAttachmentOutput {
	out := GetAttachmentOutput{
		ChatID:         meta.ChatID,
		ChatTitle:      truncateRunes(chatTitle, 120),
		MsgID:          meta.MessageID,
		FileName:       meta.FileName,
		MIMEType:       normalizeMIME(meta.MIMEType),
		MessageType:    messageTypeString(int(meta.MessageType)),
		SizeBytes:      meta.Size,
		Width:          meta.Width,
		Height:         meta.Height,
		DurationSec:    meta.DurationSec,
		AudioTitle:     truncateRunes(meta.AudioTitle, 160),
		AudioPerformer: truncateRunes(meta.AudioPerformer, 160),
		Caption:        truncateRunes(meta.Caption, 400),
		Link:           link,
	}
	if meta.Size > 0 {
		out.SizeHuman = formatByteSize(meta.Size)
	}
	return out
}

func formatChatTitleAndLink(title, username string, chatID int64, msgID int) (string, string) {
	link := fmt.Sprintf("https://t.me/c/%d/%d", chatID, msgID)
	if uname := strings.TrimPrefix(strings.TrimSpace(username), "@"); uname != "" {
		link = fmt.Sprintf("https://t.me/%s/%d", uname, msgID)
	}
	return strings.TrimSpace(title), link
}

// classifyAttachment decides whether an attachment is an allowed static image,
// an allowed small text file, or must be rejected based on metadata alone.
func classifyAttachment(meta *AttachmentMeta, maxImageBytes, maxTextBytes int64) (category, rejectReason, rejectNote string) {
	mimeType := normalizeMIME(meta.MIMEType)
	ext := strings.ToLower(path.Ext(strings.TrimSpace(meta.FileName)))
	base := strings.ToLower(path.Base(strings.TrimSpace(meta.FileName)))

	// 1. Archives -> always reject without downloading.
	if isArchiveAttachment(mimeType, ext) {
		return "archive",
			"archive files are not supported by get_attachment",
			"Download and inspect the archive locally via the Telegram link."
	}

	// 2. Audio / Video / Animated GIFs & stickers -> always reject without downloading.
	if isAudioAttachment(meta, mimeType, ext) {
		return "audio",
			"audio and voice attachments are not supported by get_attachment",
			"Play or download the audio via the Telegram link."
	}
	if isVideoAttachment(meta, mimeType, ext) {
		return "video",
			"video and animated attachments are not supported by get_attachment",
			"Watch or download the video via the Telegram link."
	}
	if meta.IsSticker && mimeType != "image/webp" && mimeType != "image/png" && mimeType != "image/jpeg" {
		return "binary",
			"animated or vector stickers are not supported by get_attachment",
			"View the sticker via the Telegram link."
	}

	// 3. Static raster images -> ImageContent (subject to size cap).
	if isStaticImageAttachment(meta, mimeType, ext) {
		if meta.Size > 0 && meta.Size > maxImageBytes {
			return "image",
				fmt.Sprintf("image size (%s) exceeds maximum limit (%s)", formatByteSize(meta.Size), formatByteSize(maxImageBytes)),
				"Open the full-resolution image via the Telegram link."
		}
		return "image", "", ""
	}

	// 4. Small text/code files -> paginated UTF-8 text (subject to size cap).
	if isTextAttachment(mimeType, ext, base) {
		if meta.Size > 0 && meta.Size > maxTextBytes {
			return "text",
				fmt.Sprintf("text file size (%s) exceeds maximum limit (%s)", formatByteSize(meta.Size), formatByteSize(maxTextBytes)),
				"Download the full text file via the Telegram link."
		}
		return "text", "", ""
	}

	// 5. PDFs and other binary/office documents -> reject with rich metadata.
	if types.IsPDF(mimeType, meta.FileName) {
		return "document",
			"PDF attachments are not returned raw by get_attachment",
			"Use get_documents to read indexed PDF extracted text if available, or open the file via the Telegram link."
	}
	if meta.Size > 0 && meta.Size > maxImageBytes {
		return "binary",
			fmt.Sprintf("large binary file (%s) is not supported by get_attachment", formatByteSize(meta.Size)),
			"Download the file via the Telegram link."
	}
	return "binary",
		fmt.Sprintf("binary or unsupported file type (%s) is not supported by get_attachment", firstNonEmpty(mimeType, ext, "unknown")),
		"Download the file via the Telegram link."
}

func normalizeMIME(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if semi := strings.IndexByte(s, ';'); semi != -1 {
		s = strings.TrimSpace(s[:semi])
	}
	return s
}

func isArchiveAttachment(mimeType, ext string) bool {
	switch ext {
	case ".zip", ".tar", ".gz", ".tgz", ".bz2", ".tbz2", ".xz", ".txz", ".zst", ".zstd",
		".7z", ".rar", ".cab", ".iso", ".dmg", ".deb", ".rpm", ".apk", ".jar", ".war",
		".ear", ".lz4", ".lzma", ".ar", ".cpio":
		return true
	}
	switch mimeType {
	case "application/zip", "application/x-zip-compressed", "application/gzip", "application/x-gzip",
		"application/x-tar", "application/x-7z-compressed", "application/x-rar-compressed",
		"application/vnd.rar", "application/x-bzip2", "application/x-xz", "application/zstd",
		"application/x-archive", "application/java-archive", "application/vnd.android.package-archive",
		"application/x-iso9660-image", "application/x-apple-diskimage", "application/x-deb",
		"application/x-rpm", "application/vnd.ms-cab-compressed":
		return true
	}
	return false
}

func isAudioAttachment(meta *AttachmentMeta, mimeType, ext string) bool {
	if meta.IsVoice || meta.MessageType == types.MessageTypeAudio || meta.MessageType == types.MessageTypeVoice {
		return true
	}
	if strings.HasPrefix(mimeType, "audio/") {
		return true
	}
	switch ext {
	case ".mp3", ".wav", ".flac", ".ogg", ".oga", ".opus", ".m4a", ".aac", ".wma", ".amr", ".aiff", ".mid", ".midi":
		return true
	}
	return false
}

func isVideoAttachment(meta *AttachmentMeta, mimeType, ext string) bool {
	if meta.IsAnimated || meta.IsRoundVideo || meta.MessageType == types.MessageTypeVideo {
		return true
	}
	if strings.HasPrefix(mimeType, "video/") || mimeType == "image/gif" {
		return true
	}
	switch ext {
	case ".mp4", ".mkv", ".mov", ".avi", ".webm", ".flv", ".wmv", ".m4v", ".mpeg", ".mpg", ".3gp", ".gif":
		return true
	}
	return false
}

func isStaticImageAttachment(meta *AttachmentMeta, mimeType, ext string) bool {
	if meta.IsPhoto {
		return true
	}
	switch mimeType {
	case "image/jpeg", "image/jpg", "image/png", "image/webp":
		return true
	}
	switch ext {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	}
	return false
}

func isTextAttachment(mimeType, ext, base string) bool {
	if strings.HasPrefix(mimeType, "text/") {
		return true
	}
	switch mimeType {
	case "application/json", "application/ld+json", "application/xml", "application/xhtml+xml",
		"application/yaml", "application/x-yaml", "application/toml", "application/javascript",
		"application/x-javascript", "application/ecmascript", "application/typescript",
		"application/sql", "application/x-sh", "application/x-shellscript", "application/x-httpd-php",
		"application/x-ndjson", "application/graphql", "image/svg+xml":
		return true
	}
	switch ext {
	case ".txt", ".md", ".markdown", ".rst", ".log", ".csv", ".tsv", ".json", ".jsonl", ".ndjson",
		".yaml", ".yml", ".toml", ".ini", ".cfg", ".conf", ".env", ".properties", ".xml", ".svg",
		".html", ".htm", ".css", ".scss", ".less", ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts",
		".jsx", ".tsx", ".go", ".mod", ".sum", ".rs", ".py", ".rb", ".php", ".java", ".kt", ".kts",
		".scala", ".c", ".h", ".cc", ".cpp", ".hpp", ".cs", ".swift", ".m", ".mm", ".lua", ".pl",
		".r", ".sql", ".sh", ".bash", ".zsh", ".fish", ".ps1", ".bat", ".cmd", ".dockerfile",
		".tf", ".hcl", ".nix", ".proto", ".graphql", ".gql", ".diff", ".patch", ".tex", ".vim",
		".el", ".clj", ".ex", ".exs", ".erl", ".hs", ".ml", ".zig", ".v", ".nim", ".dart",
		".vue", ".svelte", ".astro", ".gradle", ".cmake", ".mk", ".service", ".unit":
		return true
	}
	switch base {
	case "makefile", "dockerfile", "readme", "license", "changelog",
		".gitignore", ".dockerignore", ".editorconfig", ".env":
		return true
	}
	return false
}

func sniffStaticImageMIME(data []byte) string {
	switch normalizeMIME(http.DetectContentType(data)) {
	case "image/jpeg":
		return "image/jpeg"
	case "image/png":
		return "image/png"
	case "image/webp":
		return "image/webp"
	default:
		return ""
	}
}

func formatByteSize(b int64) string {
	if b < 0 {
		return "unknown"
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.2f MiB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func optionalMsgIDs(msgID int) []int {
	if msgID <= 0 {
		return nil
	}
	return []int{msgID}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
