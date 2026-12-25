package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSecurityHeadersAllResponses(t *testing.T) {
	for _, path := range []string{"/", "/health", "/flac/manifest.json", "/tidak-ada", "/cover/ia/test123"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		securityHeaders(http.HandlerFunc(handler)).ServeHTTP(rec, req)
		h := rec.Header()
		checks := map[string]string{
			"Strict-Transport-Security": "max-age=31536000; includeSubDomains",
			"X-Frame-Options":           "DENY",
			"X-Content-Type-Options":    "nosniff",
			"Referrer-Policy":           "strict-origin-when-cross-origin",
		}
		for name, want := range checks {
			if got := h.Get(name); got != want {
				t.Errorf("%s %s = %q, mau %q", path, name, got, want)
			}
		}
		if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") ||
			!strings.Contains(csp, "script-src 'unsafe-inline'") ||
			!strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("%s CSP tidak sesuai: %q", path, csp)
		}
		if pp := h.Get("Permissions-Policy"); !strings.Contains(pp, "camera=()") ||
			!strings.Contains(pp, "microphone=()") || !strings.Contains(pp, "geolocation=()") {
			t.Errorf("%s Permissions-Policy tidak sesuai: %q", path, pp)
		}
	}
}
