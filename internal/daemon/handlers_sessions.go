package daemon

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Hebi8/h8c-webchat/internal/h8c"
	"github.com/Hebi8/h8c-webchat/internal/store"
	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	afterRev, _ := strconv.ParseInt(q.Get("after_rev"), 10, 64)
	filter := store.SessionFilter{
		AfterRev:     afterRev,
		TopLevelOnly: q.Get("top_level") == "1" && strings.TrimSpace(q.Get("q")) == "",
		Provider:     strings.TrimSpace(q.Get("provider")),
		AccountKey:   strings.TrimSpace(q.Get("account_key")),
		TasksOnly:    q.Get("tasks_only") == "1",
		TriageState:  strings.TrimSpace(q.Get("triage_state")),
		Query:        q.Get("q"),
		Limit:        limit,
	}
	list, err := s.store.ListSessions(filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleUpsertSession(w http.ResponseWriter, r *http.Request) {
	if s.isInstallDisabled(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"paused": true,
		})
		return
	}
	var conv transcript.Conversation
	if err := readJSON(w, r, 32<<20, &conv); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	unlock := s.lockKey("h8c:" + h8c.FormatWebchatKey(strings.TrimSpace(conv.Provider), strings.TrimSpace(conv.ConvID)))
	rev, err := s.store.UpsertSession(conv)
	if err != nil {
		unlock()
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	promotedOK := false
	if s.h8c != nil {
		if _, perr := s.promoteSessionLocked(r.Context(), conv.SessionKey(), true); perr == nil {
			promotedOK = true
		}
	}
	unlock()
	if promotedOK {
		s.runBackgroundSweep()
	}
	s.notifyUI("sessions")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"rev":         rev,
		"session_key": conv.SessionKey(),
	})
}

type sessionTreeNode struct {
	Session  store.Session        `json:"session"`
	Messages []transcript.Message `json:"messages"`
	Children []sessionTreeNode    `json:"children,omitempty"`
}

func (s *Server) loadSessionTree(sessionKey string, depth int, visited map[string]bool) (sessionTreeNode, error) {
	visited[sessionKey] = true
	sess, err := s.store.GetSession(sessionKey)
	if err != nil {
		return sessionTreeNode{}, err
	}
	msgs, err := s.store.GetMessages(sessionKey)
	if err != nil {
		return sessionTreeNode{}, err
	}
	node := sessionTreeNode{
		Session:  sess,
		Messages: msgs,
		Children: []sessionTreeNode{},
	}
	if depth <= 0 {
		return node, nil
	}
	kids, err := s.store.ListSessions(store.SessionFilter{ParentKey: &sessionKey})
	if err != nil {
		return sessionTreeNode{}, err
	}
	for _, k := range kids {
		if visited[k.SessionKey] {
			continue
		}
		childNode, cerr := s.loadSessionTree(k.SessionKey, depth-1, visited)
		if cerr != nil {
			return sessionTreeNode{}, cerr
		}
		node.Children = append(node.Children, childNode)
	}
	return node, nil
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		writeError(w, http.StatusBadRequest, "missing key parameter")
		return
	}
	depth := 0
	if r.URL.Query().Get("tree") != "0" {
		depth = 2
	}
	tree, err := s.loadSessionTree(key, depth, map[string]bool{})
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tree)
}

func (s *Server) handlePendingSubsessions(w http.ResponseWriter, r *http.Request) {
	if s.isInstallDisabled(r) {
		writeJSON(w, http.StatusOK, []store.QueuedChild{})
		return
	}
	q := r.URL.Query()
	items, err := s.store.PendingChildren(q.Get("provider"), q.Get("account_key"), 50)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleUpdateSubsessionState(w http.ResponseWriter, r *http.Request) {
	if s.isInstallDisabled(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"paused": true,
		})
		return
	}
	var req struct {
		Provider string `json:"provider"`
		ChildID  string `json:"child_id"`
		State    string `json:"state"`
	}
	if err := readJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.UpdateChildState(req.Provider, req.ChildID, req.State); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.notifyUI("sync")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
