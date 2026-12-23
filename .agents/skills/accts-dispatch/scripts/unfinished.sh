#!/bin/bash
# 只读：列出没提交、没合并、看不到的工作目录和分支，避免做完的需求被漏掉。
# 用法：unfinished.sh [基准分支]，默认用 origin/main，没有时用 main。
set -u
cd "$(git rev-parse --show-toplevel)" || exit 1
base=${1:-}
if [ -z "$base" ]; then
  if git rev-parse -q --verify origin/main >/dev/null; then base=origin/main; else base=main; fi
fi
git rev-parse -q --verify "$base" >/dev/null || { echo "找不到基准分支：$base" >&2; exit 1; }
echo "基准：$base（$(git log -1 --format='%h %cd' --date=format:'%Y-%m-%d %H:%M' "$base")）"

dirty= hidden= n_hidden=0
while IFS= read -r line; do
  case "$line" in "worktree "*) dir=${line#worktree } ;; *) continue ;; esac
  if [ ! -e "$dir/.git" ]; then
    hidden="$hidden  $dir"$'\n'; n_hidden=$((n_hidden + 1)); continue
  fi
  if ! st=$(git -C "$dir" status --porcelain 2>/dev/null); then
    hidden="$hidden  $dir（读不出状态）"$'\n'; n_hidden=$((n_hidden + 1)); continue
  fi
  [ -z "$st" ] && continue
  count=$(printf '%s\n' "$st" | wc -l | tr -d ' ')
  dirty="$dirty  $dir（$(git -C "$dir" branch --show-current)，$count 个文件）"$'\n'
done <<EOF
$(git worktree list --porcelain)
EOF

echo; echo "== 有未提交改动的工作目录 =="; printf '%s' "${dirty:-  无
}"
echo; echo "== 提交还没进 $base 的本地分支 =="
found=
while read -r b; do
  [ -z "$b" ] && continue
  # cherry 按内容比较，改写过提交号的不会重复算
  n=$(git cherry "$base" "$b" 2>/dev/null | grep -c '^+')
  [ "$n" -gt 0 ] || continue
  found=1
  echo "  $b：$n 个提交，最近 $(git log -1 --format='%cd %s' --date=format:'%m-%d %H:%M' "$b" | cut -c1-90)"
done <<EOF
$(git for-each-ref --format='%(refname:short)' refs/heads)
EOF
[ -n "$found" ] || echo "  无"
if [ "$n_hidden" -gt 0 ]; then
  echo; echo "== 在这台机器上看不到的工作目录：$n_hidden 个 =="
  printf '%s' "$hidden"
  echo "  里面可能有没提交的改动。请到用户的 Mac 上再运行一次，不要运行 git worktree prune。"
fi
