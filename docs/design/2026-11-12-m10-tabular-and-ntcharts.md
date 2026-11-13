# Milestone 10 Design Note — Tabular Dataflow & `surface/ntcharts@1`

- **Date:** 2026-11-12
- **Packages:** `nimbleterminal.dev/nebula`, `nimbleterminal.dev/nebula/internal/wasmabi`, `nimbleterminal.dev/nebula/internal/wasmguests/pdk`, `nimbleterminal.dev/nebula/mcp`, `nimbleterminal.dev/nebula/nodes`, `nimbleterminal.dev/nebula/studio`, `nimbleterminal.dev/nebula/examples/m10-charts`, `nimbleterminal.dev/nebula/examples/m9-browser`
- **Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goal

`internal/nodegraph` has reserved `BaseTable = "table"` (`TypeTable`) since Milestone 1, and `README.md` lists `ntcharts` among Nebula's target NimbleTerminal surfaces alongside `nthtml`, `ntpicture`, and `nt3d`. Milestone 10 activates first-class columnar tabular dataflow across native Go, WASI WebAssembly, MCP `run`, and browser/terminal Studio, paired with multi-family terminal and RGBA8 raster charting via `surface/ntcharts@1` (`github.com/NimbleMarkets/ntcharts/v2 v2.9.0`).

### Outcome Summary
- **Immutable Columnar `nebula.Table` (`table.go`, `value.go`)**: Four typed column vectors (`ColumnString`, `ColumnNumber`, `ColumnBool`, `ColumnTime` UTC epoch milliseconds) with explicit per-cell null bitmaps, defensive deep-copy construction, bounded dimensions (`MaxTableColumns = 256`, `MaxTableRows = 100,000`, `MaxTableCells = 1,000,000`, `MaxTableBytes = 16 MiB`), deterministic CSV/TSV & lexical-order JSON ingestion, and pure projection/slicing/stable-sort helpers. Zero changes were required in `internal/nodegraph`.
- **Canonical WASM `TagTable` Wire ABI & MCP Port Injection (`internal/wasmabi/wire.go`, `wasm_host.go`, `internal/wasmguests/pdk`, `mcp/server.go`)**: Extends `WireValue` with `TagTable = 9` using packed LSB-first null bitmaps and compact non-null value streams (`O(rows/8)` null overhead), verified end-to-end across native `ExtismNodeHost` and browser `JSNodeHost` (`TestWASMTablePassthroughRoundTrip`, `FuzzDecodeWireValue`), plus `table` port injection in `nebula mcp` `run`.
- **Declarative Tabular Nodes (`nodes/table_nodes.go`)**: `transform/table@1` (CSV/TSV/JSON/table ingestion, envelope `field` extraction, column projection, bounded `offset`/`limit` windowing) and `transform/aggregate@1` (`count`, `sum`, `avg`, `min`, `max`, `first`, `last` grouping with deterministic tie-breaking) with zero query expressions or scripting in the graph spec.
- **Multi-Family `surface/ntcharts@1` (`nodes/ntcharts_surface.go`, `nodes/ntcharts_raster.go`)**: Renders `auto`, `bar` (vertical, horizontal, stacked, categorical bar+line combo), `line`, `timeseries`, `ohlc` (Braille/block candlesticks + synchronized volume subplot), `heatmap` (dense matrix & sparse `(x, y, z)` triples), `scatter`, `sparkline`, and rolling `streamline` charts from `table`, `json`, or scalar `number` streams in both `tty` (styled ANSI cells) and `raster` (`frame<rgba8>` sub-cell renderer for `surface/image@1`, Studio Kitty graphics, and `gpu/scene3d@1` 3D texture projection).
- **Runnable Example & Browser Studio Preset (`examples/m10-charts`, `examples/m9-browser`)**: Ships a 6-step `m10-charts` walkthrough (including live `ohlc_raster.frame -> market_cube.albedo` 3D candlestick cube projection and hot-reload orientation switching) plus the interactive `charts` preset (`?preset=charts`) in Browser Nebula Studio.

---

## 2. Key Design Decisions

### 2.1 Typed Columnar `nebula.Table` with Explicit Null Bitmaps and Strict Bounds
- **Choice:** Represent `Table` as an immutable slice of `Column` descriptors (`Name`, `Kind`, typed backing slice, and `[]bool` null mask) validated at `NewTable` construction time against row/column/cell/byte caps and finite-float checks (`NaN`/`±Inf` rejected).
- **Why:**
  1. **Zero-mutation fan-out safety:** Multiple downstream chart and aggregation nodes can read the same `*nebula.Table` concurrently across goroutines without copying or locking.
  2. **Deterministic JSON schema discovery:** `ParseTableJSON` scans object keys across rows in sorted lexical order when no explicit column order is supplied, obeying `AGENTS.md` Principle 6 (never rely on Go map iteration order).
  3. **Explicit conversion boundary:** Preserves `internal/nodegraph`'s rule that `json` and `table` do **not** implicitly coerce on edges; graphs splice `transform/table@1` explicitly so parsing format, envelope path, and row caps remain visible in the topology.

