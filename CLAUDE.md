# CLAUDE.md

Repo-specific gates and settled invariants for `go-bricks-openapi`. This is a static-analysis tool: it walks `go/ast` over a target project's source and never imports or runs it — anything requiring compiling or executing the target project is out of scope.

## Delegating to subagents

Subagents multiply cost and time: each one re-establishes context and re-explores, and you then read its report. Delegate when the payoff clearly exceeds that overhead, and otherwise work directly.

- **Delegate** large, independent, parallelizable work: a wide multi-file investigation, or separate implementation tracks in unrelated packages. Use one agent where one is enough.
- **Work directly** on anything you can finish in a handful of tool calls: a few file reads, a handful of edits, a simple search, a test or lint run. The number of files a change touches is not by itself a reason to delegate.
- **Check your own work in the main loop.** When an independent adversarial review is wanted, such as before opening a PR, use one agent for it.
- **Pick the model by the work:** `model: "opus"` for implementation, debugging, architecture-aware exploration and adversarial review; `model: "sonnet"` for mechanical work where a slip is cheap to catch.
- Give an implementation agent a definition of done (tests to run).

Token rules:

- Batch independent agent launches in a single message so they run concurrently.
- Give agents file paths and constraints up front so they don't rediscover this file's contents; paste the relevant doctrine into the prompt.
- Never re-read files an agent already summarized; trust the report, spot-check only what you'll edit.
- Read only the line ranges you need from large files.
- Don't echo file contents or long diffs back to the user; report conclusions.

## What must go green

- `main` is governed by a repository **ruleset**, not classic branch protection.
- `gh api repos/:owner/:repo/branches/main/protection` returning 404 does **not** mean `main` is unprotected — check `gh api repos/:owner/:repo/rulesets` instead.
- Eight required status checks: `Test (ubuntu-latest)`, `Test (windows-latest)`, `Build & Validate (ubuntu-latest)`, `Build & Validate (windows-latest)`, `Lint`, `Security (gosec)`, `SonarCloud`, `GoReleaser config check`.
- The branch must be up to date with `main` before merge (strict policy).
- CodeQL also blocks and is **not** in that list — a separate `code_scanning` rule in the same ruleset, run via GitHub's CodeQL default setup; no workflow file backs it.
- CodeQL appears on PRs as `CodeQL`, `Analyze (go)`, `Analyze (actions)`.
- The ruleset also requires squash-only merges, linear history, one approving review, stale-review dismissal on push, and resolution of every review thread.
- The ruleset names no specific required reviewer — don't claim any bot is one.
- `SonarCloud` blocks on the server-computed gate only because the scan step passes `-Dsonar.qualitygate.wait=true` in `ci.yml`.

## The two complexity limits — only one is checkable locally

- `make lint` enforces **cyclomatic** complexity via `gocyclo` in `.golangci.yml`, at `min-complexity: 15`.
- `gocognit` is **not** enabled — the linter enforces no cognitive-complexity limit at all.
- SonarCloud separately enforces **cognitive** complexity via rule `go:S3776`, threshold 15, server-side only.
- Consequence: a function can pass `make lint` cleanly and still fail the required `SonarCloud` check.
- Split on cognitive grounds, not just cyclomatic, before pushing.
- Check locally with `go run github.com/uudashr/gocognit/cmd/gocognit@latest <file>`.
- `sonar-project.properties` configures no thresholds — every gate number is server-side in the default `Sonar way` gate, not in that file.
- The server-side gate: new-code coverage ≥ 80%, new duplicated lines ≤ 3%, new ratings A.
- Sonar analyzes `cmd` and `internal`, excluding `**/*_test.go` and `**/testdata/**` — a new fixture contributes nothing toward the coverage gate.

## `make check` mutates the working tree

