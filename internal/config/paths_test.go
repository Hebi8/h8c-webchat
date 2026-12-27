package config

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestResolveWithPrecedenceAndConcurrentToken(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	home := t.TempDir()
	env := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(home, "xdg-cfg"),
		"H8S_BIN":         "~/bin/h8s",
	}
	p := ResolveWithOS(func(k string) string { return env[k] }, home, "linux")

	if want := filepath.Join(home, "xdg-cfg", "h8c-webchat"); p.ConfigDir != want {
		t.Fatalf("ConfigDir = %q, want %q", p.ConfigDir, want)
	}
	if want := filepath.Join(home, "xdg-cfg", "h8c-webchat", "pairing.token"); p.TokenFile != want {
		t.Fatalf("TokenFile = %q, want %q", p.TokenFile, want)
	}
	if want := filepath.Join(home, ".local", "share", "h8c-webchat", "webchat.db"); p.DBFile != want {
		t.Fatalf("DBFile = %q, want %q", p.DBFile, want)
	}
	if want := filepath.Join(home, "bin", "h8s"); p.H8SBin != want {
		t.Fatalf("H8SBin = %q, want %q", p.H8SBin, want)
	}
	if want := filepath.Join(home, "xdg-cfg", "hebi8xc", "control.sock"); p.H8CSocket != want {
		t.Fatalf("H8CSocket = %q, want %q", p.H8CSocket, want)
	}

	const workers = 16
	results := make([]string, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = EnsureToken(p.TokenFile)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil || len(results[i]) < 32 {
			t.Fatalf("worker %d: tok=%q err=%v", i, results[i], errs[i])
		}
		if results[i] != results[0] {
			t.Fatalf("worker %d saw %q, want %q", i, results[i], results[0])
		}
	}
	info, err := os.Stat(p.TokenFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions = %v, err=%v", info.Mode().Perm(), err)
	}
}

