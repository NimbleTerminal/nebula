# Milestone 3 Design Note — The Fourth-Node Test

**Date:** 2026-11-11  
**Packages:** `nimbleterminal.dev/nebula/nodes`, `nimbleterminal.dev/nebula/examples/m3-fourth-node`  
**Status:** Implemented & verified (`task ci`)

---

## 1. Context & Architectural Litmus Test

Milestone 3 is the architectural gate before WebAssembly hosting (Milestone 4), hot reload (Milestone 5), and the visual editor (Milestone 6):

> *Add a node that was not planned for, for example a keyword filter or a second surface, by editing only the spec. If this is painful, revisit the design before proceeding.*

To exercise both halves of that test simultaneously, Milestone 3 adds **both** an unplanned transform (`transform/filter@1`) **and** an unplanned frame-bound visual surface (`surface/image@1` backed by `nimbleterminal.dev/ntpicture v0.2.0`), then evolves Milestone 2's 3-node Hacker News graph into a 6-node spliced and fanned-out pipeline (`source/http@1 -> transform/filter@1 -> transform/hn-typesetter@1` fanning out to `surface/log@1`, `surface/nthtml@1` TTY layout, and `surface/nthtml@1` raster -> `surface/image@1` Kitty / truecolor half-block preview) purely by editing YAML.

### Outcome of the Litmus Test
- **Zero lines changed in `internal/nodegraph`** (`git diff 6ab3658 -- internal/nodegraph` is empty).
- **Zero scheduler, routing, or type-system changes in `nebula`** (the only touchpoint in `engine.go` is `fdSyncWriter` preserving `Fd() uintptr` on `HostServices.Output()` when wrapping `*os.File` so terminal-aware surfaces recognize interactive TTYs).
- Existing type compatibility (`bytes -> json` via `CoerceJSONParse`, `frame<rgba8> -> frame` via `CompatWildcard`), Max/MSP hot/cold inlet semantics, topological multi-`FrameBound` tick ordering, `kind: frame` mailbox latching, and `StopAfterFirstRender` multi-surface settlement all worked out of the box without special cases.

---

## 2. Key Design Decisions

### 2.1 Filtering Inside `transform/filter@1` Rather Than Spec Predicates
- **Choice:** `transform/filter@1` encapsulates substring filtering inside a Go `InputNode` configured via declarative static parameters (`keyword`, `field`, `array_field`, `case_sensitive`, `invert`) and a cold `keyword` inlet (`string`) alongside its hot `in` inlet (`json`).
- **Why:** Core Principle #1 forbids expressions, predicates, jq/CEL snippets, or conditionals in `internal/nodegraph` specs. Keeping `keyword` and `field` as plain data parameters—and exposing `keyword` as a cold inlet—allows both static configuration in YAML and live upstream updates at runtime without turning the spec into a DSL.

### 2.2 Verbatim Element Preservation & Deterministic Envelope Serialization
- **Choice:** `transform/filter@1` unmarshals arrays into `[]json.RawMessage` (and envelopes into `map[string]json.RawMessage`), decodes candidate elements with `json.Decoder.UseNumber()` solely for matching, splices matched `json.RawMessage` slices byte-for-byte verbatim (`spliceRawArray`), and re-serializes object envelopes with deterministically sorted keys and raw sibling value splicing (`marshalDeterministicObject`).
- **Why:**
  1. Unmodified story objects keep their exact byte representation—including `> 2^53` integer IDs, internal whitespace, `\u` escapes, unescaped `<`, and nested field ordering—under both Go 1.26 (`encoding/json` v1) and Go 1.27 (`jsonv2`).
  2. Sorting top-level envelope keys preserves Core Principle #6 (byte-for-byte deterministic output independent of Go map iteration order), verified directly by `FuzzFilterTransform`.

### 2.3 Chained `FrameBound` Surfaces (`surface/nthtml@1` -> `surface/image@1` via `ntpicture`)
- **Choice:** `surface/image@1` is declared `FrameBound: true` with hot inlet `frame` (`nodegraph.TypeFrame`, accepting `frame<rgba8>` via `CompatWildcard`) and cold inlet `columns` (`number`). It delegates rendering to `nimbleterminal.dev/ntpicture v0.2.0` (`Render` for interactive TTY writers and `Print` into a non-TTY buffer otherwise) with `MaxWidth: columns, MaxHeight: max_rows, Fit: FitContain`, supporting `mode` values `auto` (Kitty graphics where supported, colored half-block glyphs elsewhere), `kitty`, `glyph` / `halfblock`, and `discard`.
- **Why:**
  1. Reusing `ntpicture`'s non-Bubble-Tea `Render` / `Print` API gives Nebula CLI runs crisp native Kitty graphics in Ghostty, Kitty, WezTerm, and tmux passthrough while falling back cleanly to aspect-accurate half-block glyphs elsewhere—without duplicating image resampling or terminal probing logic in Nebula.
  2. Routing non-terminal writers (`bytes.Buffer`, pipes, redirected files, `js/wasm`) through `ntpicture.Print` avoids opening `/dev/tty` during headless runs and unit tests, guaranteeing deterministic `8x16` cell geometry.
  3. Testing `raster.frame -> preview.frame` across **both** `kind: signal` (same-tick topological `FrameBound` evaluation) and `kind: frame` (1-frame mailbox latch settled on tick 2) under `ManualClock` confirms Nebula's frame scheduler composes chained visual surfaces cleanly.
  4. Zero filesystem capabilities (`fs:`) are required because preview rendering streams through `HostServices.Output()` and `NotifyRender`.

---

## 3. Rejected Alternatives

1. **Adding Filter Expressions (`where: "story.score > 100 && title ~= 'Go'"`) to Edge or Node Spec Syntax:**
   *Rejected.* Violates Core Principle #1 ("The spec is a document, never a programming language"). Complex relational or analytical predicates belong in dedicated node implementations (such as WASI transforms in Milestone 4 or DuckDB SQL nodes in Milestone 8).
2. **Writing Temporary PNG Files from `surface/image@1` by Default:**
   *Rejected.* Implicitly touching `os.Create` inside a surface node would violate fail-closed capability discipline (`fs:` grants) and break `GOOS=js GOARCH=wasm` parity. Streaming Kitty APC or truecolor Unicode half-blocks to `HostServices.Output()` works across native terminals, CI buffers, and `js/wasm`.
3. **Maintaining a Bespoke Half-Block / Kitty Encoder Inside `nebula/nodes`:**
   *Rejected.* `nimbleterminal.dev/ntpicture v0.2.0` already owns terminal capability probing, tmux passthrough, Kitty image IDs, cell-aspect glyph resampling, and `MaxWidth` / `MaxHeight` bounding boxes across the NimbleTerminal ecosystem.
