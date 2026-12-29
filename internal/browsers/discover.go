package browsers

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Browser describes a locally installed browser discovered strictly from
// /Applications and ~/Applications Info.plist metadata (zero TCC prompts).
type Browser struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Engine   string `json:"engine"` // "safari" | "chromium" | "gecko"
	BundleID string `json:"bundle_id"`
	AppPath  string `json:"app_path"`
	Version  string `json:"version,omitempty"`
}

type knownBrowser struct {
	id       string
	name     string
	engine   string
	priority int
}

var bundleCatalog = map[string]knownBrowser{
	"com.apple.Safari":                    {id: "safari", name: "Safari", engine: "safari", priority: 10},
	"com.google.Chrome":                   {id: "chrome", name: "Google Chrome", engine: "chromium", priority: 20},
	"com.google.Chrome.beta":              {id: "chrome-beta", name: "Google Chrome Beta", engine: "chromium", priority: 25},
	"com.google.Chrome.canary":            {id: "chrome-canary", name: "Google Chrome Canary", engine: "chromium", priority: 28},
	"company.thebrowser.Browser":          {id: "arc", name: "Arc", engine: "chromium", priority: 30},
	"company.thebrowser.dia":              {id: "dia", name: "Dia", engine: "chromium", priority: 35},
	"com.brave.Browser":                   {id: "brave", name: "Brave", engine: "chromium", priority: 40},
	"com.microsoft.edgemac":               {id: "edge", name: "Microsoft Edge", engine: "chromium", priority: 45},
	"org.chromium.Chromium":               {id: "chromium", name: "Chromium", engine: "chromium", priority: 50},
	"net.imput.helium":                    {id: "helium", name: "Helium", engine: "chromium", priority: 55},
	"org.helium.browser":                  {id: "helium", name: "Helium", engine: "chromium", priority: 55},
	"org.mozilla.firefox":                 {id: "firefox", name: "Firefox", engine: "gecko", priority: 60},
	"org.mozilla.firefoxdeveloperedition": {id: "firefox", name: "Firefox Developer Edition", engine: "gecko", priority: 62},
	"app.zen-browser.zen":                 {id: "zen", name: "Zen", engine: "gecko", priority: 65},
	"io.github.zen_browser.zen":           {id: "zen", name: "Zen", engine: "gecko", priority: 65},
}

var idLabels = map[string]string{
	"safari":        "Safari",
	"chrome":        "Google Chrome",
	"chrome-beta":   "Google Chrome Beta",
	"chrome-canary": "Google Chrome Canary",
	"arc":           "Arc",
	"dia":           "Dia",
	"brave":         "Brave",
	"edge":          "Microsoft Edge",
	"chromium":      "Chromium",
	"helium":        "Helium",
	"firefox":       "Firefox",
	"zen":           "Zen",
}

// LabelForID returns a friendly display label for a known browser ID.
func LabelForID(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if label, ok := idLabels[id]; ok {
		return label
	}
	return id
}

// Discover scans ONLY /Applications and ~/Applications Info.plist on macOS.
// It never touches ~/Library/Application Support or any browser profile directory.
func Discover() []Browser {
	if runtime.GOOS != "darwin" {
		return []Browser{}
	}
	dirs := []string{"/Applications"}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	return DiscoverInDirs(dirs)
}

// DiscoverInDirs scans the given application directories for known *.app bundles
// by reading only <App>.app/Contents/Info.plist.
func DiscoverInDirs(dirs []string) []Browser {
	seen := map[string]struct{}{}
	type ranked struct {
		browser  Browser
		priority int
	}
	var found []ranked

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasSuffix(name, ".app") {
				continue
			}
			appPath := filepath.Join(dir, name)
			plistPath := filepath.Join(appPath, "Contents", "Info.plist")
			bundleID, version, ok := readBundleInfo(plistPath)
			if !ok {
				continue
			}
			spec, known := bundleCatalog[bundleID]
			if !known {
				continue
			}
			if _, dup := seen[spec.id]; dup {
				continue
			}
			seen[spec.id] = struct{}{}
			found = append(found, ranked{
				browser: Browser{
					ID:       spec.id,
					Name:     spec.name,
					Engine:   spec.engine,
					BundleID: bundleID,
					AppPath:  appPath,
					Version:  version,
				},
				priority: spec.priority,
			})
		}
	}

	sort.Slice(found, func(i, j int) bool {
		if found[i].priority != found[j].priority {
			return found[i].priority < found[j].priority
		}
		return found[i].browser.ID < found[j].browser.ID
	})

	out := make([]Browser, len(found))
	for i, item := range found {
		out[i] = item.browser
	}
	return out
}

func readBundlePlistFields(plistPath string) (map[string]string, bool) {
	raw, err := os.ReadFile(plistPath)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	if bytes.HasPrefix(raw, []byte("bplist")) {
		converted, cerr := convertBinaryPlist(plistPath)
		if cerr != nil {
			return nil, false
		}
		raw = converted
	}
	fields := parseTopLevelXMLPlistStrings(raw)
	if len(fields) == 0 {
		return nil, false
	}
	return fields, true
}

func readBundleInfo(plistPath string) (bundleID, version string, ok bool) {
	fields, ok := readBundlePlistFields(plistPath)
	if !ok {
		return "", "", false
	}
	bundleID = strings.TrimSpace(fields["CFBundleIdentifier"])
	if bundleID == "" {
		return "", "", false
	}
	version = strings.TrimSpace(fields["CFBundleShortVersionString"])
	if version == "" {
		version = strings.TrimSpace(fields["CFBundleVersion"])
	}
	return bundleID, version, true
}

func convertBinaryPlist(plistPath string) ([]byte, error) {
	return exec.Command("plutil", "-convert", "xml1", "-o", "-", plistPath).Output()
}

// parseTopLevelXMLPlistStrings extracts top-level <key>/<string> pairs from an Apple XML plist
// without leaking nested dictionary keys.
func parseTopLevelXMLPlistStrings(raw []byte) map[string]string {
	out := map[string]string{}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = false

	dictDepth := 0
	arrayDepth := 0
	var currentKey string

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				dictDepth++
				if dictDepth > 1 {
					currentKey = ""
				}
			case "array":
				arrayDepth++
				if dictDepth == 1 && arrayDepth == 1 {
					currentKey = ""
				}
			case "key":
				if dictDepth == 1 && arrayDepth == 0 {
					var k string
					if dec.DecodeElement(&k, &t) == nil {
						currentKey = strings.TrimSpace(k)
					}
				}
			case "string":
				if dictDepth == 1 && arrayDepth == 0 && currentKey != "" {
					var v string
					if dec.DecodeElement(&v, &t) == nil {
						out[currentKey] = v
					}
					currentKey = ""
				}
			default:
				if dictDepth == 1 && arrayDepth == 0 && currentKey != "" {
					currentKey = ""
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "dict":
				if dictDepth > 0 {
					dictDepth--
				}
			case "array":
				if arrayDepth > 0 {
					arrayDepth--
				}
			}
		}
	}
	return out
}
