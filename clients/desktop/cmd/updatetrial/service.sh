#!/bin/bash
# When does macOS start the background service of an application that was
# replaced? Every case has an application and a service of its own, so none can
# spoil the next. Nothing here has to do with Oliver ACCTS or ChatGPT.
#
#   service.sh                 all cases
#   service.sh pause:3 label   only these
#   TIMES=5 service.sh …       each of them so many times
#
# pause:N    unregister N seconds after a look at the refused service
# off:N      unregister at once and wait N seconds without a registration
# refused    unregister once the system has refused the program twice, as the
#            application does
# label      a label of its own for every version
#
# A case prints one line for each registration: how long after the exchange, what
# launchd says a moment later. "RUNS" is the wanted end.
set -uo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
GO_BIN="${GO_BIN:-go}"
OUT="$(mktemp -d /tmp/accts-service.XXXXXX)"
RUN="$(date +%s)"
DEST=/Applications
echo "results in $OUT"
sw_vers | tr '\n' ' '; echo

for v in 1 2; do
  for arch in arm64 amd64; do
    (cd "$HERE/../.." && CGO_ENABLED=1 GOARCH=$arch MACOSX_DEPLOYMENT_TARGET=14.0 "$GO_BIN" build -trimpath \
      -ldflags "-X main.version=$v -X 'main.root=$OUT'" -o "$OUT/trial-$v-$arch" ./cmd/updatetrial) || exit 1
  done
  lipo -create -output "$OUT/trial-$v-both" "$OUT/trial-$v-arm64" "$OUT/trial-$v-amd64" || exit 1
done

# bundle <version> <name> <arch> <label>
bundle() {
  local v="$1" name="$2" arch="$3" label="$4" app="$OUT/v$1/$2.app"
  mkdir -p "$app/Contents/MacOS" "$app/Contents/Helpers" "$app/Contents/Library/LaunchAgents"
  cp "$OUT/trial-$v-$arch" "$app/Contents/MacOS/trial"
  cp "$OUT/trial-$v-$arch" "$app/Contents/Helpers/trial"
  cat > "$app/Contents/Info.plist" <<P
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>$ID</string>
<key>CFBundleName</key><string>$name</string>
<key>CFBundleExecutable</key><string>trial</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>0.0.$v</string>
<key>CFBundleVersion</key><string>$v</string>
<key>LSMinimumSystemVersion</key><string>14.0</string>
<key>LSUIElement</key><true/>
</dict></plist>
P
  cat > "$app/Contents/Library/LaunchAgents/$label.plist" <<P
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>$label</string>
<key>BundleProgram</key><string>Contents/Helpers/trial</string>
<key>ProgramArguments</key><array><string>trial</string><string>agent</string></array>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
</dict></plist>
P
  codesign --force --sign - --identifier "$ID.agent" "$app/Contents/Helpers/trial" 2>/dev/null
  codesign --force --sign - "$app" 2>/dev/null
  codesign --verify --deep --strict "$app" || echo "signature of $app is broken"
}
svc() { "$APP/Contents/MacOS/trial" service "$@"; }
know() { launchctl print "gui/$(id -u)/$1" 2>&1 | grep -E '^\s*(state|runs|last exit code|parent bundle version|job state) =|needs LWCR' | grep -v 'state = active' | sed 's/properties.*needs LWCR.*/NEEDS LWCR UPDATE/' | tr -s '\t\n ' ' '; }
good() { local k; k="$(launchctl print "gui/$(id -u)/$1" 2>/dev/null)"; grep -q '^	state = running' <<<"$k" && grep -q "parent bundle version = $2\$" <<<"$k"; }
now() { perl -MTime::HiRes=time -e 'printf "%.1f", time'; }
# keep writes down all that launchd says.
keep() { launchctl print "gui/$(id -u)/$1" > "$OUT/$CASE-$tries.txt" 2>&1; }
# try <label>: registers and looks for 2.5 seconds
try() {
  local r; r="$(svc "$1" on)"; tries=$((tries + 1))
  for _ in 1 2 3 4 5; do sleep 0.5; if good "$1" 2; then echo "   +$(perl -e "printf '%.1f', $(now)-$T0")s register ($r): RUNS"; keep "$1"; return 0; fi; done
  keep "$1"
  echo "   +$(perl -e "printf '%.1f', $(now)-$T0")s register ($r): $(know "$1")"; return 1
}

