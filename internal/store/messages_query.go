package store

import (
	"database/sql"
	"encoding/json"

	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

func insertMessagesTx(tx *sql.Tx, key string, msgs []transcript.Message) error {
	stmt, err := tx.Prepare(`INSERT INTO messages (
		session_key, turn_key, seq, role, is_approval_echo, text, thinking,
		calls_json, artifacts_json, model, created_at_ms, sidechain
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, m := range msgs {
		callsJSON, err := json.Marshal(m.Calls)
		if err != nil {
			return err
		}
		artsJSON, err := json.Marshal(m.Artifacts)
		if err != nil {
			return err
		}
		approvalInt := 0
		if m.IsApprovalEcho {
			approvalInt = 1
		}
		if _, err := stmt.Exec(
			key, m.TurnKey, m.Seq, m.Role, approvalInt, m.Text, m.Thinking,
			string(callsJSON), string(artsJSON), m.Model, m.CreatedAtMs, m.Sidechain,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) GetMessages(sessionKey string) ([]transcript.Message, error) {
	return getMessagesWith(s.db, sessionKey)
}

func getMessagesWith(q queryer, sessionKey string) ([]transcript.Message, error) {
	rows, err := q.Query(`SELECT id, turn_key, seq, role, is_approval_echo, text, thinking,
		calls_json, artifacts_json, model, created_at_ms, sidechain
		FROM messages WHERE session_key=? ORDER BY seq ASC`, sessionKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []transcript.Message{}
	for rows.Next() {
		var m transcript.Message
		var approval int
		var callsRaw, artsRaw string
		if err := rows.Scan(&m.ID, &m.TurnKey, &m.Seq, &m.Role, &approval, &m.Text, &m.Thinking,
			&callsRaw, &artsRaw, &m.Model, &m.CreatedAtMs, &m.Sidechain); err != nil {
			return nil, err
		}
		m.IsApprovalEcho = approval != 0
		if err := json.Unmarshal([]byte(callsRaw), &m.Calls); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(artsRaw), &m.Artifacts); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
