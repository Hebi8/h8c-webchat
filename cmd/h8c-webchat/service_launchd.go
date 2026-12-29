package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Hebi8/h8c-webchat/internal/config"
	"github.com/Hebi8/h8c-webchat/internal/daemon"
)

const launchAgentLabel = "io.github.hebi8.h8c-webchat"

var legacyLaunchAgentLabels = []string{
	"com.hebi8.swc",
	"io.github.hebi8.swc",
	"com.hebi8.spine-webchat",
	"com.hebi8.spine-client",
}

var (
	serviceGOOS     = runtime.GOOS
	serviceHomeDir  = os.UserHomeDir
	serviceExePath  = os.Executable
	serviceGetuid   = os.Getuid
	launchctlRunner = defaultRunLaunchctl
)

func defaultRunLaunchctl(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func buildServicePath(home, currentPath string) string {
	required := []string{
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
	}
	seen := map[string]bool{}
	var parts []string
	for _, entry := range append(strings.Split(currentPath, string(os.PathListSeparator)), required...) {
		entry = strings.TrimSpace(entry)
		if entry == "" || seen[entry] {
			continue
		}
		seen[entry] = true
		parts = append(parts, entry)
	}
	return strings.Join(parts, ":")
}

func renderLaunchAgentPlist(binPath, cleanAddr, home string, paths config.Paths, currentPath string) string {
	logDir := filepath.Join(paths.DataDir, "logs")
	outLog := filepath.Join(logDir, "daemon.out.log")
	errLog := filepath.Join(logDir, "daemon.err.log")

	envPairs := [][2]string{
		{"PATH", buildServicePath(home, currentPath)},
		{"H8C_WEBCHAT_CONFIG_DIR", paths.ConfigDir},
		{"H8C_WEBCHAT_DATA_DIR", paths.DataDir},
		{"H8C_WEBCHAT_EXT_DIR", paths.ManagedExtensionDir()},
		{"H8C_WEBCHAT_TOKEN_FILE", paths.TokenFile},
		{"H8C_WEBCHAT_DB_FILE", paths.DBFile},
		{"H8C_DATA_DIR", paths.H8CDataDir},
		{"H8C_SOCKET", paths.H8CSocket},
		{"H8S_CONFIG_DIR", paths.H8SConfigDir},
		{"H8S_DATA_DIR", paths.H8SDataDir},
		{"H8S_CACHE_DIR", paths.H8SCacheDir},
	}
	if strings.TrimSpace(paths.H8SBin) != "" && filepath.IsAbs(paths.H8SBin) {
		envPairs = append(envPairs, [2]string{"H8S_BIN", paths.H8SBin})
	}
	if strings.TrimSpace(paths.H8CBin) != "" && filepath.IsAbs(paths.H8CBin) {
		envPairs = append(envPairs, [2]string{"H8C_BIN", paths.H8CBin})
	}

	var envXML strings.Builder
	for _, kv := range envPairs {
		fmt.Fprintf(&envXML, "    <key>%s</key>\n    <string>%s</string>\n", xmlEscape(kv[0]), xmlEscape(kv[1]))
	}

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>AssociatedBundleIdentifiers</key>
  <array>
    <string>%s</string>
    <string>com.hebi8.spine-client</string>
  </array>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>daemon</string>
    <string>--listen</string>
    <string>%s</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
%s  </dict>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
</dict>
</plist>
`, xmlEscape(launchAgentLabel), xmlEscape(launchAgentLabel), xmlEscape(binPath), xmlEscape(cleanAddr), envXML.String(), xmlEscape(outLog), xmlEscape(errLog))
}

func unloadLaunchAgent(ctx context.Context, target, plistPath string, removePlist bool) error {
	if _, perr := launchctlRunner(ctx, "print", target); perr == nil {
		if out, berr := launchctlRunner(ctx, "bootout", target); berr != nil {
			return fmt.Errorf("launchctl bootout %s: %w (%s)", target, berr, strings.TrimSpace(string(out)))
		}
	}
	if removePlist {
		if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func installLaunchAgentWithRollback(ctx context.Context, guiDomain, agentsDir, serviceTarget, plistPath, plistContent string) error {
	prevNew, readErr := os.ReadFile(plistPath)
	hadPrevNew := readErr == nil
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read existing launch agent plist %s: %w", plistPath, readErr)
	}

	type legacyEntry struct {
		plistPath string
		hadPlist  bool
		wasLoaded bool
	}
	var migrated []legacyEntry
	restoreLegacy := func() {
		for _, leg := range migrated {
			if leg.hadPlist && leg.wasLoaded {
				_, _ = launchctlRunner(ctx, "bootstrap", guiDomain, leg.plistPath)
			}
		}
	}
	for _, legLabel := range legacyLaunchAgentLabels {
		legPlist := filepath.Join(agentsDir, legLabel+".plist")
		legTarget := guiDomain + "/" + legLabel
		_, statErr := os.Stat(legPlist)
		hasPlist := statErr == nil
		_, printErr := launchctlRunner(ctx, "print", legTarget)
		if !hasPlist && printErr != nil {
			continue
		}
		if uerr := unloadLaunchAgent(ctx, legTarget, legPlist, false); uerr != nil {
			restoreLegacy()
			return fmt.Errorf("unload legacy launch agent %s: %w", legLabel, uerr)
		}
		migrated = append(migrated, legacyEntry{
			plistPath: legPlist,
			hadPlist:  hasPlist,
			wasLoaded: printErr == nil,
		})
	}

	if err := os.WriteFile(plistPath, []byte(plistContent), 0o600); err != nil {
		restoreLegacy()
		return err
	}
	rollback := func() {
		_ = unloadLaunchAgent(ctx, serviceTarget, plistPath, false)
		if hadPrevNew {
			if os.WriteFile(plistPath, prevNew, 0o600) == nil {
				_, _ = launchctlRunner(ctx, "bootstrap", guiDomain, plistPath)
			}
			return
		}
		_ = os.Remove(plistPath)
		restoreLegacy()
	}

	if err := unloadLaunchAgent(ctx, serviceTarget, plistPath, false); err != nil {
		rollback()
		return err
	}
	if out, err := launchctlRunner(ctx, "bootstrap", guiDomain, plistPath); err != nil {
		rollback()
		return fmt.Errorf("launchctl bootstrap: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := launchctlRunner(ctx, "kickstart", "-k", serviceTarget); err != nil {
		rollback()
		return fmt.Errorf("launchctl kickstart: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	for _, leg := range migrated {
		if leg.hadPlist {
			if rerr := os.Remove(leg.plistPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("remove legacy launch agent plist %s: %w", leg.plistPath, rerr)
			}
		}
	}
	return nil
}

func cmdService(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	var action string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if (a == "--listen" || a == "--addr") && i+1 < len(args) {
			flagArgs = append(flagArgs, a, args[i+1])
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") && action == "" {
			action = a
		} else {
			flagArgs = append(flagArgs, a)
		}
	}

	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "", "loopback listen address for LaunchAgent (default 127.0.0.1:17890)")
	addr := fs.String("addr", "", "alias for --listen")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if action == "" {
		return errors.New("usage: h8c-webchat service <install|uninstall|start|stop|status> [--listen 127.0.0.1:17890] [--json]")
	}
	if serviceGOOS != "darwin" {
		return errors.New("h8c-webchat service manages macOS LaunchAgents and requires darwin")
	}
	cleanAddr, err := daemon.VerifyLoopbackListen(resolveListenFlag(*listen, *addr))
	if err != nil {
		return err
	}
	home, err := serviceHomeDir()
	if err != nil {
		return err
	}
	agentsDir := filepath.Join(home, "Library", "LaunchAgents")
	plistPath := filepath.Join(agentsDir, launchAgentLabel+".plist")
	guiDomain := fmt.Sprintf("gui/%d", serviceGetuid())
	serviceTarget := guiDomain + "/" + launchAgentLabel

	switch action {
	case "install":
		exe, err := serviceExePath()
		if err != nil {
			return err
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		if _, err := config.EnsureToken(paths.TokenFile); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(paths.DataDir, "logs"), 0o700); err != nil {
			return err
		}
		if err := os.MkdirAll(agentsDir, 0o700); err != nil {
			return err
		}
		plist := renderLaunchAgentPlist(exe, cleanAddr, home, paths, os.Getenv("PATH"))
		if err := installLaunchAgentWithRollback(ctx, guiDomain, agentsDir, serviceTarget, plistPath, plist); err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(stdout, map[string]any{
				"ok":         true,
				"installed":  true,
				"loaded":     true,
				"label":      launchAgentLabel,
				"plist_path": plistPath,
				"endpoint":   "http://" + cleanAddr,
			})
		}
		fmt.Fprintf(stdout, "Installed and started LaunchAgent %s (%s -> http://%s)\n", launchAgentLabel, plistPath, cleanAddr)
		return nil

	case "uninstall":
		for _, legLabel := range legacyLaunchAgentLabels {
			legPlist := filepath.Join(agentsDir, legLabel+".plist")
			legTarget := guiDomain + "/" + legLabel
			_, statErr := os.Stat(legPlist)
			_, printErr := launchctlRunner(ctx, "print", legTarget)
			if statErr == nil || printErr == nil {
				if uerr := unloadLaunchAgent(ctx, legTarget, legPlist, true); uerr != nil {
					return fmt.Errorf("unload legacy launch agent %s: %w", legLabel, uerr)
				}
			}
		}
		if err := unloadLaunchAgent(ctx, serviceTarget, plistPath, true); err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(stdout, map[string]any{
				"ok":         true,
				"installed":  false,
				"loaded":     false,
				"label":      launchAgentLabel,
				"plist_path": plistPath,
			})
		}
		fmt.Fprintf(stdout, "Uninstalled LaunchAgent %s\n", launchAgentLabel)
		return nil

	case "start":
		if _, err := os.Stat(plistPath); err != nil {
			return fmt.Errorf("LaunchAgent %s is not installed at %s (run `h8c-webchat service install` first)", launchAgentLabel, plistPath)
		}
		if _, perr := launchctlRunner(ctx, "print", serviceTarget); perr != nil {
			if out, berr := launchctlRunner(ctx, "bootstrap", guiDomain, plistPath); berr != nil {
				return fmt.Errorf("launchctl bootstrap: %w (%s)", berr, strings.TrimSpace(string(out)))
			}
		}
		if out, kerr := launchctlRunner(ctx, "kickstart", "-k", serviceTarget); kerr != nil {
			return fmt.Errorf("launchctl kickstart: %w (%s)", kerr, strings.TrimSpace(string(out)))
		}
		if *asJSON {
			return writeJSON(stdout, map[string]any{
				"ok":         true,
				"installed":  true,
				"loaded":     true,
				"label":      launchAgentLabel,
				"plist_path": plistPath,
			})
		}
		fmt.Fprintf(stdout, "Started LaunchAgent %s\n", launchAgentLabel)
		return nil

	case "stop":
		if err := unloadLaunchAgent(ctx, serviceTarget, plistPath, false); err != nil {
			return err
		}
		_, statErr := os.Stat(plistPath)
		if *asJSON {
			return writeJSON(stdout, map[string]any{
				"ok":         true,
				"installed":  statErr == nil,
				"loaded":     false,
				"label":      launchAgentLabel,
				"plist_path": plistPath,
			})
		}
		fmt.Fprintf(stdout, "Stopped LaunchAgent %s\n", launchAgentLabel)
		return nil

	case "status":
		_, statErr := os.Stat(plistPath)
		_, lerr := launchctlRunner(ctx, "print", serviceTarget)
		if *asJSON {
			return writeJSON(stdout, map[string]any{
				"ok":         true,
				"installed":  statErr == nil,
				"loaded":     lerr == nil,
				"label":      launchAgentLabel,
				"plist_path": plistPath,
			})
		}
		fmt.Fprintf(stdout, "LaunchAgent %s: installed=%v loaded=%v (%s)\n", launchAgentLabel, statErr == nil, lerr == nil, plistPath)
		return nil

	default:
		return fmt.Errorf("unknown service action %q (expected install, uninstall, start, stop, or status)", action)
	}
}
