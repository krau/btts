package mcpserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/krau/btts/internal/audit"
	"github.com/krau/btts/internal/oauth"
	"github.com/krau/btts/utils"
)

const (
	attachmentSignedPath         = "/mcp/attachment"
	defaultAttachmentSignedTTL   = 5 * time.Minute
	minAttachmentSignedTTL       = 10 * time.Second
	maxAttachmentSignedTTL       = time.Hour
	attachmentSignedKeyDomain    = "btts-mcp-attachment-signed-url-v1"
	tokenInfoRequestOriginKey    = "btts_request_origin"
	maxSignedTokenLen            = 1024
	signedURLClockSkewAllowance  = 60 * time.Second
)

type requestOriginContextKey struct{}

// WithRequestOrigin attaches the resolved public origin (scheme://host) for the active request.
func WithRequestOrigin(ctx context.Context, origin string) context.Context {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if origin == "" {
		return ctx
	}
	return context.WithValue(ctx, requestOriginContextKey{}, origin)
}

func requestOriginFromCall(ctx context.Context, req *mcp.CallToolRequest) string {
	if origin, ok := ctx.Value(requestOriginContextKey{}).(string); ok && origin != "" {
		return origin
	}
	if req != nil && req.Extra != nil && req.Extra.TokenInfo != nil && req.Extra.TokenInfo.Extra != nil {
		if origin, ok := req.Extra.TokenInfo.Extra[tokenInfoRequestOriginKey].(string); ok && origin != "" {
			return origin
		}
	}
	return ""
}

type signedAttachmentPayload struct {
	ChatID   int64  `json:"c"`
	MsgID    int    `json:"m"`
	Exp      int64  `json:"e"`
	Category string `json:"k"`
	MaxBytes int64  `json:"l"`
	Subject  string `json:"s,omitempty"`
	Nonce    string `json:"n"`
}

// AttachmentURLSigner mints and verifies short-lived HMAC-SHA256 signed download URLs for MCP attachments.
type AttachmentURLSigner struct {
	baseURL string
	key     []byte
	ttl     time.Duration
	now     func() time.Time
}

// NewAttachmentURLSigner constructs a signer with a domain-separated 32-byte HMAC key.
// If secret is empty, a fresh random 32-byte ephemeral key is generated.
func NewAttachmentURLSigner(baseURL, secret string, ttl time.Duration) *AttachmentURLSigner {
	if ttl <= 0 {
		ttl = defaultAttachmentSignedTTL
	}
	if ttl < minAttachmentSignedTTL {
		ttl = minAttachmentSignedTTL
	}
	if ttl > maxAttachmentSignedTTL {
		ttl = maxAttachmentSignedTTL
	}

	var key []byte
	if strings.TrimSpace(secret) != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(attachmentSignedKeyDomain))
		key = mac.Sum(nil)
	} else {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			panic("crypto/rand failed: " + err.Error())
		}
	}

	return &AttachmentURLSigner{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		key:     key,
		ttl:     ttl,
		now:     time.Now,
	}
}

