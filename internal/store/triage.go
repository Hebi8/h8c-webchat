package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const (
	TriagePending   = "pending_triage"
	TriagePromoted  = "promoted_h8c"
	TriageLocalOnly = "local_only"
	TriageSkipped   = "skipped"
	TriagePurged410 = "purged_410"
)

func IsValidTriageState(s string) bool {
	switch s {
	case TriagePending, TriagePromoted, TriageLocalOnly, TriageSkipped, TriagePurged410:
		return true
	default:
		return false
	}
}

func triageColumnSet(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		return nil, err
	}
	existing := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return nil, err
		}
		existing[name] = true
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return existing, nil
}

func detectTriageColumns(db *sql.DB) (bool, error) {
	cols, err := triageColumnSet(db)
	if err != nil {
		return false, err
	}
	return cols["triage_state"] && cols["h8c_key"] && cols["h8c_rev"] && cols["h8c_synced_at"] && cols["h8c_last_error"], nil
}

func migrateTriageColumns(db *sql.DB) error {
	if _, err := db.Exec(`BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin triage migration: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = db.Exec(`ROLLBACK`)
		}
	}()
	existing, err := triageColumnSet(db)
	if err != nil {
		return err
	}
	alters := [][2]string{
		{"triage_state", `ALTER TABLE sessions ADD COLUMN triage_state TEXT NOT NULL DEFAULT 'pending_triage'`},
		{"h8c_key", `ALTER TABLE sessions ADD COLUMN h8c_key TEXT NOT NULL DEFAULT ''`},
		{"h8c_rev", `ALTER TABLE sessions ADD COLUMN h8c_rev INTEGER NOT NULL DEFAULT 0`},
		{"h8c_synced_at", `ALTER TABLE sessions ADD COLUMN h8c_synced_at INTEGER NOT NULL DEFAULT 0`},
		{"h8c_last_error", `ALTER TABLE sessions ADD COLUMN h8c_last_error TEXT NOT NULL DEFAULT ''`},
	}
	for _, a := range alters {
		if existing[a[0]] {
			continue
		}
		if _, err := db.Exec(a[1]); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return fmt.Errorf("migrate sessions.%s: %w", a[0], err)
		}
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_sessions_triage ON sessions (triage_state)`); err != nil {
		return err
	}
	if _, err := db.Exec(`COMMIT`); err != nil {
		return fmt.Errorf("commit triage migration: %w", err)
	}
	committed = true
	return nil
}

// GetSessionByH8CKey looks up a local session strictly by its stored h8c_key.
func (s *Store) GetSessionByH8CKey(h8cKey string) (Session, error) {
	h8cKey = strings.TrimSpace(h8cKey)
	if h8cKey == "" || !s.hasTriageCols {
		return Session{}, ErrNotFound
	}
	row := s.db.QueryRow(`SELECT `+s.sessionColumns()+` FROM sessions WHERE h8c_key = ? LIMIT 1`, h8cKey)
	sess, err := scanSession(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return sess, err
}

// SetSessionTriage persists the triage routing state and h8c sync metadata for a session.
func (s *Store) SetSessionTriage(sessionKey, state, h8cKey string, h8cRev, h8cSyncedAt int64, lastErr string) error {
	if !IsValidTriageState(state) {
		return fmt.Errorf("invalid triage_state %q", state)
	}
	res, err := s.db.Exec(`UPDATE sessions
		SET triage_state = ?, h8c_key = ?, h8c_rev = ?, h8c_synced_at = ?, h8c_last_error = ?
		WHERE session_key = ?`,
		state, strings.TrimSpace(h8cKey), h8cRev, h8cSyncedAt, strings.TrimSpace(lastErr), sessionKey)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetSessionTriageError records a non-fatal h8c sync error without changing triage_state.
func (s *Store) SetSessionTriageError(sessionKey, h8cKey, lastErr string) error {
	res, err := s.db.Exec(`UPDATE sessions
		SET h8c_key = CASE WHEN ? != '' THEN ? ELSE h8c_key END,
		    h8c_last_error = ?
		WHERE session_key = ?`,
		strings.TrimSpace(h8cKey), strings.TrimSpace(h8cKey), strings.TrimSpace(lastErr), sessionKey)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAutoPromotableCandidates returns all pending_triage sessions (uncapped) plus
// promoted_h8c sessions that have a recorded sync error or newer updated_at_ms than h8c_synced_at.
func (s *Store) ListAutoPromotableCandidates() ([]Session, error) {
	if !s.hasTriageCols {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT ` + s.sessionColumns() + ` FROM sessions
		WHERE triage_state = 'pending_triage'
		   OR (triage_state = 'promoted_h8c' AND (h8c_synced_at = 0 OR h8c_last_error <> '' OR updated_at_ms > h8c_synced_at))
		ORDER BY updated_at_ms DESC, rev DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		sess, err := scanSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ShouldAutoPromote decides whether an incoming session should be pushed directly to h8c.
// Hard blocks: skip/ignore, inject_mode off, non-auto archive_only, or local_only/skipped/purged_410.
// Both {compile, auto} and {archive_only, auto} promote directly to h8c.
// Already-promoted sessions continue syncing even when inject_mode is manual (unless hard-blocked).
func ShouldAutoPromote(route Account, existingState string) bool {
	if route.CompilePolicy == "skip" || route.CompilePolicy == "ignore" {
		return false
	}
	if route.InjectMode == "off" {
		return false
	}
	if route.CompilePolicy == "archive_only" && route.InjectMode != "auto" {
		return false
	}
	switch existingState {
	case TriagePurged410, TriageLocalOnly, TriageSkipped:
		return false
	case TriagePromoted:
		return true
	}
	if route.InjectMode == "manual" || route.Discovered {
		return false
	}
	return route.CompilePolicy == "compile" || route.CompilePolicy == "archive_only"
}
