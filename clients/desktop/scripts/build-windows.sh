#!/usr/bin/env bash
# Cross-builds the Windows desktop app (amd64 + arm64) and zips each into
# dist/OliverACCTS-<version>-windows-<arch>.zip. Runs on macOS, Linux or Git Bash;
# no cgo is needed on Windows.
#
# Environment:
#   APP_VERSION / APP_BUILD  release identity (default: main.AppVersion / main.AppBuild)
#   ARCHES                   default "amd64 arm64"
#   ACCTS_LOCAL_BUILD=1      build without release keys, for trials on this machine
#   TRIAL=1                  a trial build for cmd/accts-drill: another program with its own data
#   GO_BIN                   Go toolchain (default: go in PATH; needs Go ≥ 1.26)
#   GO_WINRES                go-winres binary (default: go-winres in PATH, else `go run` the pinned module)
set -euo pipefail

# Unset keeps the official endpoint. Explicit ACCTS_SERVER_URL='' builds
# an unconfigured package that requires a server choice before first login.
ACCTS_SERVER_URL="${ACCTS_SERVER_URL-https://accts.nevas.dev}"
if [[ -n "$ACCTS_SERVER_URL" && ! "$ACCTS_SERVER_URL" =~ ^https://[a-zA-Z0-9.-]+(:[0-9]+)?(/[a-zA-Z0-9._~/-]*)?$ ]]; then
  echo "error: ACCTS_SERVER_URL must be an HTTPS base URL or empty" >&2
  exit 1
fi
if [[ "${TRIAL:-}" == 1 ]]; then ACCTS_SERVER_URL=http://127.0.0.1:18787; fi
SERVER_FLAG="-X github.com/ninjaz0/oliver-helper-accts/internal/agent.DefaultServerURL=${ACCTS_SERVER_URL%/}"

DESKTOP_DIR="$(cd "$(dirname "$0")/.." && pwd)"
ROOT_DIR="$(cd "$DESKTOP_DIR/../.." && pwd)"
DIST_DIR="${DIST_DIR:-$ROOT_DIR/dist}"
ARCHES="${ARCHES:-amd64 arm64}"
GO_BIN="${GO_BIN:-$(command -v go || true)}"
WINRES_MODULE="github.com/tc-hib/go-winres@v0.3.3"

default_var() { sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\\(.*\\)\"[[:space:]]*$/\\1/p" "$DESKTOP_DIR/version.go" | head -n1; }
APP_VERSION="${APP_VERSION:-$(default_var AppVersion)}"
APP_BUILD="${APP_BUILD:-$(default_var AppBuild)}"

if [[ ! "$APP_BUILD" =~ ^[1-9][0-9]{0,4}$ ]] || (( APP_BUILD > 65535 )); then
  echo "error: APP_BUILD must be between 1 and 65535 (got '$APP_BUILD')" >&2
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

# Keep the Windows resource build number in sync with the updater.
NUMERIC="${APP_VERSION%%[-+]*}"
IFS=. read -r V1 V2 V3 <<<"$NUMERIC"
WIN_VERSION="${V1:-0}.${V2:-0}.${V3:-0}.$APP_BUILD"

winres() {
  if [[ -n "${GO_WINRES:-}" ]]; then "$GO_WINRES" "$@"
  elif command -v go-winres >/dev/null 2>&1; then go-winres "$@"
  else "$GO_BIN" run "$WINRES_MODULE" "$@"
  fi
}

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/oliver-accts-win.XXXXXX")"
RESOURCE_PREFIX="rsrc_$$"
cleanup() {
  rm -rf "$TMP_DIR"
  rm -f "$DESKTOP_DIR/${RESOURCE_PREFIX}_windows_"*.syso
}
trap cleanup EXIT
mkdir -p "$DIST_DIR"
DIST_DIR="$(cd "$DIST_DIR" && pwd)"

echo "==> [1/4] Rendering icons"
(cd "$DESKTOP_DIR" && "$GO_BIN" run ./cmd/genicons -out "$TMP_DIR/build")

# See cmd/wailspatch.
(cd "$DESKTOP_DIR" && PATH="$(dirname "$GO_BIN"):$PATH" "$GO_BIN" run ./cmd/wailspatch -out "$TMP_DIR/mod")

echo "==> [2/4] Embedding resources (icon, manifest, version $WIN_VERSION)"
comma_arches="$(echo $ARCHES | tr ' ' ',')"
# --file-version and --product-version update VERSIONINFO only. Keep the
# embedded assembly identity in sync with the same version override.
sed -E 's/("version":[[:space:]]*)"[^"]*"/\1"'"$WIN_VERSION"'"/' \
  "$DESKTOP_DIR/build/windows/winres.json" > "$TMP_DIR/build/windows/winres.json"
(cd "$DESKTOP_DIR" && winres make --in "$TMP_DIR/build/windows/winres.json" --out "$RESOURCE_PREFIX" --arch "$comma_arches" \
  --product-version "$WIN_VERSION" --file-version "$WIN_VERSION")

LDFLAGS="-H=windowsgui -s -w -X main.AppVersion=$APP_VERSION -X main.AppBuild=$APP_BUILD $SERVER_FLAG"
step=3
for arch in $ARCHES; do
  echo "==> [$step/4] Building windows/$arch"
  out="$TMP_DIR/$arch"
  mkdir -p "$out"
  (cd "$DESKTOP_DIR" && CGO_ENABLED=0 GOOS=windows GOARCH="$arch" "$GO_BIN" build -trimpath -buildvcs=false \
    -modfile "$TMP_DIR/mod/go.mod" -tags "production${TRIAL:+ trial}" -ldflags "$LDFLAGS" -o "$out/OliverACCTS.exe" .)
  zip_out="$DIST_DIR/OliverACCTS${TRIAL:+-Trial}-$APP_VERSION-windows-$arch.zip"
  rm -f "$zip_out"
  if command -v zip >/dev/null 2>&1; then
    (cd "$out" && zip -9 -q "$zip_out" OliverACCTS.exe)
  else
    (cd "$out" && python3 -m zipfile -c "$zip_out" OliverACCTS.exe)
  fi
  echo "Built: $zip_out"
  step=4
done