func (s *AttachmentURLSigner) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Sign mints a short-lived signed download URL for an allowed attachment ("image" or "text").
func (s *AttachmentURLSigner) Sign(requestOrigin string, chatID int64, msgID int, category string, maxBytes int64, subject string) (string, time.Time, error) {
	if s == nil {
		return "", time.Time{}, errors.New("attachment URL signer is not configured")
	}
	base := s.baseURL
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(requestOrigin), "/")
	}
	if base == "" {
		return "", time.Time{}, errors.New("cannot build signed attachment URL without public_url or HTTP request origin")
	}
	if chatID <= 0 || msgID <= 0 || msgID > math.MaxInt32 {
		return "", time.Time{}, errors.New("invalid chat_id or msg_id")
	}
	if category != "image" && category != "text" {
		return "", time.Time{}, fmt.Errorf("unsupported signed attachment category %q", category)
	}
	if maxBytes <= 0 {
		return "", time.Time{}, errors.New("maxBytes must be positive")
	}

	var nonceBytes [8]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return "", time.Time{}, fmt.Errorf("generate nonce: %w", err)
	}

	expiresAt := s.currentTime().UTC().Add(s.ttl).Truncate(time.Second)
	payload := signedAttachmentPayload{
		ChatID:   chatID,
		MsgID:    msgID,
		Exp:      expiresAt.Unix(),
		Category: category,
		MaxBytes: maxBytes,
		Subject:  truncateRunes(strings.TrimSpace(subject), 120),
		Nonce:    hex.EncodeToString(nonceBytes[:]),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("marshal signed payload: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	sig := s.computeMAC(payloadB64)
	token := payloadB64 + "." + base64.RawURLEncoding.EncodeToString(sig)
	return base + attachmentSignedPath + "?token=" + url.QueryEscape(token), expiresAt, nil
}

// Verify checks the HMAC signature, structure, and expiration of token.
func (s *AttachmentURLSigner) Verify(token string) (signedAttachmentPayload, error) {
	if s == nil {
		return signedAttachmentPayload{}, errors.New("signed attachment downloads are disabled")
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > maxSignedTokenLen {
		return signedAttachmentPayload{}, errors.New("invalid signed token")
	}
	dot := strings.IndexByte(token, '.')
	if dot <= 0 || dot == len(token)-1 || strings.IndexByte(token[dot+1:], '.') != -1 {
		return signedAttachmentPayload{}, errors.New("malformed signed token")
	}
	payloadB64 := token[:dot]
	sigB64 := token[dot+1:]

	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || len(gotSig) != sha256.Size {
		return signedAttachmentPayload{}, errors.New("invalid token signature encoding")
	}
	wantSig := s.computeMAC(payloadB64)
	if !hmac.Equal(gotSig, wantSig) {
		return signedAttachmentPayload{}, errors.New("invalid token signature")
	}

	raw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return signedAttachmentPayload{}, errors.New("invalid token payload encoding")
	}
	var payload signedAttachmentPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return signedAttachmentPayload{}, errors.New("invalid token payload")
	}
	if payload.ChatID <= 0 || payload.MsgID <= 0 || payload.MsgID > math.MaxInt32 {
		return signedAttachmentPayload{}, errors.New("invalid attachment target in token")
	}
	if payload.Category != "image" && payload.Category != "text" {
		return signedAttachmentPayload{}, errors.New("unsupported attachment category in token")
	}
	if payload.MaxBytes <= 0 {
		return signedAttachmentPayload{}, errors.New("invalid size cap in token")
	}
	nowUnix := s.currentTime().UTC().Unix()
	if nowUnix > payload.Exp {
		return signedAttachmentPayload{}, errors.New("signed link expired")
	}
	maxFuture := nowUnix + int64((maxAttachmentSignedTTL + signedURLClockSkewAllowance).Seconds())
	if payload.Exp > maxFuture {
		return signedAttachmentPayload{}, errors.New("invalid token expiration")
	}
	return payload, nil
}

func (s *AttachmentURLSigner) computeMAC(payloadB64 string) []byte {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payloadB64))
	return mac.Sum(nil)
}

