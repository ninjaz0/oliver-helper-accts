#!/usr/bin/env bash
# Builds the universal (arm64 + x86_64) Wails desktop app into dist/OliverACCTS.app.
#
#   clients/desktop/scripts/build-macos.sh
#
# Environment:
#   APP_VERSION / APP_BUILD  release identity (default: main.AppVersion / main.AppBuild)
#   CODESIGN_IDENTITY        "Developer ID Application: …" (default "-" = ad-hoc)
#   BUILD_DMG=1              also build dist/OliverACCTS.dmg
#   NOTARY_PROFILE           notarytool keychain profile; notarizes + staples the DMG
#   ACCTS_LOCAL_BUILD=1      build without release keys, for trials on this machine
#   TRIAL=1                  a trial build for cmd/accts-drill: another program with its own data
#   GO_BIN                   Go toolchain (default: go in PATH; needs Go ≥ 1.26)
set -euo pipefail

DESKTOP_DIR="$(cd "$(dirname "$0")/.." && pwd)"
ROOT_DIR="$(cd "$DESKTOP_DIR/../.." && pwd)"
DIST_DIR="${DIST_DIR:-$ROOT_DIR/dist}"
APP_BUNDLE="$DIST_DIR/OliverACCTS.app"
BUNDLE_ID=com.oliver.accts
APP_NAME="Oliver ACCTS"
DMG_NAME=OliverACCTS.dmg
TAGS=production
HELPER_TAGS=
if [[ "${TRIAL:-}" == 1 ]]; then
  APP_BUNDLE="$DIST_DIR/OliverACCTS Trial.app"
  BUNDLE_ID=com.oliver.accts.trial
  APP_NAME="Oliver ACCTS Trial"
  DMG_NAME=OliverACCTS-Trial.dmg
  TAGS="production trial"
  HELPER_TAGS=trial
  ACCTS_SERVER_URL=http://127.0.0.1:18787
fi
BUILD_DMG="${BUILD_DMG:-0}"
SIGN_ID="${CODESIGN_IDENTITY:--}"
NOTARY_PROFILE="${NOTARY_PROFILE:-}"
GO_BIN="${GO_BIN:-$(command -v go || true)}"

