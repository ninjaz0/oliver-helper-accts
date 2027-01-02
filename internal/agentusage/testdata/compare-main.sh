#!/bin/bash
# Run the same fixture against both revisions. No checkout changes.
set -eu
cd "$(git rev-parse --show-toplevel)"
dir=$(mktemp -d "${TMPDIR:-/tmp}/accts-sequences.XXXXXX")
trap 'rm -rf "$dir"' EXIT
count=${1:-300}
git archive 9663e86322d5bd5b6d320f2522a27bc7e47c02e2 go.mod go.sum internal/usage internal/agentusage | tar -x -C "$dir"
cp internal/agentusage/sequence_test.go "$dir/internal/agentusage/"
run_sequences() {
    go test -count=1 -timeout 30m -run '^TestCollectorSequences$' ./internal/agentusage -args -usage-seeds="$count" "$@"
}
(cd "$dir"; run_sequences -usage-record="$dir/main.txt")
head -n 300 "$dir/main.txt" | cmp - internal/agentusage/testdata/main-replies.txt
run_sequences -usage-base="$dir/main.txt"
