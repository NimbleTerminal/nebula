# Milestone 6 Design Note — `ntnodegraph` Visual Editor & Nebula Studio

**Date:** 2026-11-12  
**Packages:** `nimbleterminal.dev/nebula/internal/nodegraph/editor` (MIT), `nimbleterminal.dev/nebula/studio`, `nimbleterminal.dev/nebula/cmd/nebula`, `nimbleterminal.dev/nebula/examples/m6-editor`  
**Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goal

Milestone 6 delivers the interactive visual node-graph editor on the NimbleTerminal surface, populated dynamically from `nodegraph.Registry`, emitting canonical declarative spec edits, and wired live to a running Nebula instance:

> *Visual editor on the NimbleTerminal surface, palette from the registry, emitting spec edits. Connect it to a running Nebula instance so edits apply live.*

### Outcome Summary
- **Extraction-clean MIT editor (`internal/nodegraph/editor`)**: Reusable Bubble Tea v2 `editor.Model` operating strictly on `nodegraph.Spec`, `nodegraph.Registry`, `nodegraph.BackendProfile`, and `nodegraph.EditOp`, with **zero Nebula runtime or host I/O imports** (enforced by `TestEditorExtractionBoundaries` and `GOOS=js GOARCH=wasm`).
- **Dual-mode NimbleTerminal canvas**:
  1. **Vector mode (`RenderVector`, default)**: Anti-aliased rounded node cards, translucent group boxes, cased cubic Bezier wires with directional midpoint chevrons and edge-kind dash patterns (`signal` solid, `frame` dashed, `event` dotted), OpenType typography (`ntfonts.Embedded` `JetBrains Mono`), and continuous zoom/pan, rendered through `ntpicture.Picture` (`AutoMode: true, StableID: true`) for pixel-resolution Kitty graphics with automatic half-block glyph fallback.
  2. **Grid mode (`RenderGrid`, toggleable at runtime via `v`)**: Crisp `ntcanvas.GraphemeGrid` Unicode box-drawing cards (`╭─╮` / `┏━┓`), colored port sockets (`●`/`○`/`◉`), and orthogonal Manhattan + Wu-AA wires for zero-bandwidth SSH/tmux sessions.
- **Split-Pane Nebula Studio (`studio` + `nebula edit` + `examples/m6-editor`)**: Places the live visual Node Editor + searchable Registry Palette + typed Inspector on the left alongside a live Nebula Surface Output + Hot-Reload/Diagnostics pane on the right, applying edits live via `Engine.Reload` without restarting unaffected native or WASI nodes.

---

## 2. Key Design Decisions

### 2.1 Extraction Boundary & `CommitFunc` Seam
- **Choice:** Split Milestone 6 cleanly across two packages:
  1. `internal/nodegraph/editor` (`SPDX-License-Identifier: MIT`): pure spec/registry visual editor accepting an optional `Commit func(next *nodegraph.Spec, diff nodegraph.SpecDiff) error`.
  2. `studio` (dual-licensed AGPL/Commercial): owns `*nebula.Engine`, bridges `Commit` -> `eng.Reload(runCtx, next)`, routes live `FrameRenderEvent` and `Diagnostic` streams into the right-hand preview pane, pulses source triggers via `Engine.SendInput`, and persists canonical YAML via `Ctrl+S`.
- **Why:** Preserves Principle 2 (`internal/nodegraph` knows nothing about Nebula, clocks, schedulers, or host I/O) so `ntnodegraph/editor` extracts alongside `ntnodegraph` as a standalone MIT-licensed Bubble Tea component for any Go host. If `CommitFunc` returns an error (for example `nebula.ErrCapabilityDenied` when adding an ungranted capability in the Inspector), `editor.Model` rolls back the edit transactionally while keeping both the editor and the running host consistent.

### 2.2 Unified World-Space `Scene`, `Camera`, and Dual-Mode Hit Testing
- **Choice:** `BuildScene` computes a deterministic world-space `Scene` (`Nodes`, `Ports`, `Wires`, `Groups`, `Bounds`) once per spec/selection change, independent of render mode:
  - In `RenderVector`, `Camera.WorldToScreen` maps world coordinates directly to sub-pixel `rasterx` paths at exact terminal pixel dimensions (`ntpicture.CellPixelSize`, defaulting to `10x20` px/cell when unknown).
  - In `RenderGrid`, `Camera.WorldToGrid` / `Camera.GridToWorld` maps the exact same `NodeUI{X, Y}` world coordinates onto terminal cell coordinates (`10x20` world units per cell at `Zoom = 1.0`).
  - `HitTestScaled` scales port and Bezier wire hit radii inversely with zoom (and to cell-height granularity in Grid mode) using priority order: `HitPort -> HitNode / HitNodeCollapse -> HitWire -> HitGroup / HitGroupToggle -> HitCanvas`.
- **Why:** Toggling `v` between Vector and Grid modes preserves exact node positions, camera pan/zoom framing, selection state, mouse drag-wiring, and deterministic `ui: {x, y}` coordinates in YAML—eliminating dual layout engines or coordinate drift.

