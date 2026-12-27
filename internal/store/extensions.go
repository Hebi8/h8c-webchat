package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

var ErrInstallRevoked = errors.New("extension install unpaired/revoked")

// ExtensionInstall records a paired browser extension instance and its independent pause/enable state.
type ExtensionInstall struct {
	InstallID    string `json:"install_id"`
	BrowserID    string `json:"browser_id"`
	BrowserLabel string `json:"browser_label"`
	Version      string `json:"version"`
	Enabled      bool   `json:"enabled"`
	PairedAtMs   int64  `json:"paired_at_ms"`
	LastSeenMs   int64  `json:"last_seen_ms"`
}

func migrateExtensionInstallColumns(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(extension_installs)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	hasRevoked := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == "revoked" {
			hasRevoked = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !hasRevoked {
		_, err = db.Exec(`ALTER TABLE extension_installs ADD COLUMN revoked INTEGER NOT NULL DEFAULT 0`)
		return err
	}
	return nil
}

// RegisterPairedExtensionInstall explicitly pairs (or re-pairs) an install_id,
// clearing any prior revocation tombstone and enabling sync/injection.
func (s *Store) RegisterPairedExtensionInstall(installID, browserID, browserLabel, version string) (ExtensionInstall, error) {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return ExtensionInstall{}, errors.New("install_id is required")
	}
	browserID = strings.TrimSpace(browserID)
	browserLabel = strings.TrimSpace(browserLabel)
	version = strings.TrimSpace(version)
	nowMs := time.Now().UnixMilli()

	_, err := s.db.Exec(`
		INSERT INTO extension_installs (install_id, browser_id, browser_label, version, enabled, revoked, paired_at_ms, last_seen_ms)
		VALUES (?, ?, ?, ?, 1, 0, ?, ?)
		ON CONFLICT(install_id) DO UPDATE SET
			browser_id    = CASE WHEN excluded.browser_id != '' THEN excluded.browser_id ELSE extension_installs.browser_id END,
			browser_label = CASE WHEN excluded.browser_label != '' THEN excluded.browser_label ELSE extension_installs.browser_label END,
			version       = CASE WHEN excluded.version != '' THEN excluded.version ELSE extension_installs.version END,
			enabled       = 1,
			revoked       = 0,
			paired_at_ms  = excluded.paired_at_ms,
			last_seen_ms  = excluded.last_seen_ms
	`, installID, browserID, browserLabel, version, nowMs, nowMs)
	if err != nil {
		return ExtensionInstall{}, err
	}
	return s.GetExtensionInstall(installID)
}

// TouchExtensionInstall records live WS/poll presence for an install_id.
// If the install_id was previously unpaired/revoked, it returns ErrInstallRevoked and refuses resurrection.
func (s *Store) TouchExtensionInstall(installID, browserID, browserLabel, version string) (ExtensionInstall, error) {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return ExtensionInstall{}, errors.New("install_id is required")
	}
	revoked, err := s.IsExtensionInstallRevoked(installID)
	if err != nil {
		return ExtensionInstall{}, err
	}
	if revoked {
		return ExtensionInstall{}, ErrInstallRevoked
	}

	browserID = strings.TrimSpace(browserID)
	browserLabel = strings.TrimSpace(browserLabel)
	version = strings.TrimSpace(version)
	nowMs := time.Now().UnixMilli()

	_, err = s.db.Exec(`
		INSERT INTO extension_installs (install_id, browser_id, browser_label, version, enabled, revoked, paired_at_ms, last_seen_ms)
		VALUES (?, ?, ?, ?, 1, 0, ?, ?)
		ON CONFLICT(install_id) DO UPDATE SET
			browser_id    = CASE WHEN extension_installs.browser_id = '' AND excluded.browser_id != '' THEN excluded.browser_id ELSE extension_installs.browser_id END,
			browser_label = CASE WHEN extension_installs.browser_label = '' AND excluded.browser_label != '' THEN excluded.browser_label ELSE extension_installs.browser_label END,
			version       = CASE WHEN excluded.version != '' THEN excluded.version ELSE extension_installs.version END,
			last_seen_ms  = excluded.last_seen_ms
		WHERE extension_installs.revoked = 0
	`, installID, browserID, browserLabel, version, nowMs, nowMs)
	if err != nil {
		return ExtensionInstall{}, err
	}
	if revokedAfter, rerr := s.IsExtensionInstallRevoked(installID); rerr == nil && revokedAfter {
		return ExtensionInstall{}, ErrInstallRevoked
	}
	return s.GetExtensionInstall(installID)
}

