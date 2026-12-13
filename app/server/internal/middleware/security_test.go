package middleware

import (
	"crypto/tls"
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
	if strings.Contains(csp, "attacker.example") {
		t.Fatalf("CSP must not reflect untrusted Host: %q", csp)
	}
	if !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("expected same-origin frame policy, got %q", csp)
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
