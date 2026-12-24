#!/bin/bash
# 用假命令验证 check.sh 的退出码、失败摘要和完整日志。
set -eu
script=$(dirname "$0")/check.sh
tmp=$(mktemp -d "${TMPDIR:-/tmp}/accts-check-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export TMPDIR="$tmp" PATH="$tmp:$PATH" LC_ALL=en_US.UTF-8

cat > "$tmp/go" <<'STUB'
#!/bin/bash
case "${0##*/} $1" in
  'go version') echo "go version go$want"; exit 0 ;;
  'go env') echo darwin; exit 0 ;;
  'go vet') exit 0 ;;
esac
[ "$fail" = yes ] || exit 0
if [ "$1" = --test ]; then
  echo 'not ok 1 - sample'
  echo '  error: sample failure'
else
  for i in {1..12}; do
    echo "--- FAIL: TestExample$i"
    echo "    example_test.go:1: reason-$i"
    for j in {1..15}; do echo detail; done
  done
fi
for j in {1..40}; do echo end; done
exit 1
STUB
chmod +x "$tmp/go"
ln -s go "$tmp/node"
want=$(awk '$1=="go"{split($2,v,"."); print v[1]"."v[2]; exit}' "$(git rev-parse --show-toplevel)/clients/desktop/go.mod")
export want
fail=no /bin/bash "$script" full > "$tmp/pass"
[ "$(tail -1 "$tmp/pass")" = ALL-PASSED ]
rc=0
fail=yes /bin/bash "$script" full > "$tmp/fail" || rc=$?
[ "$rc" = 1 ]
grep -q 'sample failure' "$tmp/fail"
grep -q 'TestExample12' "$tmp/fail"
grep -q 'reason-12' "$tmp/fail"
grep -q '没通过： web-tests race desktop-race' "$tmp/fail"
log=$(sed -n 's/^失败  race，完整日志：//p' "$tmp/fail")
[ "$(tail -1 "$log")" = end ]
