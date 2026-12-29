#!/usr/bin/env bash
set -euo pipefail
umask 022

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "package-macos-safari-app.sh must run on macOS" >&2
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

BUILD_VERSION="${VERSION:-0.1.0}"
if [[ "$BUILD_VERSION" =~ ^v?([0-9]+\.[0-9]+\.[0-9]+)($|[-+]) ]]; then
  SAFARI_NUMERIC_VER="${BASH_REMATCH[1]}"
elif [[ "$BUILD_VERSION" =~ ^v?([0-9]+\.[0-9]+)($|[-+]) ]]; then
  SAFARI_NUMERIC_VER="${BASH_REMATCH[1]}.0"
else
  SAFARI_NUMERIC_VER="0.1.0"
fi

TARGET_GOARCH="${GOARCH:-arm64}"
case "$TARGET_GOARCH" in
  arm64) XCODE_ARCH="arm64" ;;
  amd64) XCODE_ARCH="x86_64" ;;
  *)
    echo "Unsupported GOARCH=${TARGET_GOARCH} (expected arm64 or amd64)" >&2
    exit 1
    ;;
esac

OUT_DIR="${OUT_DIR:-dist}"
mkdir -p "$OUT_DIR"
ABS_OUT_DIR="$(cd "$OUT_DIR" && pwd)"

SKIP_NOTARIZE="${SKIP_NOTARIZE:-0}"
SKIP_ZIP="${SKIP_ZIP:-0}"

HOST_BUNDLE_ID="io.github.hebi8.h8c-webchat.app"
APPEX_BUNDLE_ID="io.github.hebi8.h8c-webchat.app.Extension"
APP_NAME="H8CWebChat.app"
APP_DIR="${ABS_OUT_DIR}/${APP_NAME}"

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/h8c-webchat-safari-pkg.XXXXXXXX")"
chmod 0700 "$TMP_DIR"
EPHEMERAL_KC=""

