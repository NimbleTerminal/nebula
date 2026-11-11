# Changelog

All notable changes to `nebula` and `internal/nodegraph` are documented in this file.

## [Unreleased]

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
