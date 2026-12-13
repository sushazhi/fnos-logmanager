package middleware

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSecurityHeadersDoNotTrustRequestHost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(SecurityHeaders)
	router.GET("/", func(c *gin.Context) { c.Status(200) })

	req := httptest.NewRequest("GET", "http://attacker.example/", nil)
	req.Host = "attacker.example:8443"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'self'") || strings.Contains(csp, "attacker.example") {
		t.Fatalf("request Host must not become a trusted frame ancestor, got %q", csp)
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

func TestFrameAncestorsForHostsRequiresExplicitGatewayAllowlist(t *testing.T) {
	if got := frameAncestorsForHosts("nas.example", false); got != "'self'" {
		t.Fatalf("standalone mode must not enable cross-origin embedding, got %q", got)
	}
	if got := frameAncestorsForHosts("", true); got != "'self'" {
		t.Fatalf("empty gateway allowlist must fall back to same-origin, got %q", got)
	}
}

func TestFrameAncestorsForHostsValidatesAndSortsAllowlist(t *testing.T) {
	got := frameAncestorsForHosts(" nas.example, [2001:db8::1],evil.example; frame-src *,,nas.example ", true)
	want := "'self' http://[2001:db8::1]:* https://[2001:db8::1]:* http://nas.example:* https://nas.example:*"
	if got != want {
		t.Fatalf("unexpected frame policy: got %q want %q", got, want)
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
