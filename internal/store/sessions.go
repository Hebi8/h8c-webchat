package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

var ErrNotFound = errors.New("session not found")

type Session struct {
	SessionKey    string `json:"session_key"`
	Rev           int64  `json:"rev"`
	Provider      string `json:"provider"`
	ConvID        string `json:"conv_id"`
	AccountKey    string `json:"account_key"`
	ParentKey     string `json:"parent_key,omitempty"`
	IsSpawned     bool   `json:"is_spawned"`
	Kind          string `json:"kind"`
	Status        string `json:"status,omitempty"`
	Title         string `json:"title"`
	Model         string `json:"model,omitempty"`
	ScopeHint     string `json:"scope_hint"`
	DomainHint    string `json:"domain_hint,omitempty"`
	CompilePolicy string `json:"compile_policy"`
	MessageCount  int    `json:"message_count"`
	ToolCallCount int    `json:"tool_call_count"`
	CreatedAtMs   int64  `json:"created_at_ms"`
	UpdatedAtMs   int64  `json:"updated_at_ms"`
	RawHash       string `json:"raw_hash"`
	TriageState   string `json:"triage_state"`
	H8CKey        string `json:"h8c_key,omitempty"`
	H8CRev        int64  `json:"h8c_rev,omitempty"`
	H8CSyncedAt   int64  `json:"h8c_synced_at,omitempty"`
	H8CLastError  string `json:"h8c_last_error,omitempty"`
}

type RunningSession struct {
	Provider   string `json:"provider"`
	AccountKey string `json:"account_key"`
	ConvID     string `json:"conv_id"`
}

type SessionFilter struct {
	AfterRev     int64
	TopLevelOnly bool
	Provider     string
	AccountKey   string
	ParentKey    *string
	TasksOnly    bool
	TriageState  string
	Query        string
	Limit        int
}

const sessionColumnsBase = `session_key, rev, provider, conv_id, account_key, parent_key, is_spawned,
	kind, status, title, model, scope_hint, domain_hint, compile_policy,
	message_count, tool_call_count, created_at_ms, updated_at_ms, raw_hash`

func (s *Store) sessionColumns() string {
	if s != nil && !s.hasTriageCols {
		return sessionColumnsBase + `, 'pending_triage' AS triage_state, '' AS h8c_key, 0 AS h8c_rev, 0 AS h8c_synced_at, '' AS h8c_last_error`
	}
	return sessionColumnsBase + `, triage_state, h8c_key, h8c_rev, h8c_synced_at, h8c_last_error`
}

