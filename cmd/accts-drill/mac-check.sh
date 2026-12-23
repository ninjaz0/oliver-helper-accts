#!/bin/bash
# The whole drill on a Mac without a person: update, service, a release that does
# not start, an application that somebody replaced by hand, interruptions, a
# release held back meanwhile, a Core that fails, a window that keeps crashing
# while the service lives and installers that get in the way of each other. Uses only "OliverACCTS Trial" and its data. Needs the
# output of drill.sh build.
#
#   cmd/accts-drill/mac-check.sh <folder>
#   ROUNDS=5 cmd/accts-drill/mac-check.sh <folder>   until the first failure
#   cmd/accts-drill/mac-check.sh clean
set -uo pipefail
cd "$(dirname "$0")/../.."
APP="/Applications/OliverACCTS Trial.app"
DATA="${HOME:?}/Library/Application Support/oliver-accts-trial"
LABEL=com.oliver.accts.trial.agent
LOG="$DATA/logs/desktop.log"
failed=0
SERVER_PID=/tmp/accts-drill-server.pid
# running <program> lists the processes of exactly that file, which only this
# script has put there. Nothing is ended by its name.
running() { ps -axo pid=,comm= | awk -v p="$1" '{pid=$1; sub(/^ *[0-9]+ /, ""); if ($0 == p) print pid}'; }
end_app() { local p; for p in $(running "$APP/Contents/MacOS/OliverACCTS"); do kill "$p"; done; }
clean() {
  if [[ -x "$APP/Contents/MacOS/OliverACCTS" ]]; then "$APP/Contents/MacOS/OliverACCTS" --drill-service off; fi
  end_app
  if [[ -f "$SERVER_PID" ]]; then kill "$(cat "$SERVER_PID")"; rm -f "$SERVER_PID"; fi
  sleep 1
  rm -rf "/Applications/OliverACCTS Trial.app" "${HOME:?}/Library/Application Support/oliver-accts-trial"
  for n in 9001 9002 9009; do rm -rf "/Applications/.OliverACCTS Trial.update-$n.app"; done
}
if [[ "${1:-}" == clean ]]; then clean; echo cleaned; exit 0; fi
DIR="$(cd "${1:?folder of the drill}" && pwd)"
if [[ -n "${ROUNDS:-}" ]]; then
  for ((r = 1; r <= ROUNDS; r++)); do
    echo "######## round $r of $ROUNDS"
    if ! ROUNDS= bash "$0" "$DIR"; then echo "FAILED in round $r"; exit 1; fi
  done
  echo "ALL $ROUNDS ROUNDS PASSED"; exit 0
