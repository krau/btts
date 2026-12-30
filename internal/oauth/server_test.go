package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/krau/btts/internal/audit"
)

func pkcePair(verifier string) (string, string) {
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func runOAuthFlow(t *testing.T, ts *httptest.Server, password string, redirectURI string, resource string) (clientID string, tok tokenResponse) {
	t.Helper()
	if resource == "" {
		resource = ts.URL + "/mcp"
	}
	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Dynamic Client Registration (RFC 7591).
	regBody, _ := json.Marshal(map[string]any{
		"client_name":                "Test MCP Client",
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "none",
	})
	resp, err := httpClient.Post(ts.URL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register status=%d, want 201", resp.StatusCode)
	}
	var reg registerResponse
	if err := json.NewDecoder(resp.Body).Decode(&reg); err != nil {
		t.Fatalf("decode register: %v", err)
	}

	// 2. Authorization GET (fetches CSRF cookie).
	verifier, challenge := pkcePair("abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	authQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"xyz123"},
		"scope":                 {DefaultScope},
		"resource":              {resource},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	getResp, err := httpClient.Get(ts.URL + "/oauth/authorize?" + authQ.Encode())
	if err != nil {
		t.Fatalf("authorize GET: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("authorize GET status=%d, want 200", getResp.StatusCode)
	}
	if getResp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing X-Frame-Options DENY")
	}
	var csrfCookie *http.Cookie
	for _, c := range getResp.Cookies() {
		if c.Name == csrfCookieName {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || csrfCookie.Value == "" {
		t.Fatal("missing CSRF cookie")
	}

	// 3. Authorization POST (approve with password/key).
	form := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"xyz123"},
		"scope":                 {DefaultScope},
		"resource":              {resource},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf_token":            {csrfCookie.Value},
		"password":              {password},
		"decision":              {"approve"},
	}
	postReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.AddCookie(csrfCookie)
	postResp, err := httpClient.Do(postReq)
	if err != nil {
		t.Fatalf("authorize POST: %v", err)
	}
	defer postResp.Body.Close()
	if postResp.StatusCode != http.StatusFound {
		t.Fatalf("authorize POST status=%d, want 302", postResp.StatusCode)
	}
	loc, err := url.Parse(postResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "xyz123" || loc.Query().Get("iss") == "" {
		t.Fatalf("unexpected callback params: %s", loc.RawQuery)
	}

	// 4. Token exchange with PKCE verifier.
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {reg.ClientID},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resource},
	}
	tokResp, err := httpClient.PostForm(ts.URL+"/oauth/token", tokForm)
	if err != nil {
		t.Fatalf("token exchange: %v", err)
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("token status=%d, want 200", tokResp.StatusCode)
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&tok); err != nil {
		t.Fatalf("decode token: %v", err)
	}
	return reg.ClientID, tok
}

func TestOAuthDiscoveryAndScopedFlow(t *testing.T) {
	var auditBuf bytes.Buffer
	scopedChats := []int64{1001, 1002}
	keyAlive := true

	srv, err := New(Config{
		AdminPassword: "admin-super-secret",
		SigningSecret: "signing-secret-for-tests",
		CredentialVerifier: func(_ context.Context, secret string) (Grant, bool) {
			if secret == "scoped-sub-key" && keyAlive {
				return Grant{
					Subject:        "apikey:42:group-reader",
					Master:         false,
					APIKeyID:       42,
					AllowedChatIDs: scopedChats,
				}, true
			}
			return Grant{}, false
		},
		RefreshGrantResolver: func(_ context.Context, g Grant) (Grant, bool) {
			if g.APIKeyID == 42 {
				if !keyAlive {
					return Grant{}, false
				}
				g.AllowedChatIDs = scopedChats
				return g, true
			}
			return g, true
		},
		RefreshRotationLeeway: 2 * time.Minute,
		Audit:                 audit.New(&auditBuf),
	})
	if err != nil {
		t.Fatalf("oauth.New: %v", err)
	}

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Verify RFC 9728 metadata.
	resp, err := http.Get(ts.URL + "/.well-known/oauth-protected-resource/mcp")
	if err != nil {
		t.Fatalf("protected resource metadata: %v", err)
	}
	var prm protectedResourceMetadata
	if err := json.NewDecoder(resp.Body).Decode(&prm); err != nil {
		t.Fatalf("decode prm: %v", err)
	}
	resp.Body.Close()
	if prm.Resource != ts.URL+"/mcp" || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != ts.URL {
		t.Fatalf("unexpected RFC 9728 metadata: %+v", prm)
	}

	// Verify RFC 8414 metadata.
	resp, err = http.Get(ts.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatalf("auth server metadata: %v", err)
	}
	var asm authServerMetadata
	if err := json.NewDecoder(resp.Body).Decode(&asm); err != nil {
		t.Fatalf("decode asm: %v", err)
	}
	resp.Body.Close()
	if asm.Issuer != ts.URL || asm.AuthorizationEndpoint != ts.URL+"/oauth/authorize" || asm.TokenEndpoint != ts.URL+"/oauth/token" || asm.RegistrationEndpoint != ts.URL+"/oauth/register" {
		t.Fatalf("unexpected RFC 8414 metadata: %+v", asm)
	}

	// Run full flow using scoped sub-API key.
	clientID, tok := runOAuthFlow(t, ts, "scoped-sub-key", "http://127.0.0.1:9999/cb", "")
	req := httptest.NewRequest(http.MethodPost, ts.URL+"/mcp", nil)
	vt, ok := srv.VerifyAccessTokenForRequest(req, tok.AccessToken)
	if !ok {
		t.Fatal("expected valid OAuth access token")
	}
	if vt.ClientID != clientID || vt.Grant.Master || vt.Grant.APIKeyID != 42 || !slices.Equal(vt.Grant.AllowedChatIDs, []int64{1001, 1002}) {
		t.Fatalf("unexpected verified token claims: %+v", vt)
	}

	// Update allowed chats and refresh token: refreshed token must carry updated chats.
	scopedChats = []int64{1001}
	refResp, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {tok.RefreshToken},
	})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if refResp.StatusCode != http.StatusOK {
		t.Fatalf("refresh status=%d, want 200", refResp.StatusCode)
	}
	var tok2 tokenResponse
	_ = json.NewDecoder(refResp.Body).Decode(&tok2)
	refResp.Body.Close()
	vt2, ok := srv.VerifyAccessTokenForRequest(req, tok2.AccessToken)
	if !ok || !slices.Equal(vt2.Grant.AllowedChatIDs, []int64{1001}) {
		t.Fatalf("refreshed token did not pick up updated chat scope: %+v", vt2)
	}

	// Idempotent replay of previous refresh token within leeway succeeds without revoking family.
	graceResp, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {tok.RefreshToken},
	})
	if err != nil {
		t.Fatalf("grace replay: %v", err)
	}
	graceResp.Body.Close()
	if graceResp.StatusCode != http.StatusOK {
		t.Fatalf("grace replay status=%d, want 200", graceResp.StatusCode)
	}

	// Revoke underlying sub-API key: refresh must now fail.
	keyAlive = false
	revResp, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {tok2.RefreshToken},
	})
	if err != nil {
		t.Fatalf("revoked refresh: %v", err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("revoked key refresh status=%d, want 400", revResp.StatusCode)
	}

	// Ensure audit log never leaks secret values.
	if strings.Contains(auditBuf.String(), "scoped-sub-key") || strings.Contains(auditBuf.String(), "admin-super-secret") {
		t.Fatalf("audit log leaked credential: %s", auditBuf.String())
	}
}

