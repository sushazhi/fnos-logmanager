package middleware

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/sushazhi/fnos-logmanager/internal/config"
)

// SecurityHeaders adds security-related HTTP headers.
func SecurityHeaders(c *gin.Context) {
	c.Header("X-Content-Type-Options", "nosniff")
	// X-Frame-Options cannot express same-host/different-port embedding.
	// In fnOS gateway mode CSP frame-ancestors is the authoritative policy;
	// standalone mode keeps the legacy SAMEORIGIN protection.
	setFrameOptions(c.Writer.Header(), config.IsGatewayMode())
	// HSTS is only meaningful on HTTPS responses.
	if isHTTPSRequest(c.Request, config.IsGatewayMode()) {
		c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	c.Header("X-Permitted-Cross-Domain-Policies", "none")
	c.Header("X-Download-Options", "noopen")
	c.Header("X-DNS-Prefetch-Control", "off")

	// fnOS may embed the app through a different port on the same NAS host.
	// Preserve that integration, but only emit a host after strict validation;
	// never allow CSP directive injection through a malformed Host header.
	frameAncestors := frameAncestorsForHosts(os.Getenv("FNOS_FRAME_ANCESTOR_HOSTS"), config.IsGatewayMode())
	c.Header("Content-Security-Policy", fmt.Sprintf("default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self' ws: wss:; frame-ancestors %s; base-uri 'self'; form-action 'self'", frameAncestors))

	c.Next()
}

// frameAncestorsForHosts accepts only an explicit administrator-managed host
// allowlist. The request Host header is never trusted as an embedding origin.
// Values are comma-separated hostnames/IPs (ports are intentionally omitted;
// the policy permits any port on those explicitly trusted hosts).
func frameAncestorsForHosts(raw string, gatewayMode bool) string {
	if !gatewayMode {
		return "'self'"
	}
	hosts := make(map[string]struct{})
	for _, item := range strings.Split(raw, ",") {
		host := strings.TrimSpace(strings.ToLower(item))
		if host == "" {
			continue
		}
		if strings.ContainsAny(host, " /\\\\;:'\"\t\r\n") || strings.Contains(host, "*") {
			continue
		}
		if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
			if ip.To4() == nil {
				host = "[" + ip.String() + "]"
			} else {
				host = ip.String()
			}
		} else {
			host = strings.TrimSuffix(host, ".")
			if len(host) > 253 {
				continue
			}
			valid := true
			for _, label := range strings.Split(host, ".") {
				if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
					valid = false
					break
				}
				for _, r := range label {
					if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
						valid = false
						break
					}
				}
				if !valid {
					break
				}
			}
			if !valid {
				continue
			}
		}
		hosts[host] = struct{}{}
	}
	if len(hosts) == 0 {
		return "'self'"
	}
	ordered := make([]string, 0, len(hosts))
	for host := range hosts {
		ordered = append(ordered, host)
	}
	sort.Strings(ordered)
	ancestors := []string{"'self'"}
	for _, host := range ordered {
		ancestors = append(ancestors, "http://"+host+":*", "https://"+host+":*")
	}
	return strings.Join(ancestors, " ")
}

 // setFrameOptions keeps the legacy header in standalone mode. In gateway mode,
 // CSP frame-ancestors is required because SAMEORIGIN also blocks same-host
 // embedding through a different port.
 func setFrameOptions(headers http.Header, gatewayMode bool) {
 	if gatewayMode {
 		headers.Del("X-Frame-Options")
 		return
 	}
 	headers.Set("X-Frame-Options", "SAMEORIGIN")
 }

// isHTTPSRequest trusts X-Forwarded-Proto only when the server is running
// behind the fnOS gateway over its configured gateway socket. In standalone
// mode, forwarded headers are client-controlled and must not enable HSTS.
func isHTTPSRequest(r *http.Request, trustGatewayHeader bool) bool {
	if r.TLS != nil {
		return true
	}
	return trustGatewayHeader && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func getClientHost(r *http.Request) string {
	// 1. Host header (only trusted source — no proxy headers to prevent spoofing)
	host := r.Host
	if host != "" {
		hostBase := strings.Split(host, ":")[0]
		if hostBase != "" && hostBase != "127.0.0.1" && hostBase != "localhost" {
			return hostBase
		}
	}

	// 2. Try to get LAN IP
	interfaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range interfaces {
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				if ipNet, ok := addr.(*net.IPNet); ok {
					if ip := ipNet.IP.To4(); ip != nil && !ip.IsLoopback() && !ip.IsPrivate() {
						return ip.String()
					}
				}
			}
		}
	}

	return strings.Split(r.Host, ":")[0]
}

func isIPAddress(host string) bool {
	return net.ParseIP(host) != nil
}

// ValidateContentType validates request content-type for requests with body.
func ValidateContentType(c *gin.Context) {
	if c.Request.Method == "POST" || c.Request.Method == "PUT" || c.Request.Method == "PATCH" {
		ct := c.Request.Header.Get("Content-Type")
		if c.Request.ContentLength > 0 {
			if ct == "" || (!strings.HasPrefix(ct, "application/json") &&
				!strings.HasPrefix(ct, "application/x-www-form-urlencoded") &&
				!strings.HasPrefix(ct, "multipart/form-data")) {
				c.AbortWithStatusJSON(http.StatusUnsupportedMediaType, gin.H{
					"success": false,
					"error":   "不支持的 Content-Type",
				})
				return
			}
		}
	}
	c.Next()
}

// RequestSizeLimit limits the size of incoming requests.
func RequestSizeLimit(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		c.Next()
	}
}

// SanitizeInput sanitizes request input (basic SQL/XSS injection prevention).
func SanitizeInput(c *gin.Context) {
	// Gin's ShouldBindJSON already handles JSON parsing safely.
	// This middleware catches issues like excessively long query params.
	for key, values := range c.Request.URL.Query() {
		for _, v := range values {
			if len(v) > 4096 {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
					"success": false,
					"error":   fmt.Sprintf("参数 %s 过长", key),
				})
				return
			}
		}
	}
	c.Next()
}

// ValidateEnv checks that required environment variables are set.
func ValidateEnv() (valid bool, errors_ []string) {
	// Gateway socket is optional, but config should be valid
	gatewaySocket := os.Getenv("GATEWAY_SOCKET")
	if gatewaySocket != "" {
		dir := filepath.Dir(gatewaySocket)
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			errors_ = append(errors_, fmt.Sprintf("Gateway socket directory not found: %s", dir))
		}
	}

	// Validate data dir or default
	dataDir := os.Getenv("LOGMANAGER_DATA_DIR")
	if dataDir != "" {
		if info, err := os.Stat(dataDir); err == nil && !info.IsDir() {
			errors_ = append(errors_, fmt.Sprintf("LOGMANAGER_DATA_DIR is not a directory: %s", dataDir))
		}
	}

	return len(errors_) == 0, errors_
}

// CheckDependencies checks that external dependencies are available.
func CheckDependencies() (valid bool, missing []string) {
	// Check for docker binary (optional but common)
	if _, err := os.Stat("/usr/bin/docker"); err != nil {
		if _, err := os.Stat("/usr/local/bin/docker"); err != nil {
			// Docker is optional, just warn
		}
	}

	// Check for appcenter-cli
	if _, err := os.Stat("/usr/bin/appcenter-cli"); err != nil {
		if _, err := os.Stat("/usr/local/bin/appcenter-cli"); err != nil {
			missing = append(missing, "appcenter-cli")
		}
	}

	return len(missing) == 0, missing
}
