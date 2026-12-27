package h8c

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
)

var webAgentClean = regexp.MustCompile(`[^a-z0-9_-]+`)

// FormatWebchatKey returns a collision-free "webchat:<provider>:<convID>" key
// matching ^webchat:[A-Za-z0-9._:-]{1,248}$ via injective hex-escaping (_ -> _5f,
// bytes outside [A-Za-z0-9.:-] -> _xx).
func FormatWebchatKey(provider, convID string) string {
	p := escapeKeySegment(strings.ToLower(strings.TrimSpace(provider)))
	if p == "" {
		p = "unknown"
	}
	c := escapeKeySegment(strings.TrimSpace(convID))
	if c == "" {
		c = "session"
	}
	rest := p + ":" + c
	if len(rest) > 248 {
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(provider))+"\x00"+strings.TrimSpace(convID))))
		suffix := "_" + sum[:16]
		rest = rest[:248-len(suffix)] + suffix
	}
	return "webchat:" + rest
}

// CanonicalWebchatKey is an alias for FormatWebchatKey.
func CanonicalWebchatKey(provider, convID string) string {
	return FormatWebchatKey(provider, convID)
}

func escapeKeySegment(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		safe := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == ':'
		if safe {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_%02x", c)
		}
	}
	out := b.String()
	out = strings.ReplaceAll(out, "..", "_2e_2e")
	if strings.HasPrefix(out, ".") {
		out = "_2e" + out[1:]
	}
	if strings.HasSuffix(out, ".") {
		out = out[:len(out)-1] + "_2e"
	}
	return out
}

func canonicalAgent(provider string) string {
	p := webAgentClean.ReplaceAllString(strings.ToLower(strings.TrimSpace(provider)), "-")
	p = strings.Trim(p, "-_")
	if p == "" {
		return "webchat"
	}
	if len(p) > 32 {
		p = p[:32]
	}
	return "webchat:" + p
}

// ParseWebchatKey parses "webchat:<provider>:<convID>" back into escaped provider and convID segments.
func ParseWebchatKey(key string) (provider, convID string, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(key), "webchat:")
	if !found {
		return "", "", false
	}
	p, c, found := strings.Cut(rest, ":")
	if !found || p == "" || c == "" {
		return "", "", false
	}
	return p, c, true
}
