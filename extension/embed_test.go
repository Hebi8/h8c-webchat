package extensionfs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncManagedDirAndManifestVersion(t *testing.T) {
	if v := ManifestVersion(); v == "" {
		t.Fatal("expected non-empty ManifestVersion")
	}
	if got := NormalizeManifestVersion("v0.2.3-rc.1"); got != "0.2.3" {
		t.Fatalf("NormalizeManifestVersion = %q, want 0.2.3", got)
	}
	if got := NormalizeManifestVersion("devel"); got != "" {
		t.Fatalf("NormalizeManifestVersion(devel) = %q, want empty", got)
	}

	dest := filepath.Join(t.TempDir(), "extension")

	changed, err := SyncManagedDirWithVersion(dest, "0.2.0")
	if err != nil {
		t.Fatalf("SyncManagedDirWithVersion: %v", err)
	}
	if !changed {
		t.Fatal("expected initial SyncManagedDirWithVersion to report changed=true")
	}

	// Simulate stale files left over from an earlier Spine extension version and verify cleanup.
	staleFile := filepath.Join(dest, "obsolete.js")
	staleDir := filepath.Join(dest, "test")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleFile, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "extension.test.mjs"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	changedStale, err := SyncManagedDirWithVersion(dest, "0.2.0")
	if err != nil {
		t.Fatalf("SyncManagedDirWithVersion stale cleanup: %v", err)
	}
	if !changedStale {
		t.Fatal("expected stale cleanup to report changed=true")
	}

	rawManifest, err := os.ReadFile(filepath.Join(dest, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawManifest, []byte(`"version": "0.2.0"`)) {
		t.Fatalf("expected stamped version 0.2.0 in managed manifest.json, got: %s", rawManifest)
	}

	required := []string{
		"manifest.json",
		"icons/icon16.png",
		"icons/icon128.png",
		"background/service_worker.js",
		"background/ws_client.mjs",
		"background/fetchers/gemini.mjs",
		"background/parsers/claude.mjs",
		"content/content.js",
		"content/pair_bridge.js",
		"popup/popup.html",
	}
	for _, rel := range required {
		if _, err := os.Stat(filepath.Join(dest, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected embedded file %s to exist in managed dir: %v", rel, err)
		}
	}

	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale file to be removed, stat err=%v", err)
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("expected stale test dir to be removed, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "embed.go")); !os.IsNotExist(err) {
		t.Fatalf("embed.go must never be materialized into managed extension dir")
	}

	// Second call with identical version is a no-op (changed=false).
	changed2, err := SyncManagedDirWithVersion(dest, "0.2.0")
	if err != nil {
		t.Fatalf("second SyncManagedDirWithVersion: %v", err)
	}
	if changed2 {
		t.Fatal("expected second SyncManagedDirWithVersion to report changed=false")
	}
}

func TestSyncManagedDirRefusesNonManagedNonEmptyDir(t *testing.T) {
	// Misconfigured SPINE_CLIENT_EXT_DIR=~/Applications must NEVER delete Other.app.
	appsDir := filepath.Join(t.TempDir(), "Applications")
	otherAppPlist := filepath.Join(appsDir, "Other.app", "Contents", "Info.plist")
	if err := os.MkdirAll(filepath.Dir(otherAppPlist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherAppPlist, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := SyncManagedDirWithVersion(appsDir, "0.2.1"); err == nil {
		t.Fatalf("expected SyncManagedDirWithVersion to refuse non-empty non-extension dir %s", appsDir)
	}
	if _, err := os.Stat(otherAppPlist); err != nil {
		t.Fatalf("Other.app must remain untouched after refused sync: %v", err)
	}

	// Legacy Spine WebChat managed directory must be accepted for seamless in-place upgrade.
	legacyExt := filepath.Join(t.TempDir(), "SpineWebChatExtension")
	if err := os.MkdirAll(legacyExt, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(legacyExt, "manifest.json"), []byte(`{"manifest_version":3,"name":"Spine WebChat Bridge","version":"0.1.0","background":{"service_worker":"background/service_worker.js"}}`), 0o644)
	if changed, err := SyncManagedDirWithVersion(legacyExt, "0.2.1"); err != nil || !changed {
		t.Fatalf("expected legacy Spine WebChat directory upgrade to succeed, changed=%v err=%v", changed, err)
	}

	// Non-H8C/Spine extension directory must also be refused.
	otherExt := filepath.Join(t.TempDir(), "OtherExt")
	if err := os.MkdirAll(otherExt, 0o755); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(otherExt, "keep.js")
	_ = os.WriteFile(filepath.Join(otherExt, "manifest.json"), []byte(`{"manifest_version":3,"name":"Unrelated Extension"}`), 0o644)
	_ = os.WriteFile(otherFile, []byte("keep"), 0o644)
	if _, err := SyncManagedDirWithVersion(otherExt, "0.2.1"); err == nil {
		t.Fatalf("expected SyncManagedDirWithVersion to refuse non-Spine extension dir %s", otherExt)
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatalf("non-Spine extension files must remain untouched: %v", err)
	}

	// Repository extension/ source directory (containing Spine manifest.json + embed.go) must NEVER be pruned.
	srcExt := filepath.Join(t.TempDir(), "repo-extension")
	if err := os.MkdirAll(filepath.Join(srcExt, "test"), 0o755); err != nil {
		t.Fatal(err)
	}
	rawEmbeddedManifest, err := embeddedFS.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	embedGoFile := filepath.Join(srcExt, "embed.go")
	unitTestFile := filepath.Join(srcExt, "test", "core.test.mjs")
	_ = os.WriteFile(filepath.Join(srcExt, "manifest.json"), rawEmbeddedManifest, 0o644)
	_ = os.WriteFile(embedGoFile, []byte("package extensionfs\n"), 0o644)
	_ = os.WriteFile(unitTestFile, []byte("// test\n"), 0o644)
	if _, err := SyncManagedDirWithVersion(srcExt, "0.2.1"); err == nil {
		t.Fatalf("expected SyncManagedDirWithVersion to refuse extension source dir %s", srcExt)
	}
	if _, err := os.Stat(embedGoFile); err != nil {
		t.Fatalf("embed.go must remain untouched: %v", err)
	}
	if _, err := os.Stat(unitTestFile); err != nil {
		t.Fatalf("test/ must remain untouched in source dir: %v", err)
	}
}
