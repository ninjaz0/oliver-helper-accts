#!/bin/bash
set -euo pipefail
dest=$1
mkdir "$dest/source"
git archive v0.6.0 go.mod go.sum internal | tar -xf - -C "$dest/source"
cp internal/store/testdata/v060_test.go "$dest/source/internal/store/"
cd "$dest/source"
ACCTS_FIXTURE_DIR="$dest" go test -count=1 -run '^TestSeedV060$' ./internal/store
