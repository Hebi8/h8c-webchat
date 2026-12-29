package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Hebi8/h8c-webchat/internal/config"
)

func parsePlistEnv(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(raw))
	env := map[string]string{}
	inEnv := false
	dictDepth := 0
	var lastKey string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "dict":
				dictDepth++
				if dictDepth == 2 && lastKey == "EnvironmentVariables" {
					inEnv = true
					lastKey = ""
				}
			case "key":
				var k string
				if dec.DecodeElement(&k, &el) == nil {
					lastKey = strings.TrimSpace(k)
				}
			case "string":
				if inEnv && dictDepth == 2 && lastKey != "" {
					var v string
					if dec.DecodeElement(&v, &el) == nil {
						env[lastKey] = v
					}
					lastKey = ""
				}
			}
		case xml.EndElement:
			if el.Name.Local == "dict" {
				if inEnv && dictDepth == 2 {
					inEnv = false
				}
				dictDepth--
			}
		}
	}
	return env
}

func parsePlistStringArray(t *testing.T, raw []byte, keyName string) []string {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dictDepth := 0
	inTargetArray := false
	var lastKey string
	var items []string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "dict":
				dictDepth++
			case "key":
				if dictDepth == 1 {
					var k string
					if dec.DecodeElement(&k, &el) == nil {
						lastKey = strings.TrimSpace(k)
					}
				}
			case "array":
				if dictDepth == 1 && lastKey == keyName {
					inTargetArray = true
				}
			case "string":
				if inTargetArray {
					var v string
					if dec.DecodeElement(&v, &el) == nil {
						items = append(items, v)
					}
				}
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "array":
				if inTargetArray {
					return items
				}
			case "dict":
				dictDepth--
			}
		}
	}
	return items
}

func TestCLIServiceLaunchAgentPreservesLegacyManagedExtDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{
		"H8C_WEBCHAT_CONFIG_DIR", "H8C_WEBCHAT_DATA_DIR", "H8C_WEBCHAT_EXT_DIR", "H8C_WEBCHAT_TOKEN_FILE", "H8C_WEBCHAT_DB_FILE",
		"SPINE_CLIENT_CONFIG_DIR", "SPINE_CLIENT_DATA_DIR", "SPINE_CLIENT_EXT_DIR", "SWC_CONFIG_DIR", "SWC_DATA_DIR",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME",
	} {
		t.Setenv(k, "")
	}

	legacyExt := filepath.Join(home, "Applications", "SpineWebChatExtension")
	if err := os.MkdirAll(legacyExt, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyData := filepath.Join(home, ".local", "share", "spine-webchat")
	if err := os.MkdirAll(legacyData, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyData, "webchat.db"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}

	paths := config.ResolveWithOS(os.Getenv, home, "darwin")
	if paths.ManagedExtensionDir() != legacyExt {
		t.Fatalf("precondition failed: ManagedExtensionDir() = %q, want %q", paths.ManagedExtensionDir(), legacyExt)
	}
	plist := renderLaunchAgentPlist("/Users/alice/.local/bin/h8c-webchat", "127.0.0.1:17890", home, paths, "")
	envMap := parsePlistEnv(t, []byte(plist))
	if envMap["H8C_WEBCHAT_EXT_DIR"] != legacyExt {
		t.Fatalf("plist H8C_WEBCHAT_EXT_DIR = %q, want %q", envMap["H8C_WEBCHAT_EXT_DIR"], legacyExt)
	}
	// Resolve inside the LaunchAgent's exact environment (which also sets H8C_WEBCHAT_DATA_DIR)
	// MUST still preserve ~/Applications/SpineWebChatExtension!
	childPaths := config.ResolveWithOS(func(k string) string { return envMap[k] }, home, "darwin")
	if childPaths.ManagedExtensionDir() != legacyExt {
		t.Fatalf("LaunchAgent child ManagedExtensionDir() = %q, want %q", childPaths.ManagedExtensionDir(), legacyExt)
	}
}