one() {
  local plain="${1%%#*}"
  local kind="${plain%%:*}" pause="${plain##*:}" arch=arm64 new i old
  CASE="$(tr ':#' '--' <<<"$1")" tries=0
  ID="com.oliver.accts.servicetrial.r$RUN.$(tr -dc 'a-z0-9' <<<"$1")"
  local name="ACCTS Service Trial $(tr ':#' '  ' <<<"$1")" label="$ID.agent"
  APP="$DEST/$name.app"
  if [[ -e "$APP" ]]; then echo "$APP is in the way"; return; fi
  if [[ "$kind" == both ]]; then arch=both; fi
  new="$label"
  if [[ "$kind" == label ]]; then new="$ID.agent.2"; fi
  echo "== $1"
  bundle 1 "$name" $arch "$label"; bundle 2 "$name" $arch "$new"
  ditto "$OUT/v1/$name.app" "$APP"
  svc "$label" on >/dev/null; sleep 2
  if good "$label" 1; then echo "   version 1 runs"; else echo "   version 1 does not run: $(know "$label")"; fi
  old="$(launchctl print "gui/$(id -u)/$label" 2>/dev/null | sed -n 's/^[[:space:]]*pid = //p' | head -1)"
  # As an update does it: the old version unregisters. As by hand: it does not.
  if [[ "$kind" != hand ]]; then svc "$label" off >/dev/null; fi
  mv "$APP" "$OUT/old-$name.app"; mv "$OUT/v2/$name.app" "$APP"
  T0="$(now)"
  if [[ -n "$old" ]] && kill -0 "$old" 2>/dev/null; then echo "   the old process still runs"; else echo "   the old process is gone"; fi
  if [[ "$kind" == hand ]]; then svc "$label" off >/dev/null; fi
  if [[ "$kind" == twice ]]; then svc "$new" off >/dev/null; fi
  if [[ "$kind" == late ]]; then sleep "$pause"; fi
  if ! try "$new"; then
    for i in 1 2 3 4; do
      case "$kind" in
        pause|both|hand|twice|late) sleep "$([[ "$pause" =~ ^[0-9]+$ ]] && echo "$pause" || echo 3)" ;;
        refused) for _ in $(seq 40); do if [[ "$(launchctl print "gui/$(id -u)/$new" 2>/dev/null | sed -n 's/^[[:space:]]*runs = //p')" -ge 2 ]]; then break; fi; sleep .5; done; sleep 1
          echo "   +$(perl -e "printf '%.1f', $(now)-$T0")s refused: $(know "$new")" ;;
        kick) launchctl kickstart -k "gui/$(id -u)/$new" >/dev/null 2>&1; echo "   +$(perl -e "printf '%.1f', $(now)-$T0")s kickstart: $(know "$new")" ;;
        off) svc "$new" off >/dev/null; sleep "$pause" ;;
      esac
      svc "$new" off >/dev/null
      if [[ "$kind" == bootout ]]; then launchctl bootout "gui/$(id -u)/$new" 2>/dev/null; sleep 1; fi
      if try "$new"; then break; fi
    done
  fi
  if good "$new" 2; then
    launchctl kill 9 "gui/$(id -u)/$new" 2>/dev/null; sleep 12
    echo "   ended once: $(know "$new")"
  fi
  svc "$new" off >/dev/null; svc "$label" off >/dev/null 2>&1
  rm -rf "${DEST:?}/${name:?}.app"
}
trap 'for a in "$DEST"/"ACCTS Service Trial "*.app; do [[ -e "$a" ]] && rm -rf "$a"; done' EXIT

STARTED="$(date '+%Y-%m-%d %H:%M:%S')"
if [[ $# == 0 ]]; then set -- pause:0 pause:3 pause:8 pause:12 pause:20 both:3 both:20 hand:3 hand:12 twice:3 late:10 kick off:10 label; fi
for c in "$@"; do for ((n = 1; n <= ${TIMES:-1}; n++)); do one "$c#$n"; done; done
/usr/bin/log show --info --debug --style compact --start "$STARTED" --predicate "(process == 'launchd' OR process == 'backgroundtaskmanagementd' OR process == 'smd' OR process == 'kernel' OR process == 'amfid' OR process == 'trial') AND eventMessage CONTAINS[c] 'servicetrial'" > "$OUT/system.log" 2>/dev/null
echo "== system log: $(wc -l < "$OUT/system.log") lines in $OUT/system.log"
