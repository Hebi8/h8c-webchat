package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Hebi8/h8c-webchat/internal/config"
	"github.com/Hebi8/h8c-webchat/internal/store"
	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

func doJSON(t *testing.T, client *http.Client, method, url, bearer, origin, hostOverride string, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, out
}

func makeIsolatedPaths(t *testing.T, home string, extra map[string]string) config.Paths {
	t.Helper()
	env := map[string]string{
		"H8C_WEBCHAT_CONFIG_DIR": filepath.Join(home, "cfg"),
		"H8C_WEBCHAT_DATA_DIR":   filepath.Join(home, "data"),
		"H8S_CONFIG_DIR":         filepath.Join(home, "h8s-cfg"),
		"H8S_DATA_DIR":           filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR":          filepath.Join(home, "h8s-cache"),
		"H8C_SOCKET":             filepath.Join(home, "missing.sock"),
	}
	for k, v := range extra {
		env[k] = v
	}
	return config.ResolveWithOS(func(k string) string { return env[k] }, home, runtime.GOOS)
}

func startTestDaemon(t *testing.T, extraEnv map[string]string, modify func(*Config)) (string, *Server, *store.Store, config.Paths, string) {
	t.Helper()
	paths := makeIsolatedPaths(t, t.TempDir(), extraEnv)
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := Config{ListenAddr: "127.0.0.1:0", Paths: paths, Store: db, PairingToken: tok}
	if modify != nil {
		modify(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	base, errCh, err := srv.Start(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
	return base, srv, db, paths, tok
}

func TestLoopbackSecurityHealthAuthWSAndSessions(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	for _, bad := range []string{"0.0.0.0:17890", "[::]:17890", "[::1]:17890", "192.168.1.2:17890", "127.0.0.1:", "127.0.0.1:abc", "127.0.0.1:65536"} {
		if _, err := VerifyLoopbackListen(bad); err == nil {
			t.Fatalf("expected invalid listen address %q to be rejected", bad)
		}
	}
	if _, err := VerifyLoopbackListen("127.0.0.1:0"); err != nil {
		t.Fatalf("expected 127.0.0.1:0 loopback to pass: %v", err)
	}

	home := t.TempDir()
	paths := makeIsolatedPaths(t, home, nil)
	pairingToken, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(t.Context())
	srv1, err := NewServer(Config{
		ListenAddr:   "127.0.0.1:0",
		Paths:        paths,
		Store:        db,
		PairingToken: pairingToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	base1, errCh1, err := srv1.Start(ctx1)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Health endpoint allows empty Origin, returns service/version/h8c_online, rejects DNS rebinding.
	resHealth, rawHealth := doJSON(t, client, "GET", base1+"/api/v1/health", "", "", "", nil)
	if resHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health status=%d body=%s", resHealth.StatusCode, rawHealth)
	}
	var health struct {
		OK        bool   `json:"ok"`
		Service   string `json:"service"`
		Version   string `json:"version"`
		H8COnline bool   `json:"h8c_online"`
	}
	if err := json.Unmarshal(rawHealth, &health); err != nil || !health.OK || health.Service != "h8c-webchat" || health.Version == "" || health.H8COnline {
		t.Fatalf("unexpected health payload: %s (err=%v)", rawHealth, err)
	}

	resEvilOrigin, _ := doJSON(t, client, "GET", base1+"/api/v1/accounts", pairingToken, "https://evil.example", "", nil)
	if resEvilOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on evil Origin, got %d", resEvilOrigin.StatusCode)
	}
	resRebind, _ := doJSON(t, client, "GET", base1+"/api/v1/health", "", "", "rebind.attacker.example:17890", nil)
	if resRebind.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on DNS rebinding Host, got %d", resRebind.StatusCode)
	}
	resExt, _ := doJSON(t, client, "GET", base1+"/api/v1/accounts", pairingToken, "chrome-extension://abcdefghijklmnopabcdefghijklmnop", "", nil)
	if resExt.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on chrome-extension Origin, got %d", resExt.StatusCode)
	}
	resBadExt, _ := doJSON(t, client, "GET", base1+"/api/v1/accounts", pairingToken, "chrome-extension://evil:8080", "", nil)
	if resBadExt.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on malformed extension Origin with port, got %d", resBadExt.StatusCode)
	}

	// 2. Nonce -> persistent session token survives daemon restart.
	resNonce, rawNonce := doJSON(t, client, "POST", base1+"/api/v1/auth/nonce", pairingToken, "", "", nil)
	if resNonce.StatusCode != http.StatusOK {
		t.Fatalf("nonce status=%d body=%s", resNonce.StatusCode, rawNonce)
	}
	var nonceResp struct {
		Nonce string `json:"nonce"`
	}
	_ = json.Unmarshal(rawNonce, &nonceResp)

	resEx, rawEx := doJSON(t, client, "POST", base1+"/api/v1/auth/exchange", "", base1, "", map[string]string{"nonce": nonceResp.Nonce})
	if resEx.StatusCode != http.StatusOK {
		t.Fatalf("exchange status=%d body=%s", resEx.StatusCode, rawEx)
	}
	var exResp struct {
		SessionToken string `json:"session_token"`
	}
	_ = json.Unmarshal(rawEx, &exResp)
	if !strings.HasPrefix(exResp.SessionToken, "swcs_") {
		t.Fatalf("unexpected session token: %q", exResp.SessionToken)
	}
	resReplay, _ := doJSON(t, client, "POST", base1+"/api/v1/auth/exchange", "", base1, "", map[string]string{"nonce": nonceResp.Nonce})
	if resReplay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed nonce, got %d", resReplay.StatusCode)
	}

	cancel1()
	<-errCh1
	_ = db.Close()

	db2, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	srv2, err := NewServer(Config{
		ListenAddr:   "127.0.0.1:0",
		Paths:        paths,
		Store:        db2,
		PairingToken: pairingToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	base2, errCh2, err := srv2.Start(ctx2)
	if err != nil {
		t.Fatal(err)
	}

	resAfterRestart, _ := doJSON(t, client, "GET", base2+"/api/v1/accounts", exResp.SessionToken, base2, "", nil)
	if resAfterRestart.StatusCode != http.StatusOK {
		t.Fatalf("persistent session_token failed after daemon restart: status=%d", resAfterRestart.StatusCode)
	}

	// 3. WebSocket: extension client, heartbeat, pull, logout revocation, and expiry.
	wsURL := strings.Replace(base2, "http://", "ws://", 1) + "/api/v1/ws"
	wsConn, _, err := websocket.Dial(ctx2, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"chrome-extension://abcdefghijklmnopabcdefghijklmnop"}},
	})
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer wsConn.CloseNow()

	authPayload, _ := json.Marshal(map[string]string{"type": "auth", "token": pairingToken})
	if err := wsConn.Write(ctx2, websocket.MessageText, authPayload); err != nil {
		t.Fatal(err)
	}
	if _, readyMsg, err := wsConn.Read(ctx2); err != nil || !bytes.Contains(readyMsg, []byte(`"ready"`)) {
		t.Fatalf("expected ready frame, got %s (err=%v)", readyMsg, err)
	}
	hbPayload, _ := json.Marshal(map[string]string{"type": "heartbeat"})
	_ = wsConn.Write(ctx2, websocket.MessageText, hbPayload)
	if _, pongMsg, err := wsConn.Read(ctx2); err != nil || !bytes.Contains(pongMsg, []byte(`"pong"`)) {
		t.Fatalf("expected pong frame, got %s (err=%v)", pongMsg, err)
	}
	resPull, rawPull := doJSON(t, client, "POST", base2+"/api/v1/sync/pull", exResp.SessionToken, base2, "", map[string]string{"provider": "gemini"})
	if resPull.StatusCode != http.StatusOK || !bytes.Contains(rawPull, []byte(`"delivered":1`)) {
		t.Fatalf("sync/pull status=%d body=%s", resPull.StatusCode, rawPull)
	}
	if _, pullMsg, err := wsConn.Read(ctx2); err != nil || !bytes.Contains(pullMsg, []byte(`"pull"`)) || !bytes.Contains(pullMsg, []byte(`"gemini"`)) {
		t.Fatalf("expected pull frame, got %s (err=%v)", pullMsg, err)
	}

	// 4. Logout revokes session token cleanly.
	if resLogout, _ := doJSON(t, client, "POST", base2+"/api/v1/auth/logout", exResp.SessionToken, base2, "", nil); resLogout.StatusCode != http.StatusOK {
		t.Fatalf("logout status=%d", resLogout.StatusCode)
	}
	if resAfterLogout, _ := doJSON(t, client, "GET", base2+"/api/v1/accounts", exResp.SessionToken, base2, "", nil); resAfterLogout.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", resAfterLogout.StatusCode)
	}

	cancel2()
	<-errCh2
	if srv2.ConnectedWSClients() != 0 {
		t.Fatalf("expected 0 WS clients after server shutdown, got %d", srv2.ConnectedWSClients())
	}
}