func TestResolveLegacyFallbackAndDarwinH8CSocket(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	home := t.TempDir()
	legTok := filepath.Join(home, ".config", "spine-webchat", "swc.token")
	legDB := filepath.Join(home, ".local", "share", "spine-webchat", "webchat.db")
	_ = os.MkdirAll(filepath.Dir(legTok), 0o700)
	_ = os.MkdirAll(filepath.Dir(legDB), 0o700)
	_ = os.WriteFile(legTok, []byte("legacytok\n"), 0o600)
	_ = os.WriteFile(legDB, []byte("db"), 0o600)

	p := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if p.ConfigDir != filepath.Dir(legTok) {
		t.Fatalf("expected legacy config dir %q, got %q", filepath.Dir(legTok), p.ConfigDir)
	}
	if p.DataDir != filepath.Dir(legDB) {
		t.Fatalf("expected legacy data dir %q, got %q", filepath.Dir(legDB), p.DataDir)
	}
	if p.TokenFile != legTok {
		t.Fatalf("expected legacy token fallback %q, got %q", legTok, p.TokenFile)
	}
	if p.DBFile != legDB {
		t.Fatalf("expected legacy db fallback %q, got %q", legDB, p.DBFile)
	}
	wantMacSock := filepath.Join(home, "Library", "Application Support", "hebi8xc", "control.sock")
	if p.H8CSocket != wantMacSock {
		t.Fatalf("darwin H8CSocket = %q, want %q", p.H8CSocket, wantMacSock)
	}
	if p.H8SBin != "" {
		t.Fatalf("expected empty H8SBin when h8s missing, got %q", p.H8SBin)
	}

	// If new h8c-webchat dirs already exist on disk, they take precedence over legacy dirs.
	newCfg := filepath.Join(home, ".config", "h8c-webchat")
	newData := filepath.Join(home, ".local", "share", "h8c-webchat")
	_ = os.MkdirAll(newCfg, 0o700)
	_ = os.MkdirAll(newData, 0o700)
	_ = os.WriteFile(filepath.Join(newCfg, "pairing.token"), []byte("newtok\n"), 0o600)
	_ = os.WriteFile(filepath.Join(newData, "webchat.db"), []byte("newdb"), 0o600)

	pNew := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pNew.ConfigDir != newCfg || pNew.TokenFile != filepath.Join(newCfg, "pairing.token") {
		t.Fatalf("expected new config dir to win when present: %+v", pNew)
	}
	if pNew.DataDir != newData || pNew.DBFile != filepath.Join(newData, "webchat.db") {
		t.Fatalf("expected new data dir to win when present: %+v", pNew)
	}

	// Explicit H8C_WEBCHAT_CONFIG_DIR/DATA_DIR MUST NOT fall back to legacy dirs.
	xdgSock := filepath.Join(home, ".local", "share", "hebi8xc", "control.sock")
	_ = os.MkdirAll(filepath.Dir(xdgSock), 0o700)
	_ = os.WriteFile(xdgSock, []byte{}, 0o600)
	env := map[string]string{
		"H8C_WEBCHAT_CONFIG_DIR": filepath.Join(home, "explicit-cfg"),
		"H8C_WEBCHAT_DATA_DIR":   filepath.Join(home, "explicit-data"),
	}
	p2 := ResolveWithOS(func(k string) string { return env[k] }, home, "darwin")
	if want := filepath.Join(home, "explicit-cfg", "pairing.token"); p2.TokenFile != want {
		t.Fatalf("explicit config dir must not leak legacy token: got %q, want %q", p2.TokenFile, want)
	}
	if want := filepath.Join(home, "explicit-data", "webchat.db"); p2.DBFile != want {
		t.Fatalf("explicit data dir must not leak legacy db: got %q, want %q", p2.DBFile, want)
	}
	if p2.H8CSocket != xdgSock {
		t.Fatalf("darwin XDG fallback H8CSocket = %q, want %q", p2.H8CSocket, xdgSock)
	}

	// Explicit file overrides win directly.
	env["H8C_WEBCHAT_TOKEN_FILE"] = legTok
	env["H8C_WEBCHAT_DB_FILE"] = legDB
	env["H8C_DATA_DIR"] = filepath.Join(home, "h8c-dir")
	env["H8C_SOCKET"] = filepath.Join(home, "custom.sock")
	p3 := ResolveWithOS(func(k string) string { return env[k] }, home, "darwin")
	if p3.TokenFile != legTok || p3.DBFile != legDB {
		t.Fatalf("explicit token/db overrides ignored: %+v", p3)
	}
	if p3.H8CSocket != env["H8C_SOCKET"] {
		t.Fatalf("H8C_SOCKET override = %q, want %q", p3.H8CSocket, env["H8C_SOCKET"])
	}
	if want := filepath.Join(home, "explicit-data", "extension"); p3.ManagedExtensionDir() != want {
		t.Fatalf("ManagedExtensionDir() = %q, want %q", p3.ManagedExtensionDir(), want)
	}
}