func TestOAuthStrictRotationReuseDetectionAndPersistence(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "oauth_state.json")

	const publicURL = "https://btts.example.com"
	srv1, err := New(Config{
		PublicURL:             publicURL,
		AdminPassword:         "secret-pass",
		SigningSecret:         "fixed-signing-key",
		StateFile:             statePath,
		RefreshRotationLeeway: 0, // strict single-use rotation
	})
	if err != nil {
		t.Fatalf("oauth.New: %v", err)
	}
	mux1 := http.NewServeMux()
	srv1.RegisterRoutes(mux1)
	ts1 := httptest.NewServer(mux1)

	clientID, tok1 := runOAuthFlow(t, ts1, "secret-pass", "http://localhost:1234/cb", publicURL+"/mcp")
	ts1.Close()

	// Check persisted file permissions (0600).
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state file perm=%o, want 0600", perm)
	}

	// Restart server with same state file and signing secret.
	srv2, err := New(Config{
		PublicURL:             publicURL,
		AdminPassword:         "secret-pass",
		SigningSecret:         "fixed-signing-key",
		StateFile:             statePath,
		RefreshRotationLeeway: 0,
	})
	if err != nil {
		t.Fatalf("oauth.New reload: %v", err)
	}
	mux2 := http.NewServeMux()
	srv2.RegisterRoutes(mux2)
	ts2 := httptest.NewServer(mux2)
	defer ts2.Close()

	// First rotation succeeds.
	r1, err := http.PostForm(ts2.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {tok1.RefreshToken},
	})
	if err != nil || r1.StatusCode != http.StatusOK {
		t.Fatalf("first refresh after reload failed: err=%v status=%v", err, r1)
	}
	var tok2 tokenResponse
	_ = json.NewDecoder(r1.Body).Decode(&tok2)
	r1.Body.Close()

	// Replay of tok1 must fail AND revoke the entire family (so tok2 fails too).
	replay, _ := http.PostForm(ts2.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {tok1.RefreshToken},
	})
	replay.Body.Close()
	if replay.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed refresh status=%d, want 400", replay.StatusCode)
	}

	afterRevoke, _ := http.PostForm(ts2.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {tok2.RefreshToken},
	})
	afterRevoke.Body.Close()
	if afterRevoke.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected family revocation to reject tok2, got status=%d", afterRevoke.StatusCode)
	}
}

