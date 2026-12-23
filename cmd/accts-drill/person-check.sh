#!/bin/bash
# What only a person can do on a Mac: install a trial version that was downloaded
# with Safari, allow it in System Settings, and restart the computer. This does
# the rest and writes 结果.txt. drill.sh puts it with all that it needs into one
# folder (PERSON=1), and somebody opens 开始检查.command there, twice.
#
# Uses only "OliverACCTS Trial" and its data. With NOBODY=1 it installs and opens
# the program itself, to try this script.
set -uo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
APP="/Applications/OliverACCTS Trial.app"
DATA="${HOME:?}/Library/Application Support/oliver-accts-trial"
LABEL=com.oliver.accts.trial.agent
LOG="$DATA/logs/desktop.log"
STAGE="$DIR/.stage"
exec > >(tee -a "$DIR/结果.txt") 2>&1

server=
stop() { if [[ -n "$server" ]]; then kill "$server" 2>/dev/null; fi; }
trap stop EXIT
running() { ps -axo pid=,comm= | awk -v p="$APP/Contents/MacOS/OliverACCTS" '{pid=$1; sub(/^ *[0-9]+ /, ""); if ($0 == p) print pid}'; }
build() { /usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' "$APP/Contents/Info.plist" 2>/dev/null; }
service() { launchctl print "gui/$(id -u)/$LABEL" 2>&1 | grep -E '^\s*(state|pid|runs|last exit code|parent bundle version) =|needs LWCR' | tr -s '\t\n ' ' '; echo; }
svc() { launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null | grep -q '^	state = running' && launchctl print "gui/$(id -u)/$LABEL" | grep -q "parent bundle version = $1\$"; }
is_build() { [[ "$(build)" == "$1" ]]; }
opened() { [[ -n "$(running)" ]]; }
logged() { grep -q "$1" "$LOG" 2>/dev/null; }
wait_for() { # <what> <seconds> <command…>
  local what="$1" limit="$2" i; shift 2
  for ((i = 0; i < limit; i++)); do if "$@"; then echo "ok   ${what}（${i} 秒）"; return 0; fi; sleep 1; done
  echo "FAIL $what"; echo failed > "$DIR/.failed"; return 1
}
clean() {
  if [[ -x "$APP/Contents/MacOS/OliverACCTS" ]]; then "$APP/Contents/MacOS/OliverACCTS" --drill-service off >/dev/null; fi
  local p; for p in $(running); do kill "$p"; done
  sleep 2
  rm -rf "/Applications/OliverACCTS Trial.app" "${HOME:?}/Library/Application Support/oliver-accts-trial"
  rm -f "$STAGE"
}
result() {
  echo
  if [[ -e "$DIR/.failed" ]]; then echo "没有通过"; else echo "通过"; fi
  echo "请把这个文件夹里的「结果.txt」和截图发回来。可以关闭这个窗口了。"
}

if [[ ! -e "$STAGE" ]]; then
  rm -f "$DIR/.failed"
  echo "== 第一部分 $(date '+%F %T') macOS $(sw_vers -productVersion)"
  if [[ -e "$APP" ]]; then echo "「应用程序」里已经有 OliverACCTS Trial，请先告诉发布线程。"; exit 1; fi
  "$DIR/accts-drill" push -dir "$DIR" -build 0
  "$DIR/accts-drill" serve -dir "$DIR" > "$DIR/server.log" 2>&1 &
  server=$!
  sleep 1
  cat <<'T'

  1. Safari 会打开一个页面。点 OliverACCTS-Trial.dmg 下载。
  2. 打开下载的文件，把 OliverACCTS Trial 拖到「应用程序」。
  3. 在「应用程序」里打开它。系统说无法验证，点「完成」。
  4. 打开「系统设置 → 隐私与安全性」，拉到最下面，点「仍要打开」。
  5. 菜单栏出现图标后不用再操作，等这个窗口提示。

  中途出现别的提示就截图，不用处理。

T
  if [[ -n "${NOBODY:-}" ]]; then
    mount="$(mktemp -d /tmp/accts-person.XXXXXX)"
    hdiutil attach -nobrowse -readonly -mountpoint "$mount" "$DIR/install/OliverACCTS-Trial.dmg" >/dev/null
    ditto "$mount/OliverACCTS Trial.app" "$APP"; hdiutil detach "$mount" >/dev/null
    open "$APP"
  else
    open -a Safari "http://127.0.0.1:18787/install/"
  fi
  wait_for "装好并打开了下载的程序" 1800 opened || { result; exit 1; }
  echo "下载标记：$(xattr -p com.apple.quarantine "$APP" 2>&1)"
  sleep 5
  "$APP/Contents/MacOS/OliverACCTS" --drill-service on
  wait_for "后台启动" 90 svc 9001
  service
  "$DIR/accts-drill" push -dir "$DIR" -build 9002
  wait_for "自动更新到 9002" 180 is_build 9002
  wait_for "新版本正常" 90 logged "0.0.2 works"
  wait_for "更新后后台启动" 90 svc 9002
  service
  wait_for "旧程序已删除" 120 logged "0.0.2 has settled"
  echo "更新后的下载标记：$(xattr -p com.apple.quarantine "$APP" 2>&1)"
  codesign --verify --deep --strict "$APP" && echo "ok   签名完整"
  grep -h 'update\|service' "$LOG" | tail -20
  if [[ -e "$DIR/.failed" ]]; then result; exit 1; fi
  touch "$STAGE"
  echo
  echo ">>> 第一部分完成。请重启电脑，登录后再双击一次「开始检查.command」。"
else
  echo "== 第二部分 $(date '+%F %T')，开机时间 $(sysctl -n kern.boottime | sed 's/.*} //')"
  if opened; then echo "注意：试验程序已经打开，不能说明后台是自己启动的"; echo failed > "$DIR/.failed"; fi
  wait_for "重启后后台自己启动" 120 svc 9002
  service
  open "$APP"
  wait_for "程序能打开" 60 opened
  sleep 15
  wait_for "后台仍在运行" 30 svc 9002
  grep -h 'update\|service' "$LOG" | tail -10
  clean
  echo "试验程序已删除"
  result
fi
