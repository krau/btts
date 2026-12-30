package audit

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const (
	maxAuditFieldBytes = 4096
	maxAuditIDs        = 32
)

type contextKey struct{}

// RequestMeta carries caller identity metadata attached to a request context.
type RequestMeta struct {
	ClientID   string
	AuthType   string
	RemoteAddr string
}

// WithRequestMeta returns a child context annotated with caller metadata for audit logging.
func WithRequestMeta(ctx context.Context, meta RequestMeta) context.Context {
	return context.WithValue(ctx, contextKey{}, meta)
}

// RequestMetaFromContext extracts caller metadata from ctx if present.
func RequestMetaFromContext(ctx context.Context) RequestMeta {
	if ctx == nil {
		return RequestMeta{}
	}
	if meta, ok := ctx.Value(contextKey{}).(RequestMeta); ok {
		return meta
	}
	return RequestMeta{}
}

// Event represents a single structured MCP/OAuth audit record.
// Sensitive data (API keys, bearer tokens, passwords, full message bodies) must never be placed here.
type Event struct {
	Tool        string
	ClientID    string
	AuthType    string
	RemoteAddr  string
	Path        string
	ChatIDs     []int64
	Query       string
	MessageIDs  []int
	ResultCount *int
	DurationMS  int64
	Allowed     bool
	Truncated   bool
	Error       string
}

// Logger writes structured JSON audit events.
type Logger struct {
	slog *slog.Logger
}

type reportingWriter struct {
	mu          sync.Mutex
	dst         io.Writer
	fallbackErr io.Writer
	warned      bool
}

func (w *reportingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.dst.Write(p)
	if err != nil && w.fallbackErr != nil && !w.warned {
		w.warned = true
		_, _ = fmt.Fprintf(w.fallbackErr, "btts mcp audit log write error: %v\n", err)
	}
	return n, err
}

// New creates a Logger writing JSON lines to w.
func New(w io.Writer) *Logger {
	var target io.Writer = w
	if w != nil && w != os.Stderr {
		target = &reportingWriter{dst: w, fallbackErr: os.Stderr}
	}
	h := slog.NewJSONHandler(target, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})
	return &Logger{slog: slog.New(h)}
}

// NewFromPath opens path in append mode (0600, refusing symlinks and expanding ~/)
// or defaults to os.Stderr when empty.
func NewFromPath(filePath string) (*Logger, func() error, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return New(os.Stderr), func() error { return nil }, nil
	}
	var err error
	filePath, err = expandHome(filePath)
	if err != nil {
		return nil, nil, err
	}

	if dir := filepath.Dir(filePath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, nil, fmt.Errorf("create audit log dir %q: %w", dir, err)
		}
	}

	if info, err := os.Lstat(filePath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("audit log path %q must not be a symlink", filePath)
		}
		if info.IsDir() {
			return nil, nil, fmt.Errorf("audit log path %q is a directory", filePath)
		}
	} else if !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("stat audit log %q: %w", filePath, err)
	}

	f, err := openAppendNoFollow(filePath)
	if err != nil {
		return nil, nil, fmt.Errorf("open audit log %q: %w", filePath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("stat opened audit log %q: %w", filePath, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("audit log path %q must be a regular file", filePath)
	}
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return nil, nil, fmt.Errorf("chmod audit log %q: %w", filePath, err)
		}
	}
	return New(f), f.Close, nil
}

// Log emits a structured JSON audit log entry with bounded field sizes.
func (l *Logger) Log(ctx context.Context, ev Event) {
	if l == nil || l.slog == nil {
		return
	}
	meta := RequestMetaFromContext(ctx)
	if ev.ClientID == "" {
		ev.ClientID = meta.ClientID
	}
	if ev.AuthType == "" {
		ev.AuthType = meta.AuthType
	}
	if ev.RemoteAddr == "" {
		ev.RemoteAddr = meta.RemoteAddr
	}

	attrs := []any{
		slog.String("tool", ev.Tool),
		slog.Bool("allowed", ev.Allowed),
		slog.Int64("duration_ms", ev.DurationMS),
	}
	if ev.ClientID != "" {
		attrs = append(attrs, slog.String("client_id", clampField(ev.ClientID, 128)))
	}
	if ev.AuthType != "" {
		attrs = append(attrs, slog.String("auth_type", clampField(ev.AuthType, 64)))
	}
	if ev.RemoteAddr != "" {
		attrs = append(attrs, slog.String("remote_addr", clampField(ev.RemoteAddr, 128)))
	}
	if ev.Path != "" {
		attrs = append(attrs, slog.String("path", clampField(ev.Path, maxAuditFieldBytes)))
	}
	if len(ev.ChatIDs) > 0 {
		ids := ev.ChatIDs
		if len(ids) > maxAuditIDs {
			ids = ids[:maxAuditIDs]
		}
		attrs = append(attrs, slog.Any("chat_ids", ids))
	}
	if ev.Query != "" {
		attrs = append(attrs, slog.String("query", clampField(ev.Query, maxAuditFieldBytes)))
	}
	if len(ev.MessageIDs) > 0 {
		ids := ev.MessageIDs
		if len(ids) > maxAuditIDs {
			ids = ids[:maxAuditIDs]
		}
		attrs = append(attrs, slog.Any("message_ids", ids))
	}
	if ev.ResultCount != nil {
		attrs = append(attrs, slog.Int("result_count", *ev.ResultCount))
	}
	if ev.Truncated {
		attrs = append(attrs, slog.Bool("truncated", true))
	}
	if ev.Error != "" {
		attrs = append(attrs, slog.String("error", clampField(ev.Error, maxAuditFieldBytes)))
	}
	l.slog.InfoContext(ctx, "audit", attrs...)
}

func expandHome(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("resolve home directory for %q: %w", p, err)
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

func clampField(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "...[truncated]"
}