// UpsertSession atomically replaces the active transcript of a conversation and enqueues discovered subagents.
func (s *Store) UpsertSession(c transcript.Conversation) (int64, error) {
	if err := c.Normalize(); err != nil {
		return 0, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	key := c.SessionKey()
	var oldRev, oldUpdated int64
	var oldMsgCount int
	var oldHash, oldParent, oldKind string
	err = tx.QueryRow(`SELECT rev, raw_hash, parent_key, kind, updated_at_ms, message_count
		FROM sessions WHERE session_key=?`, key).
		Scan(&oldRev, &oldHash, &oldParent, &oldKind, &oldUpdated, &oldMsgCount)
	exists := err == nil
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}

	if exists {
		if c.ParentKey == "" && oldParent != "" {
			c.ParentKey = oldParent
			if c.Kind == "chat" {
				c.Kind = "subagent"
			}
		} else if oldParent == "" && (oldKind == "chat" || oldKind == "task" || oldKind == "scheduled") && c.ParentKey != "" && !c.ParentConfirmed {
			return 0, fmt.Errorf("refusing unconfirmed reparent of top-level session %s", key)
		}
		if (c.UpdatedAtMs > 0 && oldUpdated > c.UpdatedAtMs && len(c.Messages) <= oldMsgCount) ||
			(c.UpdatedAtMs == 0 && oldUpdated > 0 && len(c.Messages) < oldMsgCount) {
			return oldRev, nil
		}
	}

	if c.ParentKey != "" {
		if err := ensureAcyclicParentTx(tx, key, c.ParentKey); err != nil {
			return 0, err
		}
	}

	accounts, err := loadAccounts(tx)
	if err != nil {
		return 0, err
	}
	route := ResolveAccounts(accounts, c.Provider, c.AccountKey)

	hashBytes, err := json.Marshal(struct {
		Account  string               `json:"a"`
		Scope    string               `json:"sc"`
		Domain   string               `json:"d"`
		Policy   string               `json:"cp"`
		Parent   string               `json:"p"`
		Kind     string               `json:"k"`
		Status   string               `json:"s"`
		Title    string               `json:"t"`
		Model    string               `json:"m"`
		Messages []transcript.Message `json:"msgs"`
	}{c.AccountKey, route.Scope, route.Domain, route.CompilePolicy, c.ParentKey, c.Kind, c.Status, c.Title, c.Model, c.Messages})
	if err != nil {
		return 0, err
	}
	rawHash := fmt.Sprintf("%x", sha256.Sum256(hashBytes))

	if exists && rawHash == oldHash {
		changed := false
		if c.UpdatedAtMs > oldUpdated {
			if _, err := tx.Exec(`UPDATE sessions SET updated_at_ms = ?, h8c_synced_at = 0 WHERE session_key = ?`, c.UpdatedAtMs, key); err != nil {
				return 0, err
			}
			changed = true
		}
		if len(c.ChildIDs) > 0 {
			if err := enqueueChildrenTx(tx, c); err != nil {
				return 0, err
			}
			changed = true
		}
		if changed {
			return oldRev, tx.Commit()
		}
		return oldRev, nil
	}

	toolCount := 0
	for _, m := range c.Messages {
		toolCount += len(m.Calls)
	}
	spawnedInt := 0
	if c.ParentKey != "" || c.Kind == "subagent" {
		spawnedInt = 1
	}

	var nextRev int64
	err = tx.QueryRow(`INSERT INTO sessions (
		session_key, rev, provider, conv_id, account_key, parent_key, is_spawned,
		kind, status, title, model, scope_hint, domain_hint, compile_policy,
		message_count, tool_call_count, created_at_ms, updated_at_ms, raw_hash
	) VALUES (
		?, (SELECT COALESCE(MAX(rev), 0) + 1 FROM sessions), ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?
	)
	ON CONFLICT(session_key) DO UPDATE SET
		rev = excluded.rev,
		account_key = excluded.account_key,
		parent_key = excluded.parent_key,
		is_spawned = excluded.is_spawned,
		kind = excluded.kind,
		status = excluded.status,
		title = CASE WHEN excluded.title != '' THEN excluded.title ELSE sessions.title END,
		model = CASE WHEN excluded.model != '' THEN excluded.model ELSE sessions.model END,
		scope_hint = excluded.scope_hint,
		domain_hint = excluded.domain_hint,
		compile_policy = excluded.compile_policy,
		message_count = excluded.message_count,
		tool_call_count = excluded.tool_call_count,
		created_at_ms = CASE WHEN sessions.created_at_ms > 0 AND (excluded.created_at_ms = 0 OR sessions.created_at_ms < excluded.created_at_ms)
			THEN sessions.created_at_ms ELSE excluded.created_at_ms END,
		updated_at_ms = CASE WHEN excluded.updated_at_ms > sessions.updated_at_ms THEN excluded.updated_at_ms ELSE sessions.updated_at_ms END,
		raw_hash = excluded.raw_hash,
		h8c_synced_at = 0
	RETURNING rev`,
		key, c.Provider, c.ConvID, c.AccountKey, c.ParentKey, spawnedInt,
		c.Kind, c.Status, c.Title, c.Model, route.Scope, route.Domain, route.CompilePolicy,
		len(c.Messages), toolCount, c.CreatedAtMs, c.UpdatedAtMs, rawHash,
	).Scan(&nextRev)
	if err != nil {
		return 0, err
	}

	if _, err := tx.Exec(`DELETE FROM messages WHERE session_key=?`, key); err != nil {
		return 0, err
	}
	if err := insertMessagesTx(tx, key, c.Messages); err != nil {
		return 0, err
	}
	if err := enqueueChildrenTx(tx, c); err != nil {
		return 0, err
	}
	return nextRev, tx.Commit()
}
