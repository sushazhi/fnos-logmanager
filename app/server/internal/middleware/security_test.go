package middleware

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSecurityHeadersDoNotReflectHost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(SecurityHeaders)
	router.GET("/", func(c *gin.Context) { c.Status(200) })

	req := httptest.NewRequest("GET", "http://attacker.example/", nil)
	req.Host = "attacker.example:8443"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'self' http://attacker.example:* https://attacker.example:*") {
		t.Fatalf("expected validated same-host cross-port frame policy, got %q", csp)
	}
	if strings.Contains(csp, "; frame-src") {
		t.Fatalf("Host must not inject additional CSP directives: %q", csp)
	}
	if got := w.Header().Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("HSTS must not be set on HTTP: %q", got)
	}
}

func TestSecurityHeadersSetHSTSForTLS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(SecurityHeaders)
	router.GET("/", func(c *gin.Context) { c.Status(200) })

	req := httptest.NewRequest("GET", "https://example.test/", nil)
	req.TLS = &tls.ConnectionState{}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if got := w.Header().Get("Strict-Transport-Security"); got == "" {
		t.Fatal("expected HSTS on TLS request")
	}
}

func TestFrameAncestorsForHostRejectsMalformedHost(t *testing.T) {
	got := frameAncestorsForHost("nas.example; frame-src *")
	if got != "'self'" {
		t.Fatalf("malformed Host must fall back to same-origin, got %q", got)
	}
}

func TestFrameAncestorsForHostSupportsIPv6(t *testing.T) {
	got := frameAncestorsForHost("[2001:db8::1]:5666")
	want := "'self' http://[2001:db8::1]:* https://[2001:db8::1]:*"
	if got != want {
		t.Fatalf("unexpected IPv6 frame policy: got %q want %q", got, want)
	}
}

func TestSetFrameOptionsRespectsGatewayEmbedding(t *testing.T) {
	headers := make(http.Header)
	setFrameOptions(headers, true)
	if got := headers.Get("X-Frame-Options"); got != "" {
		t.Fatalf("gateway mode must not emit SAMEORIGIN, got %q", got)
	}
	setFrameOptions(headers, false)
	if got := headers.Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Fatalf("standalone mode must retain SAMEORIGIN, got %q", got)
	}
}