# Unset keeps the official endpoint. Explicit ACCTS_SERVER_URL='' builds
# an unconfigured package that requires a server choice before first login.
ACCTS_SERVER_URL="${ACCTS_SERVER_URL-https://accts.nevas.dev}"
if [[ "${TRIAL:-}" != 1 && -n "$ACCTS_SERVER_URL" && ! "$ACCTS_SERVER_URL" =~ ^https://[a-zA-Z0-9.-]+(:[0-9]+)?(/[a-zA-Z0-9._~/-]*)?$ ]]; then
  echo "error: ACCTS_SERVER_URL must be an HTTPS base URL or empty" >&2
  exit 1
fi
SERVER_FLAG="-X github.com/ninjaz0/oliver-helper-accts/internal/agent.DefaultServerURL=${ACCTS_SERVER_URL%/}"

default_var() { sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\\(.*\\)\"[[:space:]]*$/\\1/p" "$DESKTOP_DIR/version.go" | head -n1; }
APP_VERSION="${APP_VERSION:-$(default_var AppVersion)}"
APP_BUILD="${APP_BUILD:-$(default_var AppBuild)}"

if [[ ! "$APP_BUILD" =~ ^[1-9][0-9]*$ ]]; then
  echo "error: APP_BUILD must be a positive integer (got '$APP_BUILD')" >&2
  exit 1
fi
if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "error: the macOS app needs cgo against the macOS SDK; run this on a Mac" >&2
  exit 1
fi
if [[ -z "$GO_BIN" ]]; then
  echo "error: go toolchain not found in PATH (set GO_BIN or update PATH)" >&2
  exit 1
fi
(cd "$ROOT_DIR" && "$GO_BIN" run ./cmd/accts-release -check-version -version "$APP_VERSION")
# A program without the release keys can never update itself. Only a build that
# stays on this machine may go without them.
if [[ "${ACCTS_LOCAL_BUILD:-}" != 1 && "${TRIAL:-}" != 1 ]]; then
  (cd "$ROOT_DIR" && "$GO_BIN" run ./cmd/accts-sign keys)
fi

export MACOSX_DEPLOYMENT_TARGET=14.0
export CGO_ENABLED=1
export CGO_CFLAGS="${CGO_CFLAGS:-} -mmacosx-version-min=$MACOSX_DEPLOYMENT_TARGET"
export CGO_LDFLAGS="${CGO_LDFLAGS:-} -mmacosx-version-min=$MACOSX_DEPLOYMENT_TARGET"
LDFLAGS="-s -w -X main.AppVersion=$APP_VERSION -X main.AppBuild=$APP_BUILD $SERVER_FLAG"

mkdir -p "$DIST_DIR"
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/oliver-accts-desktop.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "==> [1/5] Rendering icons"
(cd "$DESKTOP_DIR" && "$GO_BIN" run ./cmd/genicons -out "$TMP_DIR/build")
iconutil -c icns "$TMP_DIR/build/darwin/AppIcon.iconset" -o "$TMP_DIR/AppIcon.icns"

echo "==> [2/5] Building OliverACCTS v$APP_VERSION ($APP_BUILD) for arm64 + amd64"
for arch in arm64 amd64; do
  (cd "$ROOT_DIR" && GOOS=darwin GOARCH="$arch" "$GO_BIN" build -trimpath -buildvcs=false -tags "$HELPER_TAGS" \
    -ldflags "-s -w -X github.com/ninjaz0/oliver-helper-accts/internal/agent.Build=$APP_BUILD -X github.com/ninjaz0/oliver-helper-accts/internal/agent.AppVersion=$APP_VERSION $SERVER_FLAG" -o "$TMP_DIR/accts-agent-$arch" ./cmd/accts-agent)
  (cd "$DESKTOP_DIR" && GOOS=darwin GOARCH="$arch" "$GO_BIN" build -trimpath -buildvcs=false \
    -tags "$TAGS" -ldflags "$LDFLAGS" -o "$TMP_DIR/OliverACCTS-$arch" .)
done
lipo -create -output "$TMP_DIR/OliverACCTS" "$TMP_DIR/OliverACCTS-arm64" "$TMP_DIR/OliverACCTS-amd64"
lipo "$TMP_DIR/OliverACCTS" -verify_arch arm64
lipo "$TMP_DIR/OliverACCTS" -verify_arch x86_64

echo "==> [3/5] Assembling $APP_BUNDLE"
rm -rf "$APP_BUNDLE"
mkdir -p "$APP_BUNDLE/Contents/MacOS" "$APP_BUNDLE/Contents/Resources"
mkdir -p "$APP_BUNDLE/Contents/Helpers" "$APP_BUNDLE/Contents/Library/LaunchAgents"
HELPER="$APP_BUNDLE/Contents/Helpers/accts-agent"
lipo -create -output "$HELPER" "$TMP_DIR/accts-agent-arm64" "$TMP_DIR/accts-agent-amd64"
lipo "$HELPER" -verify_arch arm64
lipo "$HELPER" -verify_arch x86_64
chmod +x "$HELPER"
PLIST=com.oliver.accts.agent.plist
plutil -lint "$DESKTOP_DIR/build/darwin/$PLIST"
AGENT_PLIST="$APP_BUNDLE/Contents/Library/LaunchAgents/$BUNDLE_ID.agent.plist"
cp "$DESKTOP_DIR/build/darwin/$PLIST" "$AGENT_PLIST"
if [[ "${TRIAL:-}" == 1 ]]; then /usr/libexec/PlistBuddy -c "Set :Label $BUNDLE_ID.agent" "$AGENT_PLIST"; fi
cp "$DESKTOP_DIR/build/darwin/Info.plist" "$APP_BUNDLE/Contents/Info.plist"
/usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $APP_VERSION" "$APP_BUNDLE/Contents/Info.plist"
/usr/libexec/PlistBuddy -c "Set :CFBundleVersion $APP_BUILD" "$APP_BUNDLE/Contents/Info.plist"
if [[ "${TRIAL:-}" == 1 ]]; then
  for v in "CFBundleIdentifier $BUNDLE_ID" "CFBundleName $APP_NAME" "CFBundleDisplayName $APP_NAME"; do
    /usr/libexec/PlistBuddy -c "Set :$v" "$APP_BUNDLE/Contents/Info.plist"
  done
fi
plutil -lint "$APP_BUNDLE/Contents/Info.plist" >/dev/null
cp "$TMP_DIR/OliverACCTS" "$APP_BUNDLE/Contents/MacOS/OliverACCTS"
cp "$TMP_DIR/AppIcon.icns" "$APP_BUNDLE/Contents/Resources/AppIcon.icns"
chmod +x "$APP_BUNDLE/Contents/MacOS/OliverACCTS"

echo "==> [4/5] Codesigning ($SIGN_ID)"
if [[ "$SIGN_ID" == "-" ]]; then
  codesign --force --sign - --identifier "$BUNDLE_ID.agent" "$HELPER"
  codesign --force --sign - "$APP_BUNDLE"
else
  codesign --force --options runtime --timestamp --sign "$SIGN_ID" --identifier com.oliver.accts.agent "$HELPER"
  codesign --force --options runtime --timestamp --sign "$SIGN_ID" "$APP_BUNDLE"
fi
codesign --verify --deep --strict "$APP_BUNDLE"
echo "Built: $APP_BUNDLE ($(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$APP_BUNDLE/Contents/Info.plist") build $(/usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' "$APP_BUNDLE/Contents/Info.plist"))"
lipo -info "$APP_BUNDLE/Contents/MacOS/OliverACCTS"

echo "==> [5/5] Disk image"
if [[ "$BUILD_DMG" == "1" ]]; then
  DMG_STAGE="$TMP_DIR/dmg-root"
  DMG_OUT="$DIST_DIR/$DMG_NAME"
  mkdir -p "$DMG_STAGE"
  cp -R "$APP_BUNDLE" "$DMG_STAGE/"
  ln -s /Applications "$DMG_STAGE/Applications"
  rm -f "$DMG_OUT"
  hdiutil create -volname "$APP_NAME" -srcfolder "$DMG_STAGE" -ov -format UDZO "$DMG_OUT"
  if [[ "$SIGN_ID" != "-" ]]; then
    codesign --force --timestamp --sign "$SIGN_ID" "$DMG_OUT"
    if [[ -n "$NOTARY_PROFILE" ]]; then
      xcrun notarytool submit "$DMG_OUT" --keychain-profile "$NOTARY_PROFILE" --wait
      xcrun stapler staple "$DMG_OUT"
    fi
  elif [[ -n "$NOTARY_PROFILE" ]]; then
    echo "warning: NOTARY_PROFILE ignored for ad-hoc signed builds" >&2
  fi
  echo "Built DMG: $DMG_OUT"
else
  echo "skipped (set BUILD_DMG=1)"
fi

# Publishing (after BUILD_DMG=1):
#   go run ./cmd/accts-release -app dist/OliverACCTS.app -dmg dist/OliverACCTS.dmg \
#     -version "$APP_VERSION" -build "$APP_BUILD" -notes "…" -out dist/release
