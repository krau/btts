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
	"time"
	"unicode/utf8"
)

const (
	maxAuditFieldBytes = 4096
	maxAuditIDs        = 32

	// DefaultMaxFileBytes caps a single audit log file before rotation.
	DefaultMaxFileBytes int64 = 50 << 20
	// DefaultMaxBackups caps how many rotated backups are retained on disk.
	DefaultMaxBackups = 5

	truncSuffix = "...[truncated]"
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

type rotatingFileWriter struct {
	mu               sync.Mutex
	path             string
	maxBytes         int64
	maxBackups       int
	file             *os.File
	size             int64
	closed           bool
	nextRotateRetry  time.Time
}

func newRotatingFileWriter(path string, maxBytes int64, maxBackups int) (*rotatingFileWriter, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFileBytes
	}
	if maxBackups < 0 {
		maxBackups = 0
	}
	f, size, err := openSafeRegularAppend(path)
	if err != nil {
		return nil, err
	}
	return &rotatingFileWriter{
		path:       path,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
		file:       f,
		size:       size,
	}, nil
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		f, size, err := openSafeRegularAppend(w.path)
		if err != nil {
			return 0, err
		}
		w.file = f
		w.size = size
	}
	if w.size > 0 && w.size+int64(len(p)) > w.maxBytes && time.Now().After(w.nextRotateRetry) {
		if err := w.rotateLocked(); err != nil {
			// Back off retry on persistent filesystem errors rather than hammering disk on every write.
			w.nextRotateRetry = time.Now().Add(30 * time.Second)
			if w.file == nil {
				return 0, err
			}
		} else {
			w.nextRotateRetry = time.Time{}
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingFileWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	var rotErr error
	if w.maxBackups == 0 {
		if err := os.Remove(w.path); err != nil && !os.IsNotExist(err) {
			rotErr = fmt.Errorf("remove audit log %q: %w", w.path, err)
		}
	} else {
		oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
		if err := os.Remove(oldest); err != nil && !os.IsNotExist(err) {
			rotErr = fmt.Errorf("remove oldest audit backup %q: %w", oldest, err)
		}
		for i := w.maxBackups - 1; i >= 1 && rotErr == nil; i-- {
			src := fmt.Sprintf("%s.%d", w.path, i)
			dst := fmt.Sprintf("%s.%d", w.path, i+1)
			if _, err := os.Lstat(src); err == nil {
				if err := os.Rename(src, dst); err != nil {
					rotErr = fmt.Errorf("rotate audit backup %q -> %q: %w", src, dst, err)
				}
			}
		}
		if rotErr == nil {
			if err := os.Rename(w.path, fmt.Sprintf("%s.1", w.path)); err != nil && !os.IsNotExist(err) {
				rotErr = fmt.Errorf("rotate audit log %q: %w", w.path, err)
			}
		}
	}
	// Always reopen w.path so subsequent writes never hit a nil *os.File even if rename failed.
	f, size, openErr := openSafeRegularAppend(w.path)
	if openErr != nil {
		if rotErr != nil {
			return fmt.Errorf("%w (reopen failed: %v)", rotErr, openErr)
		}
		return openErr
	}
	w.file = f
	w.size = size
	return rotErr
}

func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		return err
	}
	return nil
}

// openSafeRegularAppend validates path and opens a regular file in append mode (0600 on Unix).
// Symlinks, directories, FIFOs, sockets, and device nodes are rejected before and after opening.
func openSafeRegularAppend(filePath string) (*os.File, int64, error) {
	if dir := filepath.Dir(filePath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, 0, fmt.Errorf("create audit log dir %q: %w", dir, err)
		}
	}

	if info, err := os.Lstat(filePath); err == nil {
		if !info.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("audit log path %q must be a regular file", filePath)
		}
	} else if !os.IsNotExist(err) {
		return nil, 0, fmt.Errorf("stat audit log %q: %w", filePath, err)
	}

	f, err := openAppendNoFollow(filePath)
	if err != nil {
		return nil, 0, fmt.Errorf("open audit log %q: %w", filePath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("stat opened audit log %q: %w", filePath, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("audit log path %q must be a regular file", filePath)
	}
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return nil, 0, fmt.Errorf("chmod audit log %q: %w", filePath, err)
		}
	}
	return f, info.Size(), nil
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

// NewFromPath opens path in bounded rotating append mode (refusing non-regular files such as
// symlinks, directories, and FIFOs; 0600 on Unix; expanding ~/) or defaults to os.Stderr when empty.
func NewFromPath(filePath string) (*Logger, func() error, error) {
	return newFromPathWithLimits(filePath, DefaultMaxFileBytes, DefaultMaxBackups)
}

func newFromPathWithLimits(filePath string, maxBytes int64, maxBackups int) (*Logger, func() error, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return New(os.Stderr), func() error { return nil }, nil
	}
	var err error
	filePath, err = expandHome(filePath)
	if err != nil {
		return nil, nil, err
	}
	rw, err := newRotatingFileWriter(filePath, maxBytes, maxBackups)
	if err != nil {
		return nil, nil, err
	}
	return New(rw), rw.Close, nil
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

// clampField truncates s so the returned UTF-8 string never exceeds maxBytes in byte length
// and never splits a multi-byte UTF-8 rune.
func clampField(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncSuffix) {
		return cutUTF8Bytes(s, maxBytes)
	}
	return cutUTF8Bytes(s, maxBytes-len(truncSuffix)) + truncSuffix
}

func cutUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
