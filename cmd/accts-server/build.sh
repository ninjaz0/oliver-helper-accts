#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
revision=$(git rev-parse --short=12 HEAD)
version=${VERSION:-$(git describe --tags --always)}
modified=false
if [ -n "$(git status --porcelain)" ]; then modified=true; fi
go build -ldflags "-X main.version=$version -X main.revision=$revision -X main.modified=$modified" -o "${1:-bin/accts-server}" ./cmd/accts-server
