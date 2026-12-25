# Contributing to chord-gateway

Thanks for your interest in contributing.

## Development Prerequisites

- Go: use the version declared in `go.mod`
- `chord` binary available in your `PATH` (or set `chord_path` in config)
- Go quality tools:

```bash
go install golang.org/x/tools/cmd/goimports@v0.52.0
go install honnef.co/go/tools/cmd/staticcheck@2026.2.2
```

## Local Setup

```bash
go mod download
make build
```

This writes `./chord-gateway` with cgo disabled, `-trimpath`, and stripped symbols.

Enable commit hooks once:

```bash
./scripts/setup-git-hooks.sh
```

This installs two hooks that split the quality gate by cost:

- `.githooks/pre-commit` runs `goimports` and `gofmt` on staged `.go` files. It deliberately stops there so `git commit`, `--amend`, and rebase steps stay interactive.
- `.githooks/pre-push` runs `make preflight`: formatting, module tidiness, `go vet`, `staticcheck` and the test suite with `-short`, plus the documentation checks when docs changed. `-short` skips the cross-repo contract tests, which would otherwise build the sibling `../chord` working tree; run them with `make contract`. The coverage floor, `go test -race` and gopls diagnostics are left to CI's `test`, `race` and `gopls` jobs, which run on every pushed commit that changes more than documentation. The hook looks at the commits the push adds. A push that adds none (for example a tag on a commit the remote already has) runs no checks. When the new commits change only documentation (the paths CI ignores) or repository tooling that no Go gate reads (`.github/`, `.githooks/`, and helper scripts other than `scripts/test_tmpdir.sh`), the hook skips `make preflight`: documentation changes run `make docs-check` and `make docs-go-check`, script or hook changes run `make resource-scripts-check`, and workflow changes run `actionlint` when it is installed. Go files, `go.mod`, the `Makefile`, and `config.example.yaml` keep the full gate.

Use the Makefile for the same commands without pushing:

```bash
make preflight     # what pre-push runs
make ci            # everything CI runs
make test-fast     # tests over a memory-backed TMPDIR when one is available
make help          # list every target
```

Documentation checks use Python 3 and the website's Markdown renderer. Install Node 22.12.0 or newer and the locked website dependencies before running `make docs-check`, `make ci`, or pushing documentation changes:

```bash
npm ci --prefix website
make docs-check
```

Full quality gate (what CI's `test` and `race` jobs enforce; locally via `make quality` or `make test-cover`):

```bash
MIN_COVERAGE=80.0 ./scripts/check-go-quality.sh
```

This runs:

```bash
goimports -l -local github.com/keakon/chord-gateway .
go test -short -timeout=5m -coverprofile=coverage.out -coverpkg=./... ./...
go test -race -short -timeout=5m ./...
./scripts/check-coverage.sh coverage.out
# CI requires total coverage >= 80.0%.
go vet ./...
staticcheck -checks 'all,-ST1000' ./...
```

Keep the flags in sync with `scripts/check-go-quality.sh` and `.github/workflows/ci.yml`: `-coverpkg=./...` and the staticcheck check set both change what the gate measures, and a copy that drifts quietly runs less than CI does.

Faster local test runs are available when a memory-backed filesystem is present. `scripts/test_tmpdir.sh` resolves one; the first usable candidate wins:

1. `CHORD_GATEWAY_TEST_TMPDIR`
2. `CHORD_TEST_TMPDIR` (chord's variable, so one export covers both checkouts)
3. `.chord/test-tmpdir`, an untracked repo-local file whose first non-comment line is the path
4. the platform default: `/dev/shm` on Linux, or the APFS RAM disk `ChordTestRam` on macOS, shared with the chord checkout so both reuse one disk

`make test-fast` points `TMPDIR` at it, and `scripts/check-go-quality.sh` — the coverage/race gate behind `make quality`, `make test-cover` and `make ci` — resolves the same directory for its test runs. Both fall back to the default temp dir when no candidate is usable. The CI workflow deliberately stays on the default filesystem: it calls neither script and should keep exercising the realistic worst case. For other entry points, export the variables yourself, for example `TMPDIR=$(./scripts/test_tmpdir.sh) make test-cover`; Go reads `TMP`/`TEMP` instead of `TMPDIR` on Windows, so the helper scripts set all three. The speed-up comes from the persistence tests' fsyncs; the cross-process contract tests are unaffected. `make test-fast GOTESTFLAGS=-short` (or `-short=true`) allows cached test results, as does `make preflight`. Other flag combinations default to `-count=1`, so full runs recheck the external Chord dependency that Go's test cache does not track. An explicit `-count` in `GOTESTFLAGS` overrides that default; `make test` always forces a fresh run. A usable `ChordTestRam` is reused even without an owner record; the record only authorizes cleanup. It stores the mounted device, volume UUID, parent disk, and attached physical store. `make clean` ejects that physical store only when the current mount matches the first three fields and the store still backs the parent; it leaves an unverified mount untouched. When the disk a run just attached cannot be confirmed as the one at `/Volumes/ChordTestRam`, the helper never ejects or renames that mount — another process may already use it — and switches to a private `/Volumes/ChordTestRam-<pid>-<random>` disk. `make test-fast` and `scripts/check-go-quality.sh` eject that private disk when the run ends; other callers release it with `scripts/test_tmpdir.sh --release <dir>`, which never ejects the shared mount. When only the owner record cannot be written, the shared mount stays in use, `make clean` refuses it, and the warning names the `diskutil eject` command.

Run the gate before opening a PR:

```bash
make ci
```

## Releases

Pushing a `vX.Y.Z` tag builds the release archives and publishes the GitHub Release. The release workflow reuses a successful push CI run for the tagged commit and runs CI itself only when none exists, so push `main` and wait for its CI before pushing the tag. The release notes are the tag's section of `CHANGELOG.md`, followed by GitHub's generated compare link; a tag without a non-empty section fails before CI runs.

## Pull Request Guidelines

- Keep changes focused and avoid unrelated refactors.
- Add or update tests for behavior changes.
- If user-facing behavior/config changes, update docs.
- For documentation updates, keep English and Chinese docs in sync:
  - `README.md` / `README_CN.md`
  - `QUICKSTART.md` / `QUICKSTART_CN.md`
  - `CHANGELOG.md` / `CHANGELOG_CN.md`
  - `docs/index.md` / `docs/index_CN.md`
  - `docs/configuration.md` / `docs/configuration_CN.md`
  - `docs/usage.md` / `docs/usage_CN.md`
  - `docs/operations.md` / `docs/operations_CN.md`
  - `docs/permissions-and-safety.md` / `docs/permissions-and-safety_CN.md`
  - `docs/troubleshooting.md` / `docs/troubleshooting_CN.md`
  - `docs/event-visibility.md` / `docs/event-visibility_CN.md`

## Commit Scope

Typical acceptable scope for one PR:

- one bug fix
- one small feature
- one documentation improvement set

## Security Reporting

Do not report vulnerabilities in public issues. See [SECURITY.md](./SECURITY.md).
