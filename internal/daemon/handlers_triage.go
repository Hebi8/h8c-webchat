package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/h8c-webchat/internal/h8c"
	"github.com/Hebi8/h8c-webchat/internal/store"
)

func (s *Server) lockKey(key string) func() {
	s.locksMu.Lock()
	mu := s.sessionLocks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		s.sessionLocks[key] = mu
	}
	s.locksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

type triageTarget struct {
	Provider       string `json:"provider"`
	ConversationID string `json:"conversation_id"`
}

type triageRequest struct {
	Sessions       []triageTarget `json:"sessions"`
	Provider       string         `json:"provider"`
	ConversationID string         `json:"conversation_id"`
	Action         string         `json:"action"`
}

type triageResultItem struct {
	SessionKey   string `json:"session_key"`
	TriageState  string `json:"triage_state"`
	H8CKey       string `json:"h8c_key,omitempty"`
	H8CRev       int64  `json:"h8c_rev,omitempty"`
	H8CLastError string `json:"h8c_last_error,omitempty"`
	Error        string `json:"error,omitempty"`
}

func resolveH8CProject(sess store.Session, route store.Account) string {
	if s := strings.TrimSpace(route.Scope); s != "" {
		return s
	}
	if s := strings.TrimSpace(sess.ScopeHint); s != "" {
		return s
	}
	return "workspace:general"
}

func (s *Server) promoteSessionLocked(ctx context.Context, sessionKey string, isAuto bool) (triageResultItem, error) {
	sess, err := s.store.GetSession(sessionKey)
	if err != nil {
		return triageResultItem{SessionKey: sessionKey, Error: err.Error()}, err
	}
	route, rerr := s.resolveEffectiveRoute(sess.Provider, sess.AccountKey)
	if rerr != nil {
		return triageResultItem{SessionKey: sessionKey, TriageState: sess.TriageState, Error: rerr.Error()}, rerr
	}
	if isAuto && !store.ShouldAutoPromote(route, sess.TriageState) {
		return triageResultItem{SessionKey: sessionKey, TriageState: sess.TriageState, H8CKey: sess.H8CKey, H8CRev: sess.H8CRev}, nil
	}
	msgs, err := s.store.GetMessages(sessionKey)
	if err != nil {
		return triageResultItem{SessionKey: sessionKey, Error: err.Error()}, err
	}
	canonicalKey := h8c.FormatWebchatKey(sess.Provider, sess.ConvID)
	res := triageResultItem{SessionKey: sessionKey, TriageState: sess.TriageState, H8CKey: canonicalKey}

	if s.h8c == nil {
		msg := h8c.ErrSocketUnavailable.Error()
		if err := s.store.SetSessionTriageError(sessionKey, canonicalKey, msg); err != nil {
			res.Error = err.Error()
			return res, err
		}
		res.H8CLastError = msg
		return res, h8c.ErrSocketUnavailable
	}

	project := resolveH8CProject(sess, route)
	req := h8c.MapWebchatRequestWithAccount(
		sess.Provider, sess.ConvID, sess.ParentKey, sess.Title, sess.Model,
		project, sess.AccountKey,
		sess.IsSpawned, sess.CreatedAtMs, sess.UpdatedAtMs, msgs,
	)
	pushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := s.h8c.IngestWebchat(pushCtx, req)
	if errors.Is(err, h8c.ErrSessionPurged) {
		if uerr := s.store.SetSessionTriage(sessionKey, store.TriagePurged410, canonicalKey, "", sess.H8CRev, sess.H8CSyncedAt, err.Error()); uerr != nil {
			return res, fmt.Errorf("persist purged_410 state: %w", uerr)
		}
		res.TriageState = store.TriagePurged410
		res.H8CLastError = err.Error()
		return res, nil
	}
	if err != nil {
		if uerr := s.store.SetSessionTriageError(sessionKey, canonicalKey, err.Error()); uerr != nil {
			return res, fmt.Errorf("persist triage error: %w", uerr)
		}
		res.H8CLastError = err.Error()
		return res, err
	}

	syncedAt := max(time.Now().UnixMilli(), sess.UpdatedAtMs)
	if uerr := s.store.SetSessionTriage(sessionKey, store.TriagePromoted, resp.Key, project, resp.Rev, syncedAt, ""); uerr != nil {
		return res, fmt.Errorf("persist promoted_h8c state: %w", uerr)
	}
	res.TriageState = store.TriagePromoted
	res.H8CKey = resp.Key
	res.H8CRev = resp.Rev
	res.H8CLastError = ""
	return res, nil
}