- `check` runs `fmt lint test validate-cli`, in that order.
- `fmt` (`go fmt ./...`) runs first, so the gate itself rewrites tracked `.go` files.
- There is no formatting gate in CI — formatting is enforced only by running `make fmt` yourself.
- `make check` needs `golangci-lint` already installed via `make dev-deps` (version pinned by `GOLANGCI_VERSION`).
- With no binary at `$(GOLANGCI)`, as on a fresh clone, `make check` stops at the lint step with "golangci-lint not found at `<path>`. Run 'make dev-deps' to install the pinned version (`GOLANGCI_VERSION`)." That is a missing binary, not a lint finding.
- `gofmt -l ./cmd ./internal` has a permanent, unfixable hit at `internal/spectest/testdata/raw_add/api.go` (Go tooling skips `testdata/`).
- Don't use `gofmt -l` as the formatting check because of that permanent hit.
- `make validate-cli` depends on `build` and leaves a `go-bricks-openapi` binary in the repo root (gitignored).
- `make clean` runs `go clean -cache -testcache`, which wipes the machine-wide Go build/test cache, not just this repo's.
- `make sec`'s green exit isn't evidence it ran: gosec silently scans 0 files and exits 0 when given Go import paths.
- The `sec` target omits CI's scanned-file-count assertion — trust the CI `Security (gosec)` job, not a local `make sec`.
- gosec walks the filesystem, so `./...` also enters nested modules such as gitignored agent worktrees under `.claude/worktrees`; `make sec` adds `-exclude-dir=.claude` for that (CI never has the directory).
- `GOSEC_VERSION` (Makefile) and ci.yml's `go install …gosec@` are kept identical. Don't go back to v2.29.0 or older: those depend on `golang.org/x/tools` ≤ v0.49.0, which cannot read Go 1.27 export data (version 5) and fails typechecking.
- Renovate (`renovate.json`) finds the Makefile tool pins and their `ci.yml` copies through the `# renovate:` comment directly above each one. Keep that comment next to its pin, or the pin silently stops updating. Actions pinned by commit need a trailing `# vX` comment naming a real release for the same reason. Fixture modules under `testdata/` are ignored on purpose.
- `make validate-spec` (redocly) is deliberately excluded from `check` — it needs `npx` and network.
- `make validate-spec` runs only on Ubuntu, against one fixture: `internal/spectest/testdata/nested_schema`.
- It is belt-and-suspenders — the primary structural gate is the in-process kin-openapi validation in `internal/spectest`.

## Golden fixtures

- Regenerate with `go test ./internal/spectest -update` — there is no make target for this.
- "Update the goldens" must never mean `make update`, which is dependency updating (`go get -u ./... && go mod tidy`).
- `-update` is package-scoped: `go test ./... -update` fails every other package with "flag provided but not defined."
- A failing golden test never rewrites the golden — the write sits inside `if *update` and returns before the golden is read.
- A clean `git status` after a test run is not evidence a golden test passed — only the exit status is.
- Validation runs before comparison and before any `-update` write, so `-update` cannot persist a structurally invalid spec.
- Comparison is byte-exact apart from CRLF→LF on both sides.
- `.gitattributes` pins the fixture YAML to `eol=lf` as the primary guarantee; in-test normalization is the second line of defense.
- Fixtures are auto-enrolled by directory listing under `internal/spectest/testdata` — every subdirectory becomes a subtest, with no registration list.
- The golden test function is `TestGoldenFixtures`; a `-run 'TestFixtures/...'` pattern matches nothing and exits 0, looking like a pass.
- A new fixture needs a `go.mod`: module under `github.com/example/`, `go 1.25`, `require github.com/gaborage/go-bricks v0.53.0`, no `go.sum`, no `replace`.
- A new fixture also needs one `.go` file implementing a go-bricks module.
- Fixture Go code is only AST-parsed, never compiled — undeclared types are tolerated.
- Underscore directory names take an underscore-free package name (e.g. `jose_named_field/` → `package tokenize`).

## Test package set

- `TEST_PACKAGES` in the Makefile filters out `/models`: `go list ./... | grep -vE '/models$'`.
- CI's Unix leg uses the byte-identical filter, so `make test` and CI's Unix leg agree on which packages run.
- CI's Windows leg does **not** filter — it runs every package.
- A test added under `internal/models` is not run by `make test`, `make check`, or either Unix leg — but runs on Windows, where it can fail alone.
- `internal/models` is intentionally test-free (structs and trivial accessors, such as `FieldInfo.ResolvedShape`); it reports `[no test files]`.
- There is zero `t.Parallel()` in `internal/` or `cmd/`, deliberately.
- `internal/testutil`'s stdout-capture helper swaps the global `os.Stdout`; its doc says not to call it from parallel tests.
- The Windows leg forgives nothing by design — a pattern-based failure allowlist was deleted on purpose; don't reintroduce one.
- `go.mod` declares `go 1.26.0`, with no `toolchain` directive, because `github.com/go-openapi/jsonpointer` (an indirect dependency, imported by kin-openapi) declares `go 1.26.0`; kin-openapi v0.154.0 itself declares `go 1.26`. CI's setup-go steps pin a newer Go. `minGoVersion` in `internal/commands/doctor.go` matches `go.mod` (`go1.26`). `doctor` compares it with `runtime.Version()`, the Go that built the binary, which can't be below 1.26, so a shipped binary never fails that check. Changing it changes doctor behavior, a declared SemVer surface (`RELEASING.md`), so it is a code change, not a docs edit.
- Every `actions/setup-go` step in `ci.yml` and `release.yml` requests `go-version: '1.27'` with `check-latest: true`. Without `check-latest`, a runner's cached older patch wins: the v0.4.0 release gate ran on go1.26.8 and failed govulncheck on stdlib vulns fixed in later patches.
- Go 1.27 needs govulncheck ≥ v1.8.0: v1.1.4 (x/tools v0.29.0) panics `unexpected expr: *ast.KeyValueExpr` building SSA for the linux stdlib, which failed the v0.4.1 release gate. `make vuln` runs only in `release.yml`, never in PR CI, and a macOS run analyzes darwin files and passes — check the CI target with an installed binary: `GOOS=linux GOARCH=amd64 govulncheck ./...` (`go run` with `GOOS` set cross-compiles the tool itself and fails with `exec format error`).
- The 1.26 build floor is set by that dependency's `go` directive, not chosen. Don't rely on language features newer than `go.mod`'s `go` directive.

