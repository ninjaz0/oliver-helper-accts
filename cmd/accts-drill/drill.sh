#!/bin/bash
# Builds everything for a drill on a Mac: three trial versions, signed with keys
# made for this drill only.
#
#   cmd/accts-drill/drill.sh build <folder>   build 9001, 9002 and 9009 (which does not start)
#   cmd/accts-drill/drill.sh serve <folder>   the server, until Ctrl+C
#   cmd/accts-drill/drill.sh push <folder> <build>
#
# WINDOWS=1 adds the programs for Windows, WINDOWS=only leaves the Mac out. With
# KIT=1 as well, install/ gets a package that checks a real Windows computer.
# PERSON=1 makes the folder person/ for somebody with a Mac.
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
      python3 -m zipfile -e "$zip" "$DIST_DIR/$arch" # Git for Windows has no unzip
      args+=("-windows-$arch" "$DIST_DIR/$arch/OliverACCTS.exe")
      if [[ $n == 1 ]]; then cp "$zip" "$DIR/install/"; fi
    done
  fi
  "$GO_BIN" run ./cmd/accts-drill pack "${args[@]}"
done
if [[ -f "$DIR/build-1/OliverACCTS-Trial.dmg" ]]; then cp "$DIR/build-1/OliverACCTS-Trial.dmg" "$DIR/install/"; fi
"$GO_BIN" run ./cmd/accts-drill push -dir "$DIR" -build 0
if [[ -n "${KIT:-}" ]]; then
  # A package for somebody with a real computer. The private key of the drill
  # stays here.
  for arch in amd64 arm64; do
    kit="$DIR/kit/$arch"
    mkdir -p "$kit"
    CGO_ENABLED=0 GOOS=windows GOARCH="$arch" "$GO_BIN" build -trimpath -o "$kit/accts-drill.exe" ./cmd/accts-drill
    for n in 1 2 9; do mkdir -p "$kit/build-$n/$arch"; cp "$DIR/build-$n/$arch/OliverACCTS.exe" "$kit/build-$n/$arch/"; done
    cp -R "$DIR/signed" "$DIR/files" cmd/accts-drill/windows-check.ps1 "$kit/"
    printf '@echo off\r\npowershell -NoProfile -ExecutionPolicy Bypass -File "%%~dp0windows-check.ps1" -Dir "%%~dp0." -Person\r\npause\r\n' > "$kit/start.cmd"
    (cd "$kit" && python3 -m zipfile -c "$DIR/install/OliverACCTS-windows-check-$arch.zip" ./*)
  done
fi
if [[ -n "${PERSON:-}" ]]; then
  # A folder for somebody with a Mac, see person-check.sh. Without the private key.
  person="$DIR/person"
  mkdir -p "$person/install"
  CGO_ENABLED=0 "$GO_BIN" build -trimpath -o "$person/accts-drill" ./cmd/accts-drill
  cp -R "$DIR/signed" "$DIR/files" cmd/accts-drill/person-check.sh "$person/"
  cp "$DIR/build-1/OliverACCTS-Trial.dmg" "$person/install/"
  printf '#!/bin/bash\nbash "$(dirname "$0")/person-check.sh"\n' > "$person/开始检查.command"
  chmod +x "$person/开始检查.command"
fi
echo "Ready: $DIR"
