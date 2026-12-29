package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	extensionfs "github.com/Hebi8/h8c-webchat/extension"
	"github.com/Hebi8/h8c-webchat/internal/browsers"
	"github.com/Hebi8/h8c-webchat/internal/buildinfo"
	"github.com/Hebi8/h8c-webchat/internal/config"
	"github.com/Hebi8/h8c-webchat/internal/daemon"
	"github.com/Hebi8/h8c-webchat/internal/h8c"
	"github.com/Hebi8/h8c-webchat/internal/store"
	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

var (
	browserDiscoverFn = browsers.Discover
	safariDiscoverFn  = browsers.DiscoverSafariExtension
	browserOpener     = defaultOpenBrowserURL
	safariHostOpener  = defaultOpenSafariHost
	extRevealer       = defaultRevealPath
)

func defaultOpenSafariHost(ctx context.Context, info browsers.SafariExtensionInfo) error {
	if runtime.GOOS != "darwin" || !info.Installed {
		return nil
	}
	_ = browsers.SyncSafariExtensionRegistration(ctx, info, nil)
	if strings.TrimSpace(info.HostAppPath) == "" {
		return nil
	}
	return exec.CommandContext(ctx, "open", info.HostAppPath).Run()
}

func defaultRevealPath(ctx context.Context, target string) error {
	if runtime.GOOS == "darwin" {
		return exec.CommandContext(ctx, "open", "-R", target).Run()
	}
	return nil
}

func defaultOpenBrowserURL(ctx context.Context, appPath, targetURL string) error {
	if runtime.GOOS == "darwin" {
		if strings.TrimSpace(appPath) != "" {
			return exec.CommandContext(ctx, "open", "-a", appPath, targetURL).Run()
		}
		return exec.CommandContext(ctx, "open", targetURL).Run()
	}
	return exec.CommandContext(ctx, "xdg-open", targetURL).Run()
}

func readExistingToken(tokenFile string) string {
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

type daemonHealth struct {
	OK        bool   `json:"ok"`
	Service   string `json:"service"`
	Version   string `json:"version"`
	H8COnline bool   `json:"h8c_online"`
}

func probeDaemonHealth(ctx context.Context, cleanAddr string) (daemonHealth, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+cleanAddr+"/api/v1/health", nil)
	if err != nil {
		return daemonHealth{}, false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return daemonHealth{}, false, nil
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if err != nil {
		return daemonHealth{}, false, nil
	}
	var h daemonHealth
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &h) != nil || !h.OK {
		return daemonHealth{}, false, fmt.Errorf("port %s is occupied by an unexpected HTTP service (status %d)", cleanAddr, resp.StatusCode)
	}
	if h.Service != "h8c-webchat" {
		return daemonHealth{}, false, fmt.Errorf("port %s is occupied by non-h8c-webchat service %q; refusing to send pairing token", cleanAddr, h.Service)
	}
	return h, true, nil
}

func callLocalDaemon(ctx context.Context, cleanAddr, token, method, apiPath string, reqBody any, respDst any, timeout time.Duration) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, "http://"+cleanAddr+"/api/v1/"+apiPath, bodyReader)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("daemon rejected pairing token (401 unauthorized)")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(payload, &apiErr) == nil && apiErr.Error != "" {
			return fmt.Errorf("daemon %s (%d): %s", apiPath, resp.StatusCode, apiErr.Error)
		}
		return fmt.Errorf("daemon %s returned HTTP %d", apiPath, resp.StatusCode)
	}
	if respDst != nil && len(payload) > 0 {
		return json.Unmarshal(payload, respDst)
	}
	return nil
}

func syncExtensionDirs(paths config.Paths) error {
	_, err := extensionfs.SyncManagedDirs(paths.ManagedExtensionDir(), paths.LegacyManagedExtensionDir())
	return err
}

