package daemon

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/Hebi8/h8c-webchat/internal/store"
)

func (s *Server) handleListAccounts(w http.ResponseWriter, _ *http.Request) {
	list, err := s.effectiveAccounts()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handlePutAccount(w http.ResponseWriter, r *http.Request) {
	var acct store.Account
	if err := readJSON(w, r, 64*1024, &acct); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	skipWrite := acct.Discovered && s.isInstallDisabled(r)
	var err error
	if skipWrite {
		err = store.ValidateAccount(&acct)
	} else {
		_, err = s.store.UpsertAccount(acct, s.loadH8SWebAccounts()...)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resolved, err := s.resolveEffectiveRoute(acct.Provider, acct.AccountKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !skipWrite {
		s.notifyUI("accounts")
		if !acct.Discovered {
			s.notifyUI("sessions")
			s.runBackgroundSweep()
		}
	}
	writeJSON(w, http.StatusOK, resolved)
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	provider := strings.TrimSpace(q.Get("provider"))
	accountKey := strings.TrimSpace(q.Get("account_key"))
	if err := s.store.DeleteAccount(provider, accountKey, s.loadH8SWebAccounts()...); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.notifyUI("accounts")
	s.notifyUI("sessions")
	s.runBackgroundSweep()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSyncState(w http.ResponseWriter, _ *http.Request) {
	cursors, err := s.store.ListCursors()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	runningSessions, err := s.store.ListRunningSessions()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	runningKeys := make([]string, 0, len(runningSessions))
	for _, rs := range runningSessions {
		runningKeys = append(runningKeys, fmt.Sprintf("%s/%s:%s", rs.AccountKey, rs.Provider, rs.ConvID))
	}
	pendingChildren, _ := s.store.CountPendingChildren()
	s.runBackgroundSweep()

	writeJSON(w, http.StatusOK, map[string]any{
		"cursors":             cursors,
		"running_keys":        runningKeys,
		"running_sessions":    runningSessions,
		"ws_clients":          s.ws.extensionCount(),
		"pending_subsessions": pendingChildren,
	})
}

func (s *Server) handlePutCursor(w http.ResponseWriter, r *http.Request) {
	if s.isInstallDisabled(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"paused": true,
		})
		return
	}
	var req struct {
		store.SyncCursor
		Reset bool `json:"reset"`
	}
	if err := readJSON(w, r, 32*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	persisted, err := s.store.UpsertCursorWithReset(req.SyncCursor, req.Reset)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if persisted.Status == "idle" {
		s.runBackgroundSweep()
	}
	s.notifyUI("sync")
	writeJSON(w, http.StatusOK, persisted)
}

func (s *Server) handleTriggerPull(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider string `json:"provider"`
	}
	if err := readOptionalJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	delivered := s.TriggerExtensionPull(req.Provider)
	s.runBackgroundSweep()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "delivered": delivered})
}
