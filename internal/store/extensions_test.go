package store

import (
	"path/filepath"
	"testing"
)

func TestExtensionInstallsLifecycle(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "webchat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Unknown or empty install_id defaults to enabled.
	if ok, err := st.IsExtensionInstallEnabled(""); err != nil || !ok {
		t.Fatalf("empty install_id enabled=%v err=%v", ok, err)
	}
	if ok, err := st.IsExtensionInstallEnabled("swci_unknown"); err != nil || !ok {
		t.Fatalf("unknown install_id enabled=%v err=%v", ok, err)
	}

	inst, err := st.RegisterPairedExtensionInstall("swci_chrome1", "chrome", "Google Chrome", "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if !inst.Enabled || inst.BrowserID != "chrome" || inst.BrowserLabel != "Google Chrome" || inst.PairedAtMs <= 0 {
		t.Fatalf("unexpected registered install: %+v", inst)
	}

	// Disable and rename.
	off := false
	customLabel := "Work Chrome"
	updated, err := st.UpdateExtensionInstall("swci_chrome1", &off, &customLabel)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Enabled || updated.BrowserLabel != "Work Chrome" {
		t.Fatalf("unexpected updated install: %+v", updated)
	}
	if ok, err := st.IsExtensionInstallEnabled("swci_chrome1"); err != nil || ok {
		t.Fatalf("expected disabled install, got ok=%v err=%v", ok, err)
	}

	// Touch on reconnect preserves disabled state and custom label while updating version.
	touched, err := st.TouchExtensionInstall("swci_chrome1", "chromium", "Chrome", "0.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if touched.Enabled || touched.BrowserLabel != "Work Chrome" || touched.BrowserID != "chrome" || touched.Version != "0.2.0" {
		t.Fatalf("touch should preserve disabled state and custom metadata: %+v", touched)
	}

	list, err := st.ListExtensionInstalls()
	if err != nil || len(list) != 1 {
		t.Fatalf("ListExtensionInstalls = %+v err=%v", list, err)
	}

	if err := st.DeleteExtensionInstall("swci_chrome1"); err != nil {
		t.Fatal(err)
	}
	list, err = st.ListExtensionInstalls()
	if err != nil || len(list) != 0 {
		t.Fatalf("expected empty list after delete, got %+v err=%v", list, err)
	}

	// Revoked install must stay rejected on Touch and IsEnabled until explicitly re-paired.
	if rev, err := st.IsExtensionInstallRevoked("swci_chrome1"); err != nil || !rev {
		t.Fatalf("expected revoked=true after delete, got rev=%v err=%v", rev, err)
	}
	if ok, err := st.IsExtensionInstallEnabled("swci_chrome1"); err != nil || ok {
		t.Fatalf("expected enabled=false after delete, got ok=%v err=%v", ok, err)
	}
	if _, err := st.TouchExtensionInstall("swci_chrome1", "chrome", "Google Chrome", "0.2.0"); err != ErrInstallRevoked {
		t.Fatalf("expected ErrInstallRevoked on Touch of unpaired install, got %v", err)
	}

	// Explicit re-pair clears revocation and re-enables.
	repaired, err := st.RegisterPairedExtensionInstall("swci_chrome1", "chrome", "Google Chrome", "0.2.0")
	if err != nil || !repaired.Enabled {
		t.Fatalf("expected explicit re-pair to clear revocation, got %+v err=%v", repaired, err)
	}
	if rev, err := st.IsExtensionInstallRevoked("swci_chrome1"); err != nil || rev {
		t.Fatalf("expected revoked=false after explicit re-pair, got rev=%v err=%v", rev, err)
	}
}
