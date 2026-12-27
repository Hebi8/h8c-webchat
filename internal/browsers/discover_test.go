package browsers

import (
	"os"
	"path/filepath"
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
