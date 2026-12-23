#!/bin/bash
# Trials M1 to M4 of docs/auto-update/README.md. Run on a Mac:
#
#   trial.sh adhoc             /Applications, ad-hoc signature
#   trial.sh selfsigned        /Applications, own certificate
#   trial.sh adhoc user        ~/Applications
#   trial.sh adhoc downloaded  marked as downloaded, a person has to open it
#   trial.sh clean             remove everything
#
# Set ASK=1 to try the permission for notifications as well: a person has to
# allow it. The trial app is "ACCTS Update Trial". It does not touch
# Oliver ACCTS, ChatGPT or the login keychain.
set -euo pipefail
MODE="${1:-adhoc}"
WHERE="${2:-system}"
HERE="$(cd "$(dirname "$0")" && pwd)"
WORK="${HOME:?}/Library/Caches/accts-update-trial"
NAME="ACCTS Update Trial.app"
ID="com.oliver.accts.updatetrial.r$(date +%s)"
GO_BIN="${GO_BIN:-go}"
DEST=/Applications
if [[ "$WHERE" == user ]]; then DEST="${HOME:?}/Applications"; fi

clean() {
  local d
  for d in /Applications "${HOME:?}/Applications"; do
    if [[ -x "$d/$NAME/Contents/MacOS/trial" ]]; then "$d/$NAME/Contents/MacOS/trial" remove || true; fi
    ps -axo pid=,comm= | awk -v p="$d/$NAME/Contents/MacOS/trial" '{pid=$1; sub(/^ *[0-9]+ /, ""); if ($0 == p) print pid}' | while read -r p; do kill "$p" || true; done
    rm -rf "${d:?}/${NAME:?}" "${d:?}/.${NAME:?}.staging.app"
  done
  if [[ -f "$WORK/keychains" ]]; then
    eval "security list-keychains -d user -s $(tr '\n' ' ' < "$WORK/keychains")"
    security delete-keychain "$WORK/trial.keychain-db" 2>/dev/null || true
  fi
  rm -rf "${WORK:?}"
}
if [[ "$MODE" == clean ]]; then clean; echo removed; exit 0; fi
clean
mkdir -p "$WORK" "$DEST"

IDENTITY=-
if [[ "$MODE" == selfsigned ]]; then
  # A keychain of its own. The list of keychains is put back by "clean".
  security list-keychains -d user > "$WORK/keychains"
  cat > "$WORK/cert.cnf" <<'C'
[req]
distinguished_name=dn
x509_extensions=ext
prompt=no
[dn]
CN=ACCTS Update Trial
[ext]
basicConstraints=critical,CA:false
keyUsage=critical,digitalSignature
extendedKeyUsage=critical,codeSigning
C
  /usr/bin/openssl req -x509 -newkey rsa:2048 -nodes -days 30 -config "$WORK/cert.cnf" -keyout "$WORK/key.pem" -out "$WORK/cert.pem" 2>/dev/null
  /usr/bin/openssl pkcs12 -export -inkey "$WORK/key.pem" -in "$WORK/cert.pem" -passout pass:trial -out "$WORK/trial.p12"
  security create-keychain -p trial "$WORK/trial.keychain-db"
  security unlock-keychain -p trial "$WORK/trial.keychain-db"
  security import "$WORK/trial.p12" -k "$WORK/trial.keychain-db" -P trial -T /usr/bin/codesign >/dev/null
  security set-key-partition-list -S apple-tool:,apple: -s -k trial "$WORK/trial.keychain-db" >/dev/null
  eval "security list-keychains -d user -s '$WORK/trial.keychain-db' $(tr '\n' ' ' < "$WORK/keychains")"
  IDENTITY="$(/usr/bin/openssl x509 -in "$WORK/cert.pem" -noout -fingerprint -sha1 | sed 's/.*=//;s/://g')"
fi

for v in 1 2 3 4; do
  app="$WORK/v$v/$NAME"
  mkdir -p "$app/Contents/MacOS" "$app/Contents/Helpers" "$app/Contents/Library/LaunchAgents"
  (cd "$HERE/../.." && CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=14.0 "$GO_BIN" build -trimpath \
    -ldflags "-X main.version=$v -X main.label=$ID.agent -X 'main.root=$WORK'" -o "$app/Contents/MacOS/trial" ./cmd/updatetrial)
  cp "$app/Contents/MacOS/trial" "$app/Contents/Helpers/trial"
  cat > "$app/Contents/Info.plist" <<P
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>$ID</string>
<key>CFBundleName</key><string>ACCTS Update Trial</string>
<key>CFBundleExecutable</key><string>trial</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>0.0.$v</string>
<key>CFBundleVersion</key><string>$v</string>
<key>LSMinimumSystemVersion</key><string>14.0</string>
<key>LSUIElement</key><true/>
</dict></plist>
P
  cat > "$app/Contents/Library/LaunchAgents/$ID.agent.plist" <<P
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>$ID.agent</string>
<key>BundleProgram</key><string>Contents/Helpers/trial</string>
<key>ProgramArguments</key><array><string>trial</string><string>agent</string></array>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
</dict></plist>
P
  codesign --force --sign "$IDENTITY" --identifier "$ID.agent" "$app/Contents/Helpers/trial"
  codesign --force --sign "$IDENTITY" "$app"
  codesign --verify --deep --strict "$app"
done
if [[ -n "${ASK:-}" ]]; then touch "$WORK/ask"; fi

STARTED="$(date '+%Y-%m-%d %H:%M:%S')"
ditto "$WORK/v1/$NAME" "$DEST/$NAME"
sw_vers
codesign -d -r- "$DEST/$NAME" 2>&1 | tail -1
if [[ "$WHERE" == downloaded ]]; then
  xattr -w com.apple.quarantine "0083;$(printf %x "$(date +%s)");Safari;$(uuidgen)" "$DEST/$NAME"
  echo ">>> Open \"ACCTS Update Trial\" from Applications by hand and allow it in System Settings."
  WAIT=600
else
  open -n "$DEST/$NAME"
  WAIT=600
fi
for ((i = 0; i < WAIT; i++)); do
  if grep -q '"Step":"finished"\|EXCHANGE","Result":"FAILED' "$WORK/report.jsonl" 2>/dev/null; then break; fi
  sleep 1
done
sleep 5
echo "== report"
cat "$WORK/report.jsonl"
echo "== installed now: $(/usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' "$DEST/$NAME/Contents/Info.plist") of 4"
echo "== what the system logged"
/usr/bin/log show --style compact --start "$STARTED" --predicate "(process == 'launchd' OR process == 'backgroundtaskmanagementd' OR process == 'smd' OR process == 'kernel' OR process == 'amfid' OR process == 'syspolicyd') AND eventMessage CONTAINS[c] '$ID'" 2>/dev/null | grep -i 'fail\|error\|denied\|violat\|constraint\|LWCR\|prevent\|exit' | tail -60
echo "Afterwards: $0 clean"
