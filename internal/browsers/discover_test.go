package browsers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeAppPlist(t *testing.T, appsDir, appName, plist string) {
	t.Helper()
	p := filepath.Join(appsDir, appName, "Contents", "Info.plist")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverInDirs(t *testing.T) {
	sysApps := filepath.Join(t.TempDir(), "Applications")
	userApps := filepath.Join(t.TempDir(), "UserApps")

	writeAppPlist(t, sysApps, "Google Chrome.app", `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleDocumentTypes</key>
  <array><dict><key>CFBundleIdentifier</key><string>nested.wrong.id</string></dict></array>
  <key>CFBundleIdentifier</key><string>com.google.Chrome</string>
  <key>CFBundleShortVersionString</key><string>159.0.1</string>
</dict></plist>`)

	writeAppPlist(t, sysApps, "Safari.app", `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>com.apple.Safari</string>
  <key>CFBundleShortVersionString</key><string>27.3.1</string>
</dict></plist>`)

	writeAppPlist(t, sysApps, "RandomTool.app", `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>com.example.RandomTool</string>
</dict></plist>`)

	// Duplicate Chrome in user dir should be ignored in favor of /Applications;
	// Arc and Zen in user dir should be discovered cleanly.
	writeAppPlist(t, userApps, "Google Chrome.app", `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>com.google.Chrome</string>
  <key>CFBundleShortVersionString</key><string>999.0</string>
</dict></plist>`)
	writeAppPlist(t, userApps, "Arc.app", `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>company.thebrowser.Browser</string>
  <key>CFBundleShortVersionString</key><string>1.90.0</string>
</dict></plist>`)
	writeAppPlist(t, userApps, "Zen.app", `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>app.zen-browser.zen</string>
  <key>CFBundleShortVersionString</key><string>1.12</string>
</dict></plist>`)

	got := DiscoverInDirs([]string{sysApps, userApps, filepath.Join(t.TempDir(), "Missing")})
	if len(got) != 4 {
		t.Fatalf("DiscoverInDirs returned %d browsers, want 4: %+v", len(got), got)
	}
	wantIDs := []string{"safari", "chrome", "arc", "zen"}
	for i, wantID := range wantIDs {
		if got[i].ID != wantID {
			t.Fatalf("got[%d].ID = %q, want %q (all=%+v)", i, got[i].ID, wantID, got)
		}
	}
	if got[1].Version != "159.0.1" || got[1].AppPath != filepath.Join(sysApps, "Google Chrome.app") {
		t.Fatalf("expected sysApps Chrome to win deduplication: %+v", got[1])
	}
	if got[0].Engine != "safari" || got[1].Engine != "chromium" || got[3].Engine != "gecko" {
		t.Fatalf("unexpected engines: %+v", got)
	}
	if LabelForID("chrome-beta") != "Google Chrome Beta" {
		t.Fatalf("unexpected LabelForID: %q", LabelForID("chrome-beta"))
	}
}

func writeSafariHostBundle(t *testing.T, appsDir, hostPlist, appexName, appexPlist string) (string, string) {
	t.Helper()
	hostApp := filepath.Join(appsDir, SafariHostAppName)
	if hostPlist != "" {
		p := filepath.Join(hostApp, "Contents", "Info.plist")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(hostPlist), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	appexPath := ""
	if appexName != "" {
		appexPath = filepath.Join(hostApp, "Contents", "PlugIns", appexName)
		p := filepath.Join(appexPath, "Contents", "Info.plist")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(appexPlist), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return hostApp, appexPath
}

func TestDiscoverSafariExtensionInDirs(t *testing.T) {
	const validAppexPlist = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>io.github.hebi8.h8c-webchat.app.Extension</string>
  <key>CFBundleShortVersionString</key><string>0.1.2</string>
</dict></plist>`

	cases := []struct {
		name          string
		setup         func(t *testing.T) (dirs []string, wantHost, wantAppex string)
		wantInstalled bool
		wantBundleID  string
		wantVersion   string
	}{
		{
			name: "missing directories",
			setup: func(t *testing.T) ([]string, string, string) {
				return []string{filepath.Join(t.TempDir(), "MissingUser"), filepath.Join(t.TempDir(), "MissingSys")}, "", ""
			},
			wantInstalled: false,
		},
		{
			name: "user applications wins over system and prefers H8CReleaseVersion",
			setup: func(t *testing.T) ([]string, string, string) {
				userApps := filepath.Join(t.TempDir(), "UserApps")
				sysApps := filepath.Join(t.TempDir(), "SysApps")
				userHost, userAppex := writeSafariHostBundle(t, userApps, `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>io.github.hebi8.h8c-webchat.app</string>
  <key>CFBundleShortVersionString</key><string>0.1.2</string>
  <key>H8CReleaseVersion</key><string>v0.1.2-rc.1</string>
</dict></plist>`, "H8CWebChatExtension.appex", validAppexPlist)
				writeSafariHostBundle(t, sysApps, `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>io.github.hebi8.h8c-webchat.app</string>
  <key>H8CReleaseVersion</key><string>v0.1.0</string>
</dict></plist>`, "H8CWebChatExtension.appex", validAppexPlist)
				return []string{userApps, sysApps}, userHost, userAppex
			},
			wantInstalled: true,
			wantBundleID:  SafariExtensionBundleID,
			wantVersion:   "v0.1.2-rc.1",
		},
		{
			name: "falls back to appex version when host release version absent",
			setup: func(t *testing.T) ([]string, string, string) {
				sysApps := filepath.Join(t.TempDir(), "SysApps")
				host, appex := writeSafariHostBundle(t, sysApps, `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>io.github.hebi8.h8c-webchat.app</string>
  <key>CFBundleShortVersionString</key><string>0.1.2</string>
</dict></plist>`, "H8CWebChatExtension.appex", validAppexPlist)
				return []string{filepath.Join(t.TempDir(), "EmptyUser"), sysApps}, host, appex
			},
			wantInstalled: true,
			wantBundleID:  SafariExtensionBundleID,
			wantVersion:   "0.1.2",
		},
		{
			name: "ignores unrelated host bundle identifier",
			setup: func(t *testing.T) ([]string, string, string) {
				userApps := filepath.Join(t.TempDir(), "UserApps")
				writeSafariHostBundle(t, userApps, `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>com.example.OtherApp</string>
</dict></plist>`, "H8CWebChatExtension.appex", validAppexPlist)
				return []string{userApps}, "", ""
			},
			wantInstalled: false,
		},
		{
			name: "ignores missing host Info.plist",
			setup: func(t *testing.T) ([]string, string, string) {
				userApps := filepath.Join(t.TempDir(), "UserApps")
				writeSafariHostBundle(t, userApps, "", "H8CWebChatExtension.appex", validAppexPlist)
				return []string{userApps}, "", ""
			},
			wantInstalled: false,
		},
		{
			name: "ignores host Info.plist without bundle identifier",
			setup: func(t *testing.T) ([]string, string, string) {
				userApps := filepath.Join(t.TempDir(), "UserApps")
				writeSafariHostBundle(t, userApps, `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>H8CReleaseVersion</key><string>v0.1.2</string>
</dict></plist>`, "H8CWebChatExtension.appex", validAppexPlist)
				return []string{userApps}, "", ""
			},
			wantInstalled: false,
		},
		{
			name: "ignores unrelated and same-prefix wrong appex bundle identifiers",
			setup: func(t *testing.T) ([]string, string, string) {
				userApps := filepath.Join(t.TempDir(), "UserApps")
				writeSafariHostBundle(t, userApps, `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>io.github.hebi8.h8c-webchat.app</string>
</dict></plist>`, "Other.appex", `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>io.github.hebi8.h8c-webchat.app.Other</string>
</dict></plist>`)
				return []string{userApps}, "", ""
			},
			wantInstalled: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dirs, wantHost, wantAppex := tc.setup(t)
			got := DiscoverSafariExtensionInDirs(dirs)
			if !got.Supported {
				t.Fatalf("expected Supported=true, got %+v", got)
			}
			if got.Installed != tc.wantInstalled {
				t.Fatalf("Installed = %v, want %v (got=%+v)", got.Installed, tc.wantInstalled, got)
			}
			if got.HostAppPath != wantHost || got.AppexPath != wantAppex || got.BundleID != tc.wantBundleID || got.Version != tc.wantVersion {
				t.Fatalf("got %+v, want host=%q appex=%q bundle=%q ver=%q", got, wantHost, wantAppex, tc.wantBundleID, tc.wantVersion)
			}
		})
	}
}

func TestSyncSafariExtensionRegistration(t *testing.T) {
	info := SafariExtensionInfo{
		Supported:   true,
		Installed:   true,
		HostAppPath: "/Users/alice/Applications/H8CWebChat.app",
		AppexPath:   "/Users/alice/Applications/H8CWebChat.app/Contents/PlugIns/H8CWebChatExtension.appex",
	}

	cases := []struct {
		name     string
		info     SafariExtensionInfo
		failCmd  string
		wantCmds [][]string
		wantErr  bool
	}{
		{
			name:     "not installed runs nothing",
			info:     SafariExtensionInfo{Supported: true, Installed: false},
			wantCmds: nil,
		},
		{
			name: "installed runs lsregister and pluginkit",
			info: info,
			wantCmds: [][]string{
				{lsregisterPath, "-f", info.HostAppPath},
				{"pluginkit", "-a", info.AppexPath},
			},
		},
		{
			name:    "first failure still runs pluginkit and returns error",
			info:    info,
			failCmd: lsregisterPath,
			wantCmds: [][]string{
				{lsregisterPath, "-f", info.HostAppPath},
				{"pluginkit", "-a", info.AppexPath},
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got [][]string
			err := SyncSafariExtensionRegistration(t.Context(), tc.info, func(_ context.Context, name string, args ...string) error {
				got = append(got, append([]string{name}, args...))
				if name == tc.failCmd {
					return errors.New("boom")
				}
				return nil
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.wantCmds) {
				t.Fatalf("cmds = %#v, want %#v", got, tc.wantCmds)
			}
		})
	}
}