type statusReport struct {
	OK                  bool                          `json:"ok"`
	Service             string                        `json:"service"`
	Version             string                        `json:"version"`
	Listen              string                        `json:"listen"`
	DaemonRunning       bool                          `json:"daemon_running"`
	H8COnline           bool                          `json:"h8c_online"`
	ExtensionWSClients  int                           `json:"extension_ws_clients"`
	ManagedExtensionDir string                        `json:"managed_extension_dir"`
	Browsers            []browsers.Browser            `json:"browsers"`
	Installs            []daemon.BrowserInstallView   `json:"installs"`
	Cursors             []store.SyncCursor            `json:"cursors"`
	SafariExtension     *browsers.SafariExtensionInfo `json:"safari_extension,omitempty"`
}

func cmdStatus(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "", "loopback daemon address (default 127.0.0.1:17890)")
	addr := fs.String("addr", "", "alias for --listen")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cleanAddr, err := daemon.VerifyLoopbackListen(resolveListenFlag(*listen, *addr))
	if err != nil {
		return err
	}

	report := statusReport{
		OK:                  true,
		Service:             "h8c-webchat",
		Version:             buildinfo.Read().Version,
		Listen:              "http://" + cleanAddr,
		ManagedExtensionDir: paths.ManagedExtensionDir(),
		Browsers:            []browsers.Browser{},
		Installs:            []daemon.BrowserInstallView{},
		Cursors:             []store.SyncCursor{},
	}

	health, running, _ := probeDaemonHealth(ctx, cleanAddr)
	fetchedLiveBrowsers := false
	fetchedLiveCursors := false

	if running {
		report.DaemonRunning = true
		report.H8COnline = health.H8COnline
		if health.Version != "" {
			report.Version = health.Version
		}
		if tok := readExistingToken(paths.TokenFile); tok != "" {
			var bResp struct {
				ManagedExtensionDir string                        `json:"managed_extension_dir"`
				Browsers            []browsers.Browser            `json:"browsers"`
				Installs            []daemon.BrowserInstallView   `json:"installs"`
				SafariExtension     *browsers.SafariExtensionInfo `json:"safari_extension,omitempty"`
			}
			if callLocalDaemon(ctx, cleanAddr, tok, http.MethodGet, "browsers", nil, &bResp, 2*time.Second) == nil {
				fetchedLiveBrowsers = true
				if bResp.ManagedExtensionDir != "" {
					report.ManagedExtensionDir = bResp.ManagedExtensionDir
				}
				if bResp.Browsers != nil {
					report.Browsers = bResp.Browsers
				}
				if bResp.Installs != nil {
					report.Installs = bResp.Installs
				}
				if bResp.SafariExtension != nil && bResp.SafariExtension.Supported {
					report.SafariExtension = bResp.SafariExtension
				}
			}
			var sResp struct {
				Cursors []store.SyncCursor `json:"cursors"`
			}
			if callLocalDaemon(ctx, cleanAddr, tok, http.MethodGet, "sync/state", nil, &sResp, 2*time.Second) == nil {
				fetchedLiveCursors = true
				if sResp.Cursors != nil {
					report.Cursors = sResp.Cursors
				}
			}
		}
	} else {
		report.H8COnline = h8c.NewClient(paths.H8CSocket).Ping(ctx)
	}

	if !fetchedLiveBrowsers {
		if detected := browserDiscoverFn(); detected != nil {
			report.Browsers = detected
		}
		if safariInfo := safariDiscoverFn(); safariInfo.Supported {
			report.SafariExtension = &safariInfo
		}
	}

	if !fetchedLiveBrowsers || !fetchedLiveCursors {
		db, err := store.OpenReadOnlyIfExists(paths.DBFile)
		if err != nil {
			return err
		}
		if db != nil {
			defer db.Close()
			if !fetchedLiveBrowsers {
				if insts, err := db.ListExtensionInstalls(); err == nil {
					bundledVer := extensionfs.ManifestVersion()
					views := make([]daemon.BrowserInstallView, 0, len(insts))
					for _, inst := range insts {
						if inst.BrowserLabel == "" && inst.BrowserID != "" {
							inst.BrowserLabel = browsers.LabelForID(inst.BrowserID)
						}
						views = append(views, daemon.BrowserInstallView{
							ExtensionInstall: inst,
							Online:           false,
							NeedsReload:      bundledVer != "" && inst.Version != "" && inst.Version != bundledVer,
						})
					}
					report.Installs = views
				}
			}
			if !fetchedLiveCursors {
				if cursors, err := db.ListCursors(); err == nil && cursors != nil {
					report.Cursors = cursors
				}
			}
		}
	}

	for _, inst := range report.Installs {
		if inst.Online {
			report.ExtensionWSClients++
		}
	}

	if *asJSON {
		return writeJSON(stdout, report)
	}
	state := "stopped"
	if report.DaemonRunning {
		state = "running"
	}
	fmt.Fprintf(stdout, "Daemon:    %s (%s, version=%s)\n", state, report.Listen, report.Version)
	fmt.Fprintf(stdout, "H8C:       online=%v\n", report.H8COnline)
	fmt.Fprintf(stdout, "Extension: %s (browsers=%d, paired=%d, cursors=%d)\n",
		report.ManagedExtensionDir, len(report.Browsers), len(report.Installs), len(report.Cursors))
	if report.SafariExtension != nil && report.SafariExtension.Supported {
		if report.SafariExtension.Installed {
			fmt.Fprintf(stdout, "Safari:    installed (%s, version=%s)\n", report.SafariExtension.HostAppPath, report.SafariExtension.Version)
		} else {
			fmt.Fprintln(stdout, "Safari:    not installed")
		}
	}
	return nil
}

