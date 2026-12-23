#!/bin/bash
# What happens to the background service when somebody puts a new version over the
# released 0.6.0 by hand. Uses the real identity of Oliver ACCTS, so it refuses to
# run on a Mac where that is installed. A folder of data that exists is moved
# aside unread and put back. The login folder is a temporary one, and both
# programs talk to nobody.
#
#   cmd/accts-drill/overlay-check.sh <OliverACCTS.app 0.6.0> <OliverACCTS.app new>
#   ROUNDS=5 cmd/accts-drill/overlay-check.sh …   until the first failure
set -uo pipefail
OLD="${1:?the released 0.6.0}" NEW="${2:?the new version}"
if [[ -n "${ROUNDS:-}" ]]; then
  for ((r = 1; r <= ROUNDS; r++)); do
    echo "######## round $r of $ROUNDS"
    if ! ROUNDS= bash "$0" "$OLD" "$NEW"; then echo "FAILED in round $r"; exit 1; fi
  done
  echo "ALL $ROUNDS ROUNDS PASSED"; exit 0
fi
failed=0
APP=/Applications/OliverACCTS.app
DATA="${HOME:?}/Library/Application Support/oliver-accts"
KEEP="${HOME:?}/Library/Application Support/oliver-accts.kept-by-overlay-check"
LABEL=com.oliver.accts.agent
WORK="$(mktemp -d /tmp/accts-overlay.XXXXXX)"
if [[ -e "$APP" || -e "$HOME/Applications/OliverACCTS.app" ]] || pgrep -f 'OliverACCTS.app/Contents/' >/dev/null; then echo "Oliver ACCTS is installed or running here. Nothing was done."; exit 1; fi
if [[ -e "$KEEP" ]]; then echo "$KEEP exists already. Nothing was done."; exit 1; fi
version() { /usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$1/Contents/Info.plist"; }
echo "old $(version "$OLD"), new $(version "$NEW")"

# The released program has no switch for this. A library that is loaded into it
# registers the service in its name, and the program ends before it does anything.
cat > "$WORK/service.m" <<'M'
#import <Foundation/Foundation.h>
#import <ServiceManagement/ServiceManagement.h>
__attribute__((constructor)) static void run(void) {
  @autoreleasepool {
    const char *what = getenv("ACCTS_OVERLAY_SERVICE");
    if (!what) return;
    SMAppService *s = [SMAppService agentServiceWithPlistName:@"com.oliver.accts.agent.plist"];
    __block NSError *e = nil;
    if (!strcmp(what, "on")) [s registerAndReturnError:&e];
    if (!strcmp(what, "off")) {
      dispatch_semaphore_t done = dispatch_semaphore_create(0);
      [s unregisterWithCompletionHandler:^(NSError *x) { e = x; dispatch_semaphore_signal(done); }];
      dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 10 * NSEC_PER_SEC));
    }
    printf("status %ld %s\n", (long)s.status, e.description.UTF8String ?: "");
    fflush(stdout);
    _exit(0);
  }
}
M
clang -fobjc-arc -dynamiclib -arch arm64 -arch x86_64 -mmacosx-version-min=14.0 -framework Foundation -framework ServiceManagement -o "$WORK/service.dylib" "$WORK/service.m" || exit 1
codesign --force --sign - "$WORK/service.dylib"
service() { ACCTS_OVERLAY_SERVICE="$1" DYLD_INSERT_LIBRARIES="$WORK/service.dylib" "$APP/Contents/MacOS/OliverACCTS" --accts-self-check; }

