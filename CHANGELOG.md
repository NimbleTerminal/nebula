# Changelog

All notable changes to `nebula` and `internal/nodegraph` are documented in this file.

## [Unreleased]

### Added (2026-11-12 — Milestone 6: `ntnodegraph` Visual Editor & Nebula Studio)
- `internal/nodegraph`: `SetNodeCollapsed` edit operation (`edit.go`).
- `internal/nodegraph/editor`: MIT-licensed, extraction-clean Bubble Tea v2 visual node-graph editor (`TestEditorExtractionBoundaries`, `TestEditorRichMouseInteractions`, `TestLayeredAutoLayoutNoOverlapAndPortOrder`, `TestVectorCardTypographyAndCameraRefitRegression`, `BenchmarkEditorNodeDragVectorRaster`, `FuzzEditorInteractions`) featuring dual-mode rendering (`RenderVector` anti-aliased `rasterx` Bezier canvas with tight bounding-box tile rasterization + `ntfonts` `JetBrains Mono` typography + `KittyFormatZlib`/`PresentedMsg` backpressure on `ntpicture.Picture`, and `RenderGrid` Unicode box-drawing canvas on `ntcanvas.GraphemeGrid`), full mouse ergonomics (`MouseModeCellMotion` with 60 Hz frame-coalesced vector drag/wheel updates, clickable header toolbar pills, clickable Palette/Quick-Connect/Inspector rows + `[-][+]` numeric steppers, connected-inlet wire detach/rewire, `Shift+Drag` marquee box selection, double-click canvas/node/wire/group gestures, and a floating right-click context menu), live `PerfStats`/`PerfEvent` telemetry and `P` HUD toggle, searchable Registry Palette with one-step atomic edge splicing, Quick-Connect modal, typed Inspector, visual `Spec.Groups` (create, drag members, collapse/expand with boundary port re-pinning), configurable Sugiyama/Kahn layered auto-layout (`LayoutOptions`, `AutoLayoutOpsWith`, port-aware barycentric crossing reduction), startup viewport/cell-metric camera auto-refit, node duplication (`d`), undo/redo, and transactional host `CommitFunc` sync.
- `nebula`: `Engine.SendInput` (`engine.go`) for coordinator-serialized inlet event/value injection on running nodes.
- `studio` & `cmd/nebula`: Split-Pane Nebula Studio TUI (`studio.Model`, `nebula edit` with `--direction`, `--col-gap`, `--row-gap`, `--perf-hud`, `--perf-log`, and `--bench-drag` flags) pairing the live `ntnodegraph` visual editor with live Nebula surface previews (`surface/nthtml`, `surface/image`), clickable top-bar layout/trigger/save pills, a draggable split-pane divider (double-click to reset), hover-aware right-pane mouse wheel scrolling, runtime hot-reload telemetry, source bang triggers, and canonical YAML `Ctrl+S` saving.
- `examples/m6-editor`: runnable Nebula Studio example (`hn-studio.yaml`, interactive Split-Pane TUI when attached to a terminal and deterministic `--demo` live-rewiring walkthrough in headless runs).

### Added (2026-11-12 — Milestone 5: Hot Reload)
- `nebula`: live transactional graph hot reload via `Engine.Spec`, `Engine.Reload`, `Engine.ApplyEdits`, `ReloadReport`, and `Stats.Reloads` (`reload.go`, `engine.go`), rewiring running pipelines without restarting unaffected native Go or WASI WebAssembly nodes, preserving `SourceNode` goroutines, cold `InletState` latches, WASI linear memory, and untouched `kind: frame` mailbox slots while rolling back atomically on validation, capability, or constructor errors (`FuzzHotReload`).
- `nebula`: `WatchSpecFile` and `WatchOptions` (`watch.go`) providing bounded SHA-256 file polling across atomic editor rename-saves with single-shot error reporting that keeps the running graph alive across broken saves.
- `cmd/nebula`: `nebula run --watch` and `--watch-interval` flags for live spec reloading from disk.
- `examples/m5-hot-reload`: runnable 5-phase live hot-reload demonstration (`hn-live-patch.yaml`) splicing `transform/filter@1` + `surface/log@1`, retuning `filter.keyword`, rejecting an ungranted capability edit transactionally, and unpatching back to the full feed while keeping `source/http@1`, `wasm/neomantra.hn-typesetter@1`, and `surface/nthtml@1` running without restart.

