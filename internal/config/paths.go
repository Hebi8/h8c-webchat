package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const DefaultListen = "127.0.0.1:17890"

// Paths holds resolved directories and file locations for h8c-webchat, local hebi8XC (h8c),
// and optional hebi8-spine (h8s) opening hook integration.
type Paths struct {
	ConfigDir     string
	DataDir       string
	ManagedExtDir string
	TokenFile     string
	DBFile        string

	H8SConfigDir string
	H8SDataDir   string
	H8SCacheDir  string
	H8SBin       string

	H8CDataDir string
	H8CSocket  string
	H8CBin     string
}

func (p Paths) H8SConfigFile() string { return filepath.Join(p.H8SConfigDir, "config.json") }

func (p Paths) ManagedExtensionDir() string {
	if strings.TrimSpace(p.ManagedExtDir) != "" {
		return p.ManagedExtDir
	}
	return p.LegacyManagedExtensionDir()
}

func (p Paths) LegacyManagedExtensionDir() string {
	return filepath.Join(p.DataDir, "extension")
}

func Resolve() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve home directory: %w", err)
	}
	return ResolveWith(os.Getenv, home), nil
}

func ResolveWith(getenv func(string) string, home string) Paths {
	return ResolveWithOS(getenv, home, runtime.GOOS)
}

func ResolveWithOS(getenv func(string) string, home, goos string) Paths {
	xdgBase := func(xdgEnv, fallbackRel string) string {
		if v := strings.TrimSpace(getenv(xdgEnv)); v != "" {
			return expandHome(v, home)
		}
		return filepath.Join(home, fallbackRel)
	}
	dir := func(directEnvs []string, xdgEnv, fallbackRel, app string) string {
		for _, env := range directEnvs {
			if v := strings.TrimSpace(getenv(env)); v != "" {
				return expandHome(v, home)
			}
		}
		return filepath.Join(xdgBase(xdgEnv, fallbackRel), app)
	}
	hasExplicit := func(envs []string) bool {
		for _, env := range envs {
			if strings.TrimSpace(getenv(env)) != "" {
				return true
			}
		}
		return false
	}

	cfgEnvs := []string{"H8C_WEBCHAT_CONFIG_DIR", "SPINE_CLIENT_CONFIG_DIR", "SWC_CONFIG_DIR"}
	dataEnvs := []string{"H8C_WEBCHAT_DATA_DIR", "SPINE_CLIENT_DATA_DIR", "SWC_DATA_DIR"}
	explicitCfg := hasExplicit(cfgEnvs)
	explicitData := hasExplicit(dataEnvs)

	cfgBase := xdgBase("XDG_CONFIG_HOME", ".config")
	dataBase := xdgBase("XDG_DATA_HOME", filepath.Join(".local", "share"))

	cfgDir := dir(cfgEnvs, "XDG_CONFIG_HOME", ".config", "h8c-webchat")
	dataDir := dir(dataEnvs, "XDG_DATA_HOME", filepath.Join(".local", "share"), "h8c-webchat")

	var legacyCfgDirs []string
	if !explicitCfg {
		legWebchat := filepath.Join(cfgBase, "spine-webchat")
		legClient := filepath.Join(cfgBase, "spine-client")
		legacyCfgDirs = []string{legWebchat, legClient}
		if !dirExists(cfgDir) {
			switch {
			case hasAnyFile(legWebchat, "pairing.token", "swc.token", "spine.token"):
				cfgDir = legWebchat
			case hasAnyFile(legClient, "spine.token", "swc.token", "pairing.token"):
				cfgDir = legClient
			case dirExists(legWebchat):
				cfgDir = legWebchat
			}
		}
	}

	var legacyDataDirs []string
	if !explicitData {
		legWebchat := filepath.Join(dataBase, "spine-webchat")
		legClient := filepath.Join(dataBase, "spine-client")
		legacyDataDirs = []string{legWebchat, legClient}
		if !dirExists(dataDir) {
			switch {
			case fileExists(filepath.Join(legWebchat, "webchat.db")):
				dataDir = legWebchat
			case fileExists(filepath.Join(legClient, "webchat.db")):
				dataDir = legClient
			case dirExists(legWebchat):
				dataDir = legWebchat
			}
		}
	}

	tokenFile := resolveTokenFile(getenv, home, cfgDir, legacyCfgDirs)
	dbFile := resolveDBFile(getenv, home, cfgDir, dataDir, legacyCfgDirs, legacyDataDirs, explicitData)
	managedExtDir := resolveManagedExtDir(getenv, home, goos, dataDir, explicitData)
	h8cData, h8cSock := resolveH8C(getenv, home, goos)

	return Paths{
		ConfigDir:     cfgDir,
		DataDir:       dataDir,
		ManagedExtDir: managedExtDir,
		TokenFile:     tokenFile,
		DBFile:        dbFile,
		H8SConfigDir:  dir([]string{"H8S_CONFIG_DIR"}, "XDG_CONFIG_HOME", ".config", "hebi8-spine"),
		H8SDataDir:    dir([]string{"H8S_DATA_DIR"}, "XDG_DATA_HOME", filepath.Join(".local", "share"), "hebi8-spine"),
		H8SCacheDir:   dir([]string{"H8S_CACHE_DIR"}, "XDG_CACHE_HOME", ".cache", "hebi8-spine"),
		H8SBin:        resolveOptionalBin(getenv, home, "H8S_BIN", "h8s"),
		H8CDataDir:    h8cData,
		H8CSocket:     h8cSock,
		H8CBin:        resolveBinCandidates(getenv, home, "H8C_BIN", "h8c", "hebi8xc"),
	}
}