## Settled invariants — do not "clean these up"

- `lookupStructTag` (`internal/analyzer/analyzer.go`) is the only sanctioned way to read a struct-tag key: `json`, `param`, `query`, `header`, `doc`, `example`, `validate`.
- It replaced a hand-rolled scanner that matched any key *ending in* the target (so `queryparam:"x"` hijacked `param:`) and truncated values at the first quote byte.
- It discards `reflect.StructTag.Lookup`'s presence bit on purpose — every call site must keep gating on `!= ""`.
- `json:""` is the sentinel that keeps an embedded struct promoted rather than nested; `param:""` would otherwise become a path parameter with an empty name.
- Refactoring to `if v, ok := Lookup(...); ok` is a behavior change, not a cleanup.
- `unquoteLiteral` (same file) is the only sanctioned way to turn a `go/parser` string literal's source text into its value.
- Its fallback strips only the delimiter actually present — a combined cutset would eat a raw struct tag's own closing quote, turning `json:"pan"` into `json:"pan`.
- `hiddenTagKeys` (`internal/analyzer/tagcheck.go`) warns when a struct tag is malformed enough that `reflect.StructTag`'s own scan stops early, hiding one of the seven keys `lookupStructTag` reads.
- Because analyzer warnings feed `--strict`, a project with such a tag newly fails `generate --strict` with no artifact — a behavior change, not a bug.
- The detector reports only when reflect's scan stops early; a mangled key that reflect still parses as a (wrong) key name — e.g. `json:"b";validate:"c"` reads a key literally named `;validate` — is not reported, and no tool in this repo's toolchain catches every such shape.
- In `internal/generator/openapi.go`, `referencedSchemaNames` never marks a non-JOSE request's **own** name, but `addRequestFieldRefs` marks the `$ref` targets of every request's Fields; the two don't conflict. For a registered request that is exactly what `addFieldSchemaRefs` marks; for a struct Marshaler request (#111, not in the registry) it is the only marking its struct parameters get, or their `$ref`s dangle.
- Marking a non-JOSE request's own name orphans a component for every params-only request type and trips redocly's `no-unused-components`.
- Don't "optimize" the `schema == nil` check in `generateSchemasFromTypes` into a zero-properties check — it would drop the component and dangle a `requestBody` `$ref`.
- The `json_excluded_request` golden locks this invariant.
- The Constraint set (validate tag → OpenAPI keywords) lives only in `internal/generator/constraints.go`; the analyzer stops at the key→value map on `FieldInfo.Constraints`/`ElementConstraints`. `applyValidationConstraints` is the single entry point (collection rules onto the property, `dive` rules onto `Items`).
- `setBasicTypeAndFormat` applies the **type-range pre-stamp**: `minimum: 0` on every unsigned width, plus inclusive `minimum`/`maximum` on the widths narrower than their emitted format (`int8`, `int16`, `uint8`/`byte`, `uint16`, `uint32`; table `narrowIntRanges` in `internal/generator/openapi.go`). `int32`/`rune` and `int`/`int64` get no bounds, `uint`/`uint64` get only `minimum: 0`, and kind-only scalars stay type-only. An explicit bound wins even when looser than the type's range (`uint16 max=70000` → `maximum: 70000`; no clamp, no warning). The constraint module knows nothing about type ranges. The rule below holds for every stamped keyword.
- `applyTo` writes only the keywords the tag set — the type-range pre-stamp in `setBasicTypeAndFormat` depends on surviving an empty set and being overwritten only by an explicit bound, keyword by keyword (`int8 lt=50` keeps `minimum: -128`). Folding that pre-stamp into the constraint module was rejected in #54 (closed wontfix, 2026-09-08). `applyValidationConstraints` skips element rules when `Items.Ref != ""` — a `$ref` item takes no keywords. Both are test-pinned; neither guard is redundant.
- `example:` coercion runs in exactly one place: the free function `fieldProperty`, which calls `applyExample` after `bareFieldProperty` resolves the property's type. The `fieldInfoToProperty` method is a one-line wrapper over `fieldProperty`. The logic lives in free functions because an anonymous struct's inline object (issue 118) builds its fields' properties from `setTypeAndFormat`, which is free: `objectProperties` serves a component (`typeInfoToSchema`) and an inline object alike.
- `bareFieldProperty` itself must not stamp examples: it resolves the property's type for `fieldProperty`, the one place example coercion runs.
- An `example:` with no valid representation in its declared type is dropped silently — no warning, no `--strict` failure.
- This is deliberate: a missing example costs one hint, an ill-typed one would make the whole document invalid.
- A kept example can still violate `enum`, `format`, `minLength`/`maxLength`, or `pattern` — a known, accepted residual.
- The exception is the three string formats kin-openapi v0.154.0 checks by default — `byte`, `date`, `date-time` — where `coerceStringExample` keeps an example only if it passes: `byte` needs `isBase64Text` (padded standard base64 that `encoding/json` can decode); `date` / `date-time` need kin's own pattern (local constants pinned to `openapi3.FormatOfStringDate`/`DateTime` by `TestDateFormatPatternsContract`) **and** `time.Parse` with `time.DateOnly` / `time.RFC3339` — both checks, since Go alone passes a comma fraction kin rejects and kin alone passes `:60` and a lowercase `t` or `z`. So a kept example never fails kin's format check — it can still violate other keywords such as `minLength`; other formats (`uuid`, `email`, …) are unchecked by kin and stay verbatim.
- kin-openapi also checks `format: int64` (since v0.150.0), so a `uint`/`uint64` example above `math.MaxInt64` is dropped: `coerceIntegerExample` parses every integer example signed.
- `NOSONAR` and `//nolint` are not interchangeable: `NOSONAR` suppresses a SonarCloud rule, `//nolint` names golangci-lint linters, and both forms exist here.
- `nolintlint` runs with `allow-unused: false`, so an unnecessary `//nolint` is itself a lint error — don't strip either blindly.

