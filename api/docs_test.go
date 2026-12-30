package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/krau/btts/config"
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
