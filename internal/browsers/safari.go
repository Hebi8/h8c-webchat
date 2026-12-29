package browsers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const (
	SafariHostAppName       = "H8CWebChat.app"
	SafariHostBundleID      = "io.github.hebi8.h8c-webchat.app"
	SafariExtensionBundleID = "io.github.hebi8.h8c-webchat.app.Extension"
	lsregisterPath          = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
)

// SafariExtensionInfo describes the locally installed H8CWebChat.app Safari Web Extension host
// discovered strictly from ~/Applications and /Applications Info.plist metadata (zero TCC).
type SafariExtensionInfo struct {
	Supported   bool   `json:"supported"`
	Installed   bool   `json:"installed"`
	HostAppPath string `json:"host_app_path,omitempty"`
	AppexPath   string `json:"appex_path,omitempty"`
	BundleID    string `json:"bundle_id,omitempty"`
	Version     string `json:"version,omitempty"`
}

// DiscoverSafariExtension scans ~/Applications then /Applications on macOS for
// H8CWebChat.app/Contents/PlugIns/*.appex using only Info.plist reads (zero TCC).
func DiscoverSafariExtension() SafariExtensionInfo {
	if runtime.GOOS != "darwin" {
		return SafariExtensionInfo{Supported: false}
	}
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	dirs = append(dirs, "/Applications")
	return DiscoverSafariExtensionInDirs(dirs)
}

// DiscoverSafariExtensionInDirs scans the given application directories in order for
// H8CWebChat.app/Contents/PlugIns/*.appex by reading only Info.plist files.
func DiscoverSafariExtensionInDirs(dirs []string) SafariExtensionInfo {
	info := SafariExtensionInfo{Supported: true}
	for _, dir := range dirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		hostAppPath := filepath.Join(dir, SafariHostAppName)
		hostReleaseVer := ""
		if hostFields, ok := readBundlePlistFields(filepath.Join(hostAppPath, "Contents", "Info.plist")); ok {
			if hostID := strings.TrimSpace(hostFields["CFBundleIdentifier"]); hostID != "" && hostID != SafariHostBundleID {
				continue
			}
			hostReleaseVer = strings.TrimSpace(hostFields["H8CReleaseVersion"])
		}

		pluginsDir := filepath.Join(hostAppPath, "Contents", "PlugIns")
		entries, err := os.ReadDir(pluginsDir)
		if err != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

		var fallback *SafariExtensionInfo
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasSuffix(name, ".appex") {
				continue
			}
			appexPath := filepath.Join(pluginsDir, name)
			bundleID, appexVer, ok := readBundleInfo(filepath.Join(appexPath, "Contents", "Info.plist"))
			if !ok {
				continue
			}
			if bundleID != SafariExtensionBundleID && !strings.HasPrefix(bundleID, SafariHostBundleID+".") {
				continue
			}
			ver := hostReleaseVer
			if ver == "" {
				ver = appexVer
			}
			cand := SafariExtensionInfo{
				Supported:   true,
				Installed:   true,
				HostAppPath: hostAppPath,
				AppexPath:   appexPath,
				BundleID:    bundleID,
				Version:     ver,
			}
			if bundleID == SafariExtensionBundleID {
				return cand
			}
			if fallback == nil {
				copyCand := cand
				fallback = &copyCand
			}
		}
		if fallback != nil {
			return *fallback
		}
	}
	return info
}

// SyncSafariExtensionRegistration best-effort registers H8CWebChat.app with LaunchServices
// and its embedded .appex with PlugInKit so Safari discovers newly installed or updated builds.
func SyncSafariExtensionRegistration(
	ctx context.Context,
	info SafariExtensionInfo,
	runCmd func(ctx context.Context, name string, args ...string) error,
) error {
	if !info.Installed {
		return nil
	}
	if runCmd == nil {
		if runtime.GOOS != "darwin" {
			return nil
		}
		runCmd = func(ctx context.Context, name string, args ...string) error {
			return exec.CommandContext(ctx, name, args...).Run()
		}
	}
	var errs []error
	if hostPath := strings.TrimSpace(info.HostAppPath); hostPath != "" {
		if err := runCmd(ctx, lsregisterPath, "-f", hostPath); err != nil {
			errs = append(errs, err)
		}
	}
	if appexPath := strings.TrimSpace(info.AppexPath); appexPath != "" {
		if err := runCmd(ctx, "pluginkit", "-a", appexPath); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
