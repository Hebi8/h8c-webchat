package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/Hebi8/h8c-webchat/internal/browsers"
	"github.com/Hebi8/h8c-webchat/internal/config"
	"github.com/Hebi8/h8c-webchat/internal/daemon"
	"github.com/Hebi8/h8c-webchat/internal/store"
)

func setupCLITestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("H8C_WEBCHAT_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("H8C_WEBCHAT_DATA_DIR", filepath.Join(home, "data"))
	t.Setenv("H8S_CONFIG_DIR", filepath.Join(home, "h8s-cfg"))
	t.Setenv("H8S_DATA_DIR", filepath.Join(home, "h8s-data"))
	t.Setenv("H8S_CACHE_DIR", filepath.Join(home, "h8s-cache"))
	t.Setenv("H8C_SOCKET", filepath.Join(home, "missing.sock"))
	return home
}

func TestCLIVersionFormats(t *testing.T) {
	var buf bytes.Buffer
	if err := run(t.Context(), []string{"version"}, &buf); err != nil {
		t.Fatalf("version: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "h8c-webchat ") || !strings.HasPrefix(lines[1], "commit ") {
		t.Fatalf("unexpected version output:\n%s", buf.String())
	}

	buf.Reset()
	if err := run(t.Context(), []string{"version", "--json"}, &buf); err != nil {
		t.Fatalf("version --json: %v", err)
	}
	var out struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil || out.Version == "" || out.Commit == "" {
		t.Fatalf("unexpected version --json: %s (err=%v)", buf.String(), err)
	}
}

func TestCLIStatusPairPullAndForeignPortGuard(t *testing.T) {
	setupCLITestEnv(t)

	origDiscover := browserDiscoverFn
	browserDiscoverFn = func() []browsers.Browser {
		return []browsers.Browser{
			{ID: "chrome", Name: "Google Chrome", Engine: "chromium", BundleID: "com.google.Chrome", AppPath: "/Applications/Google Chrome.app"},
		}
	}
	t.Cleanup(func() { browserDiscoverFn = origDiscover })

	// 1. Offline status succeeds without creating pairing.token or webchat.db on disk.
	var buf bytes.Buffer
	if err := run(t.Context(), []string{"status", "--listen", "127.0.0.1:1", "--json"}, &buf); err != nil {
		t.Fatalf("offline status: %v", err)
	}
	var off statusReport
	if err := json.Unmarshal(buf.Bytes(), &off); err != nil {
		t.Fatalf("decode offline status: %v (%s)", err, buf.String())
	}
	if !off.OK || off.Service != "h8c-webchat" || off.DaemonRunning || off.H8COnline || len(off.Browsers) != 1 || off.Installs == nil || off.Cursors == nil {
		t.Fatalf("unexpected offline status: %+v", off)
	}
	paths, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.TokenFile); !os.IsNotExist(err) {
		t.Fatal("read-only status must not create pairing.token")
	}
	if _, err := os.Stat(paths.DBFile); !os.IsNotExist(err) {
		t.Fatal("read-only status must not create webchat.db")
	}

	// 2. Offline pair returns clear error while still syncing managed extension dir.
	buf.Reset()
	if err := run(t.Context(), []string{"pair", "--listen", "127.0.0.1:1", "--no-open", "--json"}, &buf); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("expected daemon not running error on offline pair, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(paths.ManagedExtensionDir(), "manifest.json")); err != nil {
		t.Fatalf("expected pair to materialize extension manifest: %v", err)
	}

	// 3. Spin up real in-process daemon on 127.0.0.1:0, connect extension WS, verify status/pair/pull.
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	srv, err := daemon.NewServer(daemon.Config{
		ListenAddr:      "127.0.0.1:0",
		Paths:           paths,
		Store:           db,
		PairingToken:    tok,
		BrowserDiscover: browserDiscoverFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	baseURL, errCh, err := srv.Start(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
	boundAddr := strings.TrimPrefix(baseURL, "http://")

	wsConn, _, err := websocket.Dial(t.Context(), "ws://"+boundAddr+"/api/v1/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"chrome-extension://abcdefghijklmnopabcdefghijklmnop"}},
	})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wsConn.CloseNow()
	authRaw, _ := json.Marshal(map[string]string{
		"type":       "auth",
		"token":      tok,
		"install_id": "swci_cli_chrome",
		"browser_id": "chrome",
		"version":    "0.1.0",
	})
	if err := wsConn.Write(t.Context(), websocket.MessageText, authRaw); err != nil {
		t.Fatal(err)
	}
	if _, readyRaw, err := wsConn.Read(t.Context()); err != nil || !bytes.Contains(readyRaw, []byte(`"ready"`)) {
		t.Fatalf("expected ready frame, got %s (err=%v)", readyRaw, err)
	}

	// Live status reports daemon_running=true and 1 online install.
	buf.Reset()
	if err := run(t.Context(), []string{"status", "--listen", boundAddr, "--json"}, &buf); err != nil {
		t.Fatalf("live status: %v", err)
	}
	var live statusReport
	if err := json.Unmarshal(buf.Bytes(), &live); err != nil {
		t.Fatalf("decode live status: %v (%s)", err, buf.String())
	}
	if !live.OK || !live.DaemonRunning || live.Service != "h8c-webchat" || len(live.Installs) != 1 || !live.Installs[0].Online || live.ExtensionWSClients != 1 {
		t.Fatalf("unexpected live status: %+v", live)
	}

	var revealedPath string
	origRevealer := extRevealer
	extRevealer = func(_ context.Context, p string) error {
		revealedPath = p
		return nil
	}
	t.Cleanup(func() { extRevealer = origRevealer })
	buf.Reset()
	if err := run(t.Context(), []string{"pair", "--reveal-ext", "--json"}, &buf); err != nil {
		t.Fatalf("pair --reveal-ext: %v", err)
	}
	if revealedPath == "" || !strings.Contains(buf.String(), `"reveal_ext"`) {
		t.Fatalf("unexpected reveal-ext output: path=%q out=%s", revealedPath, buf.String())
	}

	// Live pair opens browser unless --no-open is passed, and returns contract JSON.
	var openedApp, openedURL string
	origOpener := browserOpener
	browserOpener = func(_ context.Context, appPath, u string) error {
		openedApp, openedURL = appPath, u
		return nil
	}
	t.Cleanup(func() { browserOpener = origOpener })

	buf.Reset()
	if err := run(t.Context(), []string{"pair", "--browser", "chrome", "--listen", boundAddr, "--json"}, &buf); err != nil {
		t.Fatalf("live pair: %v", err)
	}
	var pairOut struct {
		OK                  bool   `json:"ok"`
		BrowserID           string `json:"browser_id"`
		PairURL             string `json:"pair_url"`
		ManagedExtensionDir string `json:"managed_extension_dir"`
	}
	if err := json.Unmarshal(buf.Bytes(), &pairOut); err != nil {
		t.Fatalf("decode pairOut: %v (%s)", err, buf.String())
	}
	if !pairOut.OK || pairOut.BrowserID != "chrome" || !strings.Contains(pairOut.PairURL, "/ext/pair?") || pairOut.ManagedExtensionDir == "" {
		t.Fatalf("unexpected pairOut: %+v", pairOut)
	}
	if openedApp != "/Applications/Google Chrome.app" || openedURL != pairOut.PairURL {
		t.Fatalf("unexpected browser opener call: app=%q url=%q", openedApp, openedURL)
	}

	// Live pull returns {"ok":true,"delivered":1}.
	buf.Reset()
	if err := run(t.Context(), []string{"pull", "--provider", "gemini", "--listen", boundAddr, "--json"}, &buf); err != nil {
		t.Fatalf("live pull: %v", err)
	}
	var pullOut struct {
		OK        bool `json:"ok"`
		Delivered int  `json:"delivered"`
	}
	if err := json.Unmarshal(buf.Bytes(), &pullOut); err != nil || !pullOut.OK || pullOut.Delivered != 1 {
		t.Fatalf("unexpected pullOut: %s (err=%v)", buf.String(), err)
	}

	// Foreign HTTP server on target port must refuse and NEVER leak pairing token.
	var leakedAuth string
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != "" {
			leakedAuth = a
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": "foreign-app"})
	}))
	defer foreignSrv.Close()
	foreignAddr := strings.TrimPrefix(foreignSrv.URL, "http://")
	buf.Reset()
	if err := run(t.Context(), []string{"pull", "--listen", foreignAddr}, &buf); err == nil || !strings.Contains(err.Error(), "non-h8c-webchat") {
		t.Fatalf("expected foreign service rejection, got %v", err)
	}
	if leakedAuth != "" {
		t.Fatalf("pairing token leaked to foreign service: %q", leakedAuth)
	}
}