### Added (2026-11-12 — Milestone 4: WebAssembly Hosting)
- `nebula`: `NodeHost`, `WASMCompiledModule`, `WASMInstance`, `WASMCallEnv`, `WASMModuleConfig`, and `NewWASMNodeDescriptor` (`wasm_host.go`), enabling `wasm/*` nodes in `BackendProfile()` with staged atomic outlet emission, `ErrFrameCopyForbidden` CPU `Frame` protection, lightweight `TextureHandle` pass-through, and `GOOS=js GOARCH=wasm` build compatibility (`wasm_js.go`).
- `nebula`: `ExtismNodeHost` (`wasm_extism.go`, `!js`) backed by `github.com/extism/go-sdk v1.7.1` and `github.com/tetratelabs/wazero v1.12.0`, exposing `"nebula:host/v1"` (`read_inlet`, `write_outlet`, `get_param`, `log`, `fetch_http`), SHA-256 compiled-module caching, zero ambient WASI filesystem/env/stdio, blocked `extism:host/env.http_request` bypass, 64 MiB linear-memory ceiling, per-call preemption timeouts, and `ErrFatalNode` trap/panic/OOM fault isolation.
- `internal/wasmabi` & `internal/wasmguests`: bounded binary `WireValue` / HTTP / `FrameTick` codecs (`FuzzDecodeWireValue`), zero-`unsafe` Go WASI guest PDK (`internal/wasmguests/pdk`), reproducible WASI reactor builder (`internal/tools/buildwasm`, `task wasm-guests`, `task wasm-guests-check`), and shared stdlib HN typesetter (`internal/hntypeset`).
- `nodes`: `wasm/neomantra.hn-typesetter@1` registered in `DefaultCatalog()` with byte-for-byte HTML/TTY parity against `transform/hn-typesetter@1`, plus `BenchmarkHNTypesetterNativeVsWASM` and `BenchmarkFullHNGraphWaveNativeVsWASM`.
- `examples/m4-wasm-hn`: runnable WASI-hosted Hacker News pipeline (`hn-frontpage-wasm.yaml`), structural diff verification against Milestone 2, fail-closed capability gate check, and native-vs-WASM output parity check.

### Added (2026-11-11 — Milestone 3: The Fourth-Node Test)
- `nodes`: `transform/filter@1` JSON array and story/hit envelope substring filter (hot `in` inlet, cold `keyword` inlet, nested `field` path lookup, `case_sensitive` / `invert` controls, byte-verbatim `json.RawMessage` splicing, and deterministic sorted envelope serialization) plus `FuzzFilterTransform`.
- `nodes`: `surface/image@1` frame-bound terminal raster preview surface backed by `nimbleterminal.dev/ntpicture` (`v0.2.0`), rendering `frame<rgba8>` inputs via Kitty graphics where supported with truecolor half-block (`▄`) glyph fallback (`mode: auto | kitty | glyph | halfblock | discard`) and cold `columns` resize support.
- `nebula`: `HostServices.Output()` preserves `Fd() uintptr` when wrapping `*os.File` so terminal-aware surfaces (`ntpicture`) detect interactive TTYs while keeping buffers, pipes, and redirected files non-interactive.
- `examples/m3-fourth-node`: runnable fourth-node demonstration (`hn-filtered-dual-surface.yaml` and `hn-algolia-live.yaml`) splicing `transform/filter@1` and fanning out to `surface/log@1`, `surface/nthtml@1` (TTY), and `surface/nthtml@1` (raster) -> `surface/image@1` (`ntpicture` preview) with zero modifications to `internal/nodegraph` or Nebula's routing/scheduler semantics.
- `go.mod`: pin `toolchain go1.27.4` (retaining `go 1.26.8` module minimum) to pick up the `net/http` `GO-2026-6859` standard library fix.

### Added (2026-11-10 — Milestone 2: Nebula Minimal Runtime)
- `nebula`: push-based, frame-synchronous `Engine`, `Catalog`, `NodeDescriptor`, `Clock` (`TickerClock` at default 60 Hz and deterministic `ManualClock`), immutable `Value` + edge boundary `CoerceValue`, Max/MSP hot/cold inlets (leftmost hot by default), `signal`/`frame`/`event` routing (`frame` coalescing + feedback cycle breaking), and node error/panic fault isolation.
- `nebula`: fail-closed `Policy` and per-node capability-scoped HTTP fetcher (`VerifySpecCapabilities`, redirect hostname/downgrade vetting, response size ceilings, and `ntbrowser/netpolicy`-aligned private IP / IPv6 transition SSRF blocking).
- `nodes`: native core node pack (`source/http@1`, `source/timer@1`, `transform/hn-typesetter@1`, `surface/nthtml@1` backed by `nimbleterminal.dev/nthtml` and `nttypeset`, and `surface/log@1`) plus `FuzzHNTypesetter`.
- `cmd/nebula`: `run`, `validate`, and `catalog` subcommands.
- `examples/m2-hn-runtime`: runnable Hacker News pipeline (`hn-frontpage.yaml`) from `source/http@1` through `transform/hn-typesetter@1` into `surface/nthtml@1`.

### Added (2026-11-10 — Milestone 1: Spec and Model)
- `internal/nodegraph`: declarative `Spec` v1 model (`nodes`, `edges`, `groups`, reserved `inlets`/`outlets` and `graph/` namespace for flatten-at-load subgraphs).
- `internal/nodegraph`: static port type system (`bytes`, `string`, `number`, `bool`, `json`, `table`, `document`, `frame`, `texture`, `event`, `any`, plus `<param>` specializations) and explicit conservative `CheckCompatibility` coercion table.
- `internal/nodegraph`: `Registry`, `TypeDef`, `CapabilityRule` (including `HostFromURLParam` hostname scope checks and `ntbrowser`-aligned wildcard rules), and `BackendProfile` validation with deterministic Kahn topological sorting and cycle reporting.
- `internal/nodegraph`: strict, bounded YAML and JSON parsers and diff-stable canonical encoders, embedded Draft 2020-12 JSON Schema (`SchemaV1JSON`), transactional headless editing API (`ApplyEdits`), and runtime-aware `Diff`.
- `cmd/nebula`: `fmt`, `diff`, `schema`, and `version` subcommands.
- `examples/m1-hn-spec`: runnable Hacker News spec validation, headless edit, and structural diff demonstration.
