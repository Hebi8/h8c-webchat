package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/h8c-webchat/internal/store"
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

// syncH8SConfigRoutes reads optional web_accounts overrides from ~/.config/hebi8-spine/config.json
// (read-only) and merges them into local webchat.db when config.json changes on disk.
func (s *Server) syncH8SConfigRoutes() error {
	cfgPath := s.paths.H8SConfigFile()
	if strings.TrimSpace(cfgPath) == "" {
		return nil
	}
	raw, err := os.ReadFile(cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	s.h8sCfgMu.Lock()
	defer s.h8sCfgMu.Unlock()
	if bytes.Equal(raw, s.lastH8SConfigRaw) {
		return nil
	}
	var doc struct {
		WebAccounts []store.Account `json:"web_accounts"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if len(doc.WebAccounts) > 0 {
		if _, err := s.store.SyncExplicitAccounts(doc.WebAccounts); err != nil {
			return err
		}
	}
	s.lastH8SConfigRaw = append([]byte(nil), raw...)
	return nil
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

func (s *Server) runH8SOpen(ctx context.Context, bin, scope, domain, mode, tier string) (map[string]any, error) {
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
	preview := q.Get("preview") == "1"

	if !preview && s.isInstallDisabled(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"xml":        "",
			"characters": 0,
			"sections":   map[string]int{},
			"paused":     true,
		})
		return
	}

	_ = s.syncH8SConfigRoutes()

	var route *store.Account
	if provider != "" && accountKey != "" {
		resolved, err := s.store.ResolveRoute(provider, accountKey)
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
	payload, err := s.runH8SOpen(openCtx, h8sBin, scope, domain, mode, tier)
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
