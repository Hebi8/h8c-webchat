package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/h8c-webchat/internal/browsers"
	"github.com/Hebi8/h8c-webchat/internal/store"
)

const wsIdleReadTimeout = 90 * time.Second

func closeWS(baseCtx context.Context, conn *websocket.Conn, code websocket.StatusCode, reason string) {
	if baseCtx.Err() != nil {
		_ = conn.CloseNow()
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = conn.Close(code, reason)
	}()
	select {
	case <-done:
	case <-baseCtx.Done():
		_ = conn.CloseNow()
		<-done
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if !checkRequestOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	baseCtx, ok := s.ws.acceptPreAuth()
	if !ok {
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	defer s.ws.donePreAuth()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 * 1024)

	readCtx, cancelRead := context.WithCancel(baseCtx)
	defer cancelRead()

	var authTimedOut atomic.Bool
	authTimer := time.AfterFunc(5*time.Second, func() {
		authTimedOut.Store(true)
		closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "auth timeout")
		cancelRead()
	})
	_, rawAuth, err := conn.Read(readCtx)
	authTimer.Stop()
	if err != nil {
		if !authTimedOut.Load() && baseCtx.Err() == nil {
			closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "auth timeout")
		}
		return
	}

	var authMsg struct {
		Type         string `json:"type"`
		Token        string `json:"token"`
		Client       string `json:"client"`
		InstallID    string `json:"install_id"`
		Version      string `json:"version"`
		BrowserID    string `json:"browser_id"`
		BrowserLabel string `json:"browser_label"`
	}
	tok := ""
	if json.Unmarshal(rawAuth, &authMsg) == nil {
		tok = strings.TrimSpace(authMsg.Token)
	}
	if authMsg.Type != "auth" || tok == "" {
		closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "unauthorized")
		return
	}

	isWorkbench := authMsg.Client == "workbench" || strings.HasPrefix(tok, "swcs_")
	installID := strings.TrimSpace(authMsg.InstallID)
	version := strings.TrimSpace(authMsg.Version)
	browserID := strings.TrimSpace(authMsg.BrowserID)
	browserLabel := strings.TrimSpace(authMsg.BrowserLabel)
	if !isWorkbench && browserID == "" && strings.HasPrefix(strings.TrimSpace(r.Header.Get("Origin")), "safari-web-extension://") {
		browserID = "safari"
	}
	if !isWorkbench && browserLabel == "" && browserID != "" {
		browserLabel = browsers.LabelForID(browserID)
	}

	// Reject unpaired/revoked extension installs before registering so offline unpair can never resurrect.
	if !isWorkbench && installID != "" {
		if revoked, rerr := s.store.IsExtensionInstallRevoked(installID); rerr == nil && revoked {
			wCtx, wCancel := context.WithTimeout(readCtx, 2*time.Second)
			_ = conn.Write(wCtx, websocket.MessageText, []byte(`{"type":"unpair"}`))
			wCancel()
			closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "unpaired")
			return
		}
	}

	client := &wsClient{
		token:        tok,
		isWorkbench:  isWorkbench,
		installID:    installID,
		version:      version,
		browserID:    browserID,
		browserLabel: browserLabel,
		send:         make(chan []byte, 32),
		stopCh:       make(chan struct{}),
	}
	exp, ok := s.ws.register(client, func() (time.Time, bool) {
		return s.validTokenWithExpiry(tok)
	})
	if !ok {
		closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	defer func() {
		s.ws.remove(client)
		if !isWorkbench && installID != "" {
			s.notifyWorkbench("browsers")
		}
	}()

	installEnabled := true
	if !isWorkbench && installID != "" {
		inst, terr := s.store.TouchExtensionInstall(installID, browserID, browserLabel, version)
		if errors.Is(terr, store.ErrInstallRevoked) {
			wCtx, wCancel := context.WithTimeout(readCtx, 2*time.Second)
			_ = conn.Write(wCtx, websocket.MessageText, []byte(`{"type":"unpair"}`))
			wCancel()
			closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "unpaired")
			return
		}
		if terr == nil {
			installEnabled = inst.Enabled
			client.disabled.Store(!inst.Enabled)
		}
	}

	if !exp.IsZero() {
		timer := time.AfterFunc(time.Until(exp), func() { client.stop(1) })
		defer timer.Stop()
	}

	readyPayload := map[string]any{"type": "ready"}
	if !isWorkbench {
		readyPayload["enabled"] = installEnabled
	}
	readyBytes, _ := json.Marshal(readyPayload)
	select {
	case client.send <- readyBytes:
	case <-client.stopCh:
		closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "session expired")
		return
	case <-readCtx.Done():
		return
	}

	if !isWorkbench && installID != "" {
		if s.shouldAutoReloadExtension(installID, browserID, version) {
			reloadBytes, _ := json.Marshal(map[string]string{"type": "reload_extension"})
			select {
			case client.send <- reloadBytes:
			default:
			}
		}
		s.notifyWorkbench("browsers")
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-client.stopCh:
				code, reason := websocket.StatusNormalClosure, "closing"
				if client.stopReason.Load() != 0 || (strings.HasPrefix(tok, "swcs_") && !s.validToken(tok)) {
					code, reason = websocket.StatusPolicyViolation, "session expired"
				}
				closeWS(baseCtx, conn, code, reason)
				cancelRead()
				return
			case msg := <-client.send:
				wCtx, wCancel := context.WithTimeout(readCtx, 5*time.Second)
				err := conn.Write(wCtx, websocket.MessageText, msg)
				wCancel()
				if err != nil {
					client.stop(0)
					cancelRead()
					return
				}
			}
		}
	}()
	defer func() {
		client.stop(0)
		cancelRead()
		<-writerDone
	}()

	pongBytes, _ := json.Marshal(map[string]string{"type": "pong"})
	for {
		rCtx, rCancel := context.WithTimeout(readCtx, wsIdleReadTimeout)
		_, data, rerr := conn.Read(rCtx)
		rCancel()
		if rerr != nil {
			return
		}
		var frame struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Type != "heartbeat" {
			continue
		}
		if !s.validToken(tok) {
			client.stop(1)
			<-writerDone
			return
		}
		select {
		case client.send <- pongBytes:
		case <-client.stopCh:
			return
		case <-readCtx.Done():
			return
		default:
		}
	}
}