// SweepAutoPromotableSessions pushes all eligible pending_triage and dirty/errored
// promoted_h8c sessions directly to h8c using the current merged local + h8s routes.
func (s *Server) SweepAutoPromotableSessions(ctx context.Context) (int, error) {
	if s.h8c == nil {
		return 0, nil
	}
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	effective, err := s.effectiveAccounts()
	if err != nil {
		return 0, err
	}
	if err := s.store.ReconcileEffectiveScopes(effective); err != nil {
		return 0, err
	}
	cands, err := s.store.ListAutoPromotableCandidates()
	if err != nil {
		return 0, err
	}
	promoted := 0
	for _, sess := range cands {
		if ctx.Err() != nil {
			break
		}
		route := store.ResolveAccounts(effective, sess.Provider, sess.AccountKey)
		if !store.ShouldAutoPromote(route, sess.TriageState) {
			continue
		}
		unlock := s.lockKey("h8c:" + h8c.FormatWebchatKey(sess.Provider, sess.ConvID))
		res, perr := s.promoteSessionLocked(ctx, sess.SessionKey, true)
		unlock()
		if errors.Is(perr, h8c.ErrSocketUnavailable) {
			return promoted, perr
		}
		var he *h8c.HTTPError
		if errors.As(perr, &he) && he.StatusCode >= 500 {
			return promoted, perr
		}
		if perr == nil && res.TriageState == store.TriagePromoted {
			promoted++
		}
	}
	if promoted > 0 {
		s.notifyUI("sessions")
		s.notifyUI("h8c")
	}
	return promoted, nil
}

func (s *Server) handleTriageSessions(w http.ResponseWriter, r *http.Request) {
	var req triageRequest
	if err := readJSON(w, r, 1<<20, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action := strings.TrimSpace(req.Action)
	targets := req.Sessions
	if len(targets) == 0 && strings.TrimSpace(req.Provider) != "" && strings.TrimSpace(req.ConversationID) != "" {
		targets = []triageTarget{{Provider: req.Provider, ConversationID: req.ConversationID}}
	}
	if len(targets) == 0 {
		writeError(w, http.StatusBadRequest, "sessions or provider+conversation_id required")
		return
	}

	results := make([]triageResultItem, 0, len(targets))
	for _, t := range targets {
		p := strings.TrimSpace(t.Provider)
		c := strings.TrimSpace(t.ConversationID)
		if p == "" || c == "" {
			results = append(results, triageResultItem{Error: "missing provider or conversation_id"})
			continue
		}
		key := p + ":" + c
		unlock := s.lockKey("h8c:" + h8c.FormatWebchatKey(p, c))
		switch action {
		case "promote_h8c", "retry_h8c":
			item, err := s.promoteSessionLocked(r.Context(), key, false)
			unlock()
			if err != nil && item.Error == "" {
				item.Error = err.Error()
			}
			results = append(results, item)
		case "local_only", "skip", "pending_triage":
			targetState := store.TriagePending
			if action == "local_only" {
				targetState = store.TriageLocalOnly
			} else if action == "skip" {
				targetState = store.TriageSkipped
			}
			sess, err := s.store.GetSession(key)
			if err != nil {
				unlock()
				results = append(results, triageResultItem{SessionKey: key, Error: err.Error()})
				continue
			}
			if err := s.store.SetSessionTriage(key, targetState, sess.H8CKey, "", sess.H8CRev, sess.H8CSyncedAt, ""); err != nil {
				unlock()
				results = append(results, triageResultItem{SessionKey: key, Error: err.Error()})
				continue
			}
			unlock()
			results = append(results, triageResultItem{SessionKey: key, TriageState: targetState, H8CKey: sess.H8CKey, H8CRev: sess.H8CRev})
		default:
			unlock()
			writeError(w, http.StatusBadRequest, "unsupported triage action")
			return
		}
	}
	s.notifyUI("sessions")
	s.notifyUI("h8c")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})
}

