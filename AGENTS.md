# AGENTS.md

Dela.ai is a native Go + MyGo desktop charting app (`work/` is the Go module root).

## Default Workflow: Use `pstack` (`poteto-mode`)

Before exploring code, fixing issues, reviewing PRs, or writing features, load the **`pstack`** (`poteto-mode`) skill and use it as the primary method to analyze and solve the task.

- Match the request to a `pstack` playbook (`Investigation`, `Bug fix`, `Perf issue`, `Feature`, `Refactoring`, `Shipping`, `Opening a PR`) before editing.
- Apply `pstack` core principles explicitly:
  - **Fix Root Causes**: reproduce first, trace to the first wrong decision, and fix the pattern rather than adding surface guards.
  - **Explain the Number**: profile and verify every performance or speedup claim with real measurements before acting on it.
  - **Subtract Before You Add**: remove dead code and redundant steps before introducing new abstractions.
  - **Build the Lever**: automate repeatable checks, codemods, or repros as runnable scripts/CLIs instead of manual steps.
  - **Prove It Works**: verify against the real binary, real test output, and real diff before declaring done.
  - **Encode Lessons in Structure**: turn recurring review feedback into tests, linters, or CI gates instead of longer prose.
- Run `/deslop` (or manually strip filler, redundant comments, and dead code from the diff) before committing.

## Fast Commands

```sh
# Offline full test suite (~9s, runs in CI on macOS / Windows / Linux)
cd work && go test ./...

# Targeted package test (<0.5s)
cd work && go test -count=1 ./pine ./lang ./signalbot

# Race detector check
cd work && go test -race ./pine ./lang ./market ./signalbot

# Reproduce a Pine Script compatibility issue offline (<1ms)
cd work && go run ./cmd/pinecheck path/to/script.pine
cd work && go run ./cmd/pinecheck -markdown < issue.md

# Sync third-party license bundle after touching work/go.mod
go run tools/licenses.go

# Release workflow (one-time setup installs mygo, go-winres, dela-ai-release)
go run tools/release.go setup
dela-ai-release changelog 0.12.14
dela-ai-release cut 0.12.14 -mode local   # local parallel build + concurrent upload
dela-ai-release cut 0.12.14 -mode tag     # tag push for GitHub Actions release
```

## Non-Negotiable Repository Invariants

1. **Bilingual UI (zh-CN / en)**: Every user-visible Chinese string must go through `lang.T` or `lang.F` with a matching translation in `work/lang/en.go`. `go test ./lang` and `TestEnglishShowsNoChinese` must pass.
2. **Offline, Deterministic Tests**: Every UI or chart fix must add an offscreen `ui.Tester` test built on `testApp()` (which stubs all HTTP clients and icon loaders). Never make real network requests in default `go test ./...`; live market tests must require `CANDLE_LIVE=1`.
3. **Cross-Platform Parity**: Account for macOS (`darwin/arm64`) and Windows (`windows/amd64`) differences (HiDPI scaling, font metrics, file paths, hidden files). Keep `go vet ./...` clean on both targets.
4. **Pine Script Issues**: Always reproduce first with `go run ./cmd/pinecheck`, then add a focused regression test in `work/pine/`.
5. **Licenses**: Any change to `work/go.mod` must run `go run tools/licenses.go` so `TestLicensesHaveEveryModule` stays green.
6. **PR & Worktree Hygiene**: Keep one focused problem per PR. When solving multiple issues concurrently, use separate `git worktree` checkouts instead of stacking unrelated edits on `main`. Never commit scratch tests (`work/zz_*_test.go`) or `outputs/`.
