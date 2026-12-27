package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

// Account mirrors hebi8-spine config.WebAccount 1:1 so route resolution never drifts.
type Account struct {
	Provider      string `json:"provider"`
	AccountKey    string `json:"account_key"`
	Label         string `json:"label,omitempty"`
	Scope         string `json:"scope,omitempty"`
	Domain        string `json:"domain,omitempty"`
	InjectMode    string `json:"inject_mode,omitempty"`
	CompilePolicy string `json:"compile_policy,omitempty"`
	Discovered    bool   `json:"discovered,omitempty"`
	LabelExplicit bool   `json:"label_explicit,omitempty"`
	UpdatedAtMs   int64  `json:"-"`
}

func normalizeAndValidateAccount(a *Account) error {
	a.Label = strings.TrimSpace(a.Label)
	a.Scope = strings.TrimSpace(a.Scope)
	a.Domain = strings.TrimSpace(a.Domain)

	wildcardAllowed := !a.Discovered
	if !transcript.IsProvider(a.Provider) && !(wildcardAllowed && a.Provider == "*") {
		return fmt.Errorf("invalid account provider %q", a.Provider)
	}
	if a.AccountKey != "*" || !wildcardAllowed {
		if err := transcript.ValidateIdentifier(a.AccountKey); err != nil {
			return fmt.Errorf("account_key: %w", err)
		}
	}
	if a.Discovered && (a.Scope != "" || a.Domain != "" || a.InjectMode != "" || a.CompilePolicy != "") {
		return fmt.Errorf("discovered account cannot carry route overrides")
	}
	if strings.ContainsFunc(a.Scope, unicode.IsControl) || strings.ContainsAny(a.Scope, "<>") {
		return fmt.Errorf("invalid scope %q", a.Scope)
	}
	switch a.InjectMode {
	case "", "auto", "manual", "off":
	default:
		return fmt.Errorf("invalid inject_mode %q", a.InjectMode)
	}
	switch a.CompilePolicy {
	case "", "compile", "archive_only":
	default:
		return fmt.Errorf("invalid compile_policy %q", a.CompilePolicy)
	}
	return nil
}

type rowQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func loadAccounts(q queryer) ([]Account, error) {
	rows, err := q.Query(`SELECT provider, account_key, label, scope, domain, inject_mode, compile_policy, discovered, updated_at_ms
		FROM web_accounts ORDER BY provider, account_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		var a Account
		var disc int
		if err := rows.Scan(&a.Provider, &a.AccountKey, &a.Label, &a.Scope, &a.Domain, &a.InjectMode, &a.CompilePolicy, &disc, &a.UpdatedAtMs); err != nil {
			return nil, err
		}
		a.Discovered = disc != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ListAccounts() ([]Account, error) {
	return loadAccounts(s.db)
}

// ResolveAccounts matches hebi8-spine Config.WebRoute precedence:
// exact (score 3) > provider-wide (2) > cross-provider (1) > global (0).
func ResolveAccounts(accounts []Account, provider, key string) Account {
	best := -1
	var route Account
	var label string
	for _, a := range accounts {
		if (a.Provider != provider && a.Provider != "*") || (a.AccountKey != key && a.AccountKey != "*") {
			continue
		}
		score := 0
		if a.Provider == provider {
			score += 2
		}
		if a.AccountKey == key {
			score++
		}
		if score == 3 {
			label = a.Label
		}
		if !a.Discovered && score > best {
			route, best = a, score
		}
	}
	route.Provider, route.AccountKey, route.Label = provider, key, label
	route.Discovered = best < 3 && provider != "*" && key != "*"
	route.LabelExplicit = false
	if strings.TrimSpace(route.Scope) == "" {
		route.Scope = "workspace:general"
	}
	if route.InjectMode == "" {
		route.InjectMode = "manual"
	}
	if route.CompilePolicy == "" {
		route.CompilePolicy = "compile"
	}
	return route
}

func (s *Store) ResolveRoute(provider, key string) (Account, error) {
	accounts, err := loadAccounts(s.db)
	if err != nil {
		return Account{}, err
	}
	return ResolveAccounts(accounts, provider, key), nil
}

func (s *Store) UpsertAccount(a Account) (Account, error) {
	resolved, _, err := s.UpsertAccountChanged(a)
	return resolved, err
}

// UpsertAccountChanged checks in a pure WAL read transaction first (never blocked by concurrent writers)
// before acquiring an IMMEDIATE write transaction when an actual account mutation is needed.
func (s *Store) UpsertAccountChanged(a Account) (Account, bool, error) {
	if err := normalizeAndValidateAccount(&a); err != nil {
		return Account{}, false, err
	}

	if rtx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true}); err == nil {
		_, wouldMutate, cerr := prepareAccountUpsert(rtx, a)
		if cerr == nil && !wouldMutate {
			accounts, lerr := loadAccounts(rtx)
			_ = rtx.Rollback()
			if lerr == nil {
				return ResolveAccounts(accounts, a.Provider, a.AccountKey), false, nil
			}
		} else {
			_ = rtx.Rollback()
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return Account{}, false, err
	}
	defer tx.Rollback()

	changed, err := upsertAccountTx(tx, a, time.Now().UnixMilli())
	if err != nil {
		return Account{}, false, err
	}
	if changed && !a.Discovered {
		if err := rerouteSessionsTx(tx); err != nil {
			return Account{}, false, err
		}
	}
	accounts, err := loadAccounts(tx)
	if err != nil {
		return Account{}, false, err
	}
	if changed {
		if err := tx.Commit(); err != nil {
			return Account{}, false, err
		}
	}
	return ResolveAccounts(accounts, a.Provider, a.AccountKey), changed, nil
}

// DeleteAccount removes a non-global account route and re-evaluates affected sessions against remaining tiers.
func (s *Store) DeleteAccount(provider, accountKey string) error {
	provider = strings.TrimSpace(provider)
	accountKey = strings.TrimSpace(accountKey)
	if provider == "" || accountKey == "" {
		return errors.New("provider and account_key are required")
	}
	if provider == "*" && accountKey == "*" {
		return fmt.Errorf("cannot delete global fallback route (*, *)")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM web_accounts WHERE provider = ? AND account_key = ?`, provider, accountKey); err != nil {
		return err
	}
	if err := rerouteSessionsTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ImportAccounts applies multiple account routes in one atomic transaction.
func (s *Store) ImportAccounts(items []Account) (int, error) {
	cleaned := make([]Account, len(items))
	for i, a := range items {
		if err := normalizeAndValidateAccount(&a); err != nil {
			return 0, err
		}
		cleaned[i] = a
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	nowMs := time.Now().UnixMilli()
	anyChanged := false
	for _, a := range cleaned {
		changed, err := upsertAccountTx(tx, a, nowMs)
		if err != nil {
			return 0, err
		}
		if changed {
			anyChanged = true
		}
	}
	if anyChanged {
		if err := rerouteSessionsTx(tx); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(cleaned), nil
}

func shouldSyncExplicitAccount(q rowQueryer, a *Account) (bool, error) {
	if a.Discovered {
		return false, nil
	}
	if err := normalizeAndValidateAccount(a); err != nil {
		return false, nil
	}
	var oldLabel, oldScope, oldDomain, oldInject, oldPolicy string
	var oldDisc int
	var oldUpdated int64
	err := q.QueryRow(`SELECT label, scope, domain, inject_mode, compile_policy, discovered, updated_at_ms
		FROM web_accounts WHERE provider=? AND account_key=?`,
		a.Provider, a.AccountKey).Scan(&oldLabel, &oldScope, &oldDomain, &oldInject, &oldPolicy, &oldDisc, &oldUpdated)
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	if err == sql.ErrNoRows || oldDisc == 1 {
		return true, nil
	}
	if a.Label == "" && !a.LabelExplicit {
		a.Label = oldLabel
	}
	isUntouchedGlobalSeed := a.Provider == "*" && a.AccountKey == "*" && oldUpdated == 0
	if !isUntouchedGlobalSeed &&
		oldLabel == a.Label &&
		oldScope == a.Scope &&
		oldDomain == a.Domain &&
		oldInject == a.InjectMode &&
		oldPolicy == a.CompilePolicy {
		return false, nil
	}
	return true, nil
}

// SyncExplicitAccounts reconciles explicit (!Discovered) web_accounts from h8s config.json
// into SQLite, adopting missing rows and absorbing external edits (such as compile -> archive_only)
// while re-evaluating session routes whenever any account changes.
func (s *Store) SyncExplicitAccounts(items []Account) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	if rtx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true}); err == nil {
		needsWrite := false
		var checkErr error
		for _, a := range items {
			ok, cerr := shouldSyncExplicitAccount(rtx, &a)
			if cerr != nil {
				checkErr = cerr
				break
			}
			if ok {
				needsWrite = true
				break
			}
		}
		_ = rtx.Rollback()
		if checkErr == nil && !needsWrite {
			return 0, nil
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	nowMs := time.Now().UnixMilli()
	synced := 0
	for _, a := range items {
		ok, err := shouldSyncExplicitAccount(tx, &a)
		if err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		changed, err := upsertAccountTx(tx, a, nowMs)
		if err != nil {
			return 0, err
		}
		if changed {
			synced++
		}
	}
	if synced == 0 {
		return 0, nil
	}
	if err := rerouteSessionsTx(tx); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return synced, nil
}

func prepareAccountUpsert(q rowQueryer, a Account) (Account, bool, error) {
	var oldLabel, oldScope, oldDomain, oldInject, oldPolicy string
	var oldDisc int
	var oldUpdated int64
	err := q.QueryRow(`SELECT label, scope, domain, inject_mode, compile_policy, discovered, updated_at_ms
		FROM web_accounts WHERE provider=? AND account_key=?`,
		a.Provider, a.AccountKey).Scan(&oldLabel, &oldScope, &oldDomain, &oldInject, &oldPolicy, &oldDisc, &oldUpdated)
	if err != nil && err != sql.ErrNoRows {
		return a, false, err
	}
	if err == nil {
		if a.Discovered {
			if oldDisc == 0 {
				return a, false, nil
			}
			if !a.LabelExplicit && (oldLabel != "" || a.Label == "") {
				return a, false, nil
			}
			if oldDisc == 1 && oldLabel == a.Label {
				return a, false, nil
			}
		} else {
			if a.Label == "" && !a.LabelExplicit {
				a.Label = oldLabel
			}
			isUntouchedGlobalSeed := a.Provider == "*" && a.AccountKey == "*" && oldUpdated == 0
			if !isUntouchedGlobalSeed &&
				oldDisc == 0 &&
				oldLabel == a.Label &&
				oldScope == a.Scope &&
				oldDomain == a.Domain &&
				oldInject == a.InjectMode &&
				oldPolicy == a.CompilePolicy {
				return a, false, nil
			}
		}
	}
	return a, true, nil
}

func upsertAccountTx(tx *sql.Tx, a Account, nowMs int64) (bool, error) {
	resolved, wouldMutate, err := prepareAccountUpsert(tx, a)
	if err != nil || !wouldMutate {
		return false, err
	}
	discInt := 0
	if resolved.Discovered {
		discInt = 1
	}
	_, err = tx.Exec(`INSERT INTO web_accounts (
			provider, account_key, label, scope, domain, inject_mode, compile_policy, discovered, updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider, account_key) DO UPDATE SET
			label=excluded.label,
			scope=excluded.scope,
			domain=excluded.domain,
			inject_mode=excluded.inject_mode,
			compile_policy=excluded.compile_policy,
			discovered=excluded.discovered,
			updated_at_ms=excluded.updated_at_ms`,
		resolved.Provider, resolved.AccountKey, resolved.Label, resolved.Scope, resolved.Domain,
		resolved.InjectMode, resolved.CompilePolicy, discInt, nowMs)
	if err != nil {
		return false, err
	}
	return true, nil
}

func rerouteSessionsTx(tx *sql.Tx) error {
	accounts, err := loadAccounts(tx)
	if err != nil {
		return err
	}
	type pair struct{ provider, key, scope, domain, policy string }
	rows, err := tx.Query(`SELECT DISTINCT provider, account_key, scope_hint, domain_hint, compile_policy FROM sessions`)
	if err != nil {
		return err
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.provider, &p.key, &p.scope, &p.domain, &p.policy); err != nil {
			rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	var maxRev int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(rev), 0) FROM sessions`).Scan(&maxRev); err != nil {
		return err
	}
	for _, p := range pairs {
		r := ResolveAccounts(accounts, p.provider, p.key)
		if r.Scope == p.scope && r.Domain == p.domain && r.CompilePolicy == p.policy {
			continue
		}
		targets, err := tx.Query(`SELECT session_key FROM sessions WHERE provider=? AND account_key=? ORDER BY rev`, p.provider, p.key)
		if err != nil {
			return err
		}
		var keys []string
		for targets.Next() {
			var k string
			if err := targets.Scan(&k); err != nil {
				targets.Close()
				return err
			}
			keys = append(keys, k)
		}
		targets.Close()
		for _, k := range keys {
			maxRev++
			if _, err := tx.Exec(`UPDATE sessions SET scope_hint=?, domain_hint=?, compile_policy=?, rev=?, h8c_synced_at=CASE WHEN triage_state='promoted_h8c' THEN 0 ELSE h8c_synced_at END WHERE session_key=?`,
				r.Scope, r.Domain, r.CompilePolicy, maxRev, k); err != nil {
				return err
			}
		}
	}
	return nil
}
