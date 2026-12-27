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
	"strings"
	"sync"
	"sync/atomic"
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

	// Verify SchedulePostShutdown runs strictly after listener closes and before errCh closes.
	var hookDoneBeforeErrCh atomic.Bool
	srv.SchedulePostShutdown(func() {
		if _, gerr := client.Get(base + "/api/v1/health"); gerr == nil {
			t.Error("expected listener to be closed before post-shutdown hook runs")
		}
		select {
		case <-errCh:
			t.Error("errCh closed BEFORE post-shutdown hook completed")
		default:
			hookDoneBeforeErrCh.Store(true)
		}
	})
	<-errCh
	if !hookDoneBeforeErrCh.Load() {
		t.Fatal("expected post-shutdown hook to complete before errCh closed")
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
