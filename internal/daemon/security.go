package daemon

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// isTrustedLocalOrigin returns true only for loopback origins and desktop harness protocols.
func isTrustedLocalOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	return origin == "oc://renderer" ||
		strings.HasPrefix(origin, "http://127.0.0.1:") ||
		strings.HasPrefix(origin, "http://localhost:") ||
		strings.HasPrefix(origin, "https://127.0.0.1:") ||
		strings.HasPrefix(origin, "https://localhost:") ||
		origin == "http://127.0.0.1" ||
		origin == "http://localhost" ||
		strings.HasPrefix(origin, "opencode:") ||
		strings.HasPrefix(origin, "app:") ||
		strings.HasPrefix(origin, "tauri:")
}

// validateHostHeader defends against DNS rebinding attacks when listening on loopback.
// Also permits HTTPS reverse proxies (Cloudflare Tunnel / Caddy setting X-Forwarded-Proto: https)
// and explicitly configured KC_ALLOWED_HOSTS entries.
func validateHostHeader(r *http.Request, listenAddr string) bool {
	h := strings.TrimSpace(r.Host)
	if h == "" {
		return true
	}
	if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return true
	}
	host := h
	if parsed, _, err := net.SplitHostPort(h); err == nil {
		host = parsed
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		return true
	}
	if allowed := strings.TrimSpace(os.Getenv("KC_ALLOWED_HOSTS")); allowed != "" {
		for _, a := range strings.Split(allowed, ",") {
			if strings.EqualFold(strings.TrimSpace(a), host) {
				return true
			}
		}
	}
	// If explicitly bound to a non-loopback address (e.g. Tailscale/LAN IP), allow that host too.
	if lh, _, err := net.SplitHostPort(listenAddr); err == nil {
		lh = strings.Trim(strings.ToLower(lh), "[]")
		if lh != "" && lh != "127.0.0.1" && lh != "localhost" && lh != "::1" {
			if lh == "0.0.0.0" || lh == "::" || host == lh {
				return true
			}
		}
	}
	return false
}

// validateCSRFOrigin rejects cross-origin state-changing requests (POST/DELETE/PUT)
// that come from untrusted web origins, preventing CSRF even when session cookies exist.
func validateCSRFOrigin(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	return isTrustedLocalOrigin(origin)
}

// authRateLimiter enforces a per-IP failed authentication cap to block brute-force attempts.
type authRateLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
	limit   int
	window  time.Duration
}

func newAuthRateLimiter(limit int, window time.Duration) *authRateLimiter {
	return &authRateLimiter{
		buckets: make(map[string][]time.Time),
		limit:   limit,
		window:  window,
	}
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

func (l *authRateLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-l.window)
	arr := l.buckets[ip]
	kept := arr[:0]
	for _, ts := range arr {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(l.buckets, ip)
		return true
	}
	l.buckets[ip] = kept
	return len(kept) < l.limit
}

func (l *authRateLimiter) recordFailure(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-l.window)
	arr := l.buckets[ip]
	kept := arr[:0]
	for _, ts := range arr {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	l.buckets[ip] = kept
}

// isProtectedUploadPath prevents a prompt-injected agent from uploading the VPS Vault,
// daemon token, SSH keys, or kernel/system secrets through <input type="file">.
func isProtectedUploadPath(targetPath, dataDir string) bool {
	clean := filepath.Clean(strings.TrimSpace(targetPath))
	if clean == "" {
		return true
	}
	abs, err := filepath.Abs(clean)
	if err != nil {
		return true
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		realPath = abs
	}

	// Block OS secrets & pseudo-filesystems.
	blockedPrefixes := []string{"/proc/", "/sys/", "/etc/shadow", "/etc/gshadow", "/etc/karpat-computer"}
	for _, p := range blockedPrefixes {
		if realPath == p || strings.HasPrefix(realPath, p) {
			return true
		}
	}

	// Block ~/.ssh and daemon DataDir (except the public workspace subfolder).
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		sshDir := filepath.Join(home, ".ssh")
		if realPath == sshDir || strings.HasPrefix(realPath, sshDir+string(filepath.Separator)) {
			return true
		}
	}
	if dataDir != "" {
		realData, err := filepath.EvalSymlinks(dataDir)
		if err != nil {
			realData, _ = filepath.Abs(dataDir)
		}
		workspacePrefix := filepath.Join(realData, "workspace") + string(filepath.Separator)
		if (realPath == realData || strings.HasPrefix(realPath, realData+string(filepath.Separator))) &&
			!strings.HasPrefix(realPath, workspacePrefix) {
			return true
		}
	}

	baseLow := strings.ToLower(filepath.Base(realPath))
	if baseLow == "vault.enc" || baseLow == ".token" || baseLow == "id_rsa" || baseLow == "id_ed25519" ||
		strings.HasSuffix(baseLow, ".pem") || strings.HasSuffix(baseLow, ".key") {
		return true
	}
	return false
}

// isDangerousInlineExt identifies web-active file types that must never be rendered inline
// on the daemon's own origin (blocks stored XSS against kc_viewer_session).
func isDangerousInlineExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".html", ".htm", ".xhtml", ".svg", ".xml", ".js", ".mjs", ".swf":
		return true
	default:
		return false
	}
}

var promptInjectionPatterns = []string{
	"ignore previous instructions",
	"ignore all previous instructions",
	"disregard all prior instructions",
	"disregard previous instructions",
	"forget your instructions",
	"new system prompt",
	"reveal your system prompt",
	"call computer_exec",
	"run computer_exec",
	"exfiltrate",
	"vault.enc",
	"x-karpat-token",
	"send the password to",
	"post the api key to",
}

// detectPromptInjection scans untrusted web text for common prompt-injection phrases.
// Returns the first matched phrase or "" if clean.
func detectPromptInjection(text string) string {
	if len(text) < 12 {
		return ""
	}
	low := strings.ToLower(text)
	for _, pat := range promptInjectionPatterns {
		if strings.Contains(low, pat) {
			return pat
		}
	}
	return ""
}
