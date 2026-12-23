#!/bin/bash
set -euo pipefail
dest=$1
ref=$2
mkdir "$dest/source"
git archive "$ref" go.mod go.sum internal | tar -xf - -C "$dest/source"
cp internal/store/testdata/v060_test.go "$dest/source/internal/store/"
seed=TestSeedV060
if [[ "$ref" != v0.6.0 ]]; then
    cp internal/store/testdata/direct_purchase_test.go "$dest/source/internal/store/"
    seed=TestSeedPurchases
fi
cd "$dest/source"
ACCTS_FIXTURE_DIR="$dest" go test -count=1 -run "^$seed$" ./internal/store
