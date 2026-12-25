#!/bin/sh
# Checks the whole module. On a Mac it leaves the tests out: a Mac is somebody's
# own computer, where this project's rules allow none.
set -eu
cd "$(dirname "$0")/.."

unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
	echo "run gofmt -w on:" >&2
	echo "$unformatted" >&2
	exit 1
fi
go mod tidy -diff
go mod verify

mkdir -p dist
go build -o dist/bulkhead ./cmd/bulkhead
go vet ./...
if [ "$(uname)" = Darwin ]; then
	echo "== tests NOT run: this is a Mac (see AGENTS.md)"
else
	go test -race -v ./...
fi

echo "== the built program"
./dist/bulkhead version
./dist/bulkhead engines
if ./dist/bulkhead no-such-command; then
	echo "check.sh: an unknown command must fail" >&2
	exit 1
fi
