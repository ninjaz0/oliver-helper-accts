#!/bin/bash
# 本地检查，步骤和 CI 对应。用法：check.sh quick|full
# 通过时最后一行是 ALL-PASSED，其他情况都算没通过。日志目录在开头打印。
set -u
mode=${1:-quick}
case "$mode" in quick|full) ;; *) echo "用法：$0 quick|full" >&2; exit 2 ;; esac
cd "$(git rev-parse --show-toplevel)" || exit 1

# go.mod 要求 1.26。系统里的 go 不够新时，用模块缓存里已有的工具链。
want=$(awk '$1=="go"{split($2,v,"."); print v[1]"."v[2]; exit}' clients/desktop/go.mod)
if ! { command -v go >/dev/null && GOTOOLCHAIN=local go version 2>/dev/null | grep -q "go$want"; }; then
  # 同一个缓存里可能同时有 macOS 和 Linux 的工具链。
  tc=$(ls -d "$HOME"/go/pkg/mod/golang.org/toolchain@*go"$want".*/bin 2>/dev/null | sort -Vr |
    while IFS= read -r bin; do
      if GOTOOLCHAIN=local "$bin/go" version >/dev/null 2>&1; then echo "$bin"; break; fi
    done)
  [ -n "$tc" ] || { echo "没有找到 Go $want" >&2; exit 1; }
  PATH="$tc:$PATH"; export PATH
fi
export GOTOOLCHAIN=local
command -v node >/dev/null || { echo "没有找到 node" >&2; exit 1; }
[ "$(uname)" = Darwin ] && export MACOSX_DEPLOYMENT_TARGET=14.0

logs=$(mktemp -d "${TMPDIR:-/tmp}/accts-check.XXXXXX") || exit 1
echo "$(go version) · 日志：$logs"
failed=
step() { # 名称 目录 命令…
  name=$1; dir=$2; shift 2
  start=$(date +%s)
  if (cd "$dir" && "$@") > "$logs/$name.log" 2>&1; then
    echo "通过  ${name}（$(($(date +%s) - start)) 秒）"
  else
    echo "失败  ${name}，完整日志：$logs/$name.log"
    # 失败的测试名可能离末尾几千行，只看末尾会漏掉。
    grep -anE -A12 '^[[:space:]]*(--- FAIL|not ok [0-9]+|✖ )|WARNING: DATA RACE|^panic: ' "$logs/$name.log"
    echo "日志末尾："; tail -30 "$logs/$name.log"; failed="$failed $name"
  fi
}

step web-tests . node --test clients/desktop/tests/*.test.mjs web/tests/*.test.mjs
step vet . go vet ./...
step desktop-vet clients/desktop go vet ./...
for os in linux windows darwin; do
  [ "$os" = "$(go env GOOS)" ] || step "vet-$os" . env GOOS=$os CGO_ENABLED=0 go vet ./...
done
for arch in amd64 arm64; do
  step "desktop-vet-windows-$arch" clients/desktop env GOOS=windows GOARCH=$arch CGO_ENABLED=0 go vet ./...
done
# Mac 的界面平时要用苹果的工具编译，这里至少让每个 Go 文件过一遍。带 cgo 的那几个只有 Mac CI 能查。
[ "$(go env GOOS)" = darwin ] || step desktop-vet-darwin clients/desktop env GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go vet -tags purego ./...
if [ "$mode" = full ]; then
  # SQLite 是 C 翻译成的 Go，-race 附带的指针检查会让它慢一倍，只对它关掉。
  step race . go test -race '-gcflags=modernc.org/...=-d=checkptr=0' -count=1 -timeout 60m ./...
  # 付款事务在每一步各中断一次，再加双重中断。竞态模式下只抽查，所以单独全跑。
  step checkout-faults . env ACCTS_FAULT_PAIRS=1 go test -count=1 -timeout 20m -run CheckoutSurvives ./internal/store
  step desktop-race clients/desktop go test -race -count=1 -timeout 15m ./...
fi

[ -z "$failed" ] || { echo "没通过：$failed"; exit 1; }
echo "ALL-PASSED"
