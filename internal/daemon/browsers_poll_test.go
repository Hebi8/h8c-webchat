package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/h8c-webchat/internal/browsers"
	"github.com/Hebi8/h8c-webchat/internal/config"
	"github.com/Hebi8/h8c-webchat/internal/store"
	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

type pollEventsResp struct {
	Events []map[string]any `json:"events"`
}

func TestOneClickPairingDisabledGateReloadAndPostShutdown(t *testing.T) {
	home := t.TempDir()
	paths := makeIsolatedPaths(t, home, nil)
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var openedMu sync.Mutex
	var openedCmds [][]string

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv, err := NewServer(Config{
		ListenAddr:   "127.0.0.1:0",
		Paths:        paths,
		Store:        db,
		PairingToken: tok,
		BrowserDiscover: func() []browsers.Browser {
			return []browsers.Browser{
				{ID: "safari", Name: "Safari", Engine: "safari", BundleID: "com.apple.Safari", AppPath: "/Applications/Safari.app", Version: "27.3"},
				{ID: "chrome", Name: "Google Chrome", Engine: "chromium", BundleID: "com.google.Chrome", AppPath: "/Applications/Google Chrome.app", Version: "159.0"},
			}
		},
		OpenCommand: func(_ context.Context, name string, args ...string) error {
			openedMu.Lock()
			openedCmds = append(openedCmds, append([]string{name}, args...))
			openedMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	base, errCh, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(paths.ManagedExtensionDir(), "manifest.json")); err != nil {
		t.Fatalf("expected managed extension manifest.json on startup: %v", err)
	}

	client := &http.Client{Timeout: 5 * time.Second}

	// 1. safari-web-extension origin allowed.
	resSafariOrigin, _ := doJSON(t, client, "GET", base+"/api/v1/accounts", tok, "safari-web-extension://A1B2C3D4-E5F6-4789-ABCD-0123456789AB", "", nil)
	if resSafariOrigin.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on safari-web-extension Origin, got %d", resSafariOrigin.StatusCode)
	}

	// 2. Action=pair with no_open=true issues ticket without launching browser.
	resNoOpen, bodyNoOpen := doJSON(t, client, "POST", base+"/api/v1/browsers/action", tok, base, "", map[string]any{
		"browser_id": "chrome",
		"action":     "pair",
		"no_open":    true,
	})
	if resNoOpen.StatusCode != http.StatusOK {
		t.Fatalf("pair no_open status=%d body=%s", resNoOpen.StatusCode, bodyNoOpen)
	}
	openedMu.Lock()
	if len(openedCmds) != 0 {
		openedMu.Unlock()
		t.Fatalf("expected no_open=true not to launch browser, got %v", openedCmds)
	}
	openedMu.Unlock()

	// 3. Action=pair issues single-use ticket and serves /ext/pair page.
	resAct, bodyAct := doJSON(t, client, "POST", base+"/api/v1/browsers/action", tok, base, "", map[string]string{
		"browser_id": "safari",
		"action":     "pair",
	})
	if resAct.StatusCode != http.StatusOK {
		t.Fatalf("browsers/action pair status=%d body=%s", resAct.StatusCode, bodyAct)
	}
	var actResp struct {
		OK                  bool   `json:"ok"`
		PairURL             string `json:"pair_url"`
		ManagedExtensionDir string `json:"managed_extension_dir"`
	}
	if err := json.Unmarshal(bodyAct, &actResp); err != nil || !actResp.OK || actResp.PairURL == "" || actResp.ManagedExtensionDir == "" {
		t.Fatalf("unexpected pair action response: %s", bodyAct)
	}
	parsedPair, err := url.Parse(actResp.PairURL)
	if err != nil {
		t.Fatal(err)
	}
	fragParams, _ := url.ParseQuery(parsedPair.Fragment)
	ticket := fragParams.Get("ticket")
	if !strings.HasPrefix(ticket, "swcp_") {
		t.Fatalf("expected swcp_ ticket in fragment, got %q", actResp.PairURL)
	}

	pairPageRes, err := client.Get(base + "/ext/pair?browser=safari")
	if err != nil {
		t.Fatal(err)
	}
	pairPageBody, _ := io.ReadAll(pairPageRes.Body)
	pairPageRes.Body.Close()
	if pairPageRes.StatusCode != http.StatusOK ||
		!bytes.Contains(pairPageBody, []byte("bridgeReady")) ||
		!bytes.Contains(pairPageBody, []byte("window.location.reload()")) {
		t.Fatalf("unexpected /ext/pair page: status=%d", pairPageRes.StatusCode)
	}

	// 4. Exchange ticket once -> succeeds; replay -> 401.
	resEx, bodyEx := doJSON(t, client, "POST", base+"/api/v1/ext/pair/exchange", "", "safari-web-extension://A1B2C3D4-E5F6-4789-ABCD-0123456789AB", "", map[string]string{
		"ticket":     ticket,
		"install_id": "swci_safari_01",
		"version":    "0.0.9",
	})
	if resEx.StatusCode != http.StatusOK {
		t.Fatalf("pair exchange failed: status=%d body=%s", resEx.StatusCode, bodyEx)
	}
	resReplay, _ := doJSON(t, client, "POST", base+"/api/v1/ext/pair/exchange", "", "safari-web-extension://A1B2C3D4-E5F6-4789-ABCD-0123456789AB", "", map[string]string{
		"ticket":     ticket,
		"install_id": "swci_safari_01",
	})
	if resReplay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed pair ticket, got %d", resReplay.StatusCode)
	}

	// 5. Connect WS, verify disabled gating & unpair revocation.
	wsURL := strings.Replace(base, "http://", "ws://", 1) + "/api/v1/ws"
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"safari-web-extension://A1B2C3D4-E5F6-4789-ABCD-0123456789AB"}},
	})
	if err != nil {
		t.Fatalf("dial safari ws: %v", err)
	}
	defer wsConn.CloseNow()
	authRaw, _ := json.Marshal(map[string]string{
		"type":          "auth",
		"token":         tok,
		"client":        "extension",
		"install_id":    "swci_safari_01",
		"version":       "0.0.9",
		"browser_id":    "safari",
		"browser_label": "Safari",
	})
	_ = wsConn.Write(ctx, websocket.MessageText, authRaw)
	if _, readyMsg, err := wsConn.Read(ctx); err != nil || !bytes.Contains(readyMsg, []byte(`"ready"`)) {
		t.Fatalf("expected ready frame, got %q err=%v", readyMsg, err)
	}

	resDisable, _ := doJSON(t, client, "PUT", base+"/api/v1/browsers/installs", tok, base, "", map[string]any{
		"install_id": "swci_safari_01",
		"enabled":    false,
	})
	if resDisable.StatusCode != http.StatusOK {
		t.Fatalf("PUT disable install status=%d", resDisable.StatusCode)
	}
	if _, stateMsg, err := wsConn.Read(ctx); err != nil || !bytes.Contains(stateMsg, []byte(`"install_state"`)) || !bytes.Contains(stateMsg, []byte(`"enabled":false`)) {
		t.Fatalf("expected install_state enabled=false frame, got %q err=%v", stateMsg, err)
	}
	if delivered := srv.TriggerExtensionPull("gemini"); delivered != 0 {
		t.Fatalf("disabled install must be skipped by TriggerExtensionPull, got delivered=%d", delivered)
	}

	// Disabled X-Spine-Install-ID short-circuits /sessions, /sync/cursors, and /spine/open.
	sessPayload, _ := json.Marshal(transcript.Conversation{
		Provider: "gemini", ConvID: "c_paused_01", AccountKey: "gemini:acct1", Kind: "chat", UpdatedAtMs: 1766000000000,
		Messages: []transcript.Message{{TurnKey: "t1", Role: "user", Text: "Should not ingest"}},
	})
	sessReq, _ := http.NewRequest("POST", base+"/api/v1/sessions", bytes.NewReader(sessPayload))
	sessReq.Header.Set("Authorization", "Bearer "+tok)
	sessReq.Header.Set("Content-Type", "application/json")
	sessReq.Header.Set("X-Spine-Install-ID", "swci_safari_01")
	sessRes, err := client.Do(sessReq)
	if err != nil {
		t.Fatal(err)
	}
	sessBody, _ := io.ReadAll(sessRes.Body)
	sessRes.Body.Close()
	if sessRes.StatusCode != http.StatusOK || !bytes.Contains(sessBody, []byte(`"paused":true`)) {
		t.Fatalf("expected paused short-circuit on /api/v1/sessions, got %d %s", sessRes.StatusCode, sessBody)
	}

	// Unpair sends unpair frame and permanently blocks offline reconnect.
	if resDel, _ := doJSON(t, client, "DELETE", base+"/api/v1/browsers/installs?install_id=swci_safari_01", tok, base, "", nil); resDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE install status=%d", resDel.StatusCode)
	}
	if _, unpairMsg, err := wsConn.Read(ctx); err != nil || !bytes.Contains(unpairMsg, []byte(`"unpair"`)) {
		t.Fatalf("expected unpair frame, got %q err=%v", unpairMsg, err)
	}

	// Verify ShutdownAndWait releases the listener cleanly before returning.
	srv.ShutdownAndWait()
	<-errCh
	if _, gerr := client.Get(base + "/api/v1/health"); gerr == nil {
		t.Fatal("expected listener to be closed after ShutdownAndWait")
	}
}