fi
build() { /usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' "$APP/Contents/Info.plist"; }
service() { launchctl print "gui/$(id -u)/$LABEL" 2>&1 | grep -E '^\s*(state|pid|runs|last exit code|parent bundle version) =|LWCR' | tr -s '\t\n ' ' '; echo; }
# The service runs under a relative name, so only launchd knows which process it is.
helper() { launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null | grep -q '^[[:space:]]*pid = ' && echo running || echo none; }
end_service() { launchctl kill SIGKILL "gui/$(id -u)/$LABEL"; }
until_true() { local what="$1" limit="$2"; shift 2; for ((i = 0; i < limit * 2; i++)); do if "$@" >/dev/null 2>&1; then echo "ok   $what (${i} half seconds)"; return 0; fi; sleep .5; done; echo "FAIL $what"; failed=1; return 1; }
is_build() { [[ "$(build)" == "$1" ]]; }
MARK=1
mark() { MARK=$(($(wc -l < "$LOG") + 1)); }
since() { tail -n "+$MARK" "$LOG"; }
logged() { since | grep -q "$1"; }
no_ui() { [[ -z "$(running "$APP/Contents/MacOS/OliverACCTS")" ]]; }
# The installer is the same program, started from the same place.
only_installer() { [[ -z "$(ps -axo args= | awk -v p="$APP/Contents/MacOS/OliverACCTS" 'index($0, p) == 1 && !/--finish-accts-update/')" ]]; }
no_cut() { [[ ! -e "$DATA/drill-cut" ]]; }
check() { local what="$1"; shift; if "$@" >/dev/null 2>&1; then echo "ok   $what"; else echo "FAIL $what"; failed=1; fi; }
unlogged() { ! logged "$1"; }
ui() { [[ -n "$(running "$APP/Contents/MacOS/OliverACCTS")" ]]; }
svc() { [[ "$(helper)" == running ]] && launchctl print "gui/$(id -u)/$LABEL" | grep -q 'state = running' && launchctl print "gui/$(id -u)/$LABEL" | grep -q "parent bundle version = $1"; }

# How long nobody looked after the hosted login: from the end of the last service
# to the start of this one. The ticket of an update is good for 110 seconds.
gap() {
  python3 - "$DATA/logs/agent.log" "$1" <<'P'
import sys, datetime
at = lambda l: datetime.datetime.fromisoformat(l.split()[0].replace("Z", "+00:00"))
end = start = None
for l in open(sys.argv[1]):
    if " shutdown" in l: end = at(l)
    if " startup " in l and "version=" + sys.argv[2] in l and end: start, last = at(l), end
print("gap  %.1f seconds without a service of %s" % ((start - last).total_seconds(), sys.argv[2]) if start else "gap  unknown")
P
}
# The system starts it again by itself, as after a crash or a restart.
comes_back() { end_service; sleep 2; until_true "service of $1 comes back by itself" 30 svc "$1"; service; }
# register_old: the program that this Mac knew under the label was another one, so
# the system may have to refuse this one twice first.
register_old() {
  "$APP/Contents/MacOS/OliverACCTS" --drill-service on
  for _ in 1 2 3 4 5 6; do sleep .5; if svc 9001; then return; fi; done
  sleep 12; "$APP/Contents/MacOS/OliverACCTS" --drill-service off; "$APP/Contents/MacOS/OliverACCTS" --drill-service on
}

clean >/dev/null 2>&1
go run ./cmd/accts-drill push -dir "$DIR" -build 0
go build -o "$DIR/accts-drill" ./cmd/accts-drill
"$DIR/accts-drill" serve -dir "$DIR" > "$DIR/server.log" 2>&1 &
echo $! > "$SERVER_PID"
sleep 1
ditto "$DIR/build-1/OliverACCTS Trial.app" "$APP"
echo "== 1. service on, application open"
register_old
open "$APP"
until_true "application runs" 20 ui
until_true "service of 9001 runs" 20 svc 9001
service
sleep 5
echo "== 2. push 9002"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "9002 installed" 90 is_build 9002
until_true "9002 accepted" 60 logged "0.0.2 works"
until_true "service of 9002 runs" 60 svc 9002
service
gap 9002
comes_back 9002
until_true "the old program is deleted" 90 logged "0.0.2 has settled"
ls -a /Applications | grep 'Trial'
echo "== 3. push 9009, which ends right after the start"
"$DIR/accts-drill" push -dir "$DIR" -build 9009
until_true "went back" 120 logged "going back to 0.0.2"
until_true "9002 installed again" 60 is_build 9002
until_true "application runs" 30 ui
until_true "service of 9002 runs again" 60 svc 9002
service
gap 9002
comes_back 9002
sleep 20
echo "attempts for 9009 after going back: $(grep -c 'installing 0.0.9' "$LOG") (wanted 1)"
cat "$DATA/update-notes.json"; echo
echo "== 4. somebody replaces the application by hand while the service runs"
"$DIR/accts-drill" push -dir "$DIR" -build 0
end_app; sleep 2
rm -rf "/Applications/OliverACCTS Trial.app"; ditto "$DIR/build-1/OliverACCTS Trial.app" "$APP"
echo "helper right after: $(helper)"; service
end_service; sleep 12
echo "helper after it ended once: $(helper)"; service
open "$APP"
until_true "the application repairs the service" 60 svc 9001
service
comes_back 9001
# to_9001: the first version again, as if nothing had happened.
to_9001() {
  "$DIR/accts-drill" push -dir "$DIR" -build 0
  rm -f "$DIR/slow" "$DATA"/drill-*
  end_app; until_true "the application ended" 30 no_ui
  rm -f "$DATA/update-notes.json"
  rm -rf "/Applications/OliverACCTS Trial.app"; ditto "$DIR/build-1/OliverACCTS Trial.app" "$APP"
  end_service; open "$APP"
  until_true "service of 9001 runs" 90 svc 9001
  mark
}
echo "== 5. the power goes right before the programs are exchanged"
to_9001
echo "before install" > "$DATA/drill-cut"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "interrupted" 120 no_cut
sleep 2
check "nothing runs" no_ui
check "9001 is installed" is_build 9001
open "$APP"
until_true "seen at the next start" 20 logged "was interrupted before it began"
until_true "9002 installed after all" 120 is_build 9002
until_true "9002 accepted" 120 logged "0.0.2 works"
until_true "service of 9002 runs" 60 svc 9002
echo "== 6. and right after that"
to_9001
echo "after install" > "$DATA/drill-cut"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "interrupted" 120 no_cut
sleep 2
check "nothing runs" no_ui
check "9002 is installed" is_build 9002
open "$APP"
until_true "application runs" 20 ui
until_true "service of 9002 runs" 90 svc 9002
until_true "the old program is deleted" 120 logged "0.0.2 has settled"
echo "== 7. the push is held while the files are on their way"
to_9001
echo 2 > "$DIR/slow"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
sleep 8
"$DIR/accts-drill" push -dir "$DIR" -build 0
sleep 75
check "9001 stays" is_build 9001
check "nothing was installed" unlogged "installing 0.0.2"
check "application runs" ui
rm -f "$DIR/slow"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "9002 installed once it is pushed again" 120 is_build 9002
until_true "9002 accepted" 120 logged "0.0.2 works"
echo "== 8. the window opens, but the Core of the new version fails"
to_9001
echo 9002 > "$DATA/drill-core"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "went back" 150 logged "going back to 0.0.1"
until_true "9001 installed again" 90 is_build 9001
until_true "application runs" 60 ui
until_true "service of 9001 runs" 90 svc 9001
echo "== 9. accepted, but the window crashes again and again while the service lives"
to_9001
echo 9002 > "$DATA/drill-crash"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "9002 accepted" 150 logged "0.0.2 works"
for n in 1 2 3; do
  until_true "crash $n" 40 no_ui
  echo "     helper: $(helper)"
  open "$APP"; sleep 2
done
until_true "went back" 60 logged "going back to 0.0.1"
until_true "9001 installed again" 90 is_build 9001
until_true "application runs" 60 ui
until_true "service of 9001 runs" 90 svc 9001
sleep 20
check "9002 is not tried again" is_build 9001
comes_back 9001
echo "== 10. the push is held when the old version has already ended"
to_9001
echo ask > "$DATA/drill-wait"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "the installer is about to begin" 120 test -e "$DATA/drill-waiting"
check "the application has ended" only_installer
"$DIR/accts-drill" push -dir "$DIR" -build 0
rm -f "$DATA/drill-wait"
until_true "not installed" 20 logged "0.0.2 is not wanted any more"
until_true "application runs" 60 ui
until_true "service of 9001 runs" 90 svc 9001
sleep 20
check "9001 stays" is_build 9001
echo "== 11. two installers start at the same time"
to_9001
: > "$DATA/drill-twice"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "there were two" 120 test ! -e "$DATA/drill-twice"
until_true "9002 installed" 180 is_build 9002
until_true "9002 accepted" 120 logged "0.0.2 works"
until_true "service of 9002 runs" 60 svc 9002
check "application runs" ui
check "nothing went back" unlogged "going back"
echo "== 12. the installer ends before it takes over"
to_9001
before="$(running "$APP/Contents/MacOS/OliverACCTS")"
echo "before save ready" > "$DATA/drill-cut"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "interrupted" 120 no_cut
until_true "the old version notices" 20 logged "attempt for build 9002"
check "it is still the same application" test "$before" = "$(running "$APP/Contents/MacOS/OliverACCTS" | head -1)"
until_true "9002 installed at the next attempt" 120 is_build 9002
until_true "9002 accepted" 120 logged "0.0.2 works"
until_true "service of 9002 runs" 60 svc 9002
echo "== 13. the record cannot be removed when the installer gives up"
to_9001
echo ask > "$DATA/drill-wait"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "the installer is about to begin" 120 test -e "$DATA/drill-waiting"
"$DIR/accts-drill" push -dir "$DIR" -build 0
echo clear > "$DATA/drill-fail"
rm -f "$DATA/drill-wait"
until_true "not installed" 20 logged "0.0.2 is not wanted any more"
until_true "application runs" 60 ui
until_true "service of 9001 runs" 90 svc 9001
check "it could not be removed" test ! -e "$DATA/drill-fail"
sleep 10
check "application still runs" ui
check "the record is gone" test ! -e "$DATA/update-handoff.json"
"$DIR/accts-drill" push -dir "$DIR" -build 9002
until_true "9002 installed after all" 120 is_build 9002
until_true "9002 accepted" 120 logged "0.0.2 works"
until_true "service of 9002 runs" 60 svc 9002
echo "== log"
grep -h 'update\|service' "$LOG" | tail -60
echo "== server"
grep -v policy "$DIR/server.log" | sort | uniq -c | sort -rn | head -20
if [[ $failed == 0 ]]; then echo "DRILL PASSED"; else echo "DRILL FAILED"; fi
clean >/dev/null 2>&1
exit $failed
