#!/bin/sh
# Checks the whole module. On a person's Mac it leaves the tests out, because this
# project's rules allow none there. CI alone does not count as a hosted Mac: people
# set it by hand, and a Mac of the owner's could be a runner too.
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
if [ "$(uname)" = Darwin ] && [ "${RUNNER_ENVIRONMENT:-}" != github-hosted ]; then
	echo "== tests NOT run: this is a person's Mac (see AGENTS.md)"
else
	go test -race -v ./...
	# The race detector leaves out the test of the time the gateway adds.
	go test -v ./internal/gateway
fi

echo "== the built program"
./dist/bulkhead version
./dist/bulkhead engines
if ./dist/bulkhead no-such-command; then
	echo "check.sh: an unknown command must fail" >&2
	exit 1
fi
