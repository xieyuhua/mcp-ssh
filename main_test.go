package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8090": true,
		"localhost:8090": true,
		"[::1]:8090":     true,
		":8090":          false, // binds all interfaces
		"0.0.0.0:8090":   false,
		"10.0.0.5:8090":  false,
		"192.168.1.1":    false,
	}
	for addr, want := range cases {
		if got := isLoopback(addr); got != want {
			t.Errorf("isLoopback(%q)=%v want %v", addr, got, want)
		}
	}
}

func TestResolveConfigPath(t *testing.T) {
	// Absolute paths are returned unchanged.
	if got := resolveConfigPath("E:/abs/hosts.json"); got != "E:/abs/hosts.json" {
		t.Errorf("absolute path changed: %q", got)
	}
	// Empty stays empty.
	if got := resolveConfigPath(""); got != "" {
		t.Errorf("empty path changed: %q", got)
	}
	// A relative name that does not exist next to the test binary falls back
	// to the input unchanged.
	if got := resolveConfigPath("definitely-not-here.json"); got != "definitely-not-here.json" {
		t.Errorf("missing relative path not preserved: %q", got)
	}
}

func TestAuthMiddlewareReturnsJSON401(t *testing.T) {
	h := authMiddleware("secret", "*", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Wrong token: must be a JSON 401 carrying an RFC 6750 error code, so
	// clients don't mistake the body for an OAuth authorization response.
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("content-type = %q, want application/json", ct)
	}
	if wa := rec.Header().Get("WWW-Authenticate"); !strings.Contains(wa, `error="invalid_token"`) {
		t.Errorf("WWW-Authenticate = %q, want invalid_token", wa)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("401 body is not JSON: %v (%q)", err, rec.Body.String())
	}
	if body["error"] != "invalid_token" {
		t.Errorf("error = %v, want invalid_token", body["error"])
	}

	// Correct token passes through.
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token status = %d, want 200", rec.Code)
	}
}

func TestAcceptCompat(t *testing.T) {
	cases := []struct {
		method, accept, wantAccept string
	}{
		{http.MethodPost, "application/json", "application/json, text/event-stream"},
		{http.MethodPost, "", "application/json, text/event-stream"},
		{http.MethodPost, "text/event-stream", "application/json, text/event-stream"},
		{http.MethodPost, "application/json, text/event-stream", "application/json, text/event-stream"},
		{http.MethodGet, "application/json", "application/json"}, // untouched
	}
	for _, c := range cases {
		var got string
		h := acceptCompat(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = r.Header.Get("Accept")
		}))
		req := httptest.NewRequest(c.method, "/mcp", nil)
		if c.accept != "" {
			req.Header.Set("Accept", c.accept)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		if got != c.wantAccept {
			t.Errorf("%s Accept=%q => %q, want %q", c.method, c.accept, got, c.wantAccept)
		}
	}
}
