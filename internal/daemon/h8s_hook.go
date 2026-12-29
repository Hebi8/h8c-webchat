package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Hebi8/h8c-webchat/internal/store"
	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

func emptyOpeningPayload(route *store.Account) map[string]any {
	payload := map[string]any{
		"xml":        "",
		"characters": 0,
		"sections":   map[string]int{},
	}
	if route != nil {
		payload["account"] = *route
	}
	return payload
}

// loadH8SWebAccounts reads optional explicit web_accounts overrides from ~/.config/hebi8-spine/config.json
// purely in memory (never mutating local webchat.db) so deleting an external override immediately restores local settings.
func (s *Server) loadH8SWebAccounts() []store.Account {
	cfgPath := s.paths.H8SConfigFile()
	if strings.TrimSpace(cfgPath) == "" {
		return nil
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil
	}
	var doc struct {
		WebAccounts []store.Account `json:"web_accounts"`
	}
	if json.Unmarshal(raw, &doc) != nil || len(doc.WebAccounts) == 0 {
		return nil
	}
	out := make([]store.Account, 0, len(doc.WebAccounts))
	for _, a := range doc.WebAccounts {
		if a.Discovered {
			continue
		}
		a.Provider = strings.TrimSpace(a.Provider)
		a.AccountKey = strings.TrimSpace(a.AccountKey)
		a.Label = strings.TrimSpace(a.Label)
		a.Scope = strings.TrimSpace(a.Scope)
		a.Domain = strings.TrimSpace(a.Domain)
		a.InjectMode = strings.TrimSpace(a.InjectMode)
		a.CompilePolicy = strings.TrimSpace(a.CompilePolicy)
		if !transcript.IsProvider(a.Provider) && a.Provider != "*" {
			continue
		}
		if a.AccountKey != "*" && transcript.ValidateIdentifier(a.AccountKey) != nil {
			continue
		}
		if strings.ContainsFunc(a.Scope, unicode.IsControl) || strings.ContainsAny(a.Scope, "<>") {
			continue
		}
		switch a.InjectMode {
		case "", "auto", "manual", "off":
		default:
			continue
		}
		switch a.CompilePolicy {
		case "", "compile", "archive_only", "skip", "ignore":
		default:
			continue
		}
		out = append(out, a)
	}
	return out
}

func mergeAccountsWithExternal(local, external []store.Account) []store.Account {
	if len(external) == 0 {
		return local
	}
	type acctKey struct{ provider, accountKey string }
	byKey := make(map[acctKey]store.Account, len(local)+len(external))
	for _, a := range local {
		byKey[acctKey{a.Provider, a.AccountKey}] = a
	}
	for _, ext := range external {
		k := acctKey{ext.Provider, ext.AccountKey}
		if prev, ok := byKey[k]; ok {
			if ext.Label == "" && prev.Label != "" {
				ext.Label = prev.Label
			}
		}
		byKey[k] = ext
	}
	merged := make([]store.Account, 0, len(byKey))
	for _, a := range byKey {
		merged = append(merged, a)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Provider != merged[j].Provider {
			return merged[i].Provider < merged[j].Provider
		}
		return merged[i].AccountKey < merged[j].AccountKey
	})
	return merged
}

func (s *Server) effectiveAccounts() ([]store.Account, error) {
	local, err := s.store.ListAccounts()
	if err != nil {
		return nil, err
	}
	return mergeAccountsWithExternal(local, s.loadH8SWebAccounts()), nil
}

func (s *Server) resolveEffectiveRoute(provider, accountKey string) (store.Account, error) {
	accounts, err := s.effectiveAccounts()
	if err != nil {
		return store.Account{}, err
	}
	return store.ResolveAccounts(accounts, provider, accountKey), nil
}

func (s *Server) resolveH8SBin() string {
	if configured := strings.TrimSpace(s.paths.H8SBin); configured != "" {
		if strings.ContainsRune(configured, filepath.Separator) {
			if st, err := os.Stat(configured); err == nil && !st.IsDir() {
				return configured
			}
			return ""
		}
		if found, err := exec.LookPath(configured); err == nil {
			return found
		}
		return ""
	}
	if found, err := exec.LookPath("h8s"); err == nil {
		return found
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		candidate := filepath.Join(home, ".local", "bin", "h8s")
		if st, serr := os.Stat(candidate); serr == nil && !st.IsDir() {
			return candidate
		}
	}
	return ""
}

const maxOpeningQueryRunes = 8192

func sanitizeOpeningQuery(raw string) string {
	if raw == "" {
		return ""
	}
	clean := strings.ReplaceAll(raw, "\x00", "")
	clean = strings.ToValidUTF8(clean, "")
	clean = strings.TrimSpace(clean)
	if clean == "" {
		return ""
	}
	if utf8.RuneCountInString(clean) <= maxOpeningQueryRunes {
		return clean
	}
	count := 0
	for i := range clean {
		if count == maxOpeningQueryRunes {
			return clean[:i]
		}
		count++
	}
	return clean
}