### 2.3 Split-Pane Kitty Composition & Scene-Rendered Overlays
- **Choice:** Share a single `*ntpicture.TerminalSession` across the left-pane Vector Canvas `ntpicture.Picture` and right-pane Live Surface `ntpicture.Picture`, each configured with `AutoMode: true, StableID: true`, use `tea.MouseModeCellMotion` with 60 Hz frame-coalesced vector drag/wheel updates (`scheduleVectorRefresh`), and render floating canvas overlays (`Scene.Marquee` and `Scene.ContextMenu`) directly inside `RenderSceneVector` and `RenderSceneGrid` rather than splicing ASCII text popups over the canvas string.
- **Why:** `ntpicture` emits Kitty graphics placements using row-by-row `U+10EEEE` Unicode placeholder + diacritic grids (`cols x rows`). Splicing TUI popup characters on top of a Kitty placeholder row would corrupt the placement diacritics; rendering `ContextMenuOverlay` (aligned cell-for-cell via `ContextMenuOverlay.CellBounds`) and `Marquee` inside both `RenderSceneVector` and `RenderSceneGrid` delivers crisp vector cards in Kitty mode, box-drawing popups in Grid mode, and identical terminal cell hit-testing (`ItemAt`). Alongside clickable Editor/Studio toolbars, clickable Palette/Quick-Connect/Inspector rows (`[-][+]` numeric steppers), connected-inlet wire unplug/rewire, `Shift+Drag` marquee multi-select, stationary double-click gestures, and a draggable Studio split divider, the entire patching workflow can be driven fluently by mouse or keyboard.

### 2.4 Draft State vs. Immediate Rejection in a Live Dataflow Patcher
- **Choice:** When validating an edit in `editor.Model`:
  - **Hard structural/type errors** (`IssueTypeMismatch`, `IssueCycleDetected`, `IssueInvalidParam`, `IssueUnknownNodeType`, `IssueUnsupportedEdgeKind`, or host `CommitFunc` errors like `ErrCapabilityDenied`) are **rejected immediately** with an inline error banner; the invalid wire or parameter never enters the spec.
  - **Incomplete draft wiring** (`IssueMissingRequiredInlet`, `IssueMissingRequiredParam`) is **accepted onto the canvas in `[DRAFT]` state** (`LiveSynced() == false`): the user can spawn `transform/filter@1` or `surface/nthtml@1` from the Palette (`a`) before its required inlets are wired, while the running Nebula Engine continues executing `CommittedSpec` uninterrupted. The instant the required inlet is connected, validation clears and `CommitFunc` hot-reloads the live engine automatically.
  - **One-step atomic splice (`Shift+Enter` in Palette / `SpliceNodeOnSelectedEdge`)**: Selecting an existing wire (e.g. `hn.body -> typeset.json`) and splicing `transform/filter@1` disconnects the old wire, inserts the new node at the wire midpoint, and connects both compatible ports in a single `ApplyEdits` batch so `LiveSynced()` stays `true` throughout.
- **Why:** Pure batch validators treat unconnected required inlets as errors, whereas interactive patching naturally adds a node first and wires its ports second. Separating *incomplete draft state* from *illegal graph topology* gives Max/MSP ergonomics without ever feeding an incomplete spec to `Engine.Reload`.

### 2.5 Live Source Re-Triggering (`Engine.SendInput`)
- **Choice:** Added coordinator-serialized `Engine.SendInput(ctx, nodeID, inlet, val)` alongside `Engine.Inject`, and wired `studio.Model.TriggerSources()` (`b` key and `AutoTriggerOnReload`) to pulse `BangValue()` into `trigger` event inlets (such as `source/http@1.trigger`).
- **Why:** Polling sources like `source/http@1` often use `poll: 60s`. When a user splices `transform/filter@1` or edits `filter.keyword` in the Inspector, pulsing `hn.trigger` pushes fresh data through the newly rewired downstream chain immediately—without restarting `source/http@1` or requiring a separate `source/timer@1` node in the spec.

### 2.6 Milestone 6 Subgraph Revisit Decision (`Spec.Groups` vs. `graph/*`)
- **Context:** Milestone 1 reserved the `graph/*` namespace, `ExposedPortSpec` (`inlets`/`outlets`), and `Spec.Groups`, scheduling Milestone 6 as the revisit point for flatten-at-load subgraphs.
- **Decision:** Implement full visual editor support for **`Spec.Groups`** now (`g` to group selected nodes, group bounding boxes, labels, drag-all-members via group header, and collapse/expand with boundary port re-pinning onto the collapsed group header), while keeping **`graph/*` multi-file subgraph inlining deferred**.
- **Rationale:**
  1. Visual canvas decluttering and modular organization inside a live patch are solved directly by collapsible `Spec.Groups` with zero runtime complexity (`!SpecDiff.HasRuntimeChanges()`, so grouping/collapsing never triggers node restarts).
  2. None of our current or Milestone 7–9 patches duplicate multi-node subgraphs across separate files yet, whereas `graph/*` introduces cross-file path resolution, cycle detection across files, and capability/ID namespacing rules that are better driven by a concrete multi-patch reuse case rather than speculative abstraction.

---

## 3. Rejected Alternatives

1. **Embedding `*nebula.Engine` Directly Inside `internal/nodegraph/editor`:**
   *Rejected.* Coupling the editor to Nebula's runtime or capability policy would violate the unidirectional dependency rule (`AGENTS.md` Principle 2) and prevent clean MIT extraction into `nimbleterminal.dev/ntnodegraph/editor`.
2. **Rejecting Palette Node Creation Until Required Inlets Are Connected:**
   *Rejected.* Forcing users to specify all upstream connections before placing a node on the canvas breaks standard visual patching workflows (place node -> drag wire from outlet to required inlet). Staging `IssueMissingRequiredInlet` as `[DRAFT]` while keeping `CommittedSpec` live solves this cleanly.
3. **Separate Coordinate Systems for Vector and Grid Modes:**
   *Rejected.* Maintaining separate pixel coordinates and grid cell `(col, row)` fields in `Spec` would bloat YAML diffs and desynchronize layouts when switching modes. Deriving both modes from one canonical world-space `NodeUI{X, Y}` and `Camera` keeps diffs minimal and deterministic.