func TestSafariExtPollLifecycleQueueShutdownAndStalledBody(t *testing.T) {
	home := t.TempDir()
	paths := makeIsolatedPaths(t, home, nil)
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv, err := NewServer(Config{
		ListenAddr:   "127.0.0.1:0",
		Paths:        paths,
		Store:        db,
		PairingToken: tok,
	})
	if err != nil {
		t.Fatal(err)
	}
	base, errCh, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	safariOrigin := "safari-web-extension://A1B2C3D4-E5F6-4789-ABCD-0123456789AB"

	// 1. Handshake registers presence and returns ready.
	resHS, bodyHS := doJSON(t, client, "POST", base+"/api/v1/ext/poll", tok, safariOrigin, "", map[string]any{
		"install_id": "swci_safari_poll",
		"version":    "0.2.0",
		"handshake":  true,
		"wait_ms":    0,
	})
	if resHS.StatusCode != http.StatusOK {
		t.Fatalf("handshake poll status=%d body=%s", resHS.StatusCode, bodyHS)
	}
	var hsResp pollEventsResp
	_ = json.Unmarshal(bodyHS, &hsResp)
	if len(hsResp.Events) != 1 || hsResp.Events[0]["type"] != "ready" {
		t.Fatalf("unexpected handshake events: %+v", hsResp.Events)
	}

	// 2. Between-poll buffered pull delivery.
	if delivered := srv.TriggerExtensionPull("claude"); delivered != 1 {
		t.Fatalf("expected delivered=1, got %d", delivered)
	}
	_, bodyDrain := doJSON(t, client, "POST", base+"/api/v1/ext/poll", tok, safariOrigin, "", map[string]any{
		"install_id": "swci_safari_poll",
		"version":    "0.2.0",
		"wait_ms":    25000,
	})
	var drainResp pollEventsResp
	_ = json.Unmarshal(bodyDrain, &drainResp)
	if len(drainResp.Events) != 1 || drainResp.Events[0]["type"] != "pull" || drainResp.Events[0]["provider"] != "claude" {
		t.Fatalf("expected buffered claude pull event, got %+v", drainResp.Events)
	}

	// 2b. Aborting a parked long-poll while frames are buffered in client.send must preserve them (FIFO) for the next poll.
	parkedClient := &wsClient{
		send:      make(chan []byte, 4),
		stopCh:    make(chan struct{}),
		isPoll:    true,
		token:     tok,
		installID: "swci_safari_poll",
		version:   "0.2.0",
		browserID: "safari",
	}
	if _, parked, _, _, ok, _ := srv.ws.beginPoll(parkedClient, true, nil, nil, func() (time.Time, bool) {
		return time.Time{}, true
	}); !ok || !parked {
		t.Fatalf("expected beginPoll to park client (ok=%v parked=%v)", ok, parked)
	}
	parkedClient.send <- []byte(`{"type":"pull","provider":"gemini"}`)
	parkedClient.send <- []byte(`{"type":"pull","provider":"claude"}`)
	srv.ws.abortPoll(parkedClient)

	_, bodyPreserved := doJSON(t, client, "POST", base+"/api/v1/ext/poll", tok, safariOrigin, "", map[string]any{
		"install_id": "swci_safari_poll",
		"version":    "0.2.0",
		"wait_ms":    0,
	})
	var preservedResp pollEventsResp
	_ = json.Unmarshal(bodyPreserved, &preservedResp)
	if len(preservedResp.Events) != 2 ||
		preservedResp.Events[0]["type"] != "pull" || preservedResp.Events[0]["provider"] != "gemini" ||
		preservedResp.Events[1]["type"] != "pull" || preservedResp.Events[1]["provider"] != "claude" {
		t.Fatalf("expected aborted poll frames preserved in FIFO order, got %+v", preservedResp.Events)
	}

	// 2c. A stale poll's buffered unpair frame must NOT leak into a newly re-paired lease after clearPoll.
	staleClient := &wsClient{
		send:      make(chan []byte, 4),
		stopCh:    make(chan struct{}),
		isPoll:    true,
		token:     tok,
		installID: "swci_safari_poll",
		version:   "0.2.0",
		browserID: "safari",
	}
	if _, parked, _, _, ok, _ := srv.ws.beginPoll(staleClient, true, nil, nil, func() (time.Time, bool) {
		return time.Time{}, true
	}); !ok || !parked {
		t.Fatalf("expected staleClient to park (ok=%v parked=%v)", ok, parked)
	}
	staleClient.send <- []byte(`{"type":"unpair"}`)
	srv.ws.clearPoll("swci_safari_poll")
	// Re-pair handshake supersedes staleClient across a new *pollState lease and must NOT inherit its unpair frame.
	_, bodyRepair := doJSON(t, client, "POST", base+"/api/v1/ext/poll", tok, safariOrigin, "", map[string]any{
		"install_id": "swci_safari_poll",
		"version":    "0.2.0",
		"handshake":  true,
		"wait_ms":    0,
	})
	var repairResp pollEventsResp
	_ = json.Unmarshal(bodyRepair, &repairResp)
	for _, ev := range repairResp.Events {
		if ev["type"] == "unpair" {
			t.Fatalf("stale unpair leaked into handshake response across poll leases: %+v", repairResp.Events)
		}
	}
	srv.ws.abortPoll(staleClient)
	_, bodyAfterStale := doJSON(t, client, "POST", base+"/api/v1/ext/poll", tok, safariOrigin, "", map[string]any{
		"install_id": "swci_safari_poll",
		"version":    "0.2.0",
		"wait_ms":    0,
	})
	var afterStaleResp pollEventsResp
	_ = json.Unmarshal(bodyAfterStale, &afterStaleResp)
	for _, ev := range afterStaleResp.Events {
		if ev["type"] == "unpair" {
			t.Fatalf("stale unpair frame leaked into new poll lease: %+v", afterStaleResp.Events)
		}
	}

	// 3. Stalled Expect: 100-continue body must NEVER deadlock ShutdownAndWait.
	hostPort := strings.TrimPrefix(base, "http://")
	conn, err := net.DialTimeout("tcp", hostPort, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rawReq := fmt.Sprintf(
		"POST /api/v1/ext/poll HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 64\r\nExpect: 100-continue\r\n\r\n",
		hostPort, safariOrigin, tok,
	)
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	statusLine, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "100 Continue") {
		t.Fatalf("expected 100 Continue, got %q err=%v", statusLine, err)
	}

	shutDone := make(chan struct{})
	go func() {
		srv.ShutdownAndWait()
		<-errCh
		close(shutDone)
	}()
	select {
	case <-shutDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ShutdownAndWait deadlocked on stalled Expect: 100-continue poll request body")
	}
}