func TestCLIServiceLaunchAgentLifecycleAndLegacyMigration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{
		"H8C_WEBCHAT_CONFIG_DIR", "H8C_WEBCHAT_DATA_DIR", "H8C_WEBCHAT_TOKEN_FILE", "H8C_WEBCHAT_DB_FILE",
		"SPINE_CLIENT_CONFIG_DIR", "SPINE_CLIENT_DATA_DIR", "SWC_CONFIG_DIR", "SWC_DATA_DIR",
		"H8S_CONFIG_DIR", "H8S_DATA_DIR", "H8S_CACHE_DIR", "H8C_DATA_DIR", "H8C_SOCKET",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "custom-xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "custom-xdg-data"))

	origOS, origHome, origExe, origUID, origRunner := serviceGOOS, serviceHomeDir, serviceExePath, serviceGetuid, launchctlRunner
	t.Cleanup(func() {
		serviceGOOS, serviceHomeDir, serviceExePath, serviceGetuid, launchctlRunner = origOS, origHome, origExe, origUID, origRunner
	})

	serviceGOOS = "darwin"
	serviceHomeDir = func() (string, error) { return home, nil }
	serviceExePath = func() (string, error) { return "/Users/alice/.local/bin/h8c-webchat", nil }
	serviceGetuid = func() int { return 501 }

	agentsDir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyPlist1 := filepath.Join(agentsDir, "com.hebi8.swc.plist")
	legacyPlist2 := filepath.Join(agentsDir, "io.github.hebi8.swc.plist")
	_ = os.WriteFile(legacyPlist1, []byte("legacy1"), 0o600)
	_ = os.WriteFile(legacyPlist2, []byte("legacy2"), 0o600)

	loaded := map[string]bool{
		"gui/501/com.hebi8.swc":       true,
		"gui/501/io.github.hebi8.swc": true,
	}
	failBootout := false
	launchctlRunner = func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "print":
			if loaded[args[1]] {
				return []byte("loaded"), nil
			}
			return []byte("not found"), errors.New("not loaded")
		case "bootout":
			if failBootout {
				return []byte("operation not permitted"), errors.New("EPERM")
			}
			loaded[args[1]] = false
			return []byte("ok"), nil
		case "bootstrap":
			loaded["gui/501/"+launchAgentLabel] = true
			return []byte("ok"), nil
		default:
			return []byte("ok"), nil
		}
	}

	// 1. Install writes io.github.hebi8.h8c-webchat.plist and removes legacy swc plists.
	var buf bytes.Buffer
	if err := run(t.Context(), []string{"service", "install", "--listen", "127.0.0.1:17890", "--json"}, &buf); err != nil {
		t.Fatalf("service install: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil || out["label"] != launchAgentLabel || out["installed"] != true {
		t.Fatalf("unexpected install output: %s", buf.String())
	}
	for _, leg := range []string{legacyPlist1, legacyPlist2} {
		if _, err := os.Stat(leg); !os.IsNotExist(err) {
			t.Fatalf("legacy plist %s should be removed on install", leg)
		}
	}

	plistPath := filepath.Join(agentsDir, launchAgentLabel+".plist")
	rawPlist, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	plistText := string(rawPlist)
	for _, want := range []string{
		"<string>io.github.hebi8.h8c-webchat</string>",
		"<key>AssociatedBundleIdentifiers</key>",
		"<string>com.hebi8.spine-client</string>",
		"<string>/Users/alice/.local/bin/h8c-webchat</string>",
		"<string>daemon</string>",
		"<string>--listen</string>",
		"<string>127.0.0.1:17890</string>",
		"H8C_WEBCHAT_CONFIG_DIR",
		"H8C_WEBCHAT_EXT_DIR",
		"H8C_SOCKET",
	} {
		if !strings.Contains(plistText, want) {
			t.Fatalf("plist omitted %q:\n%s", want, plistText)
		}
	}
	wantBundles := []string{"io.github.hebi8.h8c-webchat", "com.hebi8.spine-client"}
	if gotBundles := parsePlistStringArray(t, rawPlist, "AssociatedBundleIdentifiers"); !reflect.DeepEqual(gotBundles, wantBundles) {
		t.Fatalf("AssociatedBundleIdentifiers = %v, want %v", gotBundles, wantBundles)
	}

	// 2. Stop unloads without removing plist; status reports installed=true, loaded=false.
	buf.Reset()
	if err := run(t.Context(), []string{"service", "stop", "--json"}, &buf); err != nil {
		t.Fatalf("service stop: %v", err)
	}
	if _, err := os.Stat(plistPath); err != nil {
		t.Fatalf("stop must keep plist on disk: %v", err)
	}
	buf.Reset()
	if err := run(t.Context(), []string{"service", "status", "--json"}, &buf); err != nil {
		t.Fatalf("service status after stop: %v", err)
	}
	var stStopped map[string]any
	_ = json.Unmarshal(buf.Bytes(), &stStopped)
	if stStopped["installed"] != true || stStopped["loaded"] != false {
		t.Fatalf("expected installed=true loaded=false after stop, got %s", buf.String())
	}

	// 3. Start reloads plist; status reports installed=true, loaded=true.
	buf.Reset()
	if err := run(t.Context(), []string{"service", "start", "--json"}, &buf); err != nil {
		t.Fatalf("service start: %v", err)
	}
	buf.Reset()
	if err := run(t.Context(), []string{"service", "status", "--json"}, &buf); err != nil {
		t.Fatalf("service status after start: %v", err)
	}
	var stStarted map[string]any
	_ = json.Unmarshal(buf.Bytes(), &stStarted)
	if stStarted["installed"] != true || stStarted["loaded"] != true {
		t.Fatalf("expected installed=true loaded=true after start, got %s", buf.String())
	}

	// 4. Uninstall preserves plist on bootout failure, removes plist when bootout succeeds.
	failBootout = true
	buf.Reset()
	if err := run(t.Context(), []string{"service", "uninstall", "--json"}, &buf); err == nil {
		t.Fatal("expected uninstall to fail when bootout fails on a loaded service")
	}
	if _, err := os.Stat(plistPath); err != nil {
		t.Fatalf("plist should be preserved when bootout fails: %v", err)
	}

	failBootout = false
	buf.Reset()
	if err := run(t.Context(), []string{"service", "uninstall", "--json"}, &buf); err != nil {
		t.Fatalf("service uninstall: %v", err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Fatal("plist should be removed after successful uninstall")
	}
}

func TestCLIServiceInstallRestoresLegacyOnMidLoopBootoutFailure(t *testing.T) {
	home := t.TempDir()
	agentsDir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	leg1 := filepath.Join(agentsDir, "com.hebi8.swc.plist")
	leg2 := filepath.Join(agentsDir, "io.github.hebi8.swc.plist")
	_ = os.WriteFile(leg1, []byte("legacy1"), 0o600)
	_ = os.WriteFile(leg2, []byte("legacy2"), 0o600)

	origRunner := launchctlRunner
	t.Cleanup(func() { launchctlRunner = origRunner })

	var restored []string
	launchctlRunner = func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "print":
			if args[1] == "gui/501/com.hebi8.swc" || args[1] == "gui/501/io.github.hebi8.swc" {
				return []byte("loaded"), nil
			}
			return []byte("not loaded"), errors.New("not loaded")
		case "bootout":
			if args[1] == "gui/501/io.github.hebi8.swc" {
				return []byte("EPERM"), errors.New("EPERM")
			}
			return []byte("ok"), nil
		case "bootstrap":
			restored = append(restored, args[2])
			return []byte("ok"), nil
		default:
			return []byte("ok"), nil
		}
	}

	plistPath := filepath.Join(agentsDir, launchAgentLabel+".plist")
	err := installLaunchAgentWithRollback(t.Context(), "gui/501", agentsDir, "gui/501/"+launchAgentLabel, plistPath, "<plist/>")
	if err == nil {
		t.Fatal("expected installLaunchAgentWithRollback to fail when second legacy bootout fails")
	}
	if len(restored) != 1 || restored[0] != leg1 {
		t.Fatalf("expected only loaded legacy plist %s to be restored, got %v", leg1, restored)
	}

	// An unloaded legacy plist on disk must NOT be bootstrapped during rollback.
	restored = nil
	launchctlRunner = func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "print":
			return []byte("not loaded"), errors.New("not loaded")
		case "bootstrap":
			restored = append(restored, args[2])
			return []byte("fail"), errors.New("bootstrap fail")
		default:
			return []byte("ok"), nil
		}
	}
	if err := installLaunchAgentWithRollback(t.Context(), "gui/501", agentsDir, "gui/501/"+launchAgentLabel, plistPath, "<plist/>"); err == nil {
		t.Fatal("expected rollback error on bootstrap failure")
	}
	for _, r := range restored {
		if r == leg1 || r == leg2 {
			t.Fatalf("rollback must not bootstrap previously stopped legacy plist %s, got %v", r, restored)
		}
	}
}