func cmdPair(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "", "loopback daemon address (default 127.0.0.1:17890)")
	addr := fs.String("addr", "", "alias for --listen")
	browserID := fs.String("browser", "", "target browser id (e.g. chrome, safari, arc)")
	revealExt := fs.Bool("reveal-ext", false, "extract and reveal managed extension directory")
	noOpen := fs.Bool("no-open", false, "do not launch browser automatically")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cleanAddr, err := daemon.VerifyLoopbackListen(resolveListenFlag(*listen, *addr))
	if err != nil {
		return err
	}
	if err := syncExtensionDirs(paths); err != nil {
		return fmt.Errorf("sync managed extension dir: %w", err)
	}
	if *revealExt {
		extDir := paths.ManagedExtensionDir()
		if !*noOpen {
			if err := extRevealer(ctx, extDir); err != nil {
				return fmt.Errorf("reveal managed extension dir: %w", err)
			}
		}
		if *asJSON {
			return writeJSON(stdout, map[string]any{
				"ok":                    true,
				"action":                "reveal_ext",
				"managed_extension_dir": extDir,
			})
		}
		fmt.Fprintf(stdout, "Extension dir: %s\n", extDir)
		return nil
	}

	_, running, probeErr := probeDaemonHealth(ctx, cleanAddr)
	if probeErr != nil {
		return probeErr
	}
	if !running {
		return fmt.Errorf("h8c-webchat daemon is not running at http://%s (start with `h8c-webchat daemon` or `h8c-webchat service install`)", cleanAddr)
	}

	token := readExistingToken(paths.TokenFile)
	if token == "" {
		return fmt.Errorf("missing pairing token at %s (start daemon first)", paths.TokenFile)
	}

	detected := browserDiscoverFn()
	targetBrowser := strings.ToLower(strings.TrimSpace(*browserID))
	appPath := ""
	if targetBrowser == "" {
		if len(detected) > 0 {
			targetBrowser = detected[0].ID
			appPath = detected[0].AppPath
		} else {
			targetBrowser = "chrome"
		}
	} else {
		for _, b := range detected {
			if b.ID == targetBrowser {
				appPath = b.AppPath
				break
			}
		}
	}

	var resp struct {
		OK                  bool                          `json:"ok"`
		BrowserID           string                        `json:"browser_id"`
		PairURL             string                        `json:"pair_url"`
		ManagedExtensionDir string                        `json:"managed_extension_dir"`
		SafariExtension     *browsers.SafariExtensionInfo `json:"safari_extension,omitempty"`
	}
	if err := callLocalDaemon(ctx, cleanAddr, token, http.MethodPost, "browsers/action", map[string]any{
		"browser_id": targetBrowser,
		"action":     "pair",
		"no_open":    true,
	}, &resp, 5*time.Second); err != nil {
		return err
	}
	if resp.ManagedExtensionDir == "" {
		resp.ManagedExtensionDir = paths.ManagedExtensionDir()
	}
	if resp.BrowserID == "" {
		resp.BrowserID = targetBrowser
	}

	var safariInfo *browsers.SafariExtensionInfo
	if targetBrowser == "safari" {
		if resp.SafariExtension != nil {
			safariInfo = resp.SafariExtension
		} else {
			discovered := safariDiscoverFn()
			safariInfo = &discovered
		}
	}

	if !*noOpen {
		if err := browserOpener(ctx, appPath, resp.PairURL); err != nil {
			return fmt.Errorf("open browser for pairing: %w", err)
		}
		if targetBrowser == "safari" && runtime.GOOS == "darwin" && safariInfo != nil && safariInfo.Installed && safariHostOpener != nil {
			_ = safariHostOpener(ctx, *safariInfo)
		}
	}

	if *asJSON {
		out := map[string]any{
			"ok":                    true,
			"browser_id":            resp.BrowserID,
			"pair_url":              resp.PairURL,
			"managed_extension_dir": resp.ManagedExtensionDir,
		}
		if targetBrowser == "safari" && safariInfo != nil && safariInfo.Supported {
			out["safari_extension"] = safariInfo
		}
		return writeJSON(stdout, out)
	}
	fmt.Fprintf(stdout, "Browser:       %s\nExtension dir: %s\nPair URL:      %s\n",
		resp.BrowserID, resp.ManagedExtensionDir, resp.PairURL)
	return nil
}