func TestCLISafariStatusAndPair(t *testing.T) {
	setupCLITestEnv(t)

	installedInfo := browsers.SafariExtensionInfo{
		Supported:   true,
		Installed:   true,
		HostAppPath: "/Users/alice/Applications/H8CWebChat.app",
		AppexPath:   "/Users/alice/Applications/H8CWebChat.app/Contents/PlugIns/H8CWebChatExtension.appex",
		BundleID:    browsers.SafariExtensionBundleID,
		Version:     "v0.1.2-rc.1",
	}

	origBrowserDiscover := browserDiscoverFn
	origSafariDiscover := safariDiscoverFn
	origBrowserOpener := browserOpener
	origSafariHostOpener := safariHostOpener
	t.Cleanup(func() {
		browserDiscoverFn = origBrowserDiscover
		safariDiscoverFn = origSafariDiscover
		browserOpener = origBrowserOpener
		safariHostOpener = origSafariHostOpener
	})

	browserDiscoverFn = func() []browsers.Browser {
		return []browsers.Browser{
			{ID: "safari", Name: "Safari", Engine: "safari", BundleID: "com.apple.Safari", AppPath: "/Applications/Safari.app"},
			{ID: "chrome", Name: "Google Chrome", Engine: "chromium", BundleID: "com.google.Chrome", AppPath: "/Applications/Google Chrome.app"},
		}
	}

	// 1. Offline status uses safariDiscoverFn (included when supported, omitted when unsupported).
	safariDiscoverFn = func() browsers.SafariExtensionInfo { return installedInfo }
	var buf bytes.Buffer
	if err := run(t.Context(), []string{"status", "--listen", "127.0.0.1:1", "--json"}, &buf); err != nil {
		t.Fatalf("offline status (supported): %v", err)
	}
	var offRep statusReport
	if err := json.Unmarshal(buf.Bytes(), &offRep); err != nil || offRep.SafariExtension == nil || !offRep.SafariExtension.Installed || offRep.SafariExtension.Version != "v0.1.2-rc.1" {
		t.Fatalf("expected offline status safari_extension, got %s", buf.String())
	}

	safariDiscoverFn = func() browsers.SafariExtensionInfo { return browsers.SafariExtensionInfo{Supported: false} }
	buf.Reset()
	if err := run(t.Context(), []string{"status", "--listen", "127.0.0.1:1", "--json"}, &buf); err != nil {
		t.Fatalf("offline status (unsupported): %v", err)
	}
	if strings.Contains(buf.String(), `"safari_extension"`) {
		t.Fatalf("unsupported safari_extension should be omitted, got %s", buf.String())
	}

	// 2. Live daemon serves safari_extension on status and pair.
	paths, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	currentSafari := installedInfo
	srv, err := daemon.NewServer(daemon.Config{
		ListenAddr:      "127.0.0.1:0",
		Paths:           paths,
		Store:           db,
		PairingToken:    tok,
		BrowserDiscover: browserDiscoverFn,
		SafariDiscover:  func() browsers.SafariExtensionInfo { return currentSafari },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	baseURL, errCh, err := srv.Start(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
	boundAddr := strings.TrimPrefix(baseURL, "http://")

	buf.Reset()
	if err := run(t.Context(), []string{"status", "--listen", boundAddr, "--json"}, &buf); err != nil {
		t.Fatalf("live status: %v", err)
	}
	var liveRep statusReport
	if err := json.Unmarshal(buf.Bytes(), &liveRep); err != nil || liveRep.SafariExtension == nil || !liveRep.SafariExtension.Installed {
		t.Fatalf("expected live status safari_extension from daemon, got %s", buf.String())
	}

	cases := []struct {
		name           string
		args           []string
		safariState    browsers.SafariExtensionInfo
		wantHasSafari  bool
		wantBrowserApp string
		wantHostOpened bool
	}{
		{
			name:           "safari installed opens browser and host app on darwin",
			args:           []string{"pair", "--browser", "safari", "--listen", boundAddr, "--json"},
			safariState:    installedInfo,
			wantHasSafari:  true,
			wantBrowserApp: "/Applications/Safari.app",
			wantHostOpened: runtime.GOOS == "darwin",
		},
		{
			name:           "safari no-open opens neither",
			args:           []string{"pair", "--browser", "safari", "--no-open", "--listen", boundAddr, "--json"},
			safariState:    installedInfo,
			wantHasSafari:  true,
			wantBrowserApp: "",
			wantHostOpened: false,
		},
		{
			name:           "safari uninstalled opens browser only",
			args:           []string{"pair", "--browser", "safari", "--listen", boundAddr, "--json"},
			safariState:    browsers.SafariExtensionInfo{Supported: true, Installed: false},
			wantHasSafari:  true,
			wantBrowserApp: "/Applications/Safari.app",
			wantHostOpened: false,
		},
		{
			name:           "chrome omits safari_extension and skips host app",
			args:           []string{"pair", "--browser", "chrome", "--listen", boundAddr, "--json"},
			safariState:    installedInfo,
			wantHasSafari:  false,
			wantBrowserApp: "/Applications/Google Chrome.app",
			wantHostOpened: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			currentSafari = tc.safariState
			var gotApp string
			var hostOpened bool
			browserOpener = func(_ context.Context, appPath, _ string) error {
				gotApp = appPath
				return nil
			}
			safariHostOpener = func(_ context.Context, info browsers.SafariExtensionInfo) error {
				hostOpened = info.HostAppPath == installedInfo.HostAppPath
				return nil
			}

			buf.Reset()
			if err := run(t.Context(), tc.args, &buf); err != nil {
				t.Fatalf("run %v: %v", tc.args, err)
			}
			hasSafari := strings.Contains(buf.String(), `"safari_extension"`)
			if hasSafari != tc.wantHasSafari {
				t.Fatalf("hasSafari=%v, want %v (out=%s)", hasSafari, tc.wantHasSafari, buf.String())
			}
			if gotApp != tc.wantBrowserApp {
				t.Fatalf("browserOpener app=%q, want %q", gotApp, tc.wantBrowserApp)
			}
			if hostOpened != tc.wantHostOpened {
				t.Fatalf("hostOpened=%v, want %v", hostOpened, tc.wantHostOpened)
			}
		})
	}
}