func TestDisabledInstallBlocksDiscoveredAccountAndPendingSubsessions(t *testing.T) {
	base, _, db, _, tok := startTestDaemon(t, nil, nil)

	client := &http.Client{Timeout: 5 * time.Second}
	if res, body := doJSON(t, client, "POST", base+"/api/v1/ext/poll", tok, "safari-web-extension://A1B2C3D4-E5F6-4789-ABCD-0123456789AB", "", map[string]any{
		"install_id": "swci_paused",
		"version":    "0.2.0",
		"handshake":  true,
		"wait_ms":    0,
	}); res.StatusCode != http.StatusOK {
		t.Fatalf("handshake install status=%d body=%s", res.StatusCode, body)
	}
	if res, body := doJSON(t, client, "PUT", base+"/api/v1/browsers/installs", tok, base, "", map[string]any{
		"install_id": "swci_paused",
		"enabled":    false,
	}); res.StatusCode != http.StatusOK {
		t.Fatalf("disable install status=%d body=%s", res.StatusCode, body)
	}

	acctPayload, _ := json.Marshal(store.Account{Provider: "gemini", AccountKey: "gemini:paused_disc", Label: "Paused", Discovered: true})
	acctReq, _ := http.NewRequest("PUT", base+"/api/v1/accounts", bytes.NewReader(acctPayload))
	acctReq.Header.Set("Authorization", "Bearer "+tok)
	acctReq.Header.Set("Content-Type", "application/json")
	acctReq.Header.Set("X-Spine-Install-ID", "swci_paused")
	acctRes, err := client.Do(acctReq)
	if err != nil {
		t.Fatal(err)
	}
	acctRes.Body.Close()
	if acctRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on disabled discovered account PUT, got %d", acctRes.StatusCode)
	}
	if accts, _ := db.ListAccounts(); len(accts) != 1 {
		t.Fatalf("disabled discovered account PUT must not mutate web_accounts, got %+v", accts)
	}
	if _, err := db.UpsertSession(transcript.Conversation{
		Provider: "gemini", ConvID: "c_parent_q", AccountKey: "gemini:acct1", Kind: "task", UpdatedAtMs: 1766000000000,
		Messages: []transcript.Message{{TurnKey: "t1", Role: "user", Text: "parent"}}, ChildIDs: []string{"c_child_q"},
	}); err != nil {
		t.Fatal(err)
	}
	pendReq, _ := http.NewRequest("GET", base+"/api/v1/subsessions/pending?provider=gemini", nil)
	pendReq.Header.Set("Authorization", "Bearer "+tok)
	pendReq.Header.Set("X-Spine-Install-ID", "swci_paused")
	pendRes, err := client.Do(pendReq)
	if err != nil {
		t.Fatal(err)
	}
	pendBody, _ := io.ReadAll(pendRes.Body)
	pendRes.Body.Close()
	if pendRes.StatusCode != http.StatusOK || strings.TrimSpace(string(pendBody)) != "[]" {
		t.Fatalf("expected empty pending subsessions for disabled install, got %d %s", pendRes.StatusCode, pendBody)
	}
}

