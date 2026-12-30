#!/usr/bin/env bash
# Build and test as your own user (no sudo), after installing Go (golang-go)
# and a C compiler. GOTOOLCHAIN=local stops Go from fetching a newer
# toolchain on its own; modules come only from proxy.golang.org and are
# checked against sum.golang.org.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOTOOLCHAIN=local GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org CGO_ENABLED=1
TAGS="sqlite_fts5"
command -v go >/dev/null || { echo "go is not installed (sudo apt install golang-go)" >&2; exit 1; }
go version
[[ -f go.sum ]] || go mod tidy
go vet -tags "$TAGS" ./...
go test -tags "$TAGS" -count=1 ./...
mkdir -p bin
go build -tags "$TAGS" -trimpath -ldflags "-s -w" -o bin/wa-bridge ./cmd/wa-bridge
ls -l bin/wa-bridge