cleanup() {
  if [[ -n "$EPHEMERAL_KC" ]]; then
    security delete-keychain "$EPHEMERAL_KC" >/dev/null 2>&1 || true
    EPHEMERAL_KC=""
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# 1. Stage runtime MV3 extension files (strip Chrome-only "key", stamp numeric version).
SAFARI_STAGE_SRC="${TMP_DIR}/extension"
mkdir -p "$SAFARI_STAGE_SRC"
for item in manifest.json icons background content popup; do
  if [[ ! -e "${REPO_ROOT}/extension/${item}" ]]; then
    echo "Missing extension asset: ${REPO_ROOT}/extension/${item}" >&2
    exit 1
  fi
  cp -R "${REPO_ROOT}/extension/${item}" "${SAFARI_STAGE_SRC}/${item}"
done

python3 - "${SAFARI_STAGE_SRC}/manifest.json" "$SAFARI_NUMERIC_VER" <<'PY'
import json
import sys
from pathlib import Path

manifest_path = Path(sys.argv[1])
numeric_ver = sys.argv[2]
doc = json.loads(manifest_path.read_text(encoding="utf-8"))
doc.pop("key", None)
doc["version"] = numeric_ver
manifest_path.write_text(json.dumps(doc, indent=2) + "\n", encoding="utf-8")
PY

# 2. Convert MV3 extension and build ONLY the macOS Safari .appex target.
SAFARI_PROJ_DIR="${TMP_DIR}/xcode-project"
SAFARI_DERIVED="${TMP_DIR}/derived"
mkdir -p "$SAFARI_PROJ_DIR" "$SAFARI_DERIVED"

xcrun safari-web-extension-converter "$SAFARI_STAGE_SRC" \
  --project-location "$SAFARI_PROJ_DIR" \
  --app-name "H8CWebChatHost" \
  --bundle-identifier "$HOST_BUNDLE_ID" \
  --macos-only \
  --no-open \
  --no-prompt \
  --force >/dev/null

XCODEPROJ="${SAFARI_PROJ_DIR}/H8CWebChatHost/H8CWebChatHost.xcodeproj"
if [[ ! -d "$XCODEPROJ" ]]; then
  echo "Expected generated Xcode project at ${XCODEPROJ}" >&2
  exit 1
fi

xcodebuild \
  -project "$XCODEPROJ" \
  -target "H8CWebChatHost Extension" \
  -configuration Release \
  SYMROOT="${SAFARI_DERIVED}/Build/Products" \
  OBJROOT="${SAFARI_DERIVED}/Build/Intermediates.noindex" \
  MACOSX_DEPLOYMENT_TARGET=13.0 \
  ARCHS="$XCODE_ARCH" \
  ONLY_ACTIVE_ARCH=NO \
  CODE_SIGNING_ALLOWED=NO \
  CODE_SIGNING_REQUIRED=NO \
  build >/dev/null

BUILT_APPEX="${SAFARI_DERIVED}/Build/Products/Release/H8CWebChatHost Extension.appex"
if [[ ! -d "$BUILT_APPEX" ]]; then
  BUILT_APPEX="$(find "${SAFARI_DERIVED}/Build/Products/Release" -maxdepth 1 -name '*.appex' | head -n 1 || true)"
fi
if [[ -z "$BUILT_APPEX" || ! -d "$BUILT_APPEX" ]]; then
  echo "Failed to locate built Safari .appex under ${SAFARI_DERIVED}/Build/Products/Release" >&2
  exit 1
fi

# 3. Assemble headless H8CWebChat.app host bundle.
rm -rf "$APP_DIR"
mkdir -p "${APP_DIR}/Contents/MacOS" "${APP_DIR}/Contents/PlugIns"

cat > "${TMP_DIR}/H8CWebChat.swift" <<'SWIFT'
import Foundation
import SafariServices

private let extensionIdentifier = "io.github.hebi8.h8c-webchat.app.Extension"
private var finished = false

private func terminate(_ code: Int32) {
    guard !finished else { return }
    finished = true
    exit(code)
}

DispatchQueue.main.asyncAfter(deadline: .now() + 5.0) {
    fputs("H8CWebChat: timed out opening Safari extension preferences\n", stderr)
    terminate(1)
}

DispatchQueue.main.async {
    SFSafariApplication.showPreferencesForExtension(withIdentifier: extensionIdentifier) { error in
        DispatchQueue.main.async {
            if let error = error {
                fputs("H8CWebChat: \(error.localizedDescription)\n", stderr)
                terminate(1)
                return
            }
            terminate(0)
        }
    }
}

dispatchMain()
SWIFT

xcrun swiftc -O \
  -target "${XCODE_ARCH}-apple-macos13.0" \
  -o "${APP_DIR}/Contents/MacOS/H8CWebChat" \
  "${TMP_DIR}/H8CWebChat.swift"
chmod 0755 "${APP_DIR}/Contents/MacOS/H8CWebChat"

python3 - "${APP_DIR}/Contents/Info.plist" "$HOST_BUNDLE_ID" "$SAFARI_NUMERIC_VER" "$BUILD_VERSION" <<'PY'
import plistlib
import sys
from pathlib import Path

plist_path, bundle_id, numeric_ver, release_ver = sys.argv[1:5]
doc = {
    "CFBundleDevelopmentRegion": "en",
    "CFBundleDisplayName": "H8C WebChat",
    "CFBundleExecutable": "H8CWebChat",
    "CFBundleIdentifier": bundle_id,
    "CFBundleInfoDictionaryVersion": "6.0",
    "CFBundleName": "H8C WebChat",
    "CFBundlePackageType": "APPL",
    "CFBundleShortVersionString": numeric_ver,
    "CFBundleVersion": numeric_ver,
    "H8CReleaseVersion": release_ver,
    "LSMinimumSystemVersion": "13.0",
    "LSUIElement": True,
    "NSHighResolutionCapable": True,
}
Path(plist_path).write_bytes(plistlib.dumps(doc, fmt=plistlib.FMT_XML, sort_keys=True))
PY
plutil -lint "${APP_DIR}/Contents/Info.plist" >/dev/null

APPEX_DST="${APP_DIR}/Contents/PlugIns/H8CWebChatExtension.appex"
ditto --noqtn --norsrc --noextattr "$BUILT_APPEX" "$APPEX_DST"

APPEX_PLIST="${APPEX_DST}/Contents/Info.plist"
plutil -replace CFBundleIdentifier -string "$APPEX_BUNDLE_ID" "$APPEX_PLIST"
plutil -replace CFBundleDisplayName -string "H8C WebChat Bridge" "$APPEX_PLIST"
plutil -replace CFBundleName -string "H8C WebChat Bridge" "$APPEX_PLIST"
plutil -replace CFBundleShortVersionString -string "$SAFARI_NUMERIC_VER" "$APPEX_PLIST"
plutil -replace CFBundleVersion -string "$SAFARI_NUMERIC_VER" "$APPEX_PLIST"
plutil -lint "$APPEX_PLIST" >/dev/null

# 4. Resolve signing identity (explicit > P12 ephemeral keychain > local Developer ID > ad-hoc).
SIGN_IDENTITY="${CODESIGN_IDENTITY:-}"
SIGN_KEYCHAIN="${CODESIGN_KEYCHAIN:-}"

if [[ -z "$SIGN_IDENTITY" && -n "${APPLE_CERTIFICATE_P12:-}" ]]; then
  if [[ -z "${APPLE_CERTIFICATE_PASSWORD:-}" ]]; then
    echo "APPLE_CERTIFICATE_PASSWORD is required when APPLE_CERTIFICATE_P12 is set" >&2
    exit 1
  fi
  (
    umask 077
    printf '%s' "$APPLE_CERTIFICATE_P12" | base64 --decode > "${TMP_DIR}/cert.p12"
  )
  EPHEMERAL_KC="${TMP_DIR}/signing.keychain-db"
  KC_PASS="$(openssl rand -hex 24)"
  security create-keychain -p "$KC_PASS" "$EPHEMERAL_KC"
  security unlock-keychain -p "$KC_PASS" "$EPHEMERAL_KC"
  security import "${TMP_DIR}/cert.p12" -k "$EPHEMERAL_KC" -f pkcs12 \
    -P "$APPLE_CERTIFICATE_PASSWORD" -T /usr/bin/codesign
  rm -f "${TMP_DIR}/cert.p12"
  security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$KC_PASS" "$EPHEMERAL_KC" >/dev/null
  SIGN_IDENTITY="$(security find-identity -v -p codesigning "$EPHEMERAL_KC" | awk '/"Developer ID Application: / {print $2; exit}')"
  if [[ ! "$SIGN_IDENTITY" =~ ^[[:xdigit:]]{40}$ ]]; then
    echo "Expected a valid Developer ID Application identity in imported certificate" >&2
    exit 1
  fi
  SIGN_KEYCHAIN="$EPHEMERAL_KC"
elif [[ -z "$SIGN_IDENTITY" ]]; then
  DETECTED_ID="$(security find-identity -v -p codesigning 2>/dev/null | awk '/"Developer ID Application: / {print $2; exit}' || true)"
  if [[ "$DETECTED_ID" =~ ^[[:xdigit:]]{40}$ ]]; then
    SIGN_IDENTITY="$DETECTED_ID"
  else
    SIGN_IDENTITY="-"
  fi
fi

IS_ADHOC=0
if [[ "$SIGN_IDENTITY" == "-" ]]; then
  IS_ADHOC=1
fi

APPEX_ENTITLEMENTS="${TMP_DIR}/appex.entitlements"
cat > "$APPEX_ENTITLEMENTS" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>com.apple.security.app-sandbox</key>
	<true/>
	<key>com.apple.security.network.client</key>
	<true/>
</dict>
</plist>
PLIST

xattr -cr "$APP_DIR" 2>/dev/null || true

SIGN_ARGS=(--force --sign "$SIGN_IDENTITY")
if [[ -n "$SIGN_KEYCHAIN" ]]; then
  SIGN_ARGS+=(--keychain "$SIGN_KEYCHAIN")
fi
if [[ "$IS_ADHOC" -eq 0 ]]; then
  SIGN_ARGS+=(--options runtime --timestamp)
fi

# Inside-out code signing: embedded .appex -> host Mach-O -> outer .app bundle.
codesign "${SIGN_ARGS[@]}" --entitlements "$APPEX_ENTITLEMENTS" "$APPEX_DST"
codesign "${SIGN_ARGS[@]}" --identifier "$HOST_BUNDLE_ID" "${APP_DIR}/Contents/MacOS/H8CWebChat"
codesign "${SIGN_ARGS[@]}" "$APP_DIR"
codesign --verify --deep --strict "$APP_DIR"

if [[ -n "$EPHEMERAL_KC" ]]; then
  security delete-keychain "$EPHEMERAL_KC" >/dev/null 2>&1 || true
  EPHEMERAL_KC=""
fi

# 5. Optional notarization and stapling BEFORE creating the final release archive.
if [[ "$SKIP_NOTARIZE" != "1" && "$IS_ADHOC" -eq 0 ]]; then
  NOTARY_ARGS=()
  if [[ -n "${APPLE_NOTARY_PROFILE:-}" ]]; then
    NOTARY_ARGS=(--keychain-profile "$APPLE_NOTARY_PROFILE")
  elif [[ -n "${APPLE_API_KEY_ID:-}" || -n "${APPLE_API_ISSUER_ID:-}" || -n "${APPLE_API_KEY_P8_BASE64:-}" || -n "${APPLE_API_KEY_PATH:-}" ]]; then
    if [[ -z "${APPLE_API_KEY_ID:-}" || -z "${APPLE_API_ISSUER_ID:-}" ]]; then
      echo "APPLE_API_KEY_ID and APPLE_API_ISSUER_ID are both required for API key notarization" >&2
      exit 1
    fi
    NOTARY_KEY_FILE="${APPLE_API_KEY_PATH:-}"
    if [[ -z "$NOTARY_KEY_FILE" ]]; then
      if [[ -z "${APPLE_API_KEY_P8_BASE64:-}" ]]; then
        echo "APPLE_API_KEY_P8_BASE64 or APPLE_API_KEY_PATH is required for API key notarization" >&2
        exit 1
      fi
      NOTARY_KEY_FILE="${TMP_DIR}/notary-key.p8"
      (
        umask 077
        printf '%s' "$APPLE_API_KEY_P8_BASE64" | base64 --decode > "$NOTARY_KEY_FILE"
      )
    fi
    NOTARY_ARGS=(--key "$NOTARY_KEY_FILE" --key-id "$APPLE_API_KEY_ID" --issuer "$APPLE_API_ISSUER_ID")
  fi

  if [[ "${#NOTARY_ARGS[@]}" -gt 0 ]]; then
    NOTARY_ZIP="${TMP_DIR}/notarize.zip"
    ditto --noqtn --norsrc --noextattr -c -k --keepParent "$APP_DIR" "$NOTARY_ZIP"
    xcrun notarytool submit "$NOTARY_ZIP" "${NOTARY_ARGS[@]}" \
      --wait --timeout 30m --output-format json | tee "${TMP_DIR}/notary-result.json"
    if [[ "$(plutil -extract status raw -o - "${TMP_DIR}/notary-result.json")" != "Accepted" ]]; then
      echo "Apple notarization was not accepted" >&2
      exit 1
    fi
    xcrun stapler staple "$APP_DIR"
    xcrun stapler validate "$APP_DIR"
  fi
fi

# 6. Create final release archive unless SKIP_ZIP=1 (used by batch notarization callers).
if [[ "$SKIP_ZIP" != "1" ]]; then
  ZIP_PATH="${ABS_OUT_DIR}/H8CWebChat-${BUILD_VERSION}-darwin-${TARGET_GOARCH}.zip"
  rm -f "$ZIP_PATH"
  ditto --noqtn --norsrc --noextattr -c -k --keepParent "$APP_DIR" "$ZIP_PATH"
  echo "Packaged ${ZIP_PATH}"
else
  echo "Built ${APP_DIR}"
fi
