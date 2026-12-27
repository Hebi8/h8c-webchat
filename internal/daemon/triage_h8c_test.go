package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestDefaultCaptureH8CSinkAndTriageBlocks(t *testing.T) {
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

	// 1. Auto-discovered account (default (*,*) inject_mode=manual, discovered=true) pushes immediately to h8c!
	resDisc, _ := doJSON(t, client, http.MethodPut, baseURL+"/api/v1/accounts", tok, baseURL, "", store.Account{
		Provider: "gemini", AccountKey: "gemini:u0_new", Label: "Primary", Discovered: true,
	})
	if resDisc.StatusCode != http.StatusOK {
		t.Fatalf("discover account status=%d", resDisc.StatusCode)
	}

	conv := transcript.Conversation{
		Provider: "gemini", ConvID: "c_default_1", AccountKey: "gemini:u0_new", Title: "Default Capture",
		UpdatedAtMs: 1000,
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
	wantKey := "webchat:gemini:c_5fdefault_5f1"
	sess, err := db.GetSession("gemini:c_default_1")
	if err != nil || sess.TriageState != store.TriagePromoted || sess.H8CKey != wantKey || sess.H8CRev != 1 {
		t.Fatalf("expected immediate promoted_h8c on default discovered account, got %+v err=%v", sess, err)
	}
	mu.Lock()
	if len(lastReq.Messages) != 3 || lastReq.Messages[1].Role != "tool" || lastReq.Messages[2].Kind != "meta" {
		mu.Unlock()
		t.Fatalf("expected tool role and approval echo kind=meta preserved in h8c ingest, got %+v", lastReq.Messages)
	}
	mu.Unlock()

	// 2. Even with inject_mode=off and compile_policy=archive_only, raw archiving to h8c continues!
	if _, err := db.UpsertAccount(store.Account{Provider: "gemini", AccountKey: "gemini:u0_new", CompilePolicy: "archive_only", InjectMode: "off"}); err != nil {
		t.Fatal(err)
	}
	conv.UpdatedAtMs = 2000
	conv.Messages = append(conv.Messages, transcript.Message{TurnKey: "4", Seq: 4, Role: "user", Text: "follow-up"})
	res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("second upsert status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_default_1")
	if sess.H8CRev != 2 {
		t.Fatalf("expected archive_only+off account to still archive rev 2 to h8c, got h8c_rev=%d", sess.H8CRev)
	}

	// 3. Explicit local_only triage tombstone blocks subsequent automatic pushes until explicitly promoted.
	res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/triage", tok, baseURL, "", map[string]any{
		"provider": "gemini", "conversation_id": "c_default_1", "action": "local_only",
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("local_only triage status=%d body=%s", res.StatusCode, body)
	}
	conv.UpdatedAtMs = 3000
	conv.Messages = append(conv.Messages, transcript.Message{TurnKey: "5", Seq: 5, Role: "user", Text: "stay local"})
	if res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv); res.StatusCode != http.StatusOK {
		t.Fatalf("local_only upsert status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_default_1")
	if sess.TriageState != store.TriageLocalOnly || sess.H8CRev != 2 {
		t.Fatalf("expected local_only to block auto push, got %+v", sess)
	}

	// Explicit promote_h8c pushes rev 3 again.
	res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/triage", tok, baseURL, "", map[string]any{
		"provider": "gemini", "conversation_id": "c_default_1", "action": "promote_h8c",
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("promote triage status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_default_1")
	if sess.TriageState != store.TriagePromoted || sess.H8CRev != 3 {
		t.Fatalf("expected promoted_h8c rev 3, got %+v", sess)
	}

	// 4. Forget on remote node must NOT purge local session; forget on local node marks purged_410.
	if res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/h8c/forget", tok, baseURL, "", map[string]string{
		"key": wantKey,
	}); res.StatusCode != http.StatusOK {
		t.Fatalf("remote forget status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_default_1")
	if sess.TriageState != store.TriagePromoted {
		t.Fatalf("remote-resolved forget must not purge local session, got %+v", sess)
	}
	if res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/h8c/forget", tok, baseURL, "", map[string]string{
		"node": "n1", "key": wantKey,
	}); res.StatusCode != http.StatusOK {
		t.Fatalf("forget status=%d body=%s", res.StatusCode, body)
	}
	sess, _ = db.GetSession("gemini:c_default_1")
	if sess.TriageState != store.TriagePurged410 {
		t.Fatalf("expected purged_410 after local forget, got %+v", sess)
	}

	// 5. External h8s config.json compile_policy=skip blocks pushing to h8c.
	if err := os.MkdirAll(paths.H8SConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{
		"web_accounts": [{"provider":"claude","account_key":"claude:private","compile_policy":"skip"}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	skipConv := transcript.Conversation{
		Provider: "claude", ConvID: "c_skip_1", AccountKey: "claude:private", UpdatedAtMs: 1000,
		Messages: []transcript.Message{{TurnKey: "1", Seq: 1, Role: "user", Text: "skip me"}},
	}
	if res, body = doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", skipConv); res.StatusCode != http.StatusOK {
		t.Fatalf("skip upsert status=%d body=%s", res.StatusCode, body)
	}
	skipSess, _ := db.GetSession("claude:c_skip_1")
	if skipSess.TriageState != store.TriagePending || skipSess.H8CRev != 0 {
		t.Fatalf("expected compile_policy=skip to block h8c push, got %+v", skipSess)
	}

	// 6. ShouldAutoPromote matrix.
	if !store.ShouldAutoPromote(store.Account{CompilePolicy: "compile", InjectMode: "manual", Discovered: true}, store.TriagePending) {
		t.Fatalf("expected default discovered manual account to archive to h8c")
	}
	if !store.ShouldAutoPromote(store.Account{CompilePolicy: "archive_only", InjectMode: "off"}, store.TriagePending) {
		t.Fatalf("expected archive_only + inject_mode=off to archive to h8c")
	}
	if store.ShouldAutoPromote(store.Account{CompilePolicy: "skip"}, store.TriagePending) {
		t.Fatalf("expected skip policy to block h8c push")
	}
	if store.ShouldAutoPromote(store.Account{CompilePolicy: "compile"}, store.TriagePurged410) {
		t.Fatalf("expected purged_410 tombstone to block h8c push")
	}
}

func TestTransientH8COutageBackfillsStrandedSessionsOnPullAndSync(t *testing.T) {
	var failOutage atomic.Bool
	failOutage.Store(true)

	var mu sync.Mutex
	pushed := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"n1","name":"mac-local","protocol":1}`))
	})
	mux.HandleFunc("POST /v1/sessions/webchat", func(w http.ResponseWriter, r *http.Request) {
		if failOutage.Load() {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		var req h8c.WebchatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		pushed[req.Key]++
		rev := int64(pushed[req.Key])
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(h8c.WebchatResponse{OK: true, NodeID: "n1", Key: req.Key, Rev: rev, Count: len(req.Messages), Changed: true})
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
	ctx, cancel := context.WithCancel(t.Context())
	baseURL, errCh, err := srv.Start(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		<-errCh
	}()

	client := &http.Client{Timeout: 5 * time.Second}

	// Capture two sessions while h8c returns 503, then advance extension cursor to 2000 / idle.
	for _, item := range []struct {
		id string
		ts int64
	}{
		{"c_outage_1", 1000},
		{"c_outage_2", 2000},
	} {
		conv := transcript.Conversation{
			Provider: "chatgpt", ConvID: item.id, AccountKey: "chatgpt:acct1", UpdatedAtMs: item.ts,
			Messages: []transcript.Message{{TurnKey: "1", Seq: 1, Role: "user", Text: item.id}},
		}
		res, body := doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("upsert %s during outage status=%d body=%s", item.id, res.StatusCode, body)
		}
	}
	resCur, _ := doJSON(t, client, http.MethodPut, baseURL+"/api/v1/sync/cursors", tok, baseURL, "", store.SyncCursor{
		Provider: "chatgpt", AccountKey: "chatgpt:acct1", Stream: "history", WatermarkMs: 2000, Status: "idle",
	})
	if resCur.StatusCode != http.StatusOK {
		t.Fatalf("cursor put status=%d", resCur.StatusCode)
	}
	mu.Lock()
	if len(pushed) != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 pushes during 503 outage, got %+v", pushed)
	}
	mu.Unlock()

	// Recover h8c and trigger POST /api/v1/sync/pull -> returns promptly while background sweep backfills BOTH stranded sessions.
	failOutage.Store(false)
	resPull, bodyPull := doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sync/pull", tok, baseURL, "", map[string]string{})
	if resPull.StatusCode != http.StatusOK {
		t.Fatalf("pull status=%d body=%s", resPull.StatusCode, bodyPull)
	}
	k1 := h8c.FormatWebchatKey("chatgpt", "c_outage_1")
	k2 := h8c.FormatWebchatKey("chatgpt", "c_outage_2")
	waitUntil := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitUntil) {
		mu.Lock()
		n1, n2 := pushed[k1], pushed[k2]
		mu.Unlock()
		if n1 == 1 && n2 == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	got1, got2 := pushed[k1], pushed[k2]
	mu.Unlock()
	if got1 != 1 || got2 != 1 {
		t.Fatalf("expected both stranded sessions pushed on pull recovery, got %s=%d %s=%d", k1, got1, k2, got2)
	}

	// Second outage on a 3rd session + recovery via normal incremental GET /api/v1/sync/state (no pull).
	failOutage.Store(true)
	conv3 := transcript.Conversation{
		Provider: "chatgpt", ConvID: "c_outage_3", AccountKey: "chatgpt:acct1", UpdatedAtMs: 3000,
		Messages: []transcript.Message{{TurnKey: "1", Seq: 1, Role: "user", Text: "c_outage_3"}},
	}
	doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv3)

	failOutage.Store(false)
	resState, _ := doJSON(t, client, http.MethodGet, baseURL+"/api/v1/sync/state", tok, baseURL, "", nil)
	if resState.StatusCode != http.StatusOK {
		t.Fatalf("sync/state status=%d", resState.StatusCode)
	}
	k3 := h8c.FormatWebchatKey("chatgpt", "c_outage_3")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := pushed[k3]
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	got3 := pushed[k3]
	mu.Unlock()
	if got3 != 1 {
		t.Fatalf("expected stranded session %s to backfill on incremental sync/state, got count=%d", k3, got3)
	}
}