func TestResolveH8CBinPrecedence(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}

	pEmpty := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pEmpty.H8CBin != "h8c" {
		t.Fatalf("H8CBin when missing = %q, want %q", pEmpty.H8CBin, "h8c")
	}

	legacyBin := filepath.Join(localBin, "hebi8xc")
	if err := os.WriteFile(legacyBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pLegacy := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pLegacy.H8CBin != legacyBin {
		t.Fatalf("H8CBin fallback = %q, want %q", pLegacy.H8CBin, legacyBin)
	}

	h8cBin := filepath.Join(localBin, "h8c")
	if err := os.WriteFile(h8cBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pBoth := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pBoth.H8CBin != h8cBin {
		t.Fatalf("H8CBin with h8c present = %q, want %q", pBoth.H8CBin, h8cBin)
	}

	pEnv := ResolveWithOS(func(k string) string {
		if k == "H8C_BIN" {
			return "~/custom/h8c"
		}
		return ""
	}, home, "darwin")
	if want := filepath.Join(home, "custom", "h8c"); pEnv.H8CBin != want {
		t.Fatalf("H8CBin env override = %q, want %q", pEnv.H8CBin, want)
	}
}

func TestManagedExtensionDirPrecedenceAndLegacyPreservation(t *testing.T) {
	home := t.TempDir()

	// Fresh macOS install defaults to ~/Applications/H8CWebChatExtension.
	pDarwin := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	wantDarwin := filepath.Join(home, "Applications", "H8CWebChatExtension")
	if pDarwin.ManagedExtensionDir() != wantDarwin {
		t.Fatalf("darwin default ManagedExtensionDir = %q, want %q", pDarwin.ManagedExtensionDir(), wantDarwin)
	}
	wantLegacyDataExt := filepath.Join(home, ".local", "share", "h8c-webchat", "extension")
	if pDarwin.LegacyManagedExtensionDir() != wantLegacyDataExt {
		t.Fatalf("darwin LegacyManagedExtensionDir = %q, want %q", pDarwin.LegacyManagedExtensionDir(), wantLegacyDataExt)
	}

	// Existing ~/Applications/SpineWebChatExtension is preserved seamlessly on upgrade.
	legacyAppExt := filepath.Join(home, "Applications", "SpineWebChatExtension")
	if err := os.MkdirAll(legacyAppExt, 0o755); err != nil {
		t.Fatal(err)
	}
	pDarwinLegacy := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pDarwinLegacy.ManagedExtensionDir() != legacyAppExt {
		t.Fatalf("expected existing SpineWebChatExtension preserved: got %q, want %q", pDarwinLegacy.ManagedExtensionDir(), legacyAppExt)
	}

	// Linux default uses ~/.local/share/h8c-webchat/extension.
	pLinux := ResolveWithOS(func(string) string { return "" }, home, "linux")
	if pLinux.ManagedExtensionDir() != wantLegacyDataExt {
		t.Fatalf("linux default ManagedExtensionDir = %q, want %q", pLinux.ManagedExtensionDir(), wantLegacyDataExt)
	}

	// Explicit data/XDG env vars on darwin use <DataDir>/extension.
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "H8C_WEBCHAT_DATA_DIR",
			env:  map[string]string{"H8C_WEBCHAT_DATA_DIR": filepath.Join(home, "d1")},
			want: filepath.Join(home, "d1", "extension"),
		},
		{
			name: "SWC_DATA_DIR",
			env:  map[string]string{"SWC_DATA_DIR": filepath.Join(home, "d2")},
			want: filepath.Join(home, "d2", "extension"),
		},
		{
			name: "XDG_DATA_HOME",
			env:  map[string]string{"XDG_DATA_HOME": filepath.Join(home, "xdg")},
			want: filepath.Join(home, "xdg", "h8c-webchat", "extension"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := ResolveWithOS(func(k string) string { return tc.env[k] }, home, "darwin")
			if p.ManagedExtensionDir() != tc.want {
				t.Fatalf("%s ManagedExtensionDir = %q, want %q", tc.name, p.ManagedExtensionDir(), tc.want)
			}
		})
	}

	// Explicit H8C_WEBCHAT_EXT_DIR overrides everything.
	pExtEnv := ResolveWithOS(func(k string) string {
		switch k {
		case "H8C_WEBCHAT_DATA_DIR":
			return filepath.Join(home, "d1")
		case "H8C_WEBCHAT_EXT_DIR":
			return "~/CustomExtDir"
		default:
			return ""
		}
	}, home, "darwin")
	if want := filepath.Join(home, "CustomExtDir"); pExtEnv.ManagedExtensionDir() != want {
		t.Fatalf("H8C_WEBCHAT_EXT_DIR override = %q, want %q", pExtEnv.ManagedExtensionDir(), want)
	}
}
