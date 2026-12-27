package daemon

import (
	"context"
	"crypto/subtle"
	"errors"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	extensionfs "github.com/Hebi8/h8c-webchat/extension"
	"github.com/Hebi8/h8c-webchat/internal/browsers"
	"github.com/Hebi8/h8c-webchat/internal/buildinfo"
	"github.com/Hebi8/h8c-webchat/internal/config"
	"github.com/Hebi8/h8c-webchat/internal/h8c"
	"github.com/Hebi8/h8c-webchat/internal/store"
)

type Config struct {
	ListenAddr      string
	Paths           config.Paths
	Store           *store.Store
	H8C             *h8c.Client
	PairingToken    string
	BrowserDiscover func() []browsers.Browser
	OpenCommand     func(ctx context.Context, name string, args ...string) error
}

type Server struct {
	listenAddr       string
	boundAddr        string
	paths            config.Paths
	store            *store.Store
	h8c              *h8c.Client
	pairingToken     string
	browserDiscover  func() []browsers.Browser
	openCmd          func(ctx context.Context, name string, args ...string) error
	reloadedMu       sync.Mutex
	reloadedOnce     map[string]bool
	serveMu          sync.Mutex
	serveCancel      context.CancelFunc
	serveDone        chan struct{}
	postShutdownFn   func()
	locksMu          sync.Mutex
	sessionLocks     map[string]*sync.Mutex
	sweepMu          sync.Mutex
	h8sCfgMu         sync.Mutex
	lastH8SConfigRaw []byte
	bgMu             sync.Mutex
	bgClosing        bool
	bgCtx            context.Context
	bgCancel         context.CancelFunc
	bgWg             sync.WaitGroup
	nonces           *nonceBook
	pairTickets      *pairTicketBook
	ws               *wsHub
	mux              *http.ServeMux
}

func defaultOpenCmd(ctx context.Context, name string, args ...string) error {
	return exec.CommandContext(ctx, name, args...).Run()
}

