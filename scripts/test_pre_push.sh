#!/usr/bin/env bash
# Checks which gates .githooks/pre-push runs for the refs a push adds.
set -euo pipefail

repo_root=$(cd "$(dirname "$0")/.." && pwd)
hook="$repo_root/.githooks/pre-push"
for target in preflight docs-check; do
  grep -q "^${target}:" "$repo_root/Makefile" || {
    echo "Makefile has no ${target} target for the pre-push hook" >&2
    exit 1
  }
done
unset $(git rev-parse --local-env-vars)
export GIT_CONFIG_GLOBAL=/dev/null
export GIT_CONFIG_NOSYSTEM=1

test_root=$(mktemp -d "${TMPDIR:-/tmp}/chord-gateway-pre-push-test.XXXXXX")
trap 'rm -rf "$test_root"' EXIT

fail() {
  printf 'test_pre_push: %s\n' "$*" >&2
  exit 1
}

fixture="$test_root/repo"
git init -q "$fixture"
git -C "$fixture" config user.name test
git -C "$fixture" config user.email test@example.invalid
printf 'package main\n' > "$fixture/main.go"
git -C "$fixture" add main.go
git -C "$fixture" commit -qm initial
base_sha=$(git -C "$fixture" rev-parse HEAD)

mkdir -p "$fixture/docs"
printf '# Guide\n' > "$fixture/docs/guide.md"
printf '# Changes\n' > "$fixture/CHANGELOG.md"
git -C "$fixture" add docs/guide.md CHANGELOG.md
git -C "$fixture" commit -qm docs
docs_sha=$(git -C "$fixture" rev-parse HEAD)

printf 'package main\n\nfunc main() {}\n' > "$fixture/main.go"
git -C "$fixture" commit -qam code
code_sha=$(git -C "$fixture" rev-parse HEAD)

mkdir "$test_root/bin"
cat > "$test_root/bin/make" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$CHORD_GATEWAY_HOOK_TEST_LOG"
SH
cat > "$test_root/bin/goimports" <<'SH'
#!/usr/bin/env bash
exit 0
SH
chmod +x "$test_root/bin/make" "$test_root/bin/goimports"

make_log="$test_root/make.log"
run_hook() {
  : > "$make_log"
  (cd "$fixture" && printf '%s\n' "$@" | \
    CHORD_GATEWAY_HOOK_TEST_LOG="$make_log" PATH="$test_root/bin:$PATH" \
    "$hook" origin ssh://example.invalid/repo.git)
}

output=$(run_hook "refs/heads/main $docs_sha refs/heads/main $base_sha")
[[ "$output" == *"only documentation changed"* ]] || fail "docs-only push did not skip the Go gates: $output"
grep -qx "preflight" "$make_log" && fail "docs-only push ran preflight"
grep -qx "docs-check" "$make_log" || fail "docs-only push skipped docs-check"

output=$(run_hook "refs/heads/main $code_sha refs/heads/main $base_sha")
grep -qx "preflight" "$make_log" || fail "mixed docs/code push skipped preflight: $output"
grep -qx "docs-check" "$make_log" || fail "mixed docs/code push skipped docs-check: $output"

output=$(run_hook "refs/heads/main $code_sha refs/heads/main $docs_sha")
grep -qx "preflight" "$make_log" || fail "code-only push skipped preflight: $output"
grep -qx "docs-check" "$make_log" && fail "code-only push ran docs-check"

# A remote SHA that is not available locally cannot be diffed safely.
output=$(run_hook "refs/heads/main $docs_sha refs/heads/main 2222222222222222222222222222222222222222")
grep -qx "preflight" "$make_log" || fail "unknown remote SHA skipped preflight: $output"

# A push with no stdin refs keeps the full gate.
: > "$make_log"
(cd "$fixture" && CHORD_GATEWAY_HOOK_TEST_LOG="$make_log" PATH="$test_root/bin:$PATH" \
  "$hook" origin ssh://example.invalid/repo.git </dev/null) >/dev/null
grep -qx "preflight" "$make_log" || fail "push without refs skipped preflight"

echo "pre-push hook gate selection tests passed"
