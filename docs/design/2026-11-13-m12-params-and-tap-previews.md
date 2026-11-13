# Milestone 12 Design Note — Collapsible Parameter Drawers, `ntimgui` Studio Dock, & Intermediate Outlet Preview Taps

**Date:** 2026-11-13  
**Packages:** `nebula`, `internal/nodegraph/editor` (MIT), `studio`, `examples/m12-inspector-tap`

## Goals

Professional node-graph systems (TouchDesigner, Nuke, Blender Geometry Nodes, ComfyUI, Max/MSP) rely on two complementary ergonomic patterns when building multi-stage chains:

1. **Dual-surface parameter editing**:
   - **On-card collapsible parameter drawers** directly inside canvas node cards (`w` / `W` or header `≡` icon) for quick inline slider scrubbing, `[-][+]` stepping, enum cycling (`◂ val ▸`), and boolean switches right where wires meet ports.
   - **Docked parameter inspector panel** (`studio/params_dock.go`, powered by `nimbleterminal.dev/ntimgui`) with collapsible sections (`CollapsingHeader`) and **Node Pinning** (`ctrl+p` or `[Pin]`), allowing an author to lock parameter controls onto an upstream node (e.g., `grade`) while clicking or tapping downstream nodes (`bloom`, `monitor`).
2. **Non-intrusive intermediate output previewing**:
   - **On-card collapsible live thumbnail / value drawers** (`o` / `O` or header `▣` icon) showing live aspect-fitted `*image.RGBA` thumbnails in `RenderVector` and truecolor `▄` half-block thumbnails in `RenderGrid` (or formatted text previews for `table`, `json`, `document`, and scalar outlets).
   - **Studio Viewer Tap & A/B Split-Screen Wipe** (`t` explicit tap, `T` Follow-Selection tap, `m` A/B split compare) routing any intermediate node's outlet to Studio's primary Viewer—and optionally compositing it side-by-side against the final Surface—with **zero mutations to `Spec` edges or node restarts**.

## Key Design Decisions

### 1. Zero-Overhead Coordinator Outlet Tap & Cached Emission Replay (`nebula/tap.go`)

- **Atomic fast path**: `Engine.routeEmission` checks a single `e.tapActive.Load()` (`atomic.Bool`). When no tap or card preview is open, runtime overhead on every signal/frame/event wave is a single uncontended atomic load—zero allocations, zero locks, and zero GPU readbacks.
- **Coordinator-owned cached replay (`ReplayCached`)**: Every `nodeRuntime` records its latest emission per port in `nr.lastOutlets[outlet] = val` on the single Engine coordinator goroutine. When `Engine.SetTap` is called (for example, when clicking an upstream node in `Follow-Selection` mode or toggling `t` / `o` on a slow-polling HTTP/SQL/timer pipeline), `tapReplayNotifyCh` wakes the coordinator to immediately replay cached outlets in deterministic topological node order and sorted port order.
- **Dedicated GPU preview readback (`GPURuntime.ReadTexturePreview`)**: Intermediate `texture<rgba8>` outlets live in WebGPU/CPU VRAM rings (`TextureBridge`) rather than host `Frame`s. `ReadTexturePreview` reads and box-downscales tapped textures to `(maxWidth, maxHeight)` and increments `GPUStats.PreviewReads` rather than `GPUStats.Downloads`, preserving strict zero-readback accounting (`Downloads`) for the production pipeline itself.
- **Universal value previewing (`FormatValuePreview`)**: Formats all 10 `ntnodegraph` base types (`frame`, `texture`, `table`, `document`, `json`, `string`, `bytes`, `number`, `bool`, `event`) with bounded column/row budgets and extracts scalar `Numeric` samples for live `ntimgui.PlotLines` signal sparklines.

### 2. Strict MIT Boundary for On-Card Drawers (`internal/nodegraph/editor`)

- `internal/nodegraph/editor` remains 100% MIT-licensed and knows nothing about `nebula.Engine`, `GPURuntime`, or clocks (`TestEditorExtractionBoundaries`).
- The editor exposes pure data/callback hooks:
  - `NodePreview{Image *image.RGBA, Lines []string, Summary string, Outlet string, Active bool}`
  - `Options.OnWatchChange func(previewNodes []string, viewerNode string)` and `Options.OnSelectionChange func(sel Selection)`
  - `SceneOptions` (`BuildSceneWithOptions`, `AutoLayoutOpsWithScene`) so Sugiyama/Kahn auto-layout accounts for expanded parameter and preview drawer heights with zero card overlap.
- Horizontal slider drags (`dragParamSlider`) and Studio `ntimgui` slider drags (`ApplyEditsWithUndo`) push a single undo snapshot on mouse-down and stream live parameter commits at 60 Hz without flooding the undo stack.

### 3. `ntimgui` Immediate-Mode Parameter & Tap Dock (`studio/params_dock.go`)

- Studio embeds `ntimgui.Context` + `ntimgui.GlyphBackend` in the lower right pane with explicit `(OffsetX, OffsetY)` mouse/wheel coordinate translation and `WantCaptureKeyboard()` text-input focus isolation.
- Widgets are auto-synthesized deterministically from `nodegraph.TypeDef.Params`:
  - `Combo` for `ParamDef.Enum`
  - `Toggle` for `ParamBool`
  - `SliderFloat` / `SliderInt` for `ParamNumber` / `ParamInt` (sharing `editor.ResolveNumericSpan`)
  - `TextInput` for `ParamString`, `ParamDuration`, `ParamStrings`, and `ParamJSON` (sharing `editor.ParseParamInput`)
  - `PlotLines` sparklines + `KeyValue` telemetry under `CollapsingHeader("Tap & Runtime Telemetry", true)`
- In **Follow-Selection Tap (`T`)** mode, clicking any upstream `source/*`, `transform/*`, `wasm/*`, or `gpu/*` node automatically routes its outlet to the Viewer, while clicking a `surface/*` node automatically returns the Viewer to the final Live Surface.

## Rejected Alternatives

1. **Splicing temporary `surface/*` debug nodes into `nodegraph.Spec` to preview intermediate wires**:
   - *Rejected*: Mutating `Spec` just to inspect an intermediate wire pollutes undo history, marks the file dirty on disk, triggers `Engine.Reload` topology diffs, and breaks declarative spec purity (`AGENTS.md` Principle 1). Coordinator-level `Engine.SetTap` inspects any outlet with zero spec edits.
2. **Storing `params_expanded` / `preview_expanded` booleans inside `nodegraph.Spec` YAML**:
   - *Rejected*: Transient inspection drawer toggles should not dirty version-controlled YAML specs whenever a user peeks at an intermediate thumbnail. Keeping expansion and tap state as ephemeral editor/Studio session state keeps `git diff` clean.
3. **Importing `ntimgui` directly into `internal/nodegraph/editor`**:
   - *Rejected*: Keeping `internal/nodegraph/editor` lightweight with native vector (`rasterx` + `ntfonts`) and `GraphemeGrid` card drawers while hosting `ntimgui` in `studio/` preserves minimal dependencies for standalone `ntnodegraph` extraction and gives Studio a rich multi-section docked control panel.
