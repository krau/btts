package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/krau/btts/config"
	"github.com/krau/btts/database"
	"gorm.io/gorm"
)

func TestSwaggerDocsGatedByConfigAndMasterAuth(t *testing.T) {
	old := config.C
	t.Cleanup(func() { config.C = old })

	// 1. Default (EnableDocs=false): /docs/* must not be exposed.
	config.C.Api.Key = "master-secret"
	config.C.Api.EnableDocs = false
	app := NewApp()
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/docs/index.html", nil))
	if err != nil {
		t.Fatalf("test request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("expected /docs/index.html to be disabled by default, got 200")
	}

	// 2. EnableDocs=true with Api.Key set: unauthenticated request must be 401.
	config.C.Api.EnableDocs = true
	app = NewApp()
	resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/docs/index.html", nil))
	if err != nil {
		t.Fatalf("test request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /docs/index.html, got %d", resp.StatusCode)
	}

	// 3. EnableDocs=true with master Bearer token: allowed (200).
	req := httptest.NewRequest(http.MethodGet, "/docs/index.html", nil)
	req.Header.Set("Authorization", "Bearer master-secret")
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("test request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for master /docs/index.html, got %d", resp.StatusCode)
	}
}

func TestNewMuxHandlerPropagatesRequestCancellationToFiber(t *testing.T) {
	old := config.C
	t.Cleanup(func() { config.C = old })
	config.C.Api.Key = ""

	app := NewApp()
	canceled := make(chan bool, 1)
	started := make(chan struct{})
	app.Get("/test-cancel", func(c fiber.Ctx) error {
		close(started)
		select {
		case <-c.Context().Done():
			canceled <- true
		case <-time.After(2 * time.Second):
			canceled <- false
		}
		return c.SendStatus(http.StatusOK)
	})

	ts := httptest.NewServer(NewMuxHandler(app, nil))
	defer ts.Close()

	reqCtx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/test-cancel", nil)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()

	<-started
	cancel()

	if !<-canceled {
		t.Fatal("Fiber handler c.Context() did not observe net/http request cancellation")
	}
}

func TestAPIAuthFailureRateLimitingAndIPv6Normalization(t *testing.T) {
	old := config.C
	oldLookup := lookupApiKeyByHash
	t.Cleanup(func() {
		config.C = old
		lookupApiKeyByHash = oldLookup
	})
	lookupApiKeyByHash = func(context.Context, string) (*database.ApiKey, error) {
		return nil, gorm.ErrRecordNotFound
	}
	config.C.Api.Key = "master-secret"
	config.C.Api.EnableDocs = true

	app := NewApp()
	ts := httptest.NewServer(NewMuxHandler(app, nil))
	defer ts.Close()

	// Exhaust the 20-burst auth-failure bucket across sibling IPv6 /64 addresses
	// with spoofed leftmost X-Forwarded-For values (rightmost valid IP must be used).
	for i := range 20 {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/docs/index.html", nil)
		req.Header.Set("Authorization", "Bearer wrong-guess")
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d, 2001:db8:cafe:1234::%x", (i%8)+1, i+1))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status=%d, want 401", i, resp.StatusCode)
		}
	}

	// Now even a VALID master key from the same /64 must be blocked with 429 + Retry-After.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/docs/index.html", nil)
	req.Header.Set("Authorization", "Bearer master-secret")
	req.Header.Set("X-Forwarded-For", "2001:db8:cafe:1234::ffff")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("blocked attempt: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after exhausting auth failure bucket, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 response")
	}

	// A different IP with valid master key is unaffected.
	okReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/docs/index.html", nil)
	okReq.Header.Set("Authorization", "Bearer master-secret")
	okReq.Header.Set("X-Forwarded-For", "203.0.113.77")
	okResp, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatalf("valid ip request: %v", err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for clean IP with valid key, got %d", okResp.StatusCode)
	}
}