func (s *Server) writeH8CError(w http.ResponseWriter, err error) {
	if errors.Is(err, h8c.ErrSocketUnavailable) {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if errors.Is(err, h8c.ErrSessionPurged) {
		writeError(w, http.StatusGone, err.Error())
		return
	}
	var he *h8c.HTTPError
	if errors.As(err, &he) {
		writeError(w, he.StatusCode, he.Message)
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

func (s *Server) handleH8CStatus(w http.ResponseWriter, r *http.Request) {
	raw, err := s.h8c.Status(r.Context())
	if err != nil {
		s.writeH8CError(w, err)
		return
	}
	writeRawJSON(w, raw)
}

func (s *Server) matchesLocalH8CStatus(statusRaw []byte, val string) bool {
	v := strings.TrimSpace(val)
	if v == "" || len(statusRaw) == 0 {
		return false
	}
	var st h8c.StatusResponse
	if json.Unmarshal(statusRaw, &st) != nil {
		return false
	}
	locals := []string{st.ID, st.Name, st.NodeID, st.NodeName}
	if st.Node != nil {
		locals = append(locals, st.Node.ID, st.Node.Name)
	}
	for _, local := range locals {
		if l := strings.TrimSpace(local); l != "" && v == l {
			return true
		}
	}
	return false
}

func (s *Server) isLocalH8CNodeWithStatus(statusRaw []byte, requestedNode string, forgetResp []byte) bool {
	var respMeta struct {
		Node   string `json:"node"`
		NodeID string `json:"node_id"`
	}
	_ = json.Unmarshal(forgetResp, &respMeta)
	if strings.TrimSpace(respMeta.NodeID) != "" {
		return s.matchesLocalH8CStatus(statusRaw, respMeta.NodeID)
	}
	if strings.TrimSpace(respMeta.Node) != "" {
		return s.matchesLocalH8CStatus(statusRaw, respMeta.Node)
	}
	return s.matchesLocalH8CStatus(statusRaw, requestedNode)
}

func (s *Server) handleH8CForget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Node string `json:"node"`
		Key  string `json:"key"`
	}
	if err := readOptionalJSON(w, r, 16*1024, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	node := strings.TrimSpace(body.Node)
	if node == "" {
		node = strings.TrimSpace(r.URL.Query().Get("node"))
	}
	key := strings.TrimSpace(body.Key)
	if key == "" {
		key = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	if key == "" {
		writeError(w, http.StatusBadRequest, "key is required")
		return
	}

	unlock := s.lockKey("h8c:" + key)
	defer unlock()

	localSess, localErr := s.store.GetSessionByH8CKey(key)
	if localErr != nil && !errors.Is(localErr, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, "lookup local session by h8c_key: "+localErr.Error())
		return
	}
	hasLocal := localErr == nil

	var statusRaw []byte
	if hasLocal {
		var serr error
		statusRaw, serr = s.h8c.Status(r.Context())
		if serr != nil {
			s.writeH8CError(w, serr)
			return
		}
	}

	raw, err := s.h8c.Forget(r.Context(), node, key)
	if err != nil {
		s.writeH8CError(w, err)
		return
	}
	if curSess, cerr := s.store.GetSessionByH8CKey(key); cerr == nil {
		localSess = curSess
		hasLocal = true
		if len(statusRaw) == 0 {
			statusRaw, _ = s.h8c.Status(r.Context())
		}
	}
	if hasLocal && s.isLocalH8CNodeWithStatus(statusRaw, node, raw) {
		if uerr := s.store.SetSessionTriage(localSess.SessionKey, store.TriagePurged410, key, "", localSess.H8CRev, localSess.H8CSyncedAt, "forgotten via h8c"); uerr != nil {
			writeError(w, http.StatusInternalServerError, "update local purged_410 state: "+uerr.Error())
			return
		}
		s.notifyUI("sessions")
	}
	s.notifyUI("h8c")
	writeRawJSON(w, raw)
}