## Lint surprises

- `unused` is enabled even though `.golangci.yml` never names it: no `linters.default` key is set, so golangci-lint v2's `standard` set applies on top of the explicit `enable:` list.
- `gocritic` runs with all five tag groups on (`diagnostic`, `experimental`, `opinionated`, `performance`, `style`), far stricter than its default.
- `revive` does not run at `confidence: 0`, despite `.golangci.yml`. In golangci-lint v2.16.0, `getConfig` (`pkg/golinters/revive/revive.go`) treats a revive section equal to the zero value as unconfigured, and `.golangci.yml`'s only revive setting, `confidence: 0`, is the zero value; so it uses revive's `Default()` config (`config/config.go` in revive v1.17.1): its 23 default rules at `DefaultConfidence` 0.8, and failures below 0.8 are dropped. Even in a non-empty section, `normalizeConfig` raises a `confidence` of 0 to 0.8. A non-zero `confidence` alone makes the section non-empty, and revive then runs only the rules it lists, none here, unless it also sets `enable-default-rules` or `enable-all-rules`.
- `lll` is at 215, not the 120 default.
- Test files are linted, but `gocyclo`, `gosec`, `goconst`, `dupl`, `errcheck`, and `govet` are excluded on `_test.go`.
- The golangci-lint pin lives in two places that must move together: the `GOLANGCI_VERSION` variable in `Makefile`, and the `golangci-lint-action` `version:` key in `ci.yml`. Renovate moves both in one PR.
- The pin is v2.16.0. Don't go below v2.14.0, the first release on `golang.org/x/tools` v0.50.0: earlier versions (v2.12.2 through v2.13.2) fail `typecheck` on the standard library under Go 1.27.2 with "export data version 5 is greater than maximum supported version 4".
- A newer local golangci-lint can pass where the pinned one fails: PR #55 was clean under a local v2.13.2 while CI's pinned v2.12.2 flagged `goconst` (its occurrence counting differs and includes `_test.go` files) — the incident that motivated the guard below.
- `make lint` and `make dev-deps` both resolve golangci-lint through the `GOLANGCI` Makefile variable, which lives under `GOBIN_DIR`: `go env GOBIN` when set, otherwise the first non-empty `GOPATH` entry plus `/bin`, the same rule `go install` uses (`dev-deps` installs there via `GOBIN`; both targets are Unix-only). A Homebrew install earlier on `PATH` can't shadow the pin, so no `PATH` prefix is needed. `lint` fails before running golangci-lint if the binary is missing, or if its `--version` output doesn't contain `version <N>` followed by a space (`<N>` is `GOLANGCI_VERSION` without its leading `v`); the error names `make dev-deps` and, on a mismatch, both versions.
- `goconst` counts occurrences across the whole package including `_test.go` files (it only suppresses *findings* there), so moving a file into a package can push existing literals over the threshold with no new code — PR #58 hit 18 such findings from a pure relocation.