func resolveManagedExtDir(getenv func(string) string, home, goos, dataDir string, explicitData bool) string {
	for _, env := range []string{"H8C_WEBCHAT_EXT_DIR", "SPINE_CLIENT_EXT_DIR"} {
		if v := strings.TrimSpace(getenv(env)); v != "" {
			return expandHome(v, home)
		}
	}
	if goos == "darwin" && !explicitData && strings.TrimSpace(getenv("XDG_DATA_HOME")) == "" {
		newDir := filepath.Join(home, "Applications", "H8CWebChatExtension")
		legacyDir := filepath.Join(home, "Applications", "SpineWebChatExtension")
		if dirExists(legacyDir) && !dirExists(newDir) {
			return legacyDir
		}
		return newDir
	}
	return filepath.Join(dataDir, "extension")
}

func resolveTokenFile(getenv func(string) string, home, cfgDir string, legacyCfgDirs []string) string {
	for _, env := range []string{"H8C_WEBCHAT_TOKEN_FILE", "SPINE_CLIENT_TOKEN_FILE", "SWC_TOKEN_FILE"} {
		if v := strings.TrimSpace(getenv(env)); v != "" {
			return expandHome(v, home)
		}
	}
	candidates := []string{
		filepath.Join(cfgDir, "pairing.token"),
		filepath.Join(cfgDir, "spine.token"),
		filepath.Join(cfgDir, "swc.token"),
	}
	for _, leg := range legacyCfgDirs {
		if leg == "" || filepath.Clean(leg) == filepath.Clean(cfgDir) {
			continue
		}
		candidates = append(candidates,
			filepath.Join(leg, "pairing.token"),
			filepath.Join(leg, "spine.token"),
			filepath.Join(leg, "swc.token"),
		)
	}
	for _, c := range candidates {
		if fileExists(c) {
			return c
		}
	}
	return candidates[0]
}

func resolveDBFile(getenv func(string) string, home, cfgDir, dataDir string, legacyCfgDirs, legacyDataDirs []string, explicitData bool) string {
	for _, env := range []string{"H8C_WEBCHAT_DB_FILE", "SPINE_CLIENT_DB_FILE", "SWC_DB_FILE"} {
		if v := strings.TrimSpace(getenv(env)); v != "" {
			return expandHome(v, home)
		}
	}
	candidates := []string{
		filepath.Join(dataDir, "webchat.db"),
		filepath.Join(cfgDir, "webchat.db"),
	}
	if !explicitData {
		for _, leg := range legacyDataDirs {
			if leg != "" {
				candidates = append(candidates, filepath.Join(leg, "webchat.db"))
			}
		}
		for _, leg := range legacyCfgDirs {
			if leg != "" {
				candidates = append(candidates, filepath.Join(leg, "webchat.db"))
			}
		}
	}
	for _, c := range candidates {
		if fileExists(c) {
			return c
		}
	}
	return candidates[0]
}

func resolveH8C(getenv func(string) string, home, goos string) (dataDir, sock string) {
	if v := strings.TrimSpace(getenv("H8C_DATA_DIR")); v != "" {
		dataDir = expandHome(v, home)
	} else if goos == "darwin" {
		macDir := filepath.Join(home, "Library", "Application Support", "hebi8xc")
		xdgData := filepath.Join(home, ".local", "share", "hebi8xc")
		if v := strings.TrimSpace(getenv("XDG_DATA_HOME")); v != "" {
			xdgData = filepath.Join(expandHome(v, home), "hebi8xc")
		}
		if fileExists(filepath.Join(macDir, "control.sock")) || !fileExists(filepath.Join(xdgData, "control.sock")) {
			dataDir = macDir
		} else {
			dataDir = xdgData
		}
	} else {
		// Match hebi8XC/internal/datadir: os.UserConfigDir()/hebi8xc on Linux.
		xdgCfg := filepath.Join(home, ".config", "hebi8xc")
		if v := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); v != "" {
			xdgCfg = filepath.Join(expandHome(v, home), "hebi8xc")
		}
		xdgData := filepath.Join(home, ".local", "share", "hebi8xc")
		if v := strings.TrimSpace(getenv("XDG_DATA_HOME")); v != "" {
			xdgData = filepath.Join(expandHome(v, home), "hebi8xc")
		}
		if fileExists(filepath.Join(xdgCfg, "control.sock")) || !fileExists(filepath.Join(xdgData, "control.sock")) {
			dataDir = xdgCfg
		} else {
			dataDir = xdgData
		}
	}
	if v := strings.TrimSpace(getenv("H8C_SOCKET")); v != "" {
		sock = expandHome(v, home)
	} else {
		sock = filepath.Join(dataDir, "control.sock")
	}
	return dataDir, sock
}

func resolveOptionalBin(getenv func(string) string, home, envKey, binName string) string {
	if v := strings.TrimSpace(getenv(envKey)); v != "" {
		return expandHome(v, home)
	}
	if found, err := exec.LookPath(binName); err == nil {
		return found
	}
	candidate := filepath.Join(home, ".local", "bin", binName)
	if fileExists(candidate) {
		return candidate
	}
	return ""
}

func resolveBinCandidates(getenv func(string) string, home, envKey string, candidates ...string) string {
	if v := strings.TrimSpace(getenv(envKey)); v != "" {
		return expandHome(v, home)
	}
	for _, binName := range candidates {
		if found, err := exec.LookPath(binName); err == nil {
			return found
		}
		candidate := filepath.Join(home, ".local", "bin", binName)
		if fileExists(candidate) {
			return candidate
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func hasAnyFile(dir string, names ...string) bool {
	for _, name := range names {
		if fileExists(filepath.Join(dir, name)) {
			return true
		}
	}
	return false
}

func expandHome(p, home string) string {
	if p == "~" {
		return filepath.Clean(home)
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return filepath.Clean(p)
}
