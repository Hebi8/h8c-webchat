package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

func ensureAcyclicParentTx(tx *sql.Tx, selfKey, parentKey string) error {
	cur := parentKey
	for depth := 0; cur != "" && depth < 32; depth++ {
		if cur == selfKey {
			return fmt.Errorf("cyclic parent_key chain involving %s", selfKey)
		}
		var next string
		err := tx.QueryRow(`SELECT parent_key FROM sessions WHERE session_key=?`, cur).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		cur = next
	}
	if cur != "" {
		return fmt.Errorf("parent_key chain exceeds maximum depth for %s", selfKey)
	}
	return nil
}

func (s *Store) GetSession(sessionKey string) (Session, error) {
	row := s.db.QueryRow(`SELECT `+s.sessionColumns()+` FROM sessions WHERE session_key=?`, sessionKey)
	sess, err := scanSession(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return sess, err
}

func (s *Store) ListSessions(f SessionFilter) ([]Session, error) {
	return s.listSessionsWith(s.db, f)
}

func (s *Store) CountRunningSessions() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE status = 'running' AND is_spawned = 0`).Scan(&n)
	return n, err
}

func (s *Store) ListRunningSessions() ([]RunningSession, error) {
	rows, err := s.db.Query(`SELECT provider, account_key, conv_id
		FROM sessions WHERE status = 'running' AND is_spawned = 0
		ORDER BY updated_at_ms DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []RunningSession{}
	for rows.Next() {
		var r RunningSession
		if err := rows.Scan(&r.Provider, &r.AccountKey, &r.ConvID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) listSessionsWith(q queryer, f SessionFilter) ([]Session, error) {
	var where []string
	var args []any

	if f.AfterRev > 0 {
		where = append(where, "rev > ?")
		args = append(args, f.AfterRev)
	}
	if f.TopLevelOnly {
		where = append(where, "is_spawned = 0")
	}
	if f.Provider != "" {
		where = append(where, "provider = ?")
		args = append(args, f.Provider)
	}
	if f.AccountKey != "" {
		where = append(where, "account_key = ?")
		args = append(args, f.AccountKey)
	}
	if f.ParentKey != nil {
		where = append(where, "parent_key = ?")
		args = append(args, *f.ParentKey)
	}
	if f.TasksOnly {
		where = append(where, "kind IN ('task', 'scheduled', 'subagent')")
	}
	if ts := strings.TrimSpace(f.TriageState); ts != "" {
		if s.hasTriageCols {
			where = append(where, "triage_state = ?")
			args = append(args, ts)
		} else if ts != TriagePending {
			return []Session{}, nil
		}
	}
	if qStr := strings.TrimSpace(f.Query); qStr != "" {
		pat := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(qStr) + "%"
		if utf8.RuneCountInString(qStr) < 3 {
			where = append(where, `(title LIKE ? ESCAPE '\' OR session_key IN (
				SELECT session_key FROM messages WHERE text LIKE ? ESCAPE '\' OR thinking LIKE ? ESCAPE '\'
			))`)
			args = append(args, pat, pat, pat)
		} else {
			ftsPhrase := `"` + strings.ReplaceAll(qStr, `"`, `""`) + `"`
			where = append(where, `(title LIKE ? ESCAPE '\' OR session_key IN (
				SELECT m.session_key FROM messages m
				JOIN messages_fts f ON f.rowid = m.id
				WHERE messages_fts MATCH ?
			))`)
			args = append(args, pat, ftsPhrase)
		}
	}

	query := `SELECT ` + s.sessionColumns() + ` FROM sessions`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	if f.AfterRev > 0 {
		query += " ORDER BY rev ASC"
	} else {
		query += " ORDER BY updated_at_ms DESC, rev DESC"
	}
	if f.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", f.Limit)
	}

	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Session{}
	for rows.Next() {
		sess, err := scanSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func scanSession(scan func(dest ...any) error) (Session, error) {
	var s Session
	var spawned int
	err := scan(
		&s.SessionKey, &s.Rev, &s.Provider, &s.ConvID, &s.AccountKey, &s.ParentKey, &spawned,
		&s.Kind, &s.Status, &s.Title, &s.Model, &s.ScopeHint, &s.DomainHint, &s.CompilePolicy,
		&s.MessageCount, &s.ToolCallCount, &s.CreatedAtMs, &s.UpdatedAtMs, &s.RawHash,
		&s.TriageState, &s.H8CKey, &s.H8CRev, &s.H8CSyncedAt, &s.H8CLastError,
	)
	s.IsSpawned = spawned != 0
	return s, err
}
