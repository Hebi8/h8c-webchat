package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	extensionfs "github.com/Hebi8/h8c-webchat/extension"
	"github.com/Hebi8/h8c-webchat/internal/browsers"
	"github.com/Hebi8/h8c-webchat/internal/store"
)

func (s *Server) syncManagedExtensionDirs() (bool, error) {
	return extensionfs.SyncManagedDirs(s.paths.ManagedExtensionDir(), s.paths.LegacyManagedExtensionDir())
}

type BrowserInstallView struct {
	store.ExtensionInstall
	Online      bool `json:"online"`
	NeedsReload bool `json:"needs_reload"`
}

func (s *Server) isInstallDisabled(r *http.Request) bool {
	installID := strings.TrimSpace(r.Header.Get("X-Spine-Install-ID"))
	if installID == "" {
		return false
	}
	enabled, err := s.store.IsExtensionInstallEnabled(installID)
	return err == nil && !enabled
}

func (s *Server) isInstallEnabledByID(installID string) bool {
	enabled, err := s.store.IsExtensionInstallEnabled(installID)
	return err != nil || enabled
}

func (s *Server) hasOnlineBrowserInstall(browserID string) bool {
	online := s.ws.onlineInstalls()
	if len(online) == 0 {
		return false
	}
	for _, live := range online {
		if strings.EqualFold(live.BrowserID, browserID) {
			return true
		}
	}
	installs, err := s.store.ListExtensionInstalls()
	if err != nil {
		return false
	}
	for _, inst := range installs {
		if strings.EqualFold(inst.BrowserID, browserID) {
			if _, ok := online[inst.InstallID]; ok {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleListBrowsers(w http.ResponseWriter, _ *http.Request) {
	detected := s.browserDiscover()
	if detected == nil {
		detected = []browsers.Browser{}
	}
	installs, err := s.store.ListExtensionInstalls()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	online := s.ws.onlineInstalls()
	bundledVer := extensionfs.ManifestVersion()

	views := make([]BrowserInstallView, 0, len(installs))
	for _, inst := range installs {
		live, isOnline := online[inst.InstallID]
		if isOnline && live.Version != "" {
			inst.Version = live.Version
		}
		if inst.BrowserLabel == "" && inst.BrowserID != "" {
			inst.BrowserLabel = browsers.LabelForID(inst.BrowserID)
		}
		needsReload := bundledVer != "" && inst.Version != "" && inst.Version != bundledVer
		views = append(views, BrowserInstallView{
			ExtensionInstall: inst,
			Online:           isOnline,
			NeedsReload:      needsReload,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"managed_extension_dir": s.paths.ManagedExtensionDir(),
		"bundled_version":       bundledVer,
		"browsers":              detected,
		"installs":              views,
		"safari_extension":      s.safariDiscover(),
	})
}

func (s *Server) handleBrowserAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BrowserID string `json:"browser_id"`
		Action    string `json:"action"`
		NoOpen    bool   `json:"no_open"`
	}
	if err := readJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	browserID := strings.ToLower(strings.TrimSpace(req.BrowserID))
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if browserID == "" {
		writeError(w, http.StatusBadRequest, "browser_id is required")
		return
	}

	var matched *browsers.Browser
	for _, b := range s.browserDiscover() {
		if b.ID == browserID {
			copyB := b
			matched = &copyB
			break
		}
	}
	browserLabel := browsers.LabelForID(browserID)
	appPath := ""
	if matched != nil {
		browserLabel = matched.Name
		appPath = matched.AppPath
	}

	managedDir := s.paths.ManagedExtensionDir()
	switch action {
	case "reveal_ext":
		if _, err := s.syncManagedExtensionDirs(); err != nil {
			writeError(w, http.StatusInternalServerError, "sync extension dir: "+err.Error())
			return
		}
		if !req.NoOpen && s.openCmd != nil {
			if runtime.GOOS == "darwin" {
				if err := s.openCmd(r.Context(), "open", "-R", managedDir); err != nil {
					writeError(w, http.StatusInternalServerError, "open Finder: "+err.Error())
					return
				}
			} else {
				_ = s.openCmd(r.Context(), "xdg-open", managedDir)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                    true,
			"browser_id":            browserID,
			"browser_label":         browserLabel,
			"managed_extension_dir": managedDir,
		})

	case "pair":
		if _, err := s.syncManagedExtensionDirs(); err != nil {
			writeError(w, http.StatusInternalServerError, "sync extension dir: "+err.Error())
			return
		}
		ticket := s.pairTickets.Issue(pairTicket{
			BrowserID:    strings.TrimSpace(browserID),
			BrowserLabel: strings.TrimSpace(browserLabel),
		})
		expMs := time.Now().Add(pairTicketTTL).UnixMilli()
		pairURL := fmt.Sprintf("%s/ext/pair?browser=%s&exp=%d#ticket=%s",
			s.BaseURL(), url.QueryEscape(browserID), expMs, url.QueryEscape(ticket))

		var safariInfo *browsers.SafariExtensionInfo
		if browserID == "safari" {
			info := s.safariDiscover()
			safariInfo = &info
			if !req.NoOpen && runtime.GOOS == "darwin" && s.openCmd != nil && info.Installed {
				_ = browsers.SyncSafariExtensionRegistration(r.Context(), info, s.openCmd)
			}
		}

		if !req.NoOpen && s.openCmd != nil {
			var openErr error
			if runtime.GOOS == "darwin" {
				if appPath != "" {
					openErr = s.openCmd(r.Context(), "open", "-a", appPath, pairURL)
				} else {
					openErr = s.openCmd(r.Context(), "open", pairURL)
				}
			} else {
				openErr = s.openCmd(r.Context(), "xdg-open", pairURL)
			}
			if openErr != nil {
				writeError(w, http.StatusInternalServerError, "launch browser: "+openErr.Error())
				return
			}
			if safariInfo != nil && runtime.GOOS == "darwin" && safariInfo.Installed &&
				!s.hasOnlineBrowserInstall("safari") && strings.TrimSpace(safariInfo.HostAppPath) != "" {
				_ = s.openCmd(r.Context(), "open", safariInfo.HostAppPath)
			}
		}
		resp := map[string]any{
			"ok":                    true,
			"browser_id":            browserID,
			"browser_label":         browserLabel,
			"pair_url":              pairURL,
			"managed_extension_dir": managedDir,
			"expires_in_sec":        int(pairTicketTTL.Seconds()),
		}
		if safariInfo != nil {
			resp["safari_extension"] = *safariInfo
		}
		writeJSON(w, http.StatusOK, resp)

	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported browser action %q (expected reveal_ext or pair)", action))
	}
}

func (s *Server) handleExtPairPage(w http.ResponseWriter, r *http.Request) {
	if !checkStaticPageRequest(r) {
		http.Error(w, "forbidden origin or host", http.StatusForbidden)
		return
	}
	browserID := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("browser")))
	browserLabel := browsers.LabelForID(browserID)
	if browserLabel == "" {
		browserLabel = "浏览器"
	}
	expMs, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("exp")), 10, 64)
	if expMs <= 0 {
		expMs = time.Now().Add(pairTicketTTL).UnixMilli()
	}

	hint := "若尚未加载扩展，请在浏览器扩展管理页开启「开发者模式」并加载已解压扩展目录，本页会自动刷新并完成配对。"
	if browserID == "safari" {
		hint = "请在 Safari → 设置 → 扩展 中勾选「H8C WebChat Bridge」并允许访问，勾选后本页会自动刷新并完成配对。"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusOK)

	fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>H8C WebChat 扩展一键配对</title>
