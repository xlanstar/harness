# harness

A Go Agent Framework. Code is the source of truth for APIs; `docs/design.md` explains the invariants and the reasons behind them. Read the relevant chapter before changing kernel behavior, and update the doc in the same change.

## Commands

- `ai/` is a separate module (`github.com/xlanstar/harness/ai`, root `go.mod` replaces it with `./ai`). Root `./...` does not include it; run `go` commands in both modules. `prek` covers both on its own (`ai/prek.toml`).
- Release: both modules are published from this repo. Tag `ai/vX.Y.Z` and `vX.Y.Z`; the root `go.mod` must `require` the `ai` version whose tag exists, because consumers ignore `replace`. Bump the `ai` requirement in the same commit that gets tagged.
- Check: `prek run --all-files` (format, lint incl. Windows build, `go mod tidy`, govulncheck, file hygiene). It fixes files in place; review the diff.
- Test: `go test -race ./... && go -C ai test -race ./...` (single test: `go test ./session -run TestName`)
- Recovery equivalence: `go test ./session -run RecoveryEquivalence`

## Rules

- Read before you write: before any change, read the relevant `docs/design.md` chapter and every matching skill in `.agents/skills/` (e.g. `golang-testing` for tests, `golang-concurrency` for goroutines, `golang-naming` for new identifiers). Do not rely on memory of either.
- Package layering and kernel imports are enforced by `layering_test.go`; fix the code, not the test.
- Kernel (`agent` + `session`): no global state or registries; goroutines only for parallel tool execution.
- Prefer Extensions. Do not add Command kinds, Step kinds, or hook points without updating chapter 10 of the design doc first.
- Errors are data: Model and Tool must never panic.
- New Loop or Store behavior needs a `sessiontest.CheckRecovery` scenario.
- Tests use `aitest` and `sessiontest` fakes; provider tests use `httptest`. Never call real APIs.
- Comments explain only *why* (intent, invariants, constraints, non-obvious trade-offs), never *what*, and stay short. If code needs a comment to say what it does, rename or restructure it instead: names and control flow must be self-explanatory. Doc comments on exported identifiers still start with the name (godoc), but state the contract, not a paraphrase of the signature.
- Each `examples/<app>` is a complete, production-ready agent app in a single self-contained `main.go`: no shared helper package, no tests, and nothing imports examples. `prek` lints them, so they must build; update them in the same change as any public API they use.
- Commits: Follow `Conventional Commits` (`feat(player): add shuffle`), imperative, under 72 characters.