## Commits & releases

- No git hook of any kind exists — `core.hooksPath` is unset, `.git/hooks/` holds only samples.
- Nothing in CI validates commit-message or PR-title format.
- Conventional Commit form is enforced by consequence only: release-please parses the squash subject into the changelog and the version bump.
- A malformed subject fails no gate; it silently misfiles or omits the release note.
- The squash subject is not always the PR title — the live setting is `squash_merge_commit_title: COMMIT_OR_PR_TITLE`.
- A one-commit PR uses the commit's subject; only a multi-commit PR uses the PR title.
- Changelog-visible types: `feat`→Added, `fix`→Fixed, `perf`/`refactor`→Changed, `deprecate`→Deprecated, `remove`→Removed, `revert`→Fixed.
- Hidden types that do not bump the version: `docs`, `chore`, `test`, `build`, `ci`.
- Pre-1.0 policy: `feat`→MINOR, `fix`→PATCH, and BREAKING is capped to MINOR while on 0.x.
- Still mark breaking changes `feat!:` / `BREAKING CHANGE:` even though the bump is capped.
- The three declared SemVer surfaces are the CLI surface, the generated-output shape, and doctor/validation behavior (see `RELEASING.md`).
- Never merge a Release PR you are not ready to tag immediately.
- A merged-but-untagged Release PR keeps its `autorelease: pending` label and release-please then aborts silently for all future releases (googleapis/release-please#1561).
- `release-please.yml` carries a guard step that turns that silent abort red.
- Don't diagnose a deadlock from `gh pr list --label 'autorelease: pending'` alone — it serves a stale search index and returns phantom entries.
- release-please copies every `#N` in a squash commit message's trailing reference lines, `Refs #N` as well as `Closes #N`, into that commit's CHANGELOG line and the Release PR body, as `closes [#N] [#M] …`. A `#N` in the body's prose is not copied (the v0.4.0 CHANGELOG lines show this).
- When the Release PR merges, GitHub closes the first issue after each `closes`: merging the v0.4.0 Release PR (PR 77) closed issue 116, which commit `7ff8391` had only marked `Refs`, and it had to be reopened.
- So in a commit message, give a reference line only to issues it closes, refer to any other issue or PR without the hash (`issue 116`, `PR 129`), and read a Release PR's body for `closes [#N]` before merging it.
- `make release` requires `VERSION` on the command line (`make release VERSION=v0.3.0`); it rejects it from the environment.
- `scripts/release.sh` hard-refuses anything but strict pre-1.0 `v0.MINOR.PATCH`.
- Two rulesets are active: `main` (target `branch`) and `release-tags` (target `tag`, `refs/tags/v*`).
- `release-tags` restricts creating, updating and deleting `v*` tags, so pushing or yanking a release tag needs an account on its bypass list.
- The in-job signature and ancestry checks in `release.yml` still run from the pushed tag's own tree, so they catch mistakes, not a malicious tag pusher (`RELEASING.md` §0).

## Doc rot

Stale design docs here are not deleted — they get a `> **SUPERSEDED (date).**` banner naming the authoritative source (see `docs/superpowers/specs/`). This file loads in every session, so when a line here goes stale, rewrite it to the current rule; git history keeps the old one.

See README's "Known limitations" section for the analyzer's known gaps — those are decided tradeoffs, not bugs to fix.

## Agent skills

### Issue tracker

Issues live in GitHub Issues for `gaborage/go-bricks-openapi`, via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Canonical names, unchanged: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `CONTEXT.md` + `docs/adr/` at the repo root (created lazily). See `docs/agents/domain.md`.
