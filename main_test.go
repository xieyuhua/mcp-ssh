package main

import (
	"net/http"
	"net/http/httptest"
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
