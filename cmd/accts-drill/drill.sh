#!/bin/bash
# Builds everything for a drill on a Mac: three trial versions, signed with keys
# made for this drill only.
#
#   cmd/accts-drill/drill.sh build <folder>   build 9001, 9002 and 9009 (which does not start)
#   cmd/accts-drill/drill.sh serve <folder>   the server, until Ctrl+C
#   cmd/accts-drill/drill.sh push <folder> <build>
#
# WINDOWS=1 adds the programs for Windows, WINDOWS=only leaves the Mac out.
set -euo pipefail
cd "$(dirname "$0")/../.."
ACTION="${1:?build, serve or push}"
DIR="${2:?folder of the drill}"
GO_BIN="${GO_BIN:-go}"
case "$ACTION" in
  serve) exec "$GO_BIN" run ./cmd/accts-drill serve -dir "$DIR" ;;
  push) "$GO_BIN" run ./cmd/accts-drill push -dir "$DIR" -build "${3:?build}"; exit ;;
  build) ;;
  *) echo "build, serve or push" >&2; exit 1 ;;
esac
mkdir -p "$DIR/install"
DIR="$(cd "$DIR" && pwd)"
"$GO_BIN" run ./cmd/accts-drill keys -dir "$DIR"
export TRIAL=1
for n in 1 2 9; do
  export APP_VERSION="0.0.$n" APP_BUILD="900$n" DIST_DIR="$DIR/build-$n"
  args=(-dir "$DIR" -version "$APP_VERSION" -build "$APP_BUILD")
  if [[ "${WINDOWS:-}" != only ]]; then
    BUILD_DMG=$([[ $n == 1 ]] && echo 1 || echo 0) bash clients/desktop/scripts/build-macos.sh
    args+=(-mac "$DIST_DIR/OliverACCTS Trial.app")
  fi
  if [[ -n "${WINDOWS:-}" ]]; then
    bash clients/desktop/scripts/build-windows.sh
    for arch in amd64 arm64; do
      zip="$DIST_DIR/OliverACCTS-Trial-$APP_VERSION-windows-$arch.zip"
      mkdir -p "$DIST_DIR/$arch"
      unzip -oq "$zip" -d "$DIST_DIR/$arch"
      args+=("-windows-$arch" "$DIST_DIR/$arch/OliverACCTS.exe")
      if [[ $n == 1 ]]; then cp "$zip" "$DIR/install/"; fi
    done
  fi
  "$GO_BIN" run ./cmd/accts-drill pack "${args[@]}"
done
if [[ -f "$DIR/build-1/OliverACCTS-Trial.dmg" ]]; then cp "$DIR/build-1/OliverACCTS-Trial.dmg" "$DIR/install/"; fi
"$GO_BIN" run ./cmd/accts-drill push -dir "$DIR" -build 0
echo "Ready: $DIR"
