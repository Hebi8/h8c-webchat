package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

func hashSessionToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// CreateSessionToken mints a persistent session token stored as SHA-256 in SQLite.
func (s *Store) CreateSessionToken(ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = 30 * 24 * time.Hour
	}
	raw := "swcs_" + rand.Text() + rand.Text()
	nowMs := time.Now().UnixMilli()
	expMs := nowMs + ttl.Milliseconds()

	_, _ = s.db.Exec(`DELETE FROM session_tokens WHERE expires_at_ms <= ?`, nowMs)
	if _, err := s.db.Exec(`INSERT INTO session_tokens (token_hash, created_at_ms, expires_at_ms, last_seen_ms)
		VALUES (?, ?, ?, ?)`, hashSessionToken(raw), nowMs, expMs, nowMs); err != nil {
		return "", err
	}
	return raw, nil
}

func (s *Store) ValidateSessionTokenExpiry(raw string) (time.Time, bool, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "swcs_") {
		return time.Time{}, false, nil
	}
	nowMs := time.Now().UnixMilli()
	h := hashSessionToken(raw)
	var expMs int64
	err := s.db.QueryRow(`SELECT expires_at_ms FROM session_tokens WHERE token_hash = ?`, h).Scan(&expMs)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	if expMs <= nowMs {
		_, _ = s.db.Exec(`DELETE FROM session_tokens WHERE token_hash = ?`, h)
		return time.Time{}, false, nil
	}
	_, _ = s.db.Exec(`UPDATE session_tokens SET last_seen_ms = ? WHERE token_hash = ?`, nowMs, h)
	return time.UnixMilli(expMs), true, nil
}

func (s *Store) ValidateSessionToken(raw string) (bool, error) {
	_, ok, err := s.ValidateSessionTokenExpiry(raw)
	return ok, err
}

func (s *Store) RevokeSessionToken(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM session_tokens WHERE token_hash = ?`, hashSessionToken(raw))
	return err
}
