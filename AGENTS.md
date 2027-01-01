# AGENTS.md

Project rules and architectural invariants for agents and humans working on
`nebula` (`nimbleterminal.dev/nebula`) and its sibling specification and layout
libraries `ntnodegraph` (`nimbleterminal.dev/ntnodegraph` in `../ntnodegraph`)
and `ntlayout` (`nimbleterminal.dev/ntlayout` in `../ntlayout`).

## Core Principles

1. **The spec is a document, never a programming language.**
   `ntnodegraph` specs declare topology (`nodes`, `edges`), static `params`,
   host `capabilities`, optional subgraph boundary ports/params (`inlets`,
   `outlets`, `params`), and editor-only `ui` / `groups` metadata; `ntlayout`
   specs declare 2D box geometry (`grid`, `flex`, `block`), static `$vars`, and
   viewport `breakpoints`. Never add loops, conditionals, expressions,
   interpolation, or scripting to either spec. Push all computation into Go or
   WebAssembly node implementations.
2. **Strict unidirectional dependency.**
   `nimbleterminal.dev/ntnodegraph` (`../ntnodegraph`) and
   `nimbleterminal.dev/ntlayout` (`../ntlayout`) know nothing about Nebula,
   clocks, schedulers, push-vs-pull semantics, or host I/O (`os`, `net`,
   `net/http`, `syscall`, `plugin`, `unsafe`). Nebula depends on `ntnodegraph`
   and `ntlayout`, never the reverse.
3. **Licensing boundaries.**
   - Nebula runtime, CLI, and examples are dual-licensed:
     `AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial`
     (`Copyright (c) 2026 Neomantra Corp. All rights reserved.`).
   - `nimbleterminal.dev/ntnodegraph` (`../ntnodegraph`) and
     `nimbleterminal.dev/ntlayout` (`../ntlayout`) are MIT-licensed.
   - Run `task notices` whenever dependencies linked by `./cmd/nebula` change;
     `task check` verifies `THIRD_PARTY_NOTICES.md` is up to date.
4. **Fail-closed capabilities and bounded inputs.**
   Capabilities are declared in the spec and granted or denied by the host
   before execution. Zero-value policies grant nothing. Outbound HTTP calls
   (both `HostServices.FetchHTTP` and `HostServices.HTTPClient()`) and
   filesystem reads (`HostServices.FS()`) are strictly isolated per node and
   fail closed on ungranted hosts/paths, redirects, or blocked private IPs.
5. **WASM & CGO discipline.**
   Core `nebula` and `ntnodegraph` build and test with `GOWORK=off` and
   `CGO_ENABLED=0`, and must pass the `GOOS=js GOARCH=wasm` compile and Node
   execution gates (`task wasm`, `task test-wasm`) at every milestone. Never
   use Go's `plugin` package. Any CGO-backed optional node pack (such as native
   DuckDB or `ds4go`) must live behind an explicit build tag or nested
   submodule so default and `js/wasm` builds stay pure Go.
6. **Deterministic iteration and diff-stable output.**
   Never rely on Go map iteration order in serialization, validation error
   reporting, topological sorting, or diffing. Canonical YAML and JSON outputs
   must remain byte-for-byte deterministic so version control and LLM edits
   produce minimal diffs.

## Milestone Workflow

- Every milestone and major architectural change ships with:
  1. Unit, race, and fuzz tests (`task ci` green).
  2. A runnable example under `examples/` (where applicable).
  3. A concise design note in `docs/design/` recording decisions and rejected
     alternatives.
- Keep `README.md`, `CHANGELOG.md`, and `AGENTS.md` aligned with the codebase.

## Releases

- Give `CHANGELOG.md` a section for the version, `## vX.Y.Z (YYYY-MM-DD)`, and
  run `task ci`. The tag is the whole release, and a pushed tag never moves.
- Depend on released tags of the NimbleTerminal modules. Keep the `wgpu` and
  `ultraviolet` `replace` lines on the forks that the pinned `nt3d` uses, and
  the copies in `README.md` in step with `go.mod`.
- Don't commit, push, tag or release unless asked.