func TestSessionTreeAndCursorUpsert(t *testing.T) {
	base, _, _, _, pairingToken := startTestDaemon(t, nil, nil)

	client := &http.Client{Timeout: 5 * time.Second}
	resCur, rawCur := doJSON(t, client, "PUT", base+"/api/v1/sync/cursors", pairingToken, "", "", store.SyncCursor{
		Provider:    "gemini",
		AccountKey:  "gemini:acct1",
		Stream:      "history:u0",
		Status:      "idle",
		WatermarkMs: 500,
	})
	var savedCur store.SyncCursor
	_ = json.Unmarshal(rawCur, &savedCur)
	if resCur.StatusCode != http.StatusOK || savedCur.UpdatedAtMs <= 0 || savedCur.WatermarkMs != 500 {
		t.Fatalf("expected persisted cursor, got %d %s", resCur.StatusCode, rawCur)
	}

	rootConv := transcript.Conversation{
		Provider:    "gemini",
		ConvID:      "c_f00d0001aaaa2222",
		AccountKey:  "gemini:acct1",
		Kind:        "task",
		Status:      "running",
		Title:       "Root Task",
		UpdatedAtMs: 1766000100000,
		Messages:    []transcript.Message{{TurnKey: "t1:u", Role: "user", Text: "Audit"}},
		ChildIDs:    []string{"c_1111222233334444"},
	}
	if resPost, _ := doJSON(t, client, "POST", base+"/api/v1/sessions", pairingToken, "", "", rootConv); resPost.StatusCode != http.StatusOK {
		t.Fatalf("POST root session=%d", resPost.StatusCode)
	}
	subConv := transcript.Conversation{
		Provider:        "gemini",
		ConvID:          "c_1111222233334444",
		AccountKey:      "gemini:acct1",
		ParentKey:       "gemini:c_f00d0001aaaa2222",
		ParentConfirmed: true,
		Kind:            "subagent",
		Status:          "completed",
		Title:           "Audit Subagent",
		UpdatedAtMs:     1766000105000,
		Messages:        []transcript.Message{{TurnKey: "s1:a", Role: "assistant", Text: "Checked", Thinking: "Deep check"}},
	}
	doJSON(t, client, "POST", base+"/api/v1/sessions", pairingToken, "", "", subConv)
	doJSON(t, client, "PUT", base+"/api/v1/subsessions/state", pairingToken, "", "", map[string]string{
		"provider": "gemini",
		"child_id": "c_1111222233334444",
		"state":    "done",
	})
	_, rawTree := doJSON(t, client, "GET", base+"/api/v1/session?key=gemini:c_f00d0001aaaa2222&tree=1", pairingToken, base, "", nil)
	if !bytes.Contains(rawTree, []byte("c_1111222233334444")) || !bytes.Contains(rawTree, []byte("Deep check")) {
		t.Fatalf("expected nested subagent tree, got %s", rawTree)
	}
}