// NewAttachmentDownloadHandler serves short-lived HMAC-signed attachment downloads at GET/HEAD /mcp/attachment.
// All downloads are re-validated against the indexed chat store, attachment classifier, size caps,
// and magic-byte/UTF-8 checks, and served with strict anti-XSS headers.
func NewAttachmentDownloadHandler(deps Dependencies, signer *AttachmentURLSigner, trustProxy bool) http.Handler {
	opts := normalizeOptions(deps.Options)
	auditLogger := deps.Audit
	if auditLogger == nil {
		auditLogger = audit.New(io.Discard)
	}
	failLimiter := oauth.NewIPRateLimiter(20, 20.0/60.0)
	rateLimitAuditGate := oauth.NewIPRateLimiter(1, 1.0/60.0)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		setAttachmentSecurityHeaders(w)

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeAttachmentJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		clientIP := oauth.ClientIP(r, trustProxy)
		if limited, retryAfter := failLimiter.IsLimited(clientIP); limited {
			if ok, _ := rateLimitAuditGate.Allow(clientIP); ok {
				auditLogger.Log(audit.WithRequestMeta(r.Context(), audit.RequestMeta{
					AuthType:   "signed-url",
					RemoteAddr: clientIP,
				}), audit.Event{
					Tool:       "get_attachment_download",
					Path:       r.URL.Path,
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    false,
					Error:      "signed download rate limit exceeded",
				})
			}
			writeTooManyRequests(w, retryAfter)
			return
		}

		token := strings.TrimSpace(r.URL.Query().Get("token"))
		if token == "" {
			if allowed, retryAfter := failLimiter.Allow(clientIP); !allowed {
				writeTooManyRequests(w, retryAfter)
				return
			}
			writeAttachmentJSONError(w, http.StatusBadRequest, "missing token parameter")
			return
		}

		payload, err := signer.Verify(token)
		if err != nil {
			if allowed, retryAfter := failLimiter.Allow(clientIP); !allowed {
				if ok, _ := rateLimitAuditGate.Allow(clientIP); ok {
					auditLogger.Log(audit.WithRequestMeta(r.Context(), audit.RequestMeta{
						AuthType:   "signed-url",
						RemoteAddr: clientIP,
					}), audit.Event{
						Tool:       "get_attachment_download",
						Path:       r.URL.Path,
						DurationMS: time.Since(start).Milliseconds(),
						Allowed:    false,
						Error:      "signed download rate limit exceeded",
					})
				}
				writeTooManyRequests(w, retryAfter)
				return
			}
			auditLogger.Log(audit.WithRequestMeta(r.Context(), audit.RequestMeta{
				AuthType:   "signed-url",
				RemoteAddr: clientIP,
			}), audit.Event{
				Tool:       "get_attachment_download",
				Path:       r.URL.Path,
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			writeAttachmentJSONError(w, http.StatusForbidden, err.Error())
			return
		}

		ctx := audit.WithRequestMeta(r.Context(), audit.RequestMeta{
			ClientID:   payload.Subject,
			AuthType:   "signed-url",
			RemoteAddr: clientIP,
		})

		if deps.Store == nil || deps.Attachments == nil {
			auditLogger.Log(ctx, audit.Event{
				Tool:       "get_attachment_download",
				Path:       r.URL.Path,
				ChatIDs:    []int64{payload.ChatID},
				MessageIDs: []int{payload.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      "attachment service unavailable",
			})
			writeAttachmentJSONError(w, http.StatusServiceUnavailable, "attachment service unavailable")
			return
		}

		chat, err := deps.Store.GetIndexChat(ctx, payload.ChatID)
		if err != nil {
			auditLogger.Log(ctx, audit.Event{
				Tool:       "get_attachment_download",
				Path:       r.URL.Path,
				ChatIDs:    []int64{payload.ChatID},
				MessageIDs: []int{payload.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      err.Error(),
			})
			writeAttachmentJSONError(w, http.StatusInternalServerError, "failed to verify chat")
			return
		}
		if chat == nil {
			auditLogger.Log(ctx, audit.Event{
				Tool:       "get_attachment_download",
				Path:       r.URL.Path,
				ChatIDs:    []int64{payload.ChatID},
				MessageIDs: []int{payload.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      "chat is no longer indexed",
			})
			writeAttachmentJSONError(w, http.StatusForbidden, "chat is not indexed")
			return
		}

		meta, err := deps.Attachments.Inspect(ctx, payload.ChatID, payload.MsgID)
		if err != nil || meta == nil {
			errMsg := "attachment not found"
			if err != nil {
				errMsg = err.Error()
			}
			auditLogger.Log(ctx, audit.Event{
				Tool:       "get_attachment_download",
				Path:       r.URL.Path,
				ChatIDs:    []int64{payload.ChatID},
				MessageIDs: []int{payload.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      errMsg,
			})
			writeAttachmentJSONError(w, http.StatusNotFound, "attachment not found")
			return
		}

		category, rejectReason, _ := classifyAttachment(meta, opts.MaxImageBytes, opts.MaxTextBytes)
		if rejectReason != "" || category != payload.Category {
			errMsg := rejectReason
			if errMsg == "" {
				errMsg = fmt.Sprintf("attachment category changed (expected %s, got %s)", payload.Category, category)
			}
			auditLogger.Log(ctx, audit.Event{
				Tool:       "get_attachment_download",
				Path:       r.URL.Path,
				ChatIDs:    []int64{payload.ChatID},
				MessageIDs: []int{payload.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      errMsg,
			})
			writeAttachmentJSONError(w, http.StatusForbidden, errMsg)
			return
		}

		maxBytes := opts.MaxImageBytes
		if category == "text" {
			maxBytes = opts.MaxTextBytes
		}
		if payload.MaxBytes < maxBytes {
			maxBytes = payload.MaxBytes
		}

		data, _, dlName, err := deps.Attachments.Download(ctx, payload.ChatID, payload.MsgID, maxBytes)
		if err != nil {
			status := http.StatusBadGateway
			msg := "failed to download attachment"
			if errors.Is(err, utils.ErrMediaTooLarge) {
				status = http.StatusRequestEntityTooLarge
				msg = "attachment exceeds maximum size limit"
			}
			auditLogger.Log(ctx, audit.Event{
				Tool:       "get_attachment_download",
				Path:       r.URL.Path,
				ChatIDs:    []int64{payload.ChatID},
				MessageIDs: []int{payload.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    true,
				Error:      err.Error(),
			})
			writeAttachmentJSONError(w, status, msg)
			return
		}
		if int64(len(data)) > maxBytes {
			auditLogger.Log(ctx, audit.Event{
				Tool:       "get_attachment_download",
				Path:       r.URL.Path,
				ChatIDs:    []int64{payload.ChatID},
				MessageIDs: []int{payload.MsgID},
				DurationMS: time.Since(start).Milliseconds(),
				Allowed:    false,
				Error:      "attachment exceeds maximum size limit",
			})
			writeAttachmentJSONError(w, http.StatusRequestEntityTooLarge, "attachment exceeds maximum size limit")
			return
		}

		fileName := meta.FileName
		if fileName == "" && dlName != "" {
			fileName = dlName
		}

		var contentType string
		var disposition string
		switch category {
		case "image":
			detectedMIME := sniffStaticImageMIME(data)
			if detectedMIME == "" {
				auditLogger.Log(ctx, audit.Event{
					Tool:       "get_attachment_download",
					Path:       r.URL.Path,
					ChatIDs:    []int64{payload.ChatID},
					MessageIDs: []int{payload.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    false,
					Error:      "attachment content is not a supported static raster image",
				})
				writeAttachmentJSONError(w, http.StatusForbidden, "attachment content is not a supported static raster image")
				return
			}
			if meta.IsPhoto {
				fileName = alignPhotoExtension(fileName, detectedMIME)
			}
			contentType = detectedMIME
			disposition = formatContentDisposition("inline", fileName, "attachment.jpg")

		case "text":
			if bytes.IndexByte(data, 0) != -1 || !utf8.Valid(data) {
				auditLogger.Log(ctx, audit.Event{
					Tool:       "get_attachment_download",
					Path:       r.URL.Path,
					ChatIDs:    []int64{payload.ChatID},
					MessageIDs: []int{payload.MsgID},
					DurationMS: time.Since(start).Milliseconds(),
					Allowed:    false,
					Error:      "attachment content is binary or not valid UTF-8 text",
				})
				writeAttachmentJSONError(w, http.StatusForbidden, "attachment content is binary or not valid UTF-8 text")
				return
			}
			// Always serve text attachments as text/plain + attachment so HTML/SVG payloads
			// can never execute scripts on the MCP/OAuth origin.
			contentType = "text/plain; charset=utf-8"
			disposition = formatContentDisposition("attachment", fileName, "attachment.txt")
		}

		auditLogger.Log(ctx, audit.Event{
			Tool:       "get_attachment_download",
			Path:       r.URL.Path,
			ChatIDs:    []int64{payload.ChatID},
			MessageIDs: []int{payload.MsgID},
			DurationMS: time.Since(start).Milliseconds(),
			Allowed:    true,
		})

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	})
}

func setAttachmentSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func writeAttachmentJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func formatContentDisposition(dispType, rawName, fallback string) string {
	clean := sanitizeDownloadFilename(rawName)
	if clean == "" {
		clean = fallback
	}
	asciiFallback := toASCIIFilename(clean, fallback)
	encoded := url.PathEscape(clean)
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, dispType, asciiFallback, encoded)
}

func sanitizeDownloadFilename(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	// Strip any directory separators to keep basename only.
	if idx := strings.LastIndexAny(raw, `/\`); idx != -1 {
		raw = raw[idx+1:]
	}
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' || r == ';' || r == '/' {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(strings.Trim(b.String(), "."))
	return truncateRunes(out, 128)
}

func toASCIIFilename(name, fallback string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && r != ';' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.TrimSpace(strings.Trim(b.String(), "_"))
	if out == "" {
		return fallback
	}
	return out
}
