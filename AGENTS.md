# AGENTS.md

Project rules and architectural invariants for agents and humans working on
`nebula` (`nimbleterminal.dev/nebula`) and `internal/nodegraph` (future
standalone `nimbleterminal.dev/ntnodegraph`).

## Core Principles

1. **The spec is a document, never a programming language.**
   `internal/nodegraph` specs declare topology (`nodes`, `edges`), static
   `params`, host `capabilities`, optional subgraph boundary ports (`inlets`,
   `outlets`), and editor-only `ui` / `groups` metadata. Never add loops,
   conditionals, expressions, interpolation, or scripting to the spec. Push
   all computation into Go or WebAssembly node implementations.
2. **Strict unidirectional dependency.**
   `internal/nodegraph` knows nothing about Nebula, clocks, schedulers,
   push-vs-pull semantics, Bubble Tea, or host I/O (`os`, `net`, `net/http`,
   `syscall`, `plugin`, `unsafe`). `TestExtractionBoundaries` in
   `internal/nodegraph/import_guard_test.go` enforces this boundary and checks
   that every file in `internal/nodegraph` carries `SPDX-License-Identifier: MIT`.
3. **Licensing boundaries.**
   - Nebula runtime, CLI, and examples are dual-licensed:
     `AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial`
     (`Copyright (c) 2026 Neomantra Corp. All rights reserved.`).
   - `internal/nodegraph` is MIT-licensed (`internal/nodegraph/LICENSE`) so it
     can be extracted cleanly into `nimbleterminal.dev/ntnodegraph`.
   - Run `task notices` whenever dependencies linked by `./cmd/nebula` change;
     `task check` verifies `THIRD_PARTY_NOTICES.md` is up to date.
4. **Fail-closed capabilities and bounded inputs.**
   Capabilities are declared in the spec and granted or denied by the host
   before execution. Zero-value policies grant nothing. Parsers enforce bounded
   bytes, node counts, edge counts, and nesting depth (`ParseLimits`) and
   reject unknown fields, YAML aliases, multi-document streams, and duplicate
   JSON keys.
5. **WASM & CGO discipline.**
   Core `nebula` and `internal/nodegraph` build and test with `GOWORK=off` and
   `CGO_ENABLED=0`, and must pass the `GOOS=js GOARCH=wasm` compile gate
   (`task wasm`) at every milestone. Never use Go's `plugin` package. Any
   CGO-backed optional node pack (such as native DuckDB) must live behind an
   explicit build tag or nested submodule so default and `js/wasm` builds stay
   pure Go.
6. **Deterministic iteration and diff-stable output.**
   Never rely on Go map iteration order in serialization, validation error
   reporting, topological sorting, or diffing. Canonical YAML and JSON outputs
   must remain byte-for-byte deterministic so version control and LLM edits
   produce minimal diffs.

## Milestone Workflow

- Progress sequentially through the 9 milestones; do not begin the visual
  editor (Milestone 6) before the runtime passes Milestone 3 (the fourth-node
  test).
- Every milestone ships with:
  1. Unit, race, and fuzz tests (`task ci` green).
  2. A runnable example under `examples/`.
  3. A concise design note in `docs/design/` recording decisions and rejected
     alternatives.
- Keep `README.md`, `CHANGELOG.md`, and `AGENTS.md` aligned with the codebase.
