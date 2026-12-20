#!/usr/bin/env bash
set -euo pipefail

repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
cd "$repo_root"

coverage_file="${COVERAGE_FILE:-coverage.out}"
min_coverage="${MIN_COVERAGE:-80.0}"
test_timeout="${GO_TEST_TIMEOUT:-5m}"
goimports_bin="${GOIMPORTS:-goimports}"
staticcheck_bin="${STATICCHECK:-staticcheck}"

if ! command -v go >/dev/null 2>&1; then
  echo "go not found in PATH" >&2
  exit 1
fi

if ! command -v "$staticcheck_bin" >/dev/null 2>&1; then
  echo "staticcheck not found: $staticcheck_bin" >&2
  exit 1
fi

if ! command -v "$goimports_bin" >/dev/null 2>&1; then
  echo "goimports not found: $goimports_bin" >&2
  echo "install with: go install golang.org/x/tools/cmd/goimports@v0.52.0" >&2
  exit 1
fi

echo "==> $goimports_bin -l -local github.com/keakon/chord-gateway ."
goimports_diff="$("$goimports_bin" -l -local github.com/keakon/chord-gateway . 2>/dev/null)"
if [[ -n "$goimports_diff" ]]; then
  echo "goimports check failed: the following files need formatting:" >&2
  printf '%s\n' "$goimports_diff" >&2
  echo "run: goimports -w -local github.com/keakon/chord-gateway ." >&2
  exit 1
fi

# Local runs (make quality/test-cover/ci) get a memory-backed temp dir when one
# is available. CI does not call this script, so it keeps measuring the default
# filesystem; an unusable candidate falls back to the default here too.
test_tmpdir="$(./scripts/test_tmpdir.sh)"
# A private RAM disk created for this run alone is ejected on exit; the shared
# mount is never touched. Under `set -e` a failing EXIT trap replaces the exit
# status, so a failed release (which already prints the manual eject command)
# must not fail a gate that passed.
trap './scripts/test_tmpdir.sh --release "$test_tmpdir" || true' EXIT
if [[ -n "$test_tmpdir" ]]; then
  export TMPDIR="$test_tmpdir" TMP="$test_tmpdir" TEMP="$test_tmpdir"
  echo "==> test temp dir: $test_tmpdir"
fi

echo "==> go test -short -timeout=${test_timeout} -coverprofile=${coverage_file} -coverpkg=./... ./..."
go test -short -timeout="$test_timeout" -coverprofile="$coverage_file" -coverpkg=./... ./...

echo "==> go test -race -short -timeout=${test_timeout} ./..."
go test -race -short -timeout="$test_timeout" ./...

echo "==> coverage check (${coverage_file})"
MIN_COVERAGE="$min_coverage" ./scripts/check-coverage.sh "$coverage_file"

echo "==> go vet ./..."
go vet ./...

echo "==> $staticcheck_bin -checks 'all,-ST1000' ./..."
"$staticcheck_bin" -checks 'all,-ST1000' ./...

echo "==> cross-repo contract gate"
contract_repo="${CHORD_GATEWAY_CONTRACT_CHORD_REPO:-../chord}"
if [[ -f "$contract_repo/go.mod" ]]; then
  echo "Chord checkout found at $contract_repo; run ./scripts/check-chord-contract.sh to enforce the cross-repo contract tests."
else
  echo "No Chord checkout at $contract_repo; the cross-repo contract tests are not covered here. Run ./scripts/check-chord-contract.sh with CHORD_GATEWAY_CONTRACT_CHORD_REPO set once a checkout is available."
fi