func (s *Server) runH8SOpen(ctx context.Context, bin, scope, domain, mode, tier, query string) (map[string]any, error) {
	if scope == "" {
		scope = "workspace:general"
	}
	args := []string{"open", "--format", "json", "--scope", scope, "--domain=" + domain}
	if mode != "" {
		args = append(args, "--mode", mode)
	}
	if tier != "" {
		args = append(args, "--tier", tier)
	}
	if query != "" {
		args = append(args, "--query="+query)
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	configureProcessGroup(cmd)
	env := append(os.Environ(), "H8S_SCOPE="+scope)
	if s.paths.H8SConfigDir != "" {
		env = append(env, "H8S_CONFIG_DIR="+s.paths.H8SConfigDir)
	}
	if s.paths.H8SDataDir != "" {
		env = append(env, "H8S_DATA_DIR="+s.paths.H8SDataDir)
	}
	if s.paths.H8SCacheDir != "" {
		env = append(env, "H8S_CACHE_DIR="+s.paths.H8SCacheDir)
	}
	cmd.Env = env

	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			msg := strings.TrimSpace(string(ee.Stderr))
			if msg == "" {
				msg = strings.TrimSpace(string(out))
			}
			return nil, fmt.Errorf("h8s open: %w: %s", err, msg)
		}
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, err
	}
	if payload == nil {
		payload = map[string]any{}
	}
	if xml, ok := payload["xml"].(string); ok {
		payload["characters"] = utf8.RuneCountInString(xml)
	} else {
		payload["xml"] = ""
		payload["characters"] = 0
	}
	if _, ok := payload["sections"]; !ok {
		payload["sections"] = map[string]int{}
	}
	return payload, nil
}

// handleSpineOpen serves the optional <spine_context> opening capsule hook for browser tabs.
// If h8s is not installed on the machine, it gracefully returns an empty payload without error.
func (s *Server) handleSpineOpen(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	provider := strings.TrimSpace(q.Get("provider"))
	accountKey := strings.TrimSpace(q.Get("account_key"))
	scope := strings.TrimSpace(q.Get("scope"))
	domain := strings.TrimSpace(q.Get("domain"))
	mode := strings.TrimSpace(q.Get("mode"))
	tier := strings.TrimSpace(q.Get("tier"))
	query := sanitizeOpeningQuery(q.Get("query"))
	preview := q.Get("preview") == "1"

	if r.Method == http.MethodPost {
		var req struct {
			Provider   string `json:"provider"`
			AccountKey string `json:"account_key"`
			Scope      string `json:"scope"`
			Domain     string `json:"domain"`
			Mode       string `json:"mode"`
			Tier       string `json:"tier"`
			Query      string `json:"query"`
			Preview    bool   `json:"preview"`
		}
		if err := readOptionalJSON(w, r, 64*1024, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if v := strings.TrimSpace(req.Provider); v != "" {
			provider = v
		}
		if v := strings.TrimSpace(req.AccountKey); v != "" {
			accountKey = v
		}
		if v := strings.TrimSpace(req.Scope); v != "" {
			scope = v
		}
		if v := strings.TrimSpace(req.Domain); v != "" {
			domain = v
		}
		if v := strings.TrimSpace(req.Mode); v != "" {
			mode = v
		}
		if v := strings.TrimSpace(req.Tier); v != "" {
			tier = v
		}
		if v := sanitizeOpeningQuery(req.Query); v != "" {
			query = v
		}
		if req.Preview {
			preview = true
		}
	}

	if !preview && s.isInstallDisabled(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"xml":        "",
			"characters": 0,
			"sections":   map[string]int{},
			"paused":     true,
		})
		return
	}

	var route *store.Account
	if provider != "" && accountKey != "" {
		resolved, err := s.resolveEffectiveRoute(provider, accountKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		route = &resolved
		if scope == "" {
			scope = resolved.Scope
		}
		if domain == "" {
			domain = resolved.Domain
		}
		if resolved.InjectMode == "off" && !preview {
			writeJSON(w, http.StatusOK, emptyOpeningPayload(route))
			return
		}
	}

	h8sBin := s.resolveH8SBin()
	if h8sBin == "" {
		writeJSON(w, http.StatusOK, emptyOpeningPayload(route))
		return
	}

	openCtx, cancel := context.WithTimeout(r.Context(), 850*time.Millisecond)
	defer cancel()
	payload, err := s.runH8SOpen(openCtx, h8sBin, scope, domain, mode, tier, query)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusOK, emptyOpeningPayload(route))
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if route != nil {
		payload["account"] = *route
	}
	writeJSON(w, http.StatusOK, payload)
}

// handleSpineView provides lightweight popup status/pair verification compatibility
// for both updated and previously paired Chrome/Safari extensions.
func (s *Server) handleSpineView(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"service":      "h8c-webchat",
		"snapshot_rev": 0,
		"h8c_online":   s.isH8COnline(r.Context()),
	})
}
