#!/bin/sh
# Everything a hosted check runs. A Mac outside CI is somebody's own computer,
# where this project's rules allow no tests.
set -eu
cd "$(dirname "$0")/.."
if [ "$(uname)" = Darwin ] && [ "${CI:-}" != true ]; then
	echo "check.sh: tests run only in hosted checks; push a tmp/ branch instead (see AGENTS.md)" >&2
	exit 2
fi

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
go test -race -v ./...

echo "== the built program"
./dist/bulkhead version
./dist/bulkhead engines
if ./dist/bulkhead no-such-command; then
	echo "check.sh: an unknown command must fail" >&2
	exit 1
fi
