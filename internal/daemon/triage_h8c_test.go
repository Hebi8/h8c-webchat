package daemon

import (
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/h8c-webchat/internal/h8c"
	"github.com/Hebi8/h8c-webchat/internal/h8c/h8ctest"
	"github.com/Hebi8/h8c-webchat/internal/store"
	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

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
	sock := h8ctest.StartServer(t, mux)

	baseURL, _, db, paths, tok := startTestDaemon(t, map[string]string{"H8C_SOCKET": sock}, nil)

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
	pushedCh := make(chan string, 16)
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
		pushedCh <- req.Key
		_ = json.NewEncoder(w).Encode(h8c.WebchatResponse{OK: true, NodeID: "n1", Key: req.Key, Rev: rev, Count: len(req.Messages), Changed: true})
	})
	sock := h8ctest.StartServer(t, mux)

	baseURL, _, _, _, tok := startTestDaemon(t, map[string]string{"H8C_SOCKET": sock}, nil)

	client := &http.Client{Timeout: 5 * time.Second}
	waitForKeys := func(keys ...string) {
		t.Helper()
		want := map[string]bool{}
		for _, k := range keys {
			want[k] = true
		}
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for len(want) > 0 {
			select {
			case k := <-pushedCh:
				delete(want, k)
			case <-timer.C:
				t.Fatalf("timed out waiting for pushed keys: %v", want)
			}
		}
	}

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
	waitForKeys(k1, k2)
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
	waitForKeys(k3)
	mu.Lock()
	got3 := pushed[k3]
	mu.Unlock()
	if got3 != 1 {
		t.Fatalf("expected stranded session %s to backfill on incremental sync/state, got count=%d", k3, got3)
	}
}

func TestH8CSyncedAtClockSkewAndExternalScopeChange(t *testing.T) {
	var mu sync.Mutex
	var reqs []h8c.WebchatRequest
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
		reqs = append(reqs, req)
		rev := int64(len(reqs))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(h8c.WebchatResponse{OK: true, NodeID: "n1", Key: req.Key, Rev: rev, Count: len(req.Messages), Changed: true})
	})
	sock := h8ctest.StartServer(t, mux)

	baseURL, srv, db, paths, tok := startTestDaemon(t, map[string]string{"H8C_SOCKET": sock}, nil)
	if err := os.MkdirAll(paths.H8SConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertAccount(store.Account{
		Provider: "gemini", AccountKey: "gemini:acct_scope", Scope: "workspace:local",
	}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Future upstream timestamp (clock skew) must be pushed strictly once and not re-pushed on sweep.
	futureTS := time.Now().UnixMilli() + 60_000
	conv := transcript.Conversation{
		Provider: "gemini", ConvID: "c_skew_1", AccountKey: "gemini:acct_scope", UpdatedAtMs: futureTS,
		Messages: []transcript.Message{{TurnKey: "1", Seq: 1, Role: "user", Text: "skew"}},
	}
	if res, body := doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv); res.StatusCode != http.StatusOK {
		t.Fatalf("upsert skew status=%d body=%s", res.StatusCode, body)
	}
	srv.SweepAutoPromotableSessions(ctx)
	mu.Lock()
	if len(reqs) != 1 || reqs[0].Project != "workspace:local" {
		mu.Unlock()
		t.Fatalf("expected 1 push with workspace:local, got %+v", reqs)
	}
	mu.Unlock()

	// 2. Editing external h8s config.json scope re-promotes already-promoted session with new Project.
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{
		"web_accounts": [{"provider":"gemini","account_key":"gemini:acct_scope","scope":"repo:Hebi8/h8c-webchat"}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.SweepAutoPromotableSessions(ctx)
	mu.Lock()
	if len(reqs) != 2 || reqs[1].Project != "repo:Hebi8/h8c-webchat" {
		mu.Unlock()
		t.Fatalf("expected 2nd push with repo:Hebi8/h8c-webchat, got %+v", reqs)
	}
	mu.Unlock()

	// 3. Clearing external override re-promotes with local route Project while keeping db.ResolveRoute unchanged.
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{"web_accounts":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.SweepAutoPromotableSessions(ctx)
	mu.Lock()
	if len(reqs) != 3 || reqs[2].Project != "workspace:local" {
		mu.Unlock()
		t.Fatalf("expected 3rd push reverted to workspace:local, got %+v", reqs)
	}
	mu.Unlock()
	localRoute, err := db.ResolveRoute("gemini", "gemini:acct_scope")
	if err != nil || localRoute.Scope != "workspace:local" {
		t.Fatalf("expected local route unchanged as workspace:local, got %+v err=%v", localRoute, err)
	}

	// 4. Uploading a new session while an external config.json scope override is ALREADY active
	// must push strictly ONCE (not twice) even after SweepAutoPromotableSessions runs.
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{
		"web_accounts": [{"provider":"gemini","account_key":"gemini:acct_scope","scope":"repo:Hebi8/active"}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	conv2 := transcript.Conversation{
		Provider: "gemini", ConvID: "c_active_override", AccountKey: "gemini:acct_scope", UpdatedAtMs: time.Now().UnixMilli(),
		Messages: []transcript.Message{{TurnKey: "1", Seq: 1, Role: "user", Text: "once"}},
	}
	if res, body := doJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", tok, baseURL, "", conv2); res.StatusCode != http.StatusOK {
		t.Fatalf("upsert active override status=%d body=%s", res.StatusCode, body)
	}
	srv.SweepAutoPromotableSessions(ctx)
	activeKey := h8c.FormatWebchatKey("gemini", "c_active_override")
	activeCount := 0
	mu.Lock()
	for _, r := range reqs {
		if r.Key == activeKey {
			activeCount++
			if r.Project != "repo:Hebi8/active" {
				mu.Unlock()
				t.Fatalf("expected project repo:Hebi8/active for %s, got %s", activeKey, r.Project)
			}
		}
	}
	mu.Unlock()
	if activeCount != 1 {
		t.Fatalf("expected strictly 1 push for %s after sweep, got %d", activeKey, activeCount)
	}

	// 5. Updating external config.json scope across >=2 promoted sessions in the same account reconciles both without rev collision.
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{
		"web_accounts": [{"provider":"gemini","account_key":"gemini:acct_scope","scope":"repo:Hebi8/multi"}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if swept, serr := srv.SweepAutoPromotableSessions(ctx); serr != nil || swept != 2 {
		t.Fatalf("expected multi-session external scope change to re-promote 2 sessions, got swept=%d err=%v", swept, serr)
	}
	mu.Lock()
	beforeUnrelated := len(reqs)
	mu.Unlock()
	if resUnrel, bodyUnrel := doJSON(t, client, http.MethodPut, baseURL+"/api/v1/accounts", tok, baseURL, "", store.Account{
		Provider: "chatgpt", AccountKey: "chatgpt:other_acct", Scope: "workspace:other",
	}); resUnrel.StatusCode != http.StatusOK {
		t.Fatalf("put unrelated account status=%d body=%s", resUnrel.StatusCode, bodyUnrel)
	}
	if swept, serr := srv.SweepAutoPromotableSessions(ctx); serr != nil || swept != 0 {
		t.Fatalf("unrelated local account edit must not re-promote externally overridden account, got swept=%d err=%v", swept, serr)
	}
	mu.Lock()
	afterUnrelated := len(reqs)
	mu.Unlock()
	if afterUnrelated != beforeUnrelated {
		t.Fatalf("expected 0 extra pushes after unrelated account edit, before=%d after=%d", beforeUnrelated, afterUnrelated)
	}
}