### 2.2 Compact `TagTable` Binary Wire Codec (`internal/wasmabi`)
- **Choice:** Encode `WireTable` on `"nebula:host/v1"` (`TagTable = 9`) as `(name, row_count, column_count)` followed per column by `(col_name, kind, packed_null_bitmap, non_null_values)` with strict trailing-bit and byte-ceiling validation.
- **Why:**
  1. **Compact sparse columns:** Null cells consume 1 bit rather than dummy sentinel payloads, and non-null `number`/`time` values stream as contiguous little-endian 64-bit scalars without JSON formatting/parsing overhead across WASI boundaries.
  2. **Canonical fuzz-hardened decoding:** Rejecting non-zero padding bits in the final null-bitmap byte and unknown `WireColumnKind` values keeps `EncodeWireValue`/`DecodeWireValue` canonical under `FuzzDecodeWireValue`.

### 2.3 Declarative Fixed-Enum Tabular Transforms (`transform/table@1`, `transform/aggregate@1`)
- **Choice:** Expose fixed typed parameters (`format`, `field`, `columns`, `limit`, `offset` on `transform/table@1`; `group_by`, `value`, `op` enum, `as`, `sort_desc`, `limit` on `transform/aggregate@1`) rather than filter formulas, SQL strings, or column expressions.
- **Why:** Strictly upholds `AGENTS.md` Principle 1 (*"The spec is a document, never a programming language"*). Complex custom analytics belong in Go or WASI guest nodes (`nebula:host/v1` `TagTable`), while common structural ingestion and group-by reductions stay declarative, inspectable in the Studio Inspector, and trivial for LLMs to patch via MCP.

### 2.4 Pure-Go Sub-Cell ANSI-to-RGBA8 Chart Rasterizer (`nodes/ntcharts_raster.go`)
- **Choice:** Build `surface/ntcharts@1` directly on `ntcharts/v2/spec` (`Build` + `Render`) and `ntcharts/v2/streamlinechart`, and implement `mode: raster` in pure Go (`renderANSIChartToRGBA`):
  - Parse ANSI CSI SGR truecolor/256-color/16-color attributes per grapheme cell.
  - Render block elements (`█`, `▄`, `▀`, `▏`..`▉`, `▁`..`▇`), Braille patterns (`U+2800..U+28FF` 2×4 sub-pixel dots), and box-drawing/candlestick wick glyphs (`│`, `─`, `┼`, `╭`..`╯`, etc.) as crisp pixel-exact vector geometry.
  - Render text labels and titles via `ntfonts` embedded `JetBrains Mono` (`golang.org/x/image/font/opentype`) guarded by a mutex (`chartFontMu`) since `opentype.Face` is not goroutine-safe.
- **Why:**
  1. **100% visual fidelity across `tty` and `raster`:** Every `ntcharts/v2` chart family—including OHLC candlesticks with volume subplots, stacked bars, dual-axis combos, heatmaps, and streamlines—produces identical layout and palette colors in terminal cells and RGBA8 frames (`frame<rgba8>` -> Kitty graphics or `gpu/scene3d@1` textures).
  2. **Zero extra font/charting dependency bloat & `js/wasm` purity:** Avoids pulling external PNG/SVG chart libraries (`ntcharts/v2/chartpicture` / `go-analyze/charts` / deprecated `golang/freetype`), keeping `CGO_ENABLED=0` and `GOOS=js GOARCH=wasm` builds lean and deterministic.

---

## 3. Rejected Alternatives

1. **Implicit `json <-> table` Coercion in `internal/nodegraph`:**
   *Rejected.* Implicitly guessing whether arbitrary JSON is row-oriented, columnar, or wrapped in an API envelope (`{"stories": [...]}`) hides failure modes and violates `internal/nodegraph`'s conservative coercion table (`types_test.go`). Explicit `transform/table@1` nodes make schema extraction and row limits visible on the canvas.
2. **SQL or Expression Strings in `transform/aggregate@1`:**
   *Rejected.* Embedding `SELECT author, SUM(score) ...` or `expr: "score * 2"` inside node params turns YAML specs into an unvalidated query language (`AGENTS.md` Principle 1). Native Go or sandboxed WASI nodes handle arbitrary custom relational logic cleanly via `TagTable`.
3. **Importing `ntcharts/v2/chartpicture` for `mode: raster`:**
   *Rejected.* `chartpicture` delegates to `github.com/go-analyze/charts` and `github.com/golang/freetype`, adding heavy transitive dependencies while supporting fewer chart types than `ntcharts/v2/spec` (missing heatmaps, streamlines, and sub-cell Braille candlesticks). Reusing `ntfonts` `JetBrains Mono` (already linked by `internal/nodegraph/editor`) + geometric Braille/block sub-cell rasterization covers every `ntcharts` family in ~350 lines of pure Go.