func NewServer(cfg Config) (*Server, error) {
	cleanAddr, err := VerifyLoopbackListen(cfg.ListenAddr)
	if err != nil {
		return nil, err
	}
	if cfg.Store == nil {
		return nil, errors.New("daemon requires non-nil Store")
	}
	if strings.TrimSpace(cfg.PairingToken) == "" {
		return nil, errors.New("daemon requires non-empty PairingToken")
	}

	h8cClient := cfg.H8C
	if h8cClient == nil && strings.TrimSpace(cfg.Paths.H8CSocket) != "" {
		h8cClient = h8c.NewClient(cfg.Paths.H8CSocket)
	}

	discoverFn := cfg.BrowserDiscover
	if discoverFn == nil {
		discoverFn = browsers.Discover
	}
	openCmd := cfg.OpenCommand
	if openCmd == nil {
		openCmd = defaultOpenCmd
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	ws := newWSHub()

	s := &Server{
		listenAddr:      cleanAddr,
		boundAddr:       cleanAddr,
		paths:           cfg.Paths,
		store:           cfg.Store,
		h8c:             h8cClient,
		pairingToken:    strings.TrimSpace(cfg.PairingToken),
		browserDiscover: discoverFn,
		openCmd:         openCmd,
		reloadedOnce:    map[string]bool{},
		sessionLocks:    map[string]*sync.Mutex{},
		bgCtx:           bgCtx,
		bgCancel:        bgCancel,
		nonces:          newNonceBook(),
		pairTickets:     newPairTicketBook(),
		ws:              ws,
		mux:             http.NewServeMux(),
	}

	if err := s.syncH8SConfigRoutes(); err != nil {
		log.Printf("daemon: read h8s web_accounts: %v", err)
	}

	s.registerRoutes()
	return s, nil
}

// Close cancels background sweep goroutines and waits for them to exit cleanly.
func (s *Server) Close() {
	s.bgMu.Lock()
	s.bgClosing = true
	cancel := s.bgCancel
	s.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.bgWg.Wait()
}

func (s *Server) spawnBackground(fn func(context.Context)) {
	s.bgMu.Lock()
	if s.bgClosing {
		s.bgMu.Unlock()
		return
	}
	s.bgWg.Add(1)
	ctx := s.bgCtx
	s.bgMu.Unlock()
	go func() {
		defer s.bgWg.Done()
		fn(ctx)
	}()
}

func (s *Server) runBackgroundSweep() {
	if s.h8c == nil {
		return
	}
	s.spawnBackground(func(ctx context.Context) {
		if _, err := s.SweepAutoPromotableSessions(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, h8c.ErrSocketUnavailable) {
			log.Printf("daemon: background h8c sweep: %v", err)
		}
	})
}

func (s *Server) isH8COnline(ctx context.Context) bool {
	return s.h8c != nil && s.h8c.Ping(ctx)
}

// SchedulePostShutdown registers fn to run synchronously after the HTTP listener
// has completely shut down and strictly before Start's errCh closes, then triggers shutdown.
func (s *Server) SchedulePostShutdown(fn func()) {
	s.serveMu.Lock()
	if fn != nil && s.postShutdownFn == nil {
		s.postShutdownFn = fn
	}
	cancel := s.serveCancel
	done := s.serveDone
	s.serveMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (s *Server) runPostShutdownHook() {
	s.serveMu.Lock()
	fn := s.postShutdownFn
	s.postShutdownFn = nil
	s.serveMu.Unlock()
	if fn != nil {
		fn()
	}
}

// ShutdownAndWait cancels the active HTTP listener and waits until it has released the port.
func (s *Server) ShutdownAndWait() {
	s.SchedulePostShutdown(nil)
}

func (s *Server) shouldAutoReloadExtension(installID, browserID, version string) bool {
	if installID == "" || browserID == "safari" {
		return false
	}
	bundledVer := extensionfs.ManifestVersion()
	if bundledVer == "" || version == "" || version == bundledVer {
		return false
	}
	s.reloadedMu.Lock()
	defer s.reloadedMu.Unlock()
	if s.reloadedOnce[installID] {
		return false
	}
	s.reloadedOnce[installID] = true
	return true
}

func (s *Server) Handler() http.Handler       { return s.mux }
func (s *Server) BaseURL() string             { return "http://" + s.boundAddr }
func (s *Server) IssueBootstrapNonce() string { return s.nonces.Issue() }
func (s *Server) ConnectedWSClients() int     { return s.ws.extensionCount() }
func (s *Server) TriggerExtensionPull(p string) int {
	return s.ws.broadcastFiltered(
		map[string]string{"type": "pull", "provider": strings.TrimSpace(p)},
		func(c *wsClient) bool {
			if c.isWorkbench || c.disabled.Load() {
				return false
			}
			return s.isInstallEnabledByID(c.installID)
		},
	)
}

// Start binds the 127.0.0.1 TCP listener synchronously (recording the actual port when `:0` is used)
// and serves until ctx is cancelled, draining HTTP handlers and hijacked WebSockets before closing errCh.
func (s *Server) Start(ctx context.Context) (string, <-chan error, error) {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return "", nil, err
	}
	s.boundAddr = ln.Addr().String()
	srvCtx, srvCancel := context.WithCancel(ctx)
	doneShutdown := make(chan struct{})
	s.serveMu.Lock()
	s.serveCancel = srvCancel
	s.serveDone = doneShutdown
	s.serveMu.Unlock()

	if _, err := s.syncManagedExtensionDirs(); err != nil {
		log.Printf("daemon: sync managed extension dir: %v", err)
	}
	s.runBackgroundSweep()

	var (
		gateMu   sync.Mutex
		closing  bool
		inFlight sync.WaitGroup
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gateMu.Lock()
		if closing {
			gateMu.Unlock()
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		inFlight.Add(1)
		gateMu.Unlock()
		defer inFlight.Done()
		s.mux.ServeHTTP(w, r)
	})
	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(_ net.Listener) context.Context { return srvCtx },
	}
	errCh := make(chan error, 1)
	go func() {
		<-srvCtx.Done()
		s.Close()
		s.ws.closeAll()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			_ = httpSrv.Close()
		}
		gateMu.Lock()
		closing = true
		gateMu.Unlock()
		inFlight.Wait()
		close(doneShutdown)
	}()
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		if srvCtx.Err() != nil {
			<-doneShutdown
		}
		s.runPostShutdownHook()
		srvCancel()
		close(errCh)
	}()
	return s.BaseURL(), errCh, nil
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.guardOrigin(s.handleHealth))
	s.mux.HandleFunc("POST /api/v1/auth/nonce", s.guardAuth(s.handleAuthNonce))
	s.mux.HandleFunc("POST /api/v1/auth/exchange", s.guardOrigin(s.handleAuthExchange))
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.guardAuth(s.handleAuthLogout))
	s.mux.HandleFunc("GET /api/v1/pairing", s.guardAuth(s.handlePairing))
	s.mux.HandleFunc("GET /api/v1/ws", s.handleWS)

	// Browser extension discovery, one-click pairing & per-browser control endpoints
	s.mux.HandleFunc("GET /ext/pair", s.handleExtPairPage)
	s.mux.HandleFunc("POST /api/v1/ext/pair/exchange", s.guardOrigin(s.handleExtPairExchange))
	s.mux.HandleFunc("POST /api/v1/ext/poll", s.guardOrigin(s.handleExtPoll))
	s.mux.HandleFunc("GET /api/v1/browsers", s.guardAuth(s.handleListBrowsers))
	s.mux.HandleFunc("POST /api/v1/browsers/action", s.guardAuth(s.handleBrowserAction))
	s.mux.HandleFunc("PUT /api/v1/browsers/installs", s.guardAuth(s.handleUpdateBrowserInstall))
	s.mux.HandleFunc("DELETE /api/v1/browsers/installs", s.guardAuth(s.handleDeleteBrowserInstall))
	s.mux.HandleFunc("POST /api/v1/browsers/reload", s.guardAuth(s.handleReloadBrowserExtensions))

	// Optional Spine opening capsule hook & popup compatibility
	s.mux.HandleFunc("GET /api/v1/spine/open", s.guardAuth(s.handleSpineOpen))
	s.mux.HandleFunc("GET /api/v1/spine/view", s.guardAuth(s.handleSpineView))

	// Local H8C status & forget sync
	s.mux.HandleFunc("GET /api/v1/h8c/status", s.guardAuth(s.handleH8CStatus))
	s.mux.HandleFunc("POST /api/v1/h8c/forget", s.guardAuth(s.handleH8CForget))

	// Accounts & Sync state endpoints
	s.mux.HandleFunc("GET /api/v1/accounts", s.guardAuth(s.handleListAccounts))
	s.mux.HandleFunc("PUT /api/v1/accounts", s.guardAuth(s.handlePutAccount))
	s.mux.HandleFunc("DELETE /api/v1/accounts", s.guardAuth(s.handleDeleteAccount))
	s.mux.HandleFunc("GET /api/v1/sync/state", s.guardAuth(s.handleSyncState))
	s.mux.HandleFunc("PUT /api/v1/sync/cursors", s.guardAuth(s.handlePutCursor))
	s.mux.HandleFunc("POST /api/v1/sync/pull", s.guardAuth(s.handleTriggerPull))

	// WebChat session, triage & subsession endpoints
	s.mux.HandleFunc("GET /api/v1/sessions", s.guardAuth(s.handleListSessions))
	s.mux.HandleFunc("POST /api/v1/sessions", s.guardAuth(s.handleUpsertSession))
	s.mux.HandleFunc("POST /api/v1/sessions/triage", s.guardAuth(s.handleTriageSessions))
	s.mux.HandleFunc("GET /api/v1/session", s.guardAuth(s.handleGetSession))
	s.mux.HandleFunc("GET /api/v1/subsessions/pending", s.guardAuth(s.handlePendingSubsessions))
	s.mux.HandleFunc("PUT /api/v1/subsessions/state", s.guardAuth(s.handleUpdateSubsessionState))

	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !checkStaticPageRequest(r) {
			http.Error(w, "forbidden origin or host", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "api endpoint not found")
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error":   "not found (h8c-webchat is a headless capture daemon)",
			"service": "h8c-webchat",
		})
	})
}