func cmdPull(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "", "loopback daemon address (default 127.0.0.1:17890)")
	addr := fs.String("addr", "", "alias for --listen")
	provider := fs.String("provider", "", "limit pull to gemini|chatgpt|claude")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cleanAddr, err := daemon.VerifyLoopbackListen(resolveListenFlag(*listen, *addr))
	if err != nil {
		return err
	}
	targetProvider := strings.TrimSpace(*provider)
	if targetProvider != "" && !transcript.IsProvider(targetProvider) {
		return fmt.Errorf("invalid provider %q (expected gemini, chatgpt, or claude)", targetProvider)
	}

	_, running, probeErr := probeDaemonHealth(ctx, cleanAddr)
	if probeErr != nil {
		return probeErr
	}
	if !running {
		return fmt.Errorf("h8c-webchat daemon is not running at http://%s (start with `h8c-webchat daemon` or `h8c-webchat service install`)", cleanAddr)
	}

	token := readExistingToken(paths.TokenFile)
	if token == "" {
		return fmt.Errorf("missing pairing token at %s (start daemon first)", paths.TokenFile)
	}

	var resp struct {
		OK        bool `json:"ok"`
		Delivered int  `json:"delivered"`
	}
	if err := callLocalDaemon(ctx, cleanAddr, token, http.MethodPost, "sync/pull", map[string]string{
		"provider": targetProvider,
	}, &resp, 5*time.Second); err != nil {
		return err
	}

	if *asJSON {
		out := map[string]any{
			"ok":        resp.OK,
			"delivered": resp.Delivered,
		}
		if targetProvider != "" {
			out["provider"] = targetProvider
		}
		return writeJSON(stdout, out)
	}
	scopeLabel := targetProvider
	if scopeLabel == "" {
		scopeLabel = "all"
	}
	if resp.Delivered == 0 {
		fmt.Fprintf(stdout, "Pull requested (%s), but 0 extension workers are connected.\n", scopeLabel)
		return nil
	}
	fmt.Fprintf(stdout, "Triggered background pull (%s) across %d connected extension worker(s).\n", scopeLabel, resp.Delivered)
	return nil
}