func TestSafariExtensionDiscoveryAndPairAction(t *testing.T) {
	home := t.TempDir()
	paths := makeIsolatedPaths(t, home, nil)
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var (
		safariMu   sync.Mutex
		safariInfo = browsers.SafariExtensionInfo{
			Supported:   true,
			Installed:   true,
			HostAppPath: "/Users/alice/Applications/H8CWebChat.app",
			AppexPath:   "/Users/alice/Applications/H8CWebChat.app/Contents/PlugIns/H8CWebChatExtension.appex",
			BundleID:    browsers.SafariExtensionBundleID,
			Version:     "v0.1.2-rc.1",
		}
		cmdsMu sync.Mutex
		cmds   [][]string
	)
	resetCmds := func() {
		cmdsMu.Lock()
		cmds = nil
		cmdsMu.Unlock()
	}
	snapshotCmds := func() [][]string {
		cmdsMu.Lock()
		defer cmdsMu.Unlock()
		out := make([][]string, len(cmds))
		copy(out, cmds)
		return out
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv, err := NewServer(Config{
		ListenAddr:   "127.0.0.1:0",
		Paths:        paths,
		Store:        db,
		PairingToken: tok,
		BrowserDiscover: func() []browsers.Browser {
			return []browsers.Browser{
				{ID: "safari", Name: "Safari", Engine: "safari", BundleID: "com.apple.Safari", AppPath: "/Applications/Safari.app"},
				{ID: "chrome", Name: "Google Chrome", Engine: "chromium", BundleID: "com.google.Chrome", AppPath: "/Applications/Google Chrome.app"},
			}
		},
		SafariDiscover: func() browsers.SafariExtensionInfo {
			safariMu.Lock()
			defer safariMu.Unlock()
			return safariInfo
		},
		OpenCommand: func(_ context.Context, name string, args ...string) error {
			cmdsMu.Lock()
			cmds = append(cmds, append([]string{name}, args...))
			cmdsMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	base, errCh, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		<-errCh
	})

	client := &http.Client{Timeout: 5 * time.Second}

	// 1. GET /api/v1/browsers exposes safari_extension.
	resList, bodyList := doJSON(t, client, "GET", base+"/api/v1/browsers", tok, base, "", nil)
	if resList.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/browsers status=%d body=%s", resList.StatusCode, bodyList)
	}
	var listResp struct {
		SafariExtension browsers.SafariExtensionInfo `json:"safari_extension"`
	}
	if err := json.Unmarshal(bodyList, &listResp); err != nil || !listResp.SafariExtension.Installed || listResp.SafariExtension.Version != "v0.1.2-rc.1" {
		t.Fatalf("unexpected safari_extension in /api/v1/browsers: %s", bodyList)
	}

	// 2. Pair safari with no online Safari install syncs registration, opens pair URL, and launches H8CWebChat.app on darwin.
	resetCmds()
	resPair, bodyPair := doJSON(t, client, "POST", base+"/api/v1/browsers/action", tok, base, "", map[string]any{
		"browser_id": "safari",
		"action":     "pair",
	})
	if resPair.StatusCode != http.StatusOK {
		t.Fatalf("pair safari status=%d body=%s", resPair.StatusCode, bodyPair)
	}
	var pairResp struct {
		PairURL         string                        `json:"pair_url"`
		SafariExtension *browsers.SafariExtensionInfo `json:"safari_extension"`
	}
	if err := json.Unmarshal(bodyPair, &pairResp); err != nil || pairResp.SafariExtension == nil || !pairResp.SafariExtension.Installed {
		t.Fatalf("expected safari_extension in pair response: %s", bodyPair)
	}
	if runtime.GOOS == "darwin" {
		got := snapshotCmds()
		if len(got) != 4 ||
			!strings.HasSuffix(got[0][0], "lsregister") || got[0][2] != safariInfo.HostAppPath ||
			got[1][0] != "pluginkit" || got[1][2] != safariInfo.AppexPath ||
			got[2][0] != "open" || got[2][2] != "/Applications/Safari.app" || got[2][3] != pairResp.PairURL ||
			got[3][0] != "open" || got[3][1] != safariInfo.HostAppPath {
			t.Fatalf("unexpected darwin safari pair commands (offline): %#v", got)
		}
	}

	// 3. Once a Safari extension install is online, pairing Safari skips relaunching H8CWebChat.app.
	if resHS, bodyHS := doJSON(t, client, "POST", base+"/api/v1/ext/poll", tok, "safari-web-extension://A1B2C3D4-E5F6-4789-ABCD-0123456789AB", "", map[string]any{
		"install_id": "swci_safari_online",
		"version":    "0.1.2",
		"handshake":  true,
		"wait_ms":    0,
	}); resHS.StatusCode != http.StatusOK {
		t.Fatalf("safari poll handshake failed: %d %s", resHS.StatusCode, bodyHS)
	}
	resetCmds()
	if resOnline, bodyOnline := doJSON(t, client, "POST", base+"/api/v1/browsers/action", tok, base, "", map[string]any{
		"browser_id": "safari",
		"action":     "pair",
	}); resOnline.StatusCode != http.StatusOK {
		t.Fatalf("pair safari online status=%d body=%s", resOnline.StatusCode, bodyOnline)
	}
	if runtime.GOOS == "darwin" {
		got := snapshotCmds()
		if len(got) != 3 || !strings.HasSuffix(got[0][0], "lsregister") || got[1][0] != "pluginkit" || got[2][2] != "/Applications/Safari.app" {
			t.Fatalf("expected online safari pair to skip opening host app, got %#v", got)
		}
	}

	// 4. no_open=true runs zero commands; non-safari omits safari_extension; uninstalled safari skips host registration.
	resetCmds()
	if resNoOpen, _ := doJSON(t, client, "POST", base+"/api/v1/browsers/action", tok, base, "", map[string]any{
		"browser_id": "safari",
		"action":     "pair",
		"no_open":    true,
	}); resNoOpen.StatusCode != http.StatusOK {
		t.Fatalf("pair safari no_open status=%d", resNoOpen.StatusCode)
	}
	if got := snapshotCmds(); len(got) != 0 {
		t.Fatalf("expected zero commands for no_open=true, got %#v", got)
	}

	_, bodyChrome := doJSON(t, client, "POST", base+"/api/v1/browsers/action", tok, base, "", map[string]any{
		"browser_id": "chrome",
		"action":     "pair",
		"no_open":    true,
	})
	if bytes.Contains(bodyChrome, []byte(`"safari_extension"`)) {
		t.Fatalf("non-safari pair response must not include safari_extension: %s", bodyChrome)
	}

	safariMu.Lock()
	safariInfo = browsers.SafariExtensionInfo{Supported: true, Installed: false}
	safariMu.Unlock()
	resetCmds()
	if resUninst, _ := doJSON(t, client, "POST", base+"/api/v1/browsers/action", tok, base, "", map[string]any{
		"browser_id": "safari",
		"action":     "pair",
	}); resUninst.StatusCode != http.StatusOK {
		t.Fatalf("pair uninstalled safari status=%d", resUninst.StatusCode)
	}
	if runtime.GOOS == "darwin" {
		got := snapshotCmds()
		if len(got) != 1 || got[0][0] != "open" || got[0][2] != "/Applications/Safari.app" {
			t.Fatalf("expected uninstalled safari pair to only open Safari URL, got %#v", got)
		}
	}
}
