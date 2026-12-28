package extensionfs

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Hebi8/h8c-webchat/internal/buildinfo"
)

//go:embed manifest.json icons/* background/*.js background/*.mjs background/fetchers/*.mjs background/parsers/*.mjs content/*.js popup/*
var embeddedFS embed.FS

// NormalizeManifestVersion converts a SemVer tag (e.g. "v0.2.0-rc.1") into a Chrome/Safari
// manifest-compatible numeric version string (e.g. "0.2.0"). Returns "" if invalid.
func NormalizeManifestVersion(raw string) string {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	if s == "" {
		return ""
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return ""
	}
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 65535 {
			return ""
		}
	}
	return strings.Join(parts, ".")
}

// ManifestVersion returns the effective extension version for the current binary:
// stamped buildinfo version (when numeric SemVer), otherwise the embedded manifest.json version.
func ManifestVersion() string {
	if v := NormalizeManifestVersion(buildinfo.Read().Version); v != "" {
		return v
	}
	return rawEmbeddedManifestVersion()
}

func rawEmbeddedManifestVersion() string {
	raw, err := embeddedFS.ReadFile("manifest.json")
	if err != nil {
		return ""
	}
	var m struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	return strings.TrimSpace(m.Version)
}

func patchManifestVersion(raw []byte, ver string) []byte {
	ver = NormalizeManifestVersion(ver)
	if ver == "" {
		return raw
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	if cur, _ := doc["version"].(string); cur == ver {
		return raw
	}
	doc["version"] = ver
	patched, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return raw
	}
	return append(patched, '\n')
}

// SyncManagedDir materializes the embedded runtime extension files into dest using the
// effective binary version, returning true if any file or directory changed on disk.
func SyncManagedDir(dest string) (bool, error) {
	return SyncManagedDirWithVersion(dest, ManifestVersion())
}

// SyncManagedDirs syncs the primary managed extension directory and, when legacy differs
// and already contains a manifest.json, best-effort syncs the legacy directory too.
func SyncManagedDirs(primary, legacy string) (bool, error) {
	changed, err := SyncManagedDir(primary)
	if err != nil {
		return changed, err
	}
	if legacy != "" && filepath.Clean(legacy) != filepath.Clean(primary) {
		if _, statErr := os.Stat(filepath.Join(legacy, "manifest.json")); statErr == nil {
			_, _ = SyncManagedDir(legacy)
		}
	}
	return changed, nil
}

// verifyManagedTargetDir refuses to write or prune inside a non-empty directory that
// cannot be confirmed as an existing H8C / Spine WebChat managed extension directory
// (protecting users who misconfigure H8C_WEBCHAT_EXT_DIR to e.g. ~/Applications).
func verifyManagedTargetDir(dest string) error {
	info, err := os.Stat(dest)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("managed extension path %q is not a directory", dest)
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dest, "embed.go")); err == nil {
		return fmt.Errorf("refusing to sync into extension source directory %q (contains embed.go)", dest)
	}
	raw, err := os.ReadFile(filepath.Join(dest, "manifest.json"))
	if err != nil {
		return fmt.Errorf("refusing to sync non-empty non-extension directory %q (missing Spine manifest.json)", dest)
	}
	var m struct {
		ManifestVersion int    `json:"manifest_version"`
		Name            string `json:"name"`
		Background      struct {
			ServiceWorker string `json:"service_worker"`
		} `json:"background"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("refusing to sync non-empty directory %q (invalid manifest.json)", dest)
	}
	lowerName := strings.ToLower(m.Name)
	if m.ManifestVersion != 3 ||
		(!strings.Contains(lowerName, "h8c") && !strings.Contains(lowerName, "spine")) ||
		m.Background.ServiceWorker != "background/service_worker.js" {
		return fmt.Errorf("refusing to sync non-empty directory %q (not an H8C/Spine WebChat managed extension directory)", dest)
	}
	return nil
}

// SyncManagedDirWithVersion materializes the embedded runtime extension files into dest
// with an optional numeric version override stamped into manifest.json.
func SyncManagedDirWithVersion(dest, versionOverride string) (bool, error) {
	dest = filepath.Clean(strings.TrimSpace(dest))
	if dest == "" || dest == "." || dest == string(filepath.Separator) {
		return false, os.ErrInvalid
	}
	if err := verifyManagedTargetDir(dest); err != nil {
		return false, err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return false, err
	}

	expectedFiles := map[string]struct{}{}
	expectedDirs := map[string]struct{}{".": {}}
	changed := false

	err := fs.WalkDir(embeddedFS, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if d.IsDir() {
			expectedDirs[rel] = struct{}{}
			return os.MkdirAll(target, 0o755)
		}
		expectedFiles[rel] = struct{}{}
		for dir := filepath.ToSlash(filepath.Dir(rel)); dir != "." && dir != "/"; dir = filepath.ToSlash(filepath.Dir(dir)) {
			expectedDirs[dir] = struct{}{}
		}

		data, err := embeddedFS.ReadFile(rel)
		if err != nil {
			return err
		}
		if rel == "manifest.json" && versionOverride != "" {
			data = patchManifestVersion(data, versionOverride)
		}
		if existing, rerr := os.ReadFile(target); rerr == nil && bytes.Equal(existing, data) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(target), ".ext-sync-*")
		if err != nil {
			return err
		}
		tmpPath := tmp.Name()
		if _, werr := tmp.Write(data); werr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return werr
		}
		if cerr := tmp.Close(); cerr != nil {
			_ = os.Remove(tmpPath)
			return cerr
		}
		if err := os.Chmod(tmpPath, 0o644); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		if err := os.Rename(tmpPath, target); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return changed, err
	}

	// Remove stale files and directories that are no longer part of the embedded bundle.
	var staleDirs []string
	_ = filepath.WalkDir(dest, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || p == dest {
			return nil
		}
		rel, rerr := filepath.Rel(dest, p)
		if rerr != nil {
			return nil
		}
		slash := filepath.ToSlash(rel)
		if d.IsDir() {
			if _, ok := expectedDirs[slash]; !ok {
				staleDirs = append(staleDirs, p)
			}
			return nil
		}
		if _, ok := expectedFiles[slash]; !ok {
			if os.Remove(p) == nil {
				changed = true
			}
		}
		return nil
	})
	sort.Slice(staleDirs, func(i, j int) bool { return len(staleDirs[i]) > len(staleDirs[j]) })
	for _, dir := range staleDirs {
		if os.RemoveAll(dir) == nil {
			changed = true
		}
	}
	return changed, nil
}
