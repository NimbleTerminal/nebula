# Nebula

**Nebula** (`nimbleterminal.dev/nebula`) is a realtime, Max/MSP-style, push-based media and agentic dataflow runtime for the NimbleTerminal platform, built on **[`ntnodegraph`](https://nimbleterminal.dev/ntnodegraph)** (`nimbleterminal.dev/ntnodegraph`).

Nebula lets humans and LLMs wire data sources, native Go / WebAssembly transforms, LLM/vision agents (`agent/*`), GPU passes, and NimbleTerminal surfaces (`ntlayout`, `nthtml`, `ntcharts`, `ntpicture`, `nt3d`) declaratively—without turning the graph specification into a programming language.

## Architecture Layers

1. **`nimbleterminal.dev/ntnodegraph`, `ntnodegraph/editor`, & `ntnodegraph/ngmcp`** — Standalone pure-Go, MIT-licensed declarative graph specification (YAML & JSON + Draft 2020-12 JSON Schema), static port type system and conservative coercion rules, node-type registry, composable flatten-at-load subgraphs (`graph/<name>@<major>`, boundary `inlets`/`outlets` + 1:1 `params` forwarding, fail-closed capability roll-up, `ExtractSubgraph` / `PromoteGroupToSubgraph`), backend-aware validator (including `BackendProfile.CycleBreakingEdge` cold-inlet predicates), structural diff engine, headless editing API, interactive Bubble Tea v2 visual node editor (`RenderVector` Kitty/half-block canvas + `RenderGrid` `ntcanvas.GraphemeGrid` mode with collapsible inline parameter drawers, live on-card preview drawers, `G` group-to-subgraph promotion, and breadcrumb `Enter`/`Backspace` component drill-down), and zero-dependency Model Context Protocol (`MCP`) authoring core (`list`, `read`, `validate`, `edit`, `component`, `catalog://ntnodegraph/library`). Contains zero scheduling, timing, or host I/O logic.
2. **`nimbleterminal.dev/ntlayout`** — Standalone pure-Go, MIT-licensed 2D CSS Grid Level 1 + Flexbox Level 1 + Block layout engine in abstract `float32` units with cumulative grid rounding (`round.ToGrid`), declarative `"ntlayout": "1"` JSON/YAML specs (`$vars` & responsive viewport breakpoints), and `term` (merged Unicode box-drawing borders), `px` (`image.Rectangle` + pixel borders), and `spatial` (3D `Plane`/`Cylinder`/`Billboard` UV + quad projection) backends.
3. **`nebula`, `nodes`, `studio`, & `mcp`** — Push-based, frame-synchronous runtime resolving `ntnodegraph` specs and composable `graph/*` component libraries (`nodes/stdlib` embedded standard library + confined `--lib <dir>` workspace libraries) against native Go, external `agent/*` node packs (such as `nebula-apps` via capability-scoped `HostServices.HTTPClient()`), sandboxed WASI WebAssembly (`Extism` / `wazero` on native targets and `JSNodeHost` / `globalThis.WebAssembly` on `js/wasm` behind `NodeHost`), and WebGPU (`ntgpuimage` / `nt3d` / `gogpu/wgpu` with deterministic CPU fallback and zero-churn texture pooling) nodes under a fail-closed capability model (`net:<host>`, `fs:<path>`, `gpu`), with multi-backend video & SRT/WebVTT subtitle ingestion (`source/video@1`, `source/subtitles@1` via `ntvideo`), PTS-locked cue cursors & `tuiffects` terminal cell overlays (`transform/cue-sync@1`, `transform/tuiffects@1`, `transform/timeline-lfo@1`, `transform/toggle@1`), 16-preset WGSL cinema & stage filter boxes (`gpu/filter@1`), first-class columnar `nebula.Table` dataflow (`transform/table@1`, `transform/aggregate@1`, WASM `TagTable` wire ABI), Max/MSP hot/cold inlets, `signal`/`frame`/`event` edges, zero-readback GPU `texture<rgba8>` chains, non-intrusive intermediate & subgraph-boundary `Engine.SetTap` outlet probing & cached replay, surgical live hot-reload rewiring across flattened subgraphs (`Engine.Reload`, `Engine.ApplyEdits`, `nebula run --watch`), `ntlayout`-powered Split-Pane Nebula Studio (`nebula edit`, `studio/shell.ntlayout.json`, `ntimgui` docked parameter inspector with node pinning, Follow-Selection Viewer tapping, A/B split-screen comparison, live drilled-in component hot-reload, `--mcp-listen`, and client-side browser Studio via `booba` + `ntwebterm`), full MCP runtime & co-editing server (`nebula mcp`, adding `run`, persistent `<root>/lib` component extraction, and live Studio `--connect`), and `surface/layout@1` / `nthtml` / `ntcharts` / `ntpicture` / `nt3d` / `surface/video@1` surface rendering.

## Quick Start

Requires Go 1.26.8+ (`go.mod` pins `toolchain go1.27.4` for builds and `govulncheck`) and [Task](https://taskfile.dev).

```sh
# Build library, bin/nebula CLI, and examples
task build

# Run the Milestone 1–15 examples (or launch interactive Nebula Studio via task studio)
task example-m1
task example-m2
task example-m3
task example-m4
task example-m5
task example-m6
task example-m7
task example-m8
task example-m9
task example-m10
task example-m11
task example-m12
task example-m13
task example-m14
task example-m15
task studio

# Build, smoke-test, and serve client-side Browser Nebula Studio (booba + ntwebterm + nested WASI)
task build-wasm-site
task test-wasm
task serve-wasm-site

# Inspect node catalog, validate, format, edit, serve MCP, or run graph specs via the CLI
./bin/nebula catalog
./bin/nebula run --cap gpu examples/m11-gpu-video/graph.yaml
./bin/nebula edit --cap gpu examples/m11-gpu-video/graph.yaml
./bin/nebula edit --cap gpu examples/m8-gpu-3d/graph.yaml
./bin/nebula edit --cap net:hacker-news.firebaseio.com examples/m6-editor/hn-studio.yaml
./bin/nebula edit --mcp-listen 127.0.0.1:9777 --cap net:hacker-news.firebaseio.com examples/m6-editor/hn-studio.yaml
./bin/nebula mcp --root . --cap net:hacker-news.firebaseio.com examples/m7-mcp/hn-mcp.yaml
./bin/nebula mcp --connect 127.0.0.1:9777
./bin/nebula validate examples/m4-wasm-hn/hn-frontpage-wasm.yaml
./bin/nebula diff examples/m2-hn-runtime/hn-frontpage.yaml examples/m4-wasm-hn/hn-frontpage-wasm.yaml
./bin/nebula run --once --cap net:hacker-news.firebaseio.com examples/m4-wasm-hn/hn-frontpage-wasm.yaml
./bin/nebula run --watch --cap net:hacker-news.firebaseio.com examples/m4-wasm-hn/hn-frontpage-wasm.yaml
./bin/nebula run --once --cap net:hn.algolia.com examples/m3-fourth-node/hn-algolia-live.yaml
./bin/nebula fmt examples/m2-hn-runtime/hn-frontpage.yaml
./bin/nebula schema

# Rebuild embedded WASI guest modules (.wasm.gz) if guest sources change
task wasm-guests

# Run the full CI gate (fmt, tidy, verify, golangci-lint, govulncheck, vet, race tests, js/wasm gate, wasm-guests-check, notices, fuzz)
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
- [x] **Milestone 2 — Nebula minimal runtime:** Native Go nodes (`source/http@1`, `source/timer@1`, `transform/hn-typesetter@1`, `surface/nthtml@1`, `surface/log@1`), hot/cold inlets, 60 Hz frame clock, `signal`/`frame`/`event` edges, fail-closed host capability & SSRF policy, Hacker News graph into `surface/nthtml` (`examples/m2-hn-runtime`, [design note](docs/design/2026-11-10-m2-nebula-minimal-runtime.md)).
- [x] **Milestone 3 — The fourth-node test:** Spliced `transform/filter@1` and fanned out to a second visual surface (`surface/image@1` backed by `ntpicture` Kitty graphics + half-block glyphs) purely via spec edits with zero scheduler/model changes (`examples/m3-fourth-node`, [design note](docs/design/2026-11-11-m3-fourth-node-test.md)).
- [x] **Milestone 4 — WASM hosting:** WASI preview 1 node execution under Extism/wazero behind `NodeHost`, `"nebula:host/v1"` host ABI, `wasm/neomantra.hn-typesetter@1` parity, fail-closed capability & sandbox enforcement, and call-overhead benchmarks (`examples/m4-wasm-hn`, [design note](docs/design/2026-11-12-m4-wasm-hosting.md)).
- [x] **Milestone 5 — Hot reload:** Live graph rewiring without restarting unaffected native or WASI nodes, transactional rollback, and `--watch` file reloading (`examples/m5-hot-reload`, [design note](docs/design/2026-11-12-m5-hot-reload.md)).
- [x] **Milestone 6 — `ntnodegraph` editor:** Dual-mode MIT visual editor (`internal/nodegraph/editor`, `RenderVector` Kitty/half-block + `RenderGrid` `GraphemeGrid`) wired live to a running Nebula instance via Split-Pane Nebula Studio (`studio`, `nebula edit`, `examples/m6-editor`, [design note](docs/design/2026-11-12-m6-nodegraph-editor.md)).
- [x] **Milestone 7 — MCP server:** MIT-licensed `ntnodegraph` authoring MCP core (`internal/nodegraph/ngmcp`: `list`, `read`, `validate`, `edit`) + Nebula runtime & live Studio co-editing MCP server (`mcp`, `nebula mcp`, `nebula edit --mcp-listen`, `examples/m7-mcp`: adds fail-closed `run` and undoable live Studio patching, [design note](docs/design/2026-11-12-m7-mcp-server.md)).
- [x] **Milestone 8 — GPU and 3D:** Pure-Go WebGPU (`ntgpuimage` / `nt3d` / `gogpu/wgpu` + deterministic CPU fallback) `GPURuntime` & `TextureBridge`, zero-readback `texture<rgba8>` rings, `gpu/compute@1`, `gpu/scene3d@1`, `gpu/filter@1`, and `surface/nt3d@1` (`examples/m8-gpu-3d`, [design note](docs/design/2026-11-12-m8-gpu-and-3d.md)).
- [x] **Milestone 9 — Browser build:** Nebula, `ntnodegraph` editor, WebGPU/3D surfaces, and nested WASI preview 1 guest hosting (`JSNodeHost`) compiled to `js/wasm` running client-side inside NT Browser (`booba` + `ntwebterm`, `examples/m9-browser`, `web/`, [design note](docs/design/2026-11-12-m9-browser-build.md)).
- [x] **Milestone 10 — Tabular dataflow & `ntcharts`:** First-class immutable columnar `nebula.Table` (`ColumnString`, `ColumnNumber`, `ColumnBool`, `ColumnTime`), WASM `TagTable` binary wire ABI & PDK, declarative `transform/table@1` & `transform/aggregate@1` nodes, and multi-family terminal + RGBA8 raster charting via `surface/ntcharts@1` (`examples/m10-charts`, Browser Studio `charts` preset, [design note](docs/design/2026-11-12-m10-tabular-and-ntcharts.md)).
- [x] **Milestone 11 — GPU video dataflow & cinema filters:** Capability-scoped `FileHost` (`fs:<path>` with symlink-escape confinement), multi-backend `source/video@1` (`ntmediabox`-sandboxed `ffmpeg`, `CGO_ENABLED=0` `libmpv` via `goffi`, browser `<video>`, pure-Go `.y4m`/`.gif`/`synth:*`), 14-preset WGSL `gpu/filter@1` (`chroma_key`, `grade`, `glitch`, `chromatic`, `pixelate`, `sharpen`, `kaleidoscope`, etc.) with zero-churn `GPURuntime` texture pooling, and broadcast `surface/video@1` (`examples/m11-gpu-video`, Browser Studio `video-fx` preset, [design note](docs/design/2026-11-13-m11-gpu-video-pipeline.md)).
- [x] **Milestone 12 — Parameter drawers, `ntimgui` dock, & intermediate outlet taps:** Collapsible inline card parameter controls (`w`/`W`) and live on-card thumbnail/value preview drawers (`o`/`O`) in MIT `internal/nodegraph/editor`, zero-overhead runtime `Engine.SetTap` & cached outlet replay (`GPURuntime.ReadTexturePreview`, `FormatValuePreview`), and Studio's `ntimgui` Parameter & Tap Dock with node pinning (`ctrl+p`), Follow-Selection Viewer tapping (`t`/`T`), and A/B split-screen comparison (`m`) (`examples/m12-inspector-tap`, [design note](docs/design/2026-11-13-m12-params-and-tap-previews.md)).
- [x] **Milestone 13 — PTS-locked subtitles, `tuiffects` cell overlays, & stage shaders:** Bounded SRT/WebVTT ingestion & `CueCursor` synchronization via `ntvideo` (`source/subtitles@1`, `transform/cue-sync@1`, optional `ntmediabox` confined worker parsing), PTS-locked `tuiffects` entrance & drift animations (`transform/tuiffects@1`, `CellOverlay`, `ntvideo.OverlayCells` preserving Kitty placeholders), `transform/timeline-lfo@1` + WGSL `swirl` & `wipe_down` stage shaders, and per-cue `transform/toggle@1` Kitty ⇄ Glyph renderer switching (`examples/m13-rick-subtitles`, Browser Studio `lyric-fx` preset, [design note](docs/design/2026-11-13-m13-subtitles-and-tuiffects.md)).
- [x] **Milestone 14 — Composable subgraphs (`graph/*`) & component libraries:** Declarative flatten-at-load subgraphs (`component_version`, single/fan-out `inlets`, `outlets`, 1:1 `params` forwarding), fail-closed capability roll-up, embedded `nodes/stdlib` (`graph/cinema-stage@1`, `graph/lyric-overlay@1`, `graph/table-rollup-chart@1`) + confined `--lib` workspace libraries, MCP `component` tool (`list`/`inspect`/`register`/`extract`) & `catalog://ntnodegraph/library`, editor Group-to-Subgraph promotion (`G`) & breadcrumb drill-down (`Enter`/`Backspace`), and surgical hot-reload across flattened boundaries (`examples/m14-subgraphs`, Browser Studio `subgraphs` preset, [design note](docs/design/2026-11-13-m14-composable-subgraphs.md)).
- [x] **Milestone 15 — `ntlayout` Studio shell & `surface/layout@1` app composition:** Declarative `"ntlayout": "1"` Grid + Flexbox Studio shell chrome (`studio/shell.ntlayout.json`, `studio/shell_layout.go`) with `$right-pane` splitter, `$dock-rows` inspector sizing, and `< 76ch` single-pane responsive collapse, plus multi-stream `surface/layout@1` (`nodes/layout_surface.go`, `FuzzLayoutSurface`) composing `string`/ANSI, `table`, `document`, `json`, and `frame<rgba8>` streams across `term` (merged box-drawing borders) and `px` (`frame<rgba8>`) backends into downstream 3D GPU scenes (`examples/m15-layout-apps`, [design note](docs/design/2026-11-15-m15-ntlayout-studio-and-surface-composition.md)).

## License

Copyright (c) 2026 Neomantra Corp. All rights reserved.

- **Nebula** is dual-licensed under `AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial` — see [LICENSE](LICENSE) and [LICENSE-COMMERCIAL.md](LICENSE-COMMERCIAL.md).
- **`nimbleterminal.dev/ntnodegraph`** and **`nimbleterminal.dev/ntlayout`** are standalone sibling modules licensed under the MIT License.
- Third-party dependency notices are recorded in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
