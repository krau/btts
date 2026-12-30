package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"
)

func TestLoggerWritesStructuredJSON(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf)

	ctx := WithRequestMeta(context.Background(), RequestMeta{
		ClientID:   "apikey:7:reader",
		AuthType:   "bearer-apikey",
		RemoteAddr: "203.0.113.10",
	})
	count := 3
	l.Log(ctx, Event{
		Tool:        "search_messages",
		ChatIDs:     []int64{100, 200},
		Query:       strings.Repeat("a", maxAuditFieldBytes+50),
		MessageIDs:  []int{10, 11},
		ResultCount: &count,
		DurationMS:  15,
		Allowed:     true,
		Truncated:   true,
	})

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal audit record: %v\nraw: %s", err, buf.String())
	}
	if rec["tool"] != "search_messages" {
		t.Fatalf("tool=%v", rec["tool"])
	}
	if rec["client_id"] != "apikey:7:reader" || rec["auth_type"] != "bearer-apikey" || rec["remote_addr"] != "203.0.113.10" {
		t.Fatalf("unexpected identity fields: %+v", rec)
	}
	if rec["allowed"] != true || rec["truncated"] != true {
		t.Fatalf("unexpected flags: %+v", rec)
	}
	q, _ := rec["query"].(string)
	if !strings.HasSuffix(q, "...[truncated]") {
		t.Fatalf("expected truncated query, got len=%d", len(q))
	}
}

func TestNewFromPathSecurity(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "nested", "audit.jsonl")

	l, closeFn, err := NewFromPath(logPath)
	if err != nil {
		t.Fatalf("NewFromPath failed: %v", err)
	}
	l.Log(context.Background(), Event{Tool: "list_chats", Allowed: true})
	if err := closeFn(); err != nil {
		t.Fatalf("close audit log: %v", err)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatalf("stat log: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("got perm %o, want 0600", perm)
		}
	}

	if _, _, err := NewFromPath(dir); err == nil {
		t.Fatal("expected error for directory path")
	}

	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "link.jsonl")
		if err := os.Symlink(logPath, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, _, err := NewFromPath(link); err == nil {
			t.Fatal("expected error for symlink audit path")
		}

		fifoPath := filepath.Join(dir, "pipe.jsonl")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		if _, _, err := NewFromPath(fifoPath); err == nil {
			t.Fatal("expected error for FIFO audit path without blocking")
		}
	}
}

func TestClampFieldUTF8AndByteCap(t *testing.T) {
	input := strings.Repeat("中文", 40) // 240 bytes
	for _, limit := range []int{5, 14, 20, 31, 64} {
		got := clampField(input, limit)
		if len(got) > limit {
			t.Fatalf("limit=%d: len(got)=%d exceeds limit (%q)", limit, len(got), got)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("limit=%d: invalid UTF-8 output %q", limit, got)
		}
	}
}

func TestAuditLogBoundedRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "rot.jsonl")
	l, closeFn, err := newFromPathWithLimits(logPath, 256, 2)
	if err != nil {
		t.Fatalf("newFromPathWithLimits: %v", err)
	}
	defer closeFn()

	for i := range 20 {
		l.Log(context.Background(), Event{
			Tool:    "search_messages",
			Query:   strings.Repeat("q", 80),
			Allowed: i%2 == 0,
		})
	}
	if _, err := os.Stat(logPath + ".1"); err != nil {
		t.Fatalf("expected rotated backup .1: %v", err)
	}
	if _, err := os.Stat(logPath + ".3"); !os.IsNotExist(err) {
		t.Fatalf("expected at most 2 backups, found .3")
	}
}
