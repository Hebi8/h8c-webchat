package store

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

type QueuedChild struct {
	Provider    string `json:"provider"`
	ChildID     string `json:"child_id"`
	ParentKey   string `json:"parent_key"`
	AccountKey  string `json:"account_key"`
	State       string `json:"state"`
	Attempts    int    `json:"attempts"`
	UpdatedAtMs int64  `json:"updated_at_ms"`
}

type SyncCursor struct {
	Provider        string `json:"provider"`
	AccountKey      string `json:"account_key"`
	Stream          string `json:"stream"`
	WatermarkMs     int64  `json:"watermark_ms"`
	CooldownUntilMs int64  `json:"cooldown_until_ms"`
	Status          string `json:"status"`
	LastError       string `json:"last_error,omitempty"`
	UpdatedAtMs     int64  `json:"updated_at_ms"`
}

func enqueueChildrenTx(tx *sql.Tx, parent transcript.Conversation) error {
	if len(parent.ChildIDs) == 0 {
		return nil
	}
	nowMs := time.Now().UnixMilli()
	parentKey := parent.SessionKey()

	for _, childID := range parent.ChildIDs {
		childKey := parent.Provider + ":" + childID
		var existingParent, existingKind, existingStatus string
		err := tx.QueryRow(`SELECT parent_key, kind, status FROM sessions WHERE session_key=?`, childKey).
			Scan(&existingParent, &existingKind, &existingStatus)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			if existingParent == "" && (existingKind == "chat" || existingKind == "task" || existingKind == "scheduled") {
				continue
			}
			if existingStatus == "completed" || existingStatus == "cancelled" {
				continue
			}
		}

		if _, err := tx.Exec(`INSERT INTO subsession_queue (
			provider, child_id, parent_key, account_key, state, attempts, updated_at_ms
		) VALUES (?, ?, ?, ?, 'pending', 0, ?)
		ON CONFLICT(provider, child_id) DO UPDATE SET
			parent_key = CASE WHEN subsession_queue.parent_key = '' THEN excluded.parent_key ELSE subsession_queue.parent_key END,
			account_key = excluded.account_key,
			state = CASE WHEN subsession_queue.state = 'not_found' THEN 'not_found' ELSE 'pending' END,
			updated_at_ms = excluded.updated_at_ms`,
			parent.Provider, childID, parentKey, parent.AccountKey, nowMs,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CountPendingChildren() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM subsession_queue WHERE state = 'pending'`).Scan(&count)
	return count, err
}

func (s *Store) PendingChildren(provider, accountKey string, limit int) ([]QueuedChild, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT provider, child_id, parent_key, account_key, state, attempts, updated_at_ms
		FROM subsession_queue WHERE state = 'pending'`
	var args []any
	if provider != "" {
		query += " AND provider = ?"
		args = append(args, provider)
	}
	if accountKey != "" {
		query += " AND account_key = ?"
		args = append(args, accountKey)
	}
	query += fmt.Sprintf(" ORDER BY attempts ASC, updated_at_ms ASC LIMIT %d", limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []QueuedChild{}
	for rows.Next() {
		var c QueuedChild
		if err := rows.Scan(&c.Provider, &c.ChildID, &c.ParentKey, &c.AccountKey, &c.State, &c.Attempts, &c.UpdatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) UpdateChildState(provider, childID, state string) error {
	switch state {
	case "pending", "done", "not_found":
	default:
		return fmt.Errorf("invalid child queue state %q", state)
	}
	nowMs := time.Now().UnixMilli()
	_, err := s.db.Exec(`UPDATE subsession_queue
		SET state = ?, attempts = attempts + 1, updated_at_ms = ?
		WHERE provider = ? AND child_id = ?`,
		state, nowMs, provider, childID)
	return err
}

func (s *Store) ListCursors() ([]SyncCursor, error) {
	rows, err := s.db.Query(`SELECT provider, account_key, stream, watermark_ms, cooldown_until_ms, status, last_error, updated_at_ms
		FROM sync_cursors ORDER BY provider, account_key, stream`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []SyncCursor{}
	for rows.Next() {
		var c SyncCursor
		if err := rows.Scan(&c.Provider, &c.AccountKey, &c.Stream, &c.WatermarkMs, &c.CooldownUntilMs, &c.Status, &c.LastError, &c.UpdatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) UpsertCursor(c SyncCursor) (SyncCursor, error) {
	return s.UpsertCursorWithReset(c, false)
}

func (s *Store) UpsertCursorWithReset(c SyncCursor, reset bool) (SyncCursor, error) {
	if !transcript.IsProvider(c.Provider) {
		return SyncCursor{}, fmt.Errorf("invalid cursor provider %q", c.Provider)
	}
	if err := transcript.ValidateIdentifier(c.AccountKey); err != nil {
		return SyncCursor{}, fmt.Errorf("cursor account_key: %w", err)
	}
	if c.Stream == "" {
		c.Stream = "history"
	}
	if c.Status == "" {
		c.Status = "idle"
	}
	if c.UpdatedAtMs <= 0 {
		c.UpdatedAtMs = time.Now().UnixMilli()
	}
	persisted := SyncCursor{
		Provider:   c.Provider,
		AccountKey: c.AccountKey,
		Stream:     c.Stream,
	}
	wmExpr := "MAX(sync_cursors.watermark_ms, excluded.watermark_ms)"
	if reset {
		wmExpr = "excluded.watermark_ms"
	}
	err := s.db.QueryRow(`INSERT INTO sync_cursors (
		provider, account_key, stream, watermark_ms, cooldown_until_ms, status, last_error, updated_at_ms
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(provider, account_key, stream) DO UPDATE SET
		watermark_ms = `+wmExpr+`,
		cooldown_until_ms = excluded.cooldown_until_ms,
		status = excluded.status,
		last_error = excluded.last_error,
		updated_at_ms = excluded.updated_at_ms
	RETURNING watermark_ms, cooldown_until_ms, status, last_error, updated_at_ms`,
		c.Provider, c.AccountKey, c.Stream, c.WatermarkMs, c.CooldownUntilMs, c.Status, c.LastError, c.UpdatedAtMs).
		Scan(&persisted.WatermarkMs, &persisted.CooldownUntilMs, &persisted.Status, &persisted.LastError, &persisted.UpdatedAtMs)
	return persisted, err
}