<style>
  :root { color-scheme: dark; }
  body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: #10141c; color: #e7edf6; font-family: -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif; }
  .card { width: min(460px, 90vw); background: #171f2c; border: 1px solid rgba(216,226,240,.14); border-radius: 14px; padding: 24px; box-shadow: 0 20px 50px rgba(0,0,0,.45); }
  .eyebrow { font-size: 11px; letter-spacing: .06em; color: #88a4c3; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; margin-bottom: 10px; }
  h1 { margin: 0 0 10px; font-size: 17px; font-weight: 600; color: #e7edf6; }
  p { margin: 0; font-size: 13px; line-height: 1.6; color: #b2bfd2; }
  .pill { display: inline-flex; align-items: center; gap: 8px; margin-top: 16px; padding: 6px 11px; border-radius: 8px; font-size: 12px; background: #131923; border: 1px solid rgba(216,226,240,.1); color: #9ab3d4; }
  html[data-pair-state="paired"] h1 { color: #8ec2b4; }
  html[data-pair-state="paired"] .pill { color: #8ec2b4; border-color: rgba(142,194,180,.35); background: rgba(142,194,180,.1); }
  html[data-pair-state="error"] h1 { color: #d98276; }
</style>
</head>
<body>
  <div class="card">
    <div class="eyebrow">H8C WEBCHAT BRIDGE · %s</div>
    <h1 id="pair-status">正在连接 %s 扩展完成配对…</h1>
    <p id="pair-detail">%s</p>
    <div class="pill" id="pair-hint">等待扩展响应（未注入时自动刷新检测）</div>
  </div>
  <script>
    (function () {
      var expMs = %d;
      var hint = document.getElementById("pair-hint");
      var statusEl = document.getElementById("pair-status");
      var timer = setInterval(function () {
        if (document.documentElement.dataset.pairState === "paired") {
          if (hint) hint.textContent = "已安全清除一次性配对票据";
          clearInterval(timer);
          return;
        }
        if (window.location.hash.indexOf("ticket=") === -1) {
          clearInterval(timer);
          return;
        }
        if (Date.now() >= expMs) {
          document.documentElement.dataset.pairState = "error";
          if (statusEl) statusEl.textContent = "配对票据已过期";
          if (hint) hint.textContent = "请重新运行 h8c-webchat pair 或在 Spine 应用中点击一键配对";
          clearInterval(timer);
          return;
        }
        if (document.documentElement.dataset.bridgeReady === "1") {
          window.dispatchEvent(new Event("spine-pair-retry"));
        } else {
          window.location.reload();
        }
      }, 2500);
      window.addEventListener("spine-pair-complete", function () {
        if (hint) hint.textContent = "已安全清除一次性配对票据";
        clearInterval(timer);
      });
    })();
  </script>
</body>
</html>`, html.EscapeString(strings.ToUpper(browserLabel)), html.EscapeString(browserLabel), html.EscapeString(hint), expMs)
}

func (s *Server) handleExtPairExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ticket       string `json:"ticket"`
		InstallID    string `json:"install_id"`
		Version      string `json:"version"`
		BrowserID    string `json:"browser_id"`
		BrowserLabel string `json:"browser_label"`
	}
	if err := readJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	installID := strings.TrimSpace(req.InstallID)
	if installID == "" || len(installID) > 128 {
		writeError(w, http.StatusBadRequest, "invalid install_id")
		return
	}
	entry, ok := s.pairTickets.Consume(req.Ticket)
	if !ok {
		writeError(w, http.StatusUnauthorized, "invalid or expired pairing ticket")
		return
	}

	browserID := entry.BrowserID
	if browserID == "" {
		browserID = strings.ToLower(strings.TrimSpace(req.BrowserID))
	}
	if browserID == "" && strings.HasPrefix(strings.TrimSpace(r.Header.Get("Origin")), "safari-web-extension://") {
		browserID = "safari"
	}
	browserLabel := entry.BrowserLabel
	if browserLabel == "" {
		browserLabel = strings.TrimSpace(req.BrowserLabel)
	}
	if browserLabel == "" && browserID != "" {
		browserLabel = browsers.LabelForID(browserID)
	}

	inst, err := s.store.RegisterPairedExtensionInstall(installID, browserID, browserLabel, strings.TrimSpace(req.Version))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyWorkbench("browsers")
	writeJSON(w, http.StatusOK, map[string]any{
		"endpoint":      s.BaseURL(),
		"token":         s.pairingToken,
		"install_id":    inst.InstallID,
		"browser_id":    inst.BrowserID,
		"browser_label": inst.BrowserLabel,
		"enabled":       inst.Enabled,
	})
}

func (s *Server) handleUpdateBrowserInstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		InstallID    string  `json:"install_id"`
		Enabled      *bool   `json:"enabled"`
		BrowserLabel *string `json:"browser_label"`
	}
	if err := readJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	inst, err := s.store.UpdateExtensionInstall(req.InstallID, req.Enabled, req.BrowserLabel)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "extension install not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Enabled != nil {
		s.ws.setInstallEnabled(inst.InstallID, inst.Enabled)
	}
	s.notifyWorkbench("browsers")
	writeJSON(w, http.StatusOK, inst)
}

func (s *Server) handleDeleteBrowserInstall(w http.ResponseWriter, r *http.Request) {
	installID := strings.TrimSpace(r.URL.Query().Get("install_id"))
	if installID == "" {
		writeError(w, http.StatusBadRequest, "missing install_id")
		return
	}
	if err := s.store.DeleteExtensionInstall(installID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.ws.unpairInstall(installID)
	s.notifyWorkbench("browsers")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleReloadBrowserExtensions(w http.ResponseWriter, r *http.Request) {
	var req struct {
		InstallID string `json:"install_id"`
	}
	if err := readOptionalJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	_, _ = s.syncManagedExtensionDirs()
	delivered := s.ws.sendToExtension(req.InstallID, map[string]string{"type": "reload_extension"})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"delivered": delivered,
	})
}

func writePollEvents(w http.ResponseWriter, frames [][]byte) {
	events := make([]json.RawMessage, 0, len(frames))
	for _, f := range frames {
		if len(f) > 0 {
			events = append(events, json.RawMessage(f))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

// handleExtPoll provides an HTTP long-poll transport for browser extensions (e.g. Safari MV3
// where plaintext ws:// loopback WebSockets can be blocked) sharing wsHub presence & events.
func (s *Server) handleExtPoll(w http.ResponseWriter, r *http.Request) {
	baseCtx := s.ws.shutdownContext()
	if baseCtx.Err() != nil {
		writeError(w, http.StatusServiceUnavailable, "server shutting down")
		return
	}

	tok := extractBearer(r)
	exp, ok := s.validTokenWithExpiry(tok)
	if !ok || (!exp.IsZero() && !exp.After(time.Now())) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		InstallID    string `json:"install_id"`
		Version      string `json:"version"`
		BrowserID    string `json:"browser_id"`
		BrowserLabel string `json:"browser_label"`
		Handshake    bool   `json:"handshake"`
		WaitMs       int    `json:"wait_ms"`
	}
	if err := readOptionalJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	installID := strings.TrimSpace(req.InstallID)
	if installID == "" {
		installID = strings.TrimSpace(r.Header.Get("X-Spine-Install-ID"))
	}
	if installID == "" || len(installID) > 128 {
		writeError(w, http.StatusBadRequest, "invalid install_id")
		return
	}

	version := strings.TrimSpace(req.Version)
	browserID := strings.ToLower(strings.TrimSpace(req.BrowserID))
	browserLabel := strings.TrimSpace(req.BrowserLabel)
	if browserID == "" && strings.HasPrefix(strings.TrimSpace(r.Header.Get("Origin")), "safari-web-extension://") {
		browserID = "safari"
	}
	if browserLabel == "" && browserID != "" {
		browserLabel = browsers.LabelForID(browserID)
	}

	if revoked, rerr := s.store.IsExtensionInstallRevoked(installID); rerr == nil && revoked {
		if s.ws.clearPoll(installID) {
			s.notifyWorkbench("browsers")
		}
		writePollEvents(w, [][]byte{[]byte(`{"type":"unpair"}`)})
		return
	}

	inst, err := s.store.TouchExtensionInstall(installID, browserID, browserLabel, version)
	if errors.Is(err, store.ErrInstallRevoked) {
		if s.ws.clearPoll(installID) {
			s.notifyWorkbench("browsers")
		}
		writePollEvents(w, [][]byte{[]byte(`{"type":"unpair"}`)})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var prepend [][]byte
	var reacquireFrame []byte
	if req.Handshake {
		readyBytes, _ := json.Marshal(map[string]any{"type": "ready", "enabled": inst.Enabled})
		prepend = append(prepend, readyBytes)
		if s.shouldAutoReloadExtension(installID, browserID, version) {
			reloadBytes, _ := json.Marshal(map[string]string{"type": "reload_extension"})
			prepend = append(prepend, reloadBytes)
		}
	} else {
		reacquireFrame, _ = json.Marshal(map[string]any{"type": "install_state", "enabled": inst.Enabled})
	}

	waitMs := req.WaitMs
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > pollMaxWaitMs {
		waitMs = pollMaxWaitMs
	}

	client := &wsClient{
		token:        tok,
		isPoll:       true,
		installID:    installID,
		version:      version,
		browserID:    browserID,
		browserLabel: browserLabel,
		send:         make(chan []byte, 32),
		stopCh:       make(chan struct{}),
	}
	client.disabled.Store(!inst.Enabled)

	events, parked, liveExp, statusChanged, authOK, closed := s.ws.beginPoll(
		client,
		waitMs > 0,
		prepend,
		reacquireFrame,
		func() (time.Time, bool) { return s.validTokenWithExpiry(tok) },
	)
	if closed {
		writeError(w, http.StatusServiceUnavailable, "server shutting down")
		return
	}
	if !authOK {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if statusChanged {
		s.notifyWorkbench("browsers")
	}
	if !parked {
		writePollEvents(w, events)
		return
	}

	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()

	var expCh <-chan time.Time
	if !liveExp.IsZero() {
		d := time.Until(liveExp)
		if d <= 0 {
			s.ws.finishPoll(client)
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		expTimer := time.NewTimer(d)
		defer expTimer.Stop()
		expCh = expTimer.C
	}

	select {
	case msg := <-client.send:
		events = append(events, msg)
		events = append(events, s.ws.finishPoll(client)...)
		writePollEvents(w, events)
	case <-timer.C:
		events = append(events, s.ws.finishPoll(client)...)
		writePollEvents(w, events)
	case <-r.Context().Done():
		s.ws.abortPoll(client)
	case <-baseCtx.Done():
		events = append(events, s.ws.finishPoll(client)...)
		writePollEvents(w, events)
	case <-expCh:
		s.ws.finishPoll(client)
		s.ws.clearPoll(installID)
		writeError(w, http.StatusUnauthorized, "unauthorized")
	case <-client.stopCh:
		events = append(events, s.ws.finishPoll(client)...)
		if len(events) == 0 && client.stopReason.Load() != 0 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		writePollEvents(w, events)
	}
}
