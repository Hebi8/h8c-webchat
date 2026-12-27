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

type nonceBook struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

func newNonceBook() *nonceBook {
	return &nonceBook{entries: map[string]time.Time{}}
}

func (nb *nonceBook) Issue() string {
	nb.mu.Lock()
	defer nb.mu.Unlock()

	now := time.Now()
	for k, exp := range nb.entries {
		if !exp.After(now) {
			delete(nb.entries, k)
		}
	}
	if len(nb.entries) >= 64 {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range nb.entries {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey, oldestExp = k, exp
			}
		}
		if oldestKey != "" {
			delete(nb.entries, oldestKey)
		}
	}
	n := "swcn_" + rand.Text() + rand.Text()
	nb.entries[n] = now.Add(nonceTTL)
	return n
}

func (nb *nonceBook) Consume(nonce string) bool {
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return false
	}
	nb.mu.Lock()
	defer nb.mu.Unlock()

	exp, ok := nb.entries[nonce]
	delete(nb.entries, nonce)
	return ok && exp.After(time.Now())
}

type pairTicket struct {
	BrowserID    string
	BrowserLabel string
	ExpiresAt    time.Time
}

type pairTicketBook struct {
	mu      sync.Mutex
	entries map[string]pairTicket
}

func newPairTicketBook() *pairTicketBook {
	return &pairTicketBook{entries: map[string]pairTicket{}}
}

func (pb *pairTicketBook) Issue(browserID, browserLabel string) string {
	pb.mu.Lock()
	defer pb.mu.Unlock()

	now := time.Now()
	for k, entry := range pb.entries {
		if !entry.ExpiresAt.After(now) {
			delete(pb.entries, k)
		}
	}
	if len(pb.entries) >= 64 {
		var oldestKey string
		var oldestExp time.Time
		for k, entry := range pb.entries {
			if oldestKey == "" || entry.ExpiresAt.Before(oldestExp) {
				oldestKey, oldestExp = k, entry.ExpiresAt
			}
		}
		if oldestKey != "" {
			delete(pb.entries, oldestKey)
		}
	}
	tok := "swcp_" + rand.Text() + rand.Text()
	pb.entries[tok] = pairTicket{
		BrowserID:    strings.TrimSpace(browserID),
		BrowserLabel: strings.TrimSpace(browserLabel),
		ExpiresAt:    now.Add(pairTicketTTL),
	}
	return tok
}

func (pb *pairTicketBook) Consume(ticket string) (pairTicket, bool) {
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return pairTicket{}, false
	}
	pb.mu.Lock()
	defer pb.mu.Unlock()

	entry, ok := pb.entries[ticket]
	delete(pb.entries, ticket)
	if !ok || !entry.ExpiresAt.After(time.Now()) {
		return pairTicket{}, false
	}
	return entry, true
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
