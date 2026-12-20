#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/../../.." && pwd)"
MAC_DIR="$ROOT_DIR/clients/macos"
DIST_DIR="$ROOT_DIR/dist"
APP_BUNDLE="$DIST_DIR/OliverACCTS.app"
BUILD_DMG="${BUILD_DMG:-0}"
SIGN_ID="${CODESIGN_IDENTITY:--}"
NOTARY_PROFILE="${NOTARY_PROFILE:-}"
GO_BIN="${GO_BIN:-$(command -v go || true)}"

if [[ -z "$GO_BIN" ]]; then
  echo "error: go toolchain not found in PATH (set GO_BIN or update PATH)" >&2
  exit 1
fi

mkdir -p "$DIST_DIR"
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/oliver-accts-pkg.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "==> [1/5] Building Universal Go Helper (darwin arm64 + amd64)"
(
  cd "$ROOT_DIR"
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 "$GO_BIN" build -trimpath -ldflags="-s -w" -o "$TMP_DIR/accts-agent-arm64" ./cmd/accts-agent
  CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 "$GO_BIN" build -trimpath -ldflags="-s -w" -o "$TMP_DIR/accts-agent-amd64" ./cmd/accts-agent
  lipo -create -output "$TMP_DIR/accts-agent-universal" "$TMP_DIR/accts-agent-arm64" "$TMP_DIR/accts-agent-amd64"
  lipo "$TMP_DIR/accts-agent-universal" -verify_arch arm64
  lipo "$TMP_DIR/accts-agent-universal" -verify_arch x86_64
)

echo "==> [2/5] Building Universal SwiftUI macOS App (arm64 + x86_64 release)"
(
  cd "$MAC_DIR"
  swift build -c release --arch arm64 --arch x86_64 --product OliverACCTS
)
SWIFT_BIN="$(cd "$MAC_DIR" && swift build -c release --arch arm64 --arch x86_64 --show-bin-path)/OliverACCTS"
lipo "$SWIFT_BIN" -verify_arch arm64
lipo "$SWIFT_BIN" -verify_arch x86_64

echo "==> [3/5] Generating AppIcon.icns"
swift "$MAC_DIR/scripts/make-icon.swift" "$TMP_DIR/AppIcon.icns"

echo "==> [4/5] Assembling $APP_BUNDLE"
rm -rf "$APP_BUNDLE"
mkdir -p "$APP_BUNDLE/Contents/MacOS" "$APP_BUNDLE/Contents/Helpers" "$APP_BUNDLE/Contents/Resources"
cp "$MAC_DIR/Resources/Info.plist" "$APP_BUNDLE/Contents/Info.plist"
cp "$SWIFT_BIN" "$APP_BUNDLE/Contents/MacOS/OliverACCTS"
cp "$TMP_DIR/accts-agent-universal" "$APP_BUNDLE/Contents/Helpers/accts-agent"
cp "$TMP_DIR/AppIcon.icns" "$APP_BUNDLE/Contents/Resources/AppIcon.icns"
chmod +x "$APP_BUNDLE/Contents/MacOS/OliverACCTS" "$APP_BUNDLE/Contents/Helpers/accts-agent"

echo "==> [5/5] Codesigning ($SIGN_ID)"
if [[ "$SIGN_ID" == "-" ]]; then
  codesign --force --sign - "$APP_BUNDLE/Contents/Helpers/accts-agent"
  codesign --force --sign - "$APP_BUNDLE/Contents/MacOS/OliverACCTS"
  codesign --force --sign - "$APP_BUNDLE"
else
  codesign --force --options runtime --timestamp --sign "$SIGN_ID" "$APP_BUNDLE/Contents/Helpers/accts-agent"
  codesign --force --options runtime --timestamp --sign "$SIGN_ID" "$APP_BUNDLE/Contents/MacOS/OliverACCTS"
  codesign --force --options runtime --timestamp --sign "$SIGN_ID" "$APP_BUNDLE"
fi
codesign --verify --deep --strict "$APP_BUNDLE"

echo "Built: $APP_BUNDLE"
lipo -info "$APP_BUNDLE/Contents/Helpers/accts-agent"
lipo -info "$APP_BUNDLE/Contents/MacOS/OliverACCTS"

if [[ "$BUILD_DMG" == "1" ]]; then
  DMG_STAGE="$TMP_DIR/dmg-root"
  DMG_OUT="$DIST_DIR/OliverACCTS.dmg"
  mkdir -p "$DMG_STAGE"
  cp -R "$APP_BUNDLE" "$DMG_STAGE/"
  ln -s /Applications "$DMG_STAGE/Applications"
  rm -f "$DMG_OUT"
  hdiutil create -volname "Oliver ACCTS" -srcfolder "$DMG_STAGE" -ov -format UDZO "$DMG_OUT"
  if [[ "$SIGN_ID" != "-" ]]; then
    codesign --force --timestamp --sign "$SIGN_ID" "$DMG_OUT"
    if [[ -n "$NOTARY_PROFILE" ]]; then
      xcrun notarytool submit "$DMG_OUT" --keychain-profile "$NOTARY_PROFILE" --wait
      xcrun stapler staple "$DMG_OUT"
    fi
  fi
  echo "Built DMG: $DMG_OUT"
fi