func (s *Server) guardOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkRequestOrigin(r) {
			writeError(w, http.StatusForbidden, "forbidden origin or host")
			return
		}
		next(w, r)
	}
}

func (s *Server) guardAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkRequestOrigin(r) {
			writeError(w, http.StatusForbidden, "forbidden origin or host")
			return
		}
		if !s.validToken(extractBearer(r)) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if installID := strings.TrimSpace(r.Header.Get("X-Spine-Install-ID")); installID != "" {
			if revoked, err := s.store.IsExtensionInstallRevoked(installID); err == nil && revoked {
				writeError(w, http.StatusUnauthorized, "extension install unpaired")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) notifyUI(topic string) {
	s.ws.broadcast(map[string]string{"type": "invalidate", "topic": topic}, false)
}

func (s *Server) notifyWorkbench(topic string) {
	s.ws.broadcastFiltered(map[string]string{"type": "invalidate", "topic": topic}, func(c *wsClient) bool {
		return c.isWorkbench
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"service":    "h8c-webchat",
		"version":    buildinfo.Read().Version,
		"h8c_online": s.isH8COnline(r.Context()),
	})
}

func (s *Server) handleAuthNonce(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"nonce": s.nonces.Issue()})
}

func (s *Server) handleAuthExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Nonce string `json:"nonce"`
		Token string `json:"token"`
	}
	if err := readJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	authorized := false
	if strings.TrimSpace(req.Nonce) != "" {
		authorized = s.nonces.Consume(req.Nonce)
	} else if tok := strings.TrimSpace(req.Token); tok != "" {
		authorized = subtle.ConstantTimeCompare([]byte(tok), []byte(s.pairingToken)) == 1
	}
	if !authorized {
		writeError(w, http.StatusUnauthorized, "invalid or expired bootstrap credentials")
		return
	}
	sessTok, err := s.store.CreateSessionToken(30 * 24 * time.Hour)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"session_token": sessTok,
		"endpoint":      s.BaseURL(),
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	tok := extractBearer(r)
	if strings.HasPrefix(tok, "swcs_") {
		if err := s.store.RevokeSessionToken(tok); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.ws.revokeToken(tok)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handlePairing(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"endpoint":   s.BaseURL(),
		"token":      s.pairingToken,
		"ws_clients": s.ws.extensionCount(),
	})
}