func TestSpineOpenGracefulFallbackAndOptionalH8SHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake h8s test runs on unix")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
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

	// Write optional ~/.config/hebi8-spine/config.json with web_accounts route overrides.
	if err := os.MkdirAll(paths.H8SConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{
		"web_accounts": [
			{"provider":"gemini","account_key":"gemini:work1","scope":"repo:Hebi8/h8c-webchat","domain":"work","inject_mode":"auto","compile_policy":"compile"},
			{"provider":"gemini","account_key":"gemini:off1","scope":"workspace:general","domain":"life","inject_mode":"off","compile_policy":"archive_only"}
		]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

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
	defer func() {
		cancel()
		<-errCh
	}()

	client := &http.Client{Timeout: 5 * time.Second}

	// 1. When h8s is NOT installed, GET /api/v1/spine/open gracefully returns empty XML with HTTP 200.
	resMissing, rawMissing := doJSON(t, client, "GET", base+"/api/v1/spine/open?provider=gemini&account_key=gemini:work1", tok, "", "", nil)
	if resMissing.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when h8s missing, got %d %s", resMissing.StatusCode, rawMissing)
	}
	var missingOut struct {
		XML        string         `json:"xml"`
		Characters int            `json:"characters"`
		Sections   map[string]int `json:"sections"`
		Account    store.Account  `json:"account"`
	}
	if err := json.Unmarshal(rawMissing, &missingOut); err != nil {
		t.Fatalf("decode missingOut: %v (%s)", err, rawMissing)
	}
	if missingOut.XML != "" || missingOut.Characters != 0 || missingOut.Account.Scope != "repo:Hebi8/h8c-webchat" || missingOut.Account.Domain != "work" {
		t.Fatalf("unexpected fallback open payload: %+v", missingOut)
	}

	// 2. When h8s IS installed, GET /api/v1/spine/open invokes h8s open and respects inject_mode=off vs preview=1.
	fakeH8S := filepath.Join(t.TempDir(), "h8s")
	script := `#!/bin/sh
echo '{"xml":"<spine_context scope=\"repo:Hebi8/h8c-webchat\">hello</spine_context>","sections":{"trunk_included":1}}'
`
	if err := os.WriteFile(fakeH8S, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-exec once so macOS syspolicyd first-launch scanning of a freshly written script
	// does not consume the 850ms request timeout budget under heavy parallel test load.
	if out, err := exec.Command(fakeH8S).CombinedOutput(); err != nil {
		t.Fatalf("warm up fake h8s: %v (%s)", err, out)
	}
	srv.paths.H8SBin = fakeH8S

	resOff, rawOff := doJSON(t, client, "GET", base+"/api/v1/spine/open?provider=gemini&account_key=gemini:off1", tok, "", "", nil)
	if resOff.StatusCode != http.StatusOK || !bytes.Contains(rawOff, []byte(`"xml":""`)) {
		t.Fatalf("expected empty xml when inject_mode=off, got %d %s", resOff.StatusCode, rawOff)
	}

	resWork, rawWork := doJSON(t, client, "GET", base+"/api/v1/spine/open?provider=gemini&account_key=gemini:work1", tok, "", "", nil)
	if resWork.StatusCode != http.StatusOK || !bytes.Contains(rawWork, []byte("<spine_context")) {
		t.Fatalf("expected <spine_context> when h8s installed, got %d %s", resWork.StatusCode, rawWork)
	}

	resPreview, rawPreview := doJSON(t, client, "GET", base+"/api/v1/spine/open?provider=gemini&account_key=gemini:off1&preview=1", tok, "", "", nil)
	if resPreview.StatusCode != http.StatusOK || !bytes.Contains(rawPreview, []byte("<spine_context")) {
		t.Fatalf("expected <spine_context> on preview=1 even when inject_mode=off, got %d %s", resPreview.StatusCode, rawPreview)
	}

	// 3. Clearing/removing h8s config.json web_accounts immediately restores local SQLite route settings.
	if _, err := db.UpsertAccount(store.Account{
		Provider:   "gemini",
		AccountKey: "gemini:revert1",
		Scope:      "workspace:general",
		InjectMode: "off",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{
		"web_accounts": [
			{"provider":"gemini","account_key":"gemini:revert1","scope":"repo:Hebi8/h8c-webchat","domain":"work","inject_mode":"auto","compile_policy":"compile"}
		]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	resOver, rawOver := doJSON(t, client, "GET", base+"/api/v1/spine/open?provider=gemini&account_key=gemini:revert1", tok, "", "", nil)
	if resOver.StatusCode != http.StatusOK || !bytes.Contains(rawOver, []byte("<spine_context")) {
		t.Fatalf("expected external auto override to render <spine_context>, got %d %s", resOver.StatusCode, rawOver)
	}

	// Remove external override -> local inject_mode=off must take effect immediately.
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{"web_accounts":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	resRev, rawRev := doJSON(t, client, "GET", base+"/api/v1/spine/open?provider=gemini&account_key=gemini:revert1", tok, "", "", nil)
	if resRev.StatusCode != http.StatusOK || !bytes.Contains(rawRev, []byte(`"xml":""`)) || !bytes.Contains(rawRev, []byte(`"inject_mode":"off"`)) {
		t.Fatalf("expected clearing h8s override to restore local inject_mode=off, got %d %s", resRev.StatusCode, rawRev)
	}
	// Local SQLite row must remain unmodified ("off").
	localRow, err := db.ResolveRoute("gemini", "gemini:revert1")
	if err != nil || localRow.InjectMode != "off" {
		t.Fatalf("local store route was unexpectedly mutated: %+v err=%v", localRow, err)
	}

	// 4. GET /api/v1/spine/view returns 200 OK for popup compatibility.
	resView, rawView := doJSON(t, client, "GET", base+"/api/v1/spine/view", tok, "", "", nil)
	if resView.StatusCode != http.StatusOK || !bytes.Contains(rawView, []byte(`"service":"h8c-webchat"`)) {
		t.Fatalf("unexpected /api/v1/spine/view: %d %s", resView.StatusCode, rawView)
	}
}

func TestSpineOpenDynamicQueryAndPostContract(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake h8s test runs on unix")
	}
	if got := sanitizeOpeningQuery("  hello\x00\xffworld  "); got != "helloworld" {
		t.Fatalf("sanitizeOpeningQuery NUL/UTF8 = %q, want %q", got, "helloworld")
	}
	if got := sanitizeOpeningQuery(" \x00\xff "); got != "" {
		t.Fatalf("sanitizeOpeningQuery blank = %q, want empty", got)
	}
	longRunes := sanitizeOpeningQuery(strings.Repeat("测", maxOpeningQueryRunes+500))
	if utf8.RuneCountInString(longRunes) != maxOpeningQueryRunes || longRunes != strings.Repeat("测", maxOpeningQueryRunes) {
		t.Fatalf("sanitizeOpeningQuery rune cap = %d, want %d", utf8.RuneCountInString(longRunes), maxOpeningQueryRunes)
	}

	base, srv, db, _, tok := startTestDaemon(t, nil, nil)
	if _, err := db.UpsertAccount(store.Account{
		Provider: "gemini", AccountKey: "gemini:work1", Scope: "repo:Hebi8/h8c-webchat", Domain: "work", InjectMode: "auto",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertAccount(store.Account{
		Provider: "gemini", AccountKey: "gemini:off1", Scope: "workspace:general", Domain: "life", InjectMode: "off",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RegisterPairedExtensionInstall("swci_paused_open", "chrome", "Chrome", "0.1.0"); err != nil {
		t.Fatal(err)
	}
	pausedOff := false
	if _, err := db.UpdateExtensionInstall("swci_paused_open", &pausedOff, nil); err != nil {
		t.Fatal(err)
	}

	scriptDir := t.TempDir()
	argsFile := filepath.Join(scriptDir, "args.txt")
	fakeH8S := filepath.Join(scriptDir, "h8s")
	script := "#!/bin/sh\n" +
		": > '" + argsFile + "'\n" +
		"for arg in \"$@\"; do\n" +
		"  printf '%s\\n---ENDARG---\\n' \"$arg\" >> '" + argsFile + "'\n" +
		"done\n" +
		"echo '{\"xml\":\"<spine_context>dynamic</spine_context>\",\"sections\":{\"trunk_included\":1}}'\n"
	if err := os.WriteFile(fakeH8S, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(fakeH8S).CombinedOutput(); err != nil {
		t.Fatalf("warm up fake h8s: %v (%s)", err, out)
	}
	srv.paths.H8SBin = fakeH8S

	readArgs := func() []string {
		t.Helper()
		raw, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("read argsFile: %v", err)
		}
		parts := strings.Split(string(raw), "\n---ENDARG---\n")
		if len(parts) > 0 && parts[len(parts)-1] == "" {
			parts = parts[:len(parts)-1]
		}
		return parts
	}
	findQueryArg := func(args []string) (string, bool) {
		for _, a := range args {
			if strings.HasPrefix(a, "--query=") {
				return strings.TrimPrefix(a, "--query="), true
			}
		}
		return "", false
	}

	client := &http.Client{Timeout: 5 * time.Second}
	doOpen := func(method, path string, headers map[string]string, rawBody []byte) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if rawBody != nil {
			rdr = bytes.NewReader(rawBody)
		}
		req, err := http.NewRequest(method, base+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if rawBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res, out
	}

	// 1. POST forwards sanitized --query=..., strips NULs, preserves leading dashes, and caps at 8,192 runes.
	_ = os.Remove(argsFile)
	hugeQuery := "  --leading\x00" + strings.Repeat("测", maxOpeningQueryRunes+200) + "  "
	res, raw := doJSON(t, client, "POST", base+"/api/v1/spine/open", tok, "", "", map[string]any{
		"provider":    "gemini",
		"account_key": "gemini:work1",
		"query":       hugeQuery,
	})
	if res.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte("<spine_context>dynamic</spine_context>")) {
		t.Fatalf("POST /spine/open with query: %d %s", res.StatusCode, raw)
	}
	gotQuery, hasQuery := findQueryArg(readArgs())
	wantQuery := "--leading" + strings.Repeat("测", maxOpeningQueryRunes-len("--leading"))
	if !hasQuery || utf8.RuneCountInString(gotQuery) != maxOpeningQueryRunes || gotQuery != wantQuery {
		t.Fatalf("forwarded --query mismatch: has=%v runes=%d prefix=%q", hasQuery, utf8.RuneCountInString(gotQuery), gotQuery[:min(24, len(gotQuery))])
	}

	// 2. Empty/whitespace query omits --query flag; GET ?query=... forwards it; POST body overrides URL defaults.
	_ = os.Remove(argsFile)
	resEmpty, _ := doJSON(t, client, "POST", base+"/api/v1/spine/open", tok, "", "", map[string]any{
		"provider": "gemini", "account_key": "gemini:work1", "query": " \x00 ",
	})
	if resEmpty.StatusCode != http.StatusOK {
		t.Fatalf("POST empty query status=%d", resEmpty.StatusCode)
	}
	if q, ok := findQueryArg(readArgs()); ok {
		t.Fatalf("expected --query omitted on empty query, got %q", q)
	}

	_ = os.Remove(argsFile)
	resGet, _ := doJSON(t, client, "GET", base+"/api/v1/spine/open?provider=gemini&account_key=gemini:work1&query=deploy+check", tok, "", "", nil)
	if resGet.StatusCode != http.StatusOK {
		t.Fatalf("GET ?query status=%d", resGet.StatusCode)
	}
	if q, ok := findQueryArg(readArgs()); !ok || q != "deploy check" {
		t.Fatalf("GET forwarded --query=%q (ok=%v), want %q", q, ok, "deploy check")
	}

	_ = os.Remove(argsFile)
	resOverride, _ := doJSON(t, client, "POST", base+"/api/v1/spine/open?provider=gemini&account_key=gemini:work1&mode=url-mode&tier=url-tier&query=url-q", tok, "", "", map[string]any{
		"scope": "repo:override", "domain": "override-dom", "tier": "body-tier", "query": "body-q",
	})
	if resOverride.StatusCode != http.StatusOK {
		t.Fatalf("POST override status=%d", resOverride.StatusCode)
	}
	argsJoined := strings.Join(readArgs(), "\n")
	for _, want := range []string{"--scope\nrepo:override", "--domain=override-dom", "--mode\nurl-mode", "--tier\nbody-tier", "--query=body-q"} {
		if !strings.Contains(argsJoined, want) {
			t.Fatalf("expected %q in h8s args:\n%s", want, argsJoined)
		}
	}

	// 3. Invalid or oversized (>64KiB) POST JSON body returns 400.
	if rBad, _ := doOpen("POST", "/api/v1/spine/open", nil, []byte("{bad")); rBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on malformed JSON, got %d", rBad.StatusCode)
	}
	oversized := []byte(`{"query":"` + strings.Repeat("a", 65*1024) + `"}`)
	if rBig, _ := doOpen("POST", "/api/v1/spine/open", nil, oversized); rBig.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on oversized JSON body, got %d", rBig.StatusCode)
	}

	// 4. Paused install & inject_mode=off on POST short-circuit unless preview is true.
	_ = os.Remove(argsFile)
	pausedBody, _ := json.Marshal(map[string]any{"provider": "gemini", "account_key": "gemini:work1", "query": "paused-q"})
	rPaused, rawPaused := doOpen("POST", "/api/v1/spine/open", map[string]string{"X-Spine-Install-ID": "swci_paused_open"}, pausedBody)
	if rPaused.StatusCode != http.StatusOK || !bytes.Contains(rawPaused, []byte(`"paused":true`)) {
		t.Fatalf("expected paused short-circuit on POST, got %d %s", rPaused.StatusCode, rawPaused)
	}
	if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
		t.Fatal("h8s open must not run for paused install")
	}

	_ = os.Remove(argsFile)
	offBody, _ := json.Marshal(map[string]any{"provider": "gemini", "account_key": "gemini:off1", "query": "off-q"})
	rOff, rawOff := doOpen("POST", "/api/v1/spine/open", nil, offBody)
	if rOff.StatusCode != http.StatusOK || !bytes.Contains(rawOff, []byte(`"xml":""`)) {
		t.Fatalf("expected empty xml for inject_mode=off on POST, got %d %s", rOff.StatusCode, rawOff)
	}
	if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
		t.Fatal("h8s open must not run when inject_mode=off without preview")
	}

	_ = os.Remove(argsFile)
	previewBody, _ := json.Marshal(map[string]any{"provider": "gemini", "account_key": "gemini:off1", "query": "preview-q", "preview": true})
	rPrev, rawPrev := doOpen("POST", "/api/v1/spine/open", map[string]string{"X-Spine-Install-ID": "swci_paused_open"}, previewBody)
	if rPrev.StatusCode != http.StatusOK || !bytes.Contains(rawPrev, []byte("<spine_context>dynamic</spine_context>")) {
		t.Fatalf("expected preview=true POST to bypass pause and inject_mode=off, got %d %s", rPrev.StatusCode, rawPrev)
	}
	if q, ok := findQueryArg(readArgs()); !ok || q != "preview-q" {
		t.Fatalf("preview POST forwarded --query=%q (ok=%v), want %q", q, ok, "preview-q")
	}
}

func TestWSTokenExpiryConcurrentDisconnectRace(t *testing.T) {
	base, srv, db, _, _ := startTestDaemon(t, nil, nil)
	ctx := t.Context()
	wsURL := strings.Replace(base, "http://", "ws://", 1) + "/api/v1/ws"

	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, terr := db.CreateSessionToken(time.Minute)
			if terr != nil {
				t.Errorf("CreateSessionToken: %v", terr)
				return
			}
			conn, _, derr := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
				HTTPHeader: http.Header{"Origin": []string{base}},
			})
			if derr != nil {
				t.Errorf("Dial: %v", derr)
				return
			}
			auth, _ := json.Marshal(map[string]string{"type": "auth", "token": tok, "client": "workbench"})
			if err := conn.Write(ctx, websocket.MessageText, auth); err != nil {
				_ = conn.CloseNow()
				t.Errorf("Write(auth): %v", err)
				return
			}
			if _, msg, err := conn.Read(ctx); err != nil || !bytes.Contains(msg, []byte(`"ready"`)) {
				_ = conn.CloseNow()
				t.Errorf("Read(ready): %q err=%v", msg, err)
				return
			}
			doneRevoke := make(chan struct{})
			go func() {
				defer close(doneRevoke)
				srv.ws.revokeToken(tok)
			}()
			_ = conn.CloseNow()
			<-doneRevoke
		}()
	}
	wg.Wait()

	// Verify server-side expiry timer closes an idle authenticated socket cleanly (no time.Sleep).
	shortTok, err := db.CreateSessionToken(40 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{base}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	auth, _ := json.Marshal(map[string]string{"type": "auth", "token": shortTok, "client": "workbench"})
	if err := conn.Write(ctx, websocket.MessageText, auth); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := conn.Read(ctx); err != nil || !bytes.Contains(msg, []byte(`"ready"`)) {
		t.Fatalf("expected ready frame for short-TTL socket, got %q err=%v", msg, err)
	}
	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	defer readCancel()
	if _, _, err := conn.Read(readCtx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("expected StatusPolicyViolation from server expiry timer, got %v", err)
	}
}
