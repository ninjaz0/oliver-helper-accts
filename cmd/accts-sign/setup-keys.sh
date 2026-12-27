#!/bin/bash
# Makes the two release keys. Run once by the owner of the product, in Terminal
# on their own Mac. See docs/auto-update/keys.md.
set -euo pipefail
cd "$(dirname "$0")/../.."
DIR="${HOME:?}/OliverACCTS-keys"
PINNED="$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.12.darwin-arm64/bin"
if [[ -x "$PINNED/go" ]]; then export PATH="$PINNED:$PATH"; fi
command -v go >/dev/null || { echo "找不到 Go，请让发布线程先准备好" >&2; exit 1; }
if [[ ! -t 0 ]]; then echo "请在「终端」里由本人运行" >&2; exit 1; fi
mkdir -p "$DIR"
chmod 700 "$DIR"
go build -o "$DIR/accts-sign" ./cmd/accts-sign
for name in main backup; do
  echo
  how=()
  if [[ "$name" == main ]]; then
    echo "第 1 把：日常发布用。口令随机生成，存进这台 Mac 的钥匙串，不用输入。"
    how=(-keychain)
  else
    echo "第 2 把：备用。口令由你自己设置和保管。"
  fi
  if grep -q "^$name " internal/update/release_keys.txt; then
    echo "已经有 $name 的公钥，跳过。"
    continue
  fi
  if [[ -e "$DIR/$name.json" ]]; then
    echo "上次已生成 $name.json，但没有写入公钥。现在补上。"
    "$DIR/accts-sign" adopt -private "$DIR/$name.json" ${how[@]+"${how[@]}"}
    continue
  fi
  "$DIR/accts-sign" keygen -name "$name" -private "$DIR/$name.json" ${how[@]+"${how[@]}"}
done
echo
echo "现在确认两把都能用，备用的那把要再输入一次口令。"
go build -o "$DIR/accts-sign" ./cmd/accts-sign
"$DIR/accts-sign" check -private "$DIR/main.json" -keychain
"$DIR/accts-sign" check -private "$DIR/backup.json"
echo
echo "完成。请把 $DIR/backup.json 复制到 U 盘，确认能打开后，从这台 Mac 上删除。"
