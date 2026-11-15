# Milestone 15 Design Note — `ntlayout` Studio Shell & `surface/layout@1` App Composition

**Date:** 2026-11-15  
**Packages:** `studio`, `nodes`, `examples/m15-layout-apps` (integrating standalone MIT-licensed `nimbleterminal.dev/ntlayout`)

## Goals

Adopt the standalone, pure-Go 2D layout engine **`nimbleterminal.dev/ntlayout`** (CSS Grid Level 1 + Flexbox Level 1 + Block in abstract `float32` units with cumulative grid rounding, declarative `"ntlayout": "1"` JSON/YAML specs, and `term`/`px`/`spatial` backends) across two layers of Nebula:

1. **Nebula Studio shell chrome (`studio`):** Replace hand-rolled pane, splitter, and dock coordinate arithmetic with an embedded declarative `"ntlayout": "1"` specification while preserving 100% visual, mouse hit-testing, and Kitty graphics (`U+10EEEE`) parity.
2. **User-authored multi-surface Nebula apps (`surface/layout@1`):** Let graphs compose heterogeneous upstream dataflow streams (`string`/ANSI, `table`, `document`, `json`, `frame<rgba8>`) into responsive CSS Grid & Flexbox application layouts across both terminal cells (`rendered`) and RGBA8 pixel canvases (`frame`), including feeding solved 2D app canvases directly onto 3D GPU scene geometry.

## Key Design Decisions

### 1. Strict Separation Between `ntnodegraph`, `ntlayout`, and `nebula`

- **Two orthogonal declarative documents, zero scripting (`AGENTS.md` Principles 1 & 2):** `ntnodegraph` declares *dataflow topology* (`nodes`, `edges`, `capabilities`, `inlets`/`outlets`/`params`), while `ntlayout` declares *2D spatial box geometry* (`grid`, `flex`, `block`, `vars`, `breakpoints`). Neither library imports the other or `nebula`, and neither permits loops, conditionals, expressions, or string interpolation.
- **MIT sibling dependency (`AGENTS.md` Principle 3):** `nimbleterminal.dev/ntlayout` (`../ntlayout`) is MIT-licensed, `CGO_ENABLED=0`, and `GOOS=js GOARCH=wasm`-clean, matching `nimbleterminal.dev/ntnodegraph`.

### 2. Declarative Nebula Studio Shell (`studio/shell.ntlayout.json` & `studio/shell_layout.go`)

- **Single source of truth for shell geometry:** `studio/shell.ntlayout.json` models Studio's outer CSS Grid (`1row` `topbar`, `1fr` `body`, `1row` `footer`) and inner Flexbox row (`1fr` `editor`, `1ch` `splitter`, `$right-pane` `right-pane`) containing the vertical Flex stack (`1row` `viewer-header`, `1fr` `viewer-content`, `$dock-rows` `dock`).
- **Runtime `$vars` & `< 76ch` responsive breakpoints:** Dragging or double-clicking the vertical divider updates `$right-pane` (`clampSplitRatio`), toggling the `ntimgui` Parameter & Tap Dock updates `$dock-rows` and `$min-content-rows`, and `max-width: 75ch` breakpoints automatically collapse the split view into a single pane on narrow terminals (with `LayoutOutputFull` explicitly revealing `right-pane` while keeping `editor` and `splitter` `display: none`).
- **Zero-seam cumulative rounding & Kitty placeholder safety:** `term.Solve` snaps adjacent float32 tracks via cumulative rounding (`round.ToGrid(..., 1)`), guaranteeing `editor.W + splitter.W + rightPane.W == cols` with zero 1-cell gaps or overlaps, and `studio.Model` derives `editor.SetSize`, `surfacePic` cell bounds, `dockScreenBounds()`, and mouse hit-testing (`topbar`, `splitter`, `viewer-content`, `editor`) from the same cached `term.CellLayout`.

### 3. Multi-Stream `surface/layout@1` Node (`nodes/layout_surface.go`)

- **Static `TypeDef` ports with semantic `slot_map` aliasing:** Rather than inventing dynamic port schemas in `ntnodegraph`, `surface/layout@1` declares eight typed-any hot slot inlets (`slot_a`..`slot_h`), a hot `panels` (`json` map of `<slotID> -> content`) inlet, and three cold control inlets (`columns`, `rows`, `vars`). `params.slot_map` (JSON object or `slot_a=header,slot_b=chart` pairs) maps static graph ports onto semantic `"ntlayout": "1"` box IDs.
- **Explicit multi-inlet hotness (`NodeDescriptor.InletHot`):** Under Nebula's Max/MSP rule, only `Inlets[0]` is hot by default. `LayoutSurfaceDescriptor()` marks `slot_a`..`slot_h` and `panels` hot (`FrameBound: true`) so an update on any upstream stream schedules a coalesced 60 Hz frame evaluation, while `columns`, `rows`, and `vars` remain cold state latches.
- **Non-destructive per-frame unit scaling:** `spec.EvaluateBreakpoints` rebuilds each node's active `ntlayout.Style` from `ArenaTree.BaseStyle`, re-applies `$vars`, and patches matching breakpoints. `surface/layout@1` keeps `BaseStyle` unscaled and scales only active styles (`scaleActiveTreeForTerm` / `scaleActiveTreeForPx`, defaulting to `1ch = 10px`, `1row = 20px`) immediately after `EvaluateBreakpoints`, preventing cumulative scaling drift across frames or `$vars` updates.
- **Fail-closed spec & unit validation (`FuzzLayoutSurface`):** `surface/layout@1` enforces `spec.DefaultLimits` (64 KiB spec ceiling, 1,024 nodes, depth 32, YAML anchors/aliases rejected), rejects undeclared runtime `vars` keys, and fails closed on 3D `m` (meter) lengths when solving 2D `term`/`px` surfaces.
- **Dual `term` + `px` composition into 3D GPU scenes (`examples/m15-layout-apps`):** `backend: term | px | both` emits merged-border ANSI compositions (`ntlayout/term.RenderBorders` + Lip Gloss v2 slot clipping, `nebula.Table` summaries, `nthtml` TTY blocks, and `▄` half-block raster fallbacks) on `rendered` alongside crisp RGBA8 frames (`ntlayout/px` borders + `nttypeset`, `nthtml/typeset`, and aspect-fitted `frame<rgba8>` chart blits) on `frame`, which wire directly into `gpu/scene3d@1` (`albedo`) -> `surface/nt3d@1`.

## Rejected Alternatives

1. **Embedding layout rules or CSS Grid properties inside `ntnodegraph` `Spec.UI` or `Spec.Groups`:**
   - *Rejected*: `Spec.UI` and `Spec.Groups` are graph-editor canvas annotations, not application surface layout primitives. Keeping `"ntlayout": "1"` inside `surface/layout@1`'s `layout` parameter (and `studio/shell.ntlayout.json`) preserves clean module boundaries.
2. **Allowing dynamic arbitrary inlet names on `surface/layout@1` based on `params.layout`:**
   - *Rejected*: Breaks static `TypeDef` port validation in `ntnodegraph` and requires parsing node parameters before schema validation. Eight hot `slot_a`..`slot_h` inlets plus `slot_map` and `panels` cover both typed point-to-point wiring and dynamic multi-panel dictionaries cleanly.
3. **Mutating `ArenaTree.BaseStyle` during `ch`/`row`/`px` unit conversion:**
   - *Rejected*: `EvaluateBreakpoints` restores from `BaseStyle` on every solve and re-resolves `$vars` afterward; scaling `BaseStyle` either misses `$vars`/breakpoint patches or double-scales dimensions across evaluations.