func (s *Store) GetExtensionInstall(installID string) (ExtensionInstall, error) {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return ExtensionInstall{}, ErrNotFound
	}
	var inst ExtensionInstall
	var enabled, revoked int
	err := s.db.QueryRow(`
		SELECT install_id, browser_id, browser_label, version, enabled, revoked, paired_at_ms, last_seen_ms
		FROM extension_installs
		WHERE install_id = ?
	`, installID).Scan(
		&inst.InstallID,
		&inst.BrowserID,
		&inst.BrowserLabel,
		&inst.Version,
		&enabled,
		&revoked,
		&inst.PairedAtMs,
		&inst.LastSeenMs,
	)
	if errors.Is(err, sql.ErrNoRows) || revoked != 0 {
		return ExtensionInstall{}, ErrNotFound
	}
	if err != nil {
		return ExtensionInstall{}, err
	}
	inst.Enabled = enabled != 0
	return inst, nil
}

func (s *Store) ListExtensionInstalls() ([]ExtensionInstall, error) {
	rows, err := s.db.Query(`
		SELECT install_id, browser_id, browser_label, version, enabled, paired_at_ms, last_seen_ms
		FROM extension_installs
		WHERE revoked = 0
		ORDER BY paired_at_ms ASC, install_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ExtensionInstall{}
	for rows.Next() {
		var inst ExtensionInstall
		var enabled int
		if err := rows.Scan(
			&inst.InstallID,
			&inst.BrowserID,
			&inst.BrowserLabel,
			&inst.Version,
			&enabled,
			&inst.PairedAtMs,
			&inst.LastSeenMs,
		); err != nil {
			return nil, err
		}
		inst.Enabled = enabled != 0
		out = append(out, inst)
	}
	return out, rows.Err()
}

func (s *Store) UpdateExtensionInstall(installID string, enabled *bool, browserLabel *string) (ExtensionInstall, error) {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return ExtensionInstall{}, errors.New("install_id is required")
	}
	cur, err := s.GetExtensionInstall(installID)
	if err != nil {
		return ExtensionInstall{}, err
	}
	nextEnabled := cur.Enabled
	if enabled != nil {
		nextEnabled = *enabled
	}
	nextLabel := cur.BrowserLabel
	if browserLabel != nil {
		nextLabel = strings.TrimSpace(*browserLabel)
	}
	enabledInt := 0
	if nextEnabled {
		enabledInt = 1
	}
	_, err = s.db.Exec(`
		UPDATE extension_installs
		SET enabled = ?, browser_label = ?
		WHERE install_id = ? AND revoked = 0
	`, enabledInt, nextLabel, installID)
	if err != nil {
		return ExtensionInstall{}, err
	}
	return s.GetExtensionInstall(installID)
}

// DeleteExtensionInstall revokes an install_id so an offline extension carrying the old
// pairing token is permanently rejected on reconnect until explicitly re-paired.
func (s *Store) DeleteExtensionInstall(installID string) error {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return errors.New("install_id is required")
	}
	nowMs := time.Now().UnixMilli()
	_, err := s.db.Exec(`
		INSERT INTO extension_installs (install_id, browser_id, browser_label, version, enabled, revoked, paired_at_ms, last_seen_ms)
		VALUES (?, '', '', '', 0, 1, 0, ?)
		ON CONFLICT(install_id) DO UPDATE SET
			enabled      = 0,
			revoked      = 1,
			last_seen_ms = excluded.last_seen_ms
	`, installID, nowMs)
	return err
}

// IsExtensionInstallRevoked reports whether installID was explicitly unpaired.
func (s *Store) IsExtensionInstallRevoked(installID string) (bool, error) {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return false, nil
	}
	var revoked int
	err := s.db.QueryRow(`SELECT revoked FROM extension_installs WHERE install_id = ?`, installID).Scan(&revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return revoked != 0, nil
}

// IsExtensionInstallEnabled returns false when installID is explicitly paused or revoked.
func (s *Store) IsExtensionInstallEnabled(installID string) (bool, error) {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return true, nil
	}
	var enabled, revoked int
	err := s.db.QueryRow(`SELECT enabled, revoked FROM extension_installs WHERE install_id = ?`, installID).Scan(&enabled, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return revoked == 0 && enabled != 0, nil
}
