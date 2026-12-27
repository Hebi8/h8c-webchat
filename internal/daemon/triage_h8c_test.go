package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Hebi8/h8c-webchat/internal/config"
	"github.com/Hebi8/h8c-webchat/internal/h8c"
	"github.com/Hebi8/h8c-webchat/internal/store"
	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

func startMockH8C(t *testing.T, handler http.Handler) string {
	t.Helper()
	// Short temp dir keeps Unix socket path < 104 bytes on macOS/Linux.
	dir, err := os.MkdirTemp("", "h8cd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	return sock
}

func TestTriagePromotionAndH8CSink(t *testing.T) {
	var mu sync.Mutex
	var ingested []string
	var lastReq h8c.WebchatRequest
	purged := map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"n1","name":"mac-local","protocol":1}`))
	})
	mux.HandleFunc("POST /v1/sessions/webchat", func(w http.ResponseWriter, r *http.Request) {
		var req h8c.WebchatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if purged[req.Key] {
			http.Error(w, "purged", http.StatusGone)
			return
		}
		lastReq = req
		ingested = append(ingested, req.Key)
		_ = json.NewEncoder(w).Encode(h8c.WebchatResponse{OK: true, NodeID: "n1", Key: req.Key, Rev: int64(len(ingested)), Count: len(req.Messages), Changed: true})
	})
	mux.HandleFunc("POST /v1/sessions/forget", func(w http.ResponseWriter, r *http.Request) {
		node := r.URL.Query().Get("node")
		mu.Lock()
		purged[r.URL.Query().Get("key")] = true
		mu.Unlock()
		if node == "" {
			node = "remote-resolved"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "node_id": node})
	})
	sock := startMockH8C(t, mux)

	home := t.TempDir()
	paths := makeIsolatedPaths(t, home, map[string]string{"H8C_SOCKET": sock})
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	srv, err := NewServer(Config{ListenAddr: "127.0.0.1:0", Paths: paths, Store: db, PairingToken: tok})
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, srvCancel := context.WithCancel(t.Context())
	baseURL, errCh, err := srv.Start(srvCtx)
	if err != nil {
		srvCancel()
		t.Fatal(err)
	}
	defer func() {
		srvCancel()
		<-errCh
	}()

	client := &http.Client{}

	// Health reports h8c_online=true when mock control.sock is up.
	resH, bodyH := doJSON(t, client, http.MethodGet, baseURL+"/api/v1/health", "", "", "", nil)
	if resH.StatusCode != http.StatusOK {
		t.Fatalf("health status=%d", resH.StatusCode)
	}
	var hResp struct {
		H8COnline bool `json:"h8c_online"`
	}
	if err := json.Unmarshal(bodyH, &hResp); err != nil || !hResp.H8COnline {
		t.Fatalf("expected h8c_online=true, got %s (err=%v)", bodyH, err)
	}

	conv := transcript.Conversation{
		Provider: "gemini", ConvID: "c_manual_1", AccountKey: "u0", Title: "Manual Triage",
		Messages: []transcript.Message{
			{TurnKey: "1", Seq: 1, Role: "user", Text: "hello"},
			{TurnKey: "2", Seq: 2, Role: "tool", Text: "ok"},
			{TurnKey: "3", Seq: 3, Role: "user", Text: "approved", IsApprovalEcho: true},
		},
	}
	res, body := doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upsert status=%d body=%s", res.StatusCode, body)
	}

	// Default wildcard route is manual -> stays pending_triage until promoted.
	sess, err := db.GetSession("gemini:c_manual_1")
	if err != nil || sess.TriageState != store.TriagePending {
		t.Fatalf("expected pending_triage, got %+v err=%v", sess, err)
	}

	// Promote via POST /api/v1/sessions/triage.
	res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/triage", tok, baseURL, "", map[string]any{
		"provider": "gemini", "conversation_id": "c_manual_1", "action": "promote_h8c",
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("triage status=%d body=%s", res.StatusCode, body)
	}
	mu.Lock()
	if len(lastReq.Messages) != 3 || lastReq.Messages[1].Role != "tool" || lastReq.Messages[2].Kind != "meta" {
		mu.Unlock()
		t.Fatalf("expected tool role and approval echo kind=meta preserved in h8c ingest, got %+v", lastReq.Messages)
	}
	mu.Unlock()
	sess, _ = db.GetSession("gemini:c_manual_1")
	wantKey := "webchat:gemini:c_5fmanual_5f1"
	if sess.TriageState != store.TriagePromoted || sess.H8CKey != wantKey || sess.H8CRev != 1 {
		t.Fatalf("expected promoted_h8c state with %s, got %+v", wantKey, sess)
	}

	// Second MV3 upsert on manual account auto-syncs rev 2 because thread is already promoted_h8c.
	conv.Messages = append(conv.Messages, transcript.Message{TurnKey: "4", Seq: 4, Role: "user", Text: "follow-up"})
	res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("second upsert status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_manual_1")
	if sess.H8CRev != 2 {
		t.Fatalf("expected manual-account promoted session to auto-sync rev 2, got h8c_rev=%d", sess.H8CRev)
	}

	// Switching account to archive_only blocks rev 3 from syncing to h8c.
	if _, err := db.UpsertAccount(store.Account{Provider: "gemini", AccountKey: "u0", CompilePolicy: "archive_only", InjectMode: "manual"}); err != nil {
		t.Fatal(err)
	}
	conv.Messages = append(conv.Messages, transcript.Message{TurnKey: "5", Seq: 5, Role: "user", Text: "private"})
	res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("third upsert status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_manual_1")
	if sess.H8CRev != 2 {
		t.Fatalf("expected archive_only to stop rev 3 from syncing to h8c, got h8c_rev=%d", sess.H8CRev)
	}

	// Filter GET /api/v1/sessions?triage_state=promoted_h8c.
	res, body = doJSON(t, client, http.MethodGet, baseURL+"/api/v1/sessions?triage_state=promoted_h8c", tok, baseURL, "", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("list filtered status=%d body=%s", res.StatusCode, body)
	}
	var filtered []store.Session
	if err := json.Unmarshal(body, &filtered); err != nil || len(filtered) != 1 {
		t.Fatalf("expected 1 promoted session, got %d (%s)", len(filtered), body)
	}

	// Forget on remote node must NOT purge local session.
	res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/h8c/forget", tok, baseURL, "", map[string]string{
		"key": wantKey,
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("remote forget status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_manual_1")
	if sess.TriageState != store.TriagePromoted {
		t.Fatalf("remote-resolved forget must not purge local session, got %+v", sess)
	}

	// Forget on local node n1 marks local session purged_410.
	res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/h8c/forget", tok, baseURL, "", map[string]string{
		"node": "n1", "key": wantKey,
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("forget status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_manual_1")
	if sess.TriageState != store.TriagePurged410 {
		t.Fatalf("expected purged_410 after local forget, got %+v", sess)
	}

	// H8C status proxy check.
	if res, body = doJSON(t, client, http.MethodGet, baseURL+"/api/v1/h8c/status", tok, baseURL, "", nil); res.StatusCode != http.StatusOK {
		t.Fatalf("h8c status=%d body=%s", res.StatusCode, body)
	}

	// ShouldAutoPromote matrix.
	if !store.ShouldAutoPromote(store.Account{CompilePolicy: "archive_only", InjectMode: "auto"}, store.TriagePending) {
		t.Fatalf("expected {archive_only, auto} to auto-promote to h8c")
	}
	if store.ShouldAutoPromote(store.Account{CompilePolicy: "archive_only", InjectMode: "manual"}, store.TriagePending) {
		t.Fatalf("expected {archive_only, manual} to stay blocked from h8c")
	}
	if store.ShouldAutoPromote(store.Account{CompilePolicy: "archive_only", InjectMode: "manual"}, store.TriagePromoted) {
		t.Fatalf("expected {archive_only, manual} to hard-block even promoted sessions")
	}
}
