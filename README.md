# Nebula

**Nebula** (`nimbleterminal.dev/nebula`) is a realtime, Max/MSP-style, push-based media dataflow runtime for the NimbleTerminal platform, built on **ntnodegraph** (`internal/nodegraph`, to be extracted as `nimbleterminal.dev/ntnodegraph`).

Nebula lets humans and LLMs wire data sources, native Go / WebAssembly transforms, GPU passes, and NimbleTerminal surfaces (`nthtml`, `ntcharts`, `ntpicture`, `nt3d`) declaratively—without turning the graph specification into a programming language.

## Architecture Layers

1. **`internal/nodegraph` (`ntnodegraph`)** — Pure-Go, MIT-licensed declarative graph specification (YAML & JSON + Draft 2020-12 JSON Schema), static port type system and conservative coercion rules, node-type registry, backend-aware validator, structural diff engine, and headless editing API. Contains zero scheduling, timing, or host I/O logic.
2. **`nebula` (Milestone 2+)** — Push-based, frame-synchronous runtime resolving `ntnodegraph` specs against native Go and wazero/Extism WebAssembly nodes under a fail-closed capability model, with live hot-reload rewiring.

## Quick Start

Requires Go 1.26.8+ and [Task](https://taskfile.dev).

```sh
# Build library, bin/nebula CLI, and examples
task build

# Run the Milestone 1 Hacker News spec validation, headless edit, and diff example
task example-m1

# Format or inspect graph specs via the CLI
./bin/nebula fmt examples/m1-hn-spec/hn-frontpage.yaml
./bin/nebula fmt --json examples/m1-hn-spec/hn-frontpage.yaml
./bin/nebula schema

# Run the full CI gate (fmt, tidy, verify, golangci-lint, govulncheck, vet, race tests, js/wasm gate, notices, fuzz)
task ci
```

## Example Specification (`v1`)

```yaml
version: 1
name: hn-frontpage
nodes:
  hn:
    type: source/http@1
    capabilities: [net:hacker-news.firebaseio.com]
    params:
      poll: 60s
      url: https://hacker-news.firebaseio.com/v0/topstories.json
    ui: {x: 40, y: 120}
  typeset:
    type: wasm/neomantra.hn-typesetter@1
    params:
      limit: 30
    ui: {x: 320, y: 120}
  view:
    type: surface/nthtml@1
    ui: {x: 600, y: 120}
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
```

## Milestone Roadmap

- [x] **Milestone 1 — Spec and model:** `internal/nodegraph` types, YAML/JSON codecs, validator, Draft 2020-12 JSON Schema, headless edit & diff API, round-trip & fuzz tests (`examples/m1-hn-spec`, [design note](docs/design/2026-11-10-m1-nodegraph-spec-and-model.md)).
- [ ] **Milestone 2 — Nebula minimal runtime:** Native Go nodes, hot/cold inlets, frame clock, `signal` & `frame` edges, Hacker News graph into `surface/nthtml`.
- [ ] **Milestone 3 — The fourth-node test:** Add an unplanned transform or second surface by editing only the spec.
- [ ] **Milestone 4 — WASM hosting:** WASI node execution under Extism/wazero behind `NodeHost`, capability enforcement, call-overhead benchmark.
- [ ] **Milestone 5 — Hot reload:** Live graph rewiring without restarting unaffected nodes.
- [ ] **Milestone 6 — `ntnodegraph` editor:** Visual vector-surface node editor emitting spec edits to a live Nebula runtime.
- [ ] **Milestone 7 — MCP server:** Agent authoring tools (`list`, `read`, `validate`, `edit`, `run`).
- [ ] **Milestone 8 — GPU and 3D:** GPU-resident `texture` edges, compute/render nodes, `surface/nt3d`.
- [ ] **Milestone 9 — Browser build:** Nebula and editor compiled to `js/wasm` running inside NT Browser.

## License

Copyright (c) 2026 Neomantra Corp. All rights reserved.

- **Nebula** is dual-licensed under `AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial` — see [LICENSE](LICENSE) and [LICENSE-COMMERCIAL.md](LICENSE-COMMERCIAL.md).
- **`internal/nodegraph`** is licensed under the MIT License — see [internal/nodegraph/LICENSE](internal/nodegraph/LICENSE).
- Third-party dependency notices are recorded in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
