package daemon

import (
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	nonceTTL      = 60 * time.Second
	pairTicketTTL = 180 * time.Second
)

func validateNumericPort(port string, allowZero bool) error {
	if port == "" {
		return fmt.Errorf("missing port")
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return fmt.Errorf("non-numeric port %q", port)
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("invalid port %q", port)
	}
	minPort := 1
	if allowZero {
		minPort = 0
	}
	if n < minPort || n > 65535 {
		return fmt.Errorf("port %d out of range [%d..65535]", n, minPort)
	}
	return nil
}

// VerifyLoopbackListen aligns with the MV3 extension host_permissions (`http://127.0.0.1/*`),
// requiring 127.0.0.1:PORT with a valid numeric TCP port.
func VerifyLoopbackListen(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = "127.0.0.1:17890"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if err := validateNumericPort(port, true); err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip != netip.MustParseAddr("127.0.0.1") {
		return "", fmt.Errorf("listen address %q must be 127.0.0.1:PORT", addr)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

func isLoopbackHostHeader(hostHeader string) bool {
	hostHeader = strings.TrimSpace(hostHeader)
	if hostHeader == "" {
		return false
	}
	host := hostHeader
	if h, port, err := net.SplitHostPort(hostHeader); err == nil {
		if validateNumericPort(port, false) != nil {
			return false
		}
		host = h
	} else if strings.Contains(hostHeader, ":") {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip == netip.MustParseAddr("127.0.0.1")
}

func isAllowedExtensionOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.Port() != "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme != "chrome-extension" && u.Scheme != "moz-extension" && u.Scheme != "safari-web-extension" {
		return false
	}
	for i := 0; i < len(u.Host); i++ {
		ch := u.Host[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-') {
			return false
		}
	}
	return true
}

// checkRequestOrigin blocks DNS rebinding (non-127.0.0.1 Host) and cross-origin / cross-port browser CSRF.
func checkRequestOrigin(r *http.Request) bool {
	if !isLoopbackHostHeader(r.Host) {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	secSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if secSite == "cross-site" && !isAllowedExtensionOrigin(origin) {
		return false
	}
	if secSite == "same-site" && origin == "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if origin == "" {
		return true
	}
	if isAllowedExtensionOrigin(origin) {
		return true
	}
	return origin == "http://"+r.Host
}

func checkStaticPageRequest(r *http.Request) bool {
	if !isLoopbackHostHeader(r.Host) {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && !isAllowedExtensionOrigin(origin) && origin != "http://"+r.Host {
		return false
	}
	return true
}

const maxTTLBookEntries = 64

type ttlEntry[T any] struct {
	val       T
	expiresAt time.Time
}

type ttlBook[T any] struct {
	mu      sync.Mutex
	prefix  string
	ttl     time.Duration
	entries map[string]ttlEntry[T]
}

func newTTLBook[T any](prefix string, ttl time.Duration) *ttlBook[T] {
	return &ttlBook[T]{
		prefix:  prefix,
		ttl:     ttl,
		entries: map[string]ttlEntry[T]{},
	}
}

func (b *ttlBook[T]) Issue(val T) string {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now()
	for k, e := range b.entries {
		if !e.expiresAt.After(now) {
			delete(b.entries, k)
		}
	}
	if len(b.entries) >= maxTTLBookEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, e := range b.entries {
			if oldestKey == "" || e.expiresAt.Before(oldestExp) {
				oldestKey, oldestExp = k, e.expiresAt
			}
		}
		if oldestKey != "" {
			delete(b.entries, oldestKey)
		}
	}
	tok := b.prefix + rand.Text() + rand.Text()
	b.entries[tok] = ttlEntry[T]{val: val, expiresAt: now.Add(b.ttl)}
	return tok
}

func (b *ttlBook[T]) Consume(tok string) (T, bool) {
	var zero T
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return zero, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	e, ok := b.entries[tok]
	delete(b.entries, tok)
	if !ok || !e.expiresAt.After(time.Now()) {
		return zero, false
	}
	return e.val, true
}

type pairTicket struct {
	BrowserID    string
	BrowserLabel string
}

func (s *Server) validTokenWithExpiry(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if subtle.ConstantTimeCompare([]byte(raw), []byte(s.pairingToken)) == 1 {
		return time.Time{}, true
	}
	exp, ok, err := s.store.ValidateSessionTokenExpiry(raw)
	if err != nil || !ok {
		return time.Time{}, false
	}
	return exp, true
}

func (s *Server) validToken(raw string) bool {
	_, ok := s.validTokenWithExpiry(raw)
	return ok
}

func extractBearer(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if tok, ok := strings.CutPrefix(auth, "Bearer "); ok {
		return strings.TrimSpace(tok)
	}
	return ""
}
