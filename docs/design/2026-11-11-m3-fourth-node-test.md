# Milestone 3 Design Note — The Fourth-Node Test

**Date:** 2026-11-11  
**Packages:** `nimbleterminal.dev/nebula/nodes`, `nimbleterminal.dev/nebula/examples/m3-fourth-node`  
**Status:** Implemented & verified (`task ci`)

---

## 1. Context & Architectural Litmus Test

Milestone 3 is the architectural gate before WebAssembly hosting (Milestone 4), hot reload (Milestone 5), and the visual editor (Milestone 6):

> *Add a node that was not planned for, for example a keyword filter or a second surface, by editing only the spec. If this is painful, revisit the design before proceeding.*

To exercise both halves of that test simultaneously, Milestone 3 adds **both** an unplanned transform (`transform/filter@1`) **and** an unplanned frame-bound visual surface (`surface/image@1`), then evolves Milestone 2's 3-node Hacker News graph into a 6-node spliced and fanned-out pipeline (`source/http@1 -> transform/filter@1 -> transform/hn-typesetter@1` fanning out to `surface/log@1`, `surface/nthtml@1` TTY layout, and `surface/nthtml@1` raster -> `surface/image@1` truecolor ANSI half-blocks) purely by editing YAML.

### Outcome of the Litmus Test
- **Zero lines changed in `internal/nodegraph`** (`git diff 6ab3658 -- internal/nodegraph` is empty).
- **Zero lines changed in `nebula` core runtime** (`git diff 6ab3658 -- *.go` in root package `nebula` is empty).
- Existing type compatibility (`bytes -> json` via `CoerceJSONParse`, `frame<rgba8> -> frame` via `CompatWildcard`), Max/MSP hot/cold inlet semantics, topological multi-`FrameBound` tick ordering, `kind: frame` mailbox latching, and `StopAfterFirstRender` multi-surface settlement all worked out of the box without special cases.

---

## 2. Key Design Decisions

### 2.1 Filtering Inside `transform/filter@1` Rather Than Spec Predicates
- **Choice:** `transform/filter@1` encapsulates substring filtering inside a Go `InputNode` configured via declarative static parameters (`keyword`, `field`, `array_field`, `case_sensitive`, `invert`) and a cold `keyword` inlet (`string`) alongside its hot `in` inlet (`json`).
- **Why:** Core Principle #1 forbids expressions, predicates, jq/CEL snippets, or conditionals in `internal/nodegraph` specs. Keeping `keyword` and `field` as plain data parameters—and exposing `keyword` as a cold inlet—allows both static configuration in YAML and live upstream updates at runtime without turning the spec into a DSL.

### 2.2 Verbatim Element Preservation & Deterministic Envelope Serialization
- **Choice:** `transform/filter@1` unmarshals arrays into `[]json.RawMessage` (and envelopes into `map[string]json.RawMessage`), decodes candidate elements with `json.Decoder.UseNumber()` solely for matching, retains matched `json.RawMessage` slices verbatim, and re-serializes object envelopes with deterministically sorted keys (`marshalDeterministicObject`).
- **Why:**
  1. Unmodified story objects keep their exact numeric precision (including 64-bit integer IDs) and nested field layout without lossy `map[string]any` / `float64` round-tripping.
  2. Sorting top-level envelope keys preserves Core Principle #6 (byte-for-byte deterministic output independent of Go map iteration order), verified directly by `FuzzFilterTransform`.

### 2.3 Chained `FrameBound` Surfaces (`surface/nthtml@1` -> `surface/image@1`)
- **Choice:** `surface/image@1` is declared `FrameBound: true` with hot inlet `frame` (`nodegraph.TypeFrame`, accepting `frame<rgba8>` via `CompatWildcard`) and cold inlet `columns` (`number`). It box-filters (area-averages) RGBA8 pixels and composites premultiplied alpha over a dark `#111111` matte into truecolor ANSI Unicode lower-half-block (`▄`) terminal cells.
- **Why:**
  1. Area-average box downsampling preserves thin `nttypeset` glyph strokes and `#ff6600` banner bars that nearest-neighbor point sampling drops.
  2. Testing `raster.frame -> preview.frame` across **both** `kind: signal` (same-tick topological `FrameBound` evaluation) and `kind: frame` (1-frame mailbox latch settled on tick 2) confirms Nebula's frame scheduler composes chained visual surfaces cleanly in headless CLI and terminal environments.
  3. Zero filesystem capabilities (`fs:`) are required because preview rendering streams through `HostServices.Output()` and `NotifyRender`.

---

## 3. Rejected Alternatives

1. **Adding Filter Expressions (`where: "story.score > 100 && title ~= 'Go'"`) to Edge or Node Spec Syntax:**
   *Rejected.* Violates Core Principle #1 ("The spec is a document, never a programming language"). Complex relational or analytical predicates belong in dedicated node implementations (such as WASI transforms in Milestone 4 or DuckDB SQL nodes in Milestone 8).
2. **Writing Temporary PNG Files from `surface/image@1` by Default:**
   *Rejected.* Implicitly touching `os.Create` inside a surface node would violate fail-closed capability discipline (`fs:` grants) and break `GOOS=js GOARCH=wasm` parity. Emitting truecolor Unicode half-blocks to `HostServices.Output()` works identically across native terminals, CI buffers, and `js/wasm`.
3. **Nearest-Neighbor Pixel Sampling for Terminal Previews:**
   *Rejected.* High-DPI or 520px-wide typeset documents contain 1–2px strokes that alias severely under point sampling; integer box-averaging costs negligible CPU per 60 Hz frame and produces legible document thumbnails.