# running lists the processes of the application, which was not here before.
running() { ps -axo pid=,comm= | awk -v p="$APP/Contents/MacOS/OliverACCTS" '{pid=$1; sub(/^ *[0-9]+ /, ""); if ($0 == p) print pid}'; }
end_app() { local p; for p in $(running); do kill "$p"; done; }
finish() {
  echo "== clean up"
  if [[ -x "$APP/Contents/MacOS/OliverACCTS" ]]; then service off; fi
  end_app; sleep 2; for p in $(running); do kill -9 "$p"; done
  rm -rf /Applications/OliverACCTS.app
  if [[ -d "$DATA" ]]; then mv "$DATA" "$WORK/data"; fi
  if [[ -e "$KEEP" ]]; then mv "$KEEP" "$DATA"; fi
  ls -la "$DATA" 2>/dev/null
  launchctl print "gui/$(id -u)/$LABEL" 2>&1 | head -2
}
trap finish EXIT
if [[ -e "$DATA" ]]; then mv "$DATA" "$KEEP"; fi
mkdir -p "$DATA" "$WORK/codex-home"
chmod 700 "$DATA"
printf '{"serverUrl":"http://127.0.0.1:9","insecureLocal":true,"codexHomes":["%s"],"notifyExpiry":true,"backgroundMode":true}' "$WORK/codex-home" > "$DATA/ui-config.json"
printf '{"version":1,"intent":"auto","epoch":1}' > "$DATA/lifecycle.json"
chmod 600 "$DATA"/*.json

# The service runs under a relative name, so only launchd knows which process it is.
end_service() { launchctl kill SIGKILL "gui/$(id -u)/$LABEL"; }
show() {
  local pid; pid="$(launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null | sed -n 's/^[[:space:]]*pid = //p' | head -1)"
  echo "$1: helper ${pid:-not running}, $(launchctl print "gui/$(id -u)/$LABEL" 2>&1 | grep -E '^\s*(state|runs|last exit code|parent bundle version) =|needs LWCR' | tr -s '\t\n ' ' ')"
}
runs() { launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null | grep -q 'state = running' && launchctl print "gui/$(id -u)/$LABEL" | grep -q "parent bundle version = $1"; }
wait_for() { local what="$1" limit="$2"; shift 2; for ((i = 0; i < limit; i++)); do if "$@"; then echo "ok   $what (${i}s)"; return; fi; sleep 1; done; echo "FAIL $what"; failed=1; }
number() { /usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' "$1/Contents/Info.plist"; }

# The system starts it again by itself, as after a crash or a restart.
comes_back() { end_service; sleep 2; wait_for "service of $1 comes back by itself" 30 runs "$1"; }
# The last program of this label may have been another one. Then the system has to
# refuse this one twice first.
register_old() {
  service on; sleep 3
  if runs "$(number "$OLD")"; then return; fi
  sleep 12; service off; service on
}

echo "== 1. 0.6.0 with its service"
ditto "$OLD" "$APP"
register_old
wait_for "service of the old version runs" 20 runs "$(number "$OLD")"
show "old version"
echo "== 2. the new version is copied over it, the service goes on"
rm -rf /Applications/OliverACCTS.app; ditto "$NEW" "$APP"
sleep 3; show "right after"
echo "== 3. the service ends once, as after a restart of the Mac"
end_service; sleep 15
show "after its end"
echo "== 4. the new version is opened"
open "$APP"
wait_for "service of the new version runs" 60 runs "$(number "$NEW")"
show "repaired"
comes_back "$(number "$NEW")"
echo "== 5. again from the start, but the new version is opened while the old service still runs"
end_app; sleep 2; service off; sleep 1
rm -rf /Applications/OliverACCTS.app; ditto "$OLD" "$APP"
register_old
wait_for "service of the old version runs" 20 runs "$(number "$OLD")"
rm -rf /Applications/OliverACCTS.app; ditto "$NEW" "$APP"
open "$APP"
wait_for "service of the new version runs" 90 runs "$(number "$NEW")"
show "replaced"
comes_back "$(number "$NEW")"
show "after it ended once more"
echo "== log of the new version"
grep -h 'service\|update' "$DATA/logs/desktop.log" | tail -30
if [[ $failed == 0 ]]; then echo "OVERLAY PASSED"; else echo "OVERLAY FAILED"; fi
exit $failed