func TestOAuthHardeningScopesRateLimitPersistenceAndRFC(t *testing.T) {
	// 1. Reject empty hostname in PublicURL and redirect URI.
	if _, err := New(Config{PublicURL: "https://:443", AdminPassword: "pw"}); err == nil {
		t.Fatal("expected error for empty hostname in PublicURL")
	}
	if err := validateRedirectURI("https://:443/cb"); err == nil {
		t.Fatal("expected error for empty hostname in redirect_uri")
	}

	// 2. X-Forwarded-For uses rightmost valid IP only from trusted proxy peer;
	// untrusted public peer cannot spoof CF-Connecting-IP or X-Forwarded-For.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.9")
	if got := ClientIP(req, true); got != "203.0.113.9" {
		t.Fatalf("ClientIP rightmost XFF=%q, want 203.0.113.9", got)
	}
	untrustedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	untrustedReq.RemoteAddr = "198.51.100.55:54321"
	untrustedReq.Header.Set("CF-Connecting-IP", "203.0.113.88")
	untrustedReq.Header.Set("X-Forwarded-For", "203.0.113.99")
	if got := ClientIP(untrustedReq, true); got != "198.51.100.55" {
		t.Fatalf("untrusted peer spoofed ClientIP: got %q, want 198.51.100.55", got)
	}

	lim := NewIPRateLimiter(2, 1.0/60.0)
	if ok, _ := lim.Allow("2001:db8:abcd:0001::1"); !ok {
		t.Fatal("first ipv6 allow failed")
	}
	if ok, _ := lim.Allow("2001:db8:abcd:0001::2"); !ok {
		t.Fatal("second ipv6 allow failed")
	}
	if limited, wait := lim.IsLimited("2001:db8:abcd:0001::ffff"); !limited || RetryAfterSeconds(wait) < 1 {
		t.Fatalf("expected /64 sibling IPv6 to be limited, limited=%v wait=%v", limited, wait)
	}
	if got := RetryAfterSeconds(1200 * time.Millisecond); got != 2 {
		t.Fatalf("RetryAfterSeconds(1.2s)=%d, want 2", got)
	}

	// 3. Scope validation, confidential DCR client_secret_expires_at, and 401 Basic WWW-Authenticate.
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	if err := os.WriteFile(stateFile, []byte(`{"version":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		AdminPassword: "pw",
		SigningSecret: "sig",
		StateFile:     stateFile,
	})
	if err != nil {
		t.Fatalf("oauth.New: %v", err)
	}
	info, _ := os.Stat(stateFile)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected loadState to tighten perm to 0600, got %o", info.Mode().Perm())
	}

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Confidential DCR must return client_secret_expires_at: 0.
	regBody, _ := json.Marshal(map[string]any{
		"client_name":                "ConfClient",
		"redirect_uris":              []string{"http://127.0.0.1:8888/cb"},
		"token_endpoint_auth_method": "client_secret_basic",
	})
	regResp, err := http.Post(ts.URL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil || regResp.StatusCode != http.StatusCreated {
		t.Fatalf("confidential register failed: err=%v resp=%v", err, regResp)
	}
	var regMap map[string]any
	_ = json.NewDecoder(regResp.Body).Decode(&regMap)
	regResp.Body.Close()
	if exp, ok := regMap["client_secret_expires_at"]; !ok || exp.(float64) != 0 {
		t.Fatalf("expected client_secret_expires_at=0 in DCR response, got %+v", regMap)
	}
	cid := regMap["client_id"].(string)

	// Invalid scope on /oauth/authorize must redirect with error=invalid_scope.
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	badScopeResp, err := noRedir.Get(ts.URL + "/oauth/authorize?" + url.Values{
		"response_type": {"code"},
		"client_id":     {cid},
		"redirect_uri":  {"http://127.0.0.1:8888/cb"},
		"scope":         {"mcp:read admin:write"},
	}.Encode())
	if err != nil || badScopeResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 invalid_scope, got err=%v resp=%v", err, badScopeResp)
	}
	badScopeResp.Body.Close()
	loc, _ := url.Parse(badScopeResp.Header.Get("Location"))
	if loc.Query().Get("error") != "invalid_scope" {
		t.Fatalf("expected error=invalid_scope, got %s", loc.RawQuery)
	}

	// Failed HTTP Basic auth on /oauth/token must set WWW-Authenticate: Basic.
	tokReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/oauth/token", strings.NewReader("grant_type=authorization_code&code=bad"))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokReq.SetBasicAuth(cid, "wrong-secret")
	tokResp, err := http.DefaultClient.Do(tokReq)
	if err != nil {
		t.Fatalf("token request: %v", err)
	}
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(tokResp.Header.Get("WWW-Authenticate"), "Basic ") {
		t.Fatalf("expected 401 with Basic WWW-Authenticate, got status=%d header=%q", tokResp.StatusCode, tokResp.Header.Get("WWW-Authenticate"))
	}

	// Persistence error during DCR must roll back in-memory client and return 500
	// (using a directory path as stateFile fails deterministically even as root).
	blockerDir := filepath.Join(dir, "not-a-regular-file")
	if err := os.MkdirAll(blockerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	srv.stateFile = blockerDir
	clientsBefore := len(srv.clients)
	srv.mu.Unlock()

	failRegResp, err := http.Post(ts.URL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("fail register: %v", err)
	}
	failRegResp.Body.Close()
	if failRegResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on persist failure, got %d", failRegResp.StatusCode)
	}
	srv.mu.Lock()
	clientsAfter := len(srv.clients)
	srv.mu.Unlock()
	if clientsAfter != clientsBefore {
		t.Fatalf("expected rollback on persist failure: before=%d after=%d", clientsBefore, clientsAfter)
	}
}

func TestOAuthKeyedFingerprintEmptyRejectionAndAbsoluteSessionTTL(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	srv, err := New(Config{
		PublicURL:             "https://btts.example.com",
		AdminPassword:         "my-admin-pass",
		SigningSecret:         "independent-signing-secret",
		RefreshTokenTTL:       2 * time.Hour,
		MaxSessionTTL:         5 * time.Hour,
		RefreshRotationLeeway: 0,
	})
	if err != nil {
		t.Fatalf("oauth.New: %v", err)
	}
	srv.now = func() time.Time { return now }

	// Keyed fingerprint must NOT equal plain sha256(password)[:16].
	rawSum := sha256.Sum256([]byte("my-admin-pass"))
	if srv.adminPasswordFP == hex.EncodeToString(rawSum[:16]) {
		t.Fatal("admin fingerprint must be keyed HMAC, not plain sha256")
	}
	// Empty fingerprint admin grant must be rejected.
	if _, ok := srv.RevalidateAdminGrant(Grant{Subject: "admin", Master: true}); ok {
		t.Fatal("empty fingerprint admin grant must be rejected")
	}

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	clientID, tok := runOAuthFlow(t, ts, "my-admin-pass", "http://127.0.0.1:9998/cb", "https://btts.example.com/mcp")

	// Advance +1h30m: refresh succeeds (within 5h absolute cap).
	now = now.Add(90 * time.Minute)
	r1, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {tok.RefreshToken},
	})
	if err != nil || r1.StatusCode != http.StatusOK {
		t.Fatalf("refresh at +1.5h failed: err=%v resp=%v", err, r1)
	}
	var tok2 tokenResponse
	_ = json.NewDecoder(r1.Body).Decode(&tok2)
	r1.Body.Close()

	// Advance to +5h01m (past MaxSessionTTL): refresh must fail even though sliding TTL would still be valid.
	now = now.Add(3*time.Hour + 31*time.Minute)
	r2, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {tok2.RefreshToken},
	})
	if err != nil {
		t.Fatalf("refresh past cap: %v", err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 past MaxSessionTTL, got %d", r2.StatusCode)
	}
}
