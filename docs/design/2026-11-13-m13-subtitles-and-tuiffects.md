# Milestone 13 Design Note — PTS-Locked Subtitles, `tuiffects` Cell Overlays, & Stage Shaders

**Date:** 2026-11-13  
**Packages:** `nebula`, `nodes`, `studio`, `cmd/nebula`, `examples/m13-rick-subtitles`, `examples/m9-browser`

## Goals

Represent `nimbleterminal.dev/ntrick`'s audiovisual sequence—PTS-locked video, `.srt` / WebVTT subtitle synchronization, `tuiffects` entrance and post-settlement drift animations, smoothstep 800ms top-down stage curtain, inscribed radial bilinear swirl, and per-cue Kitty ⇄ Glyph renderer alternation—**purely declaratively** in Nebula without adding expressions, loops, conditionals, or scripting to `internal/nodegraph` (`AGENTS.md` Principle 1 & 2).

## Key Design Decisions

### 1. Delegating Bounded Subtitle Parsing, Cue Indexing, & Cell Compositing to `ntvideo`

Rather than duplicating `.srt` / WebVTT parsers or terminal cell-grid compositors inside Nebula:

- **`source/subtitles@1` (`nodes/subtitle_source.go`)** delegates bounded UTF-8 SRT and WebVTT parsing (`<= 4 MiB`, `<= 16,384` cues, stripped markup/ANSI/bidi/control runes) to `ntvideo.ParseCueTimeline` and optional OS-confined worker parsing (`sandbox: true`) to `ntvideo.ParseCueTimelineConfined` (`ntmediabox` `ServeWorker`). File sidecars pass through Nebula's fail-closed `HostServices.FS()` (`fs:<scope>` + `EvalSymlinks` confinement) before emits produce an immutable columnar `nebula.Table` (`id`, `index`, `start_sec`, `end_sec`, `duration_sec`, `text`).
- **`transform/cue-sync@1` (`nodes/cue_sync.go`)** joins upstream `video.meta` (`pts_sec`) or direct numeric `pts` against `cues` via `ntvideo.CueTimeline` and `ntvideo.CueCursor`, supporting live `lead_ms` / cold `offset_ms` shifting, non-linear backward seeks, loop wraparound, and edge-triggered `cue_enter` / `cue_exit` bang outlets alongside normalized active cue progress JSON.
- **Terminal Cell Compositing (`nebula/overlay.go`)** delegates cell-level placement onto rendered video strings to `ntvideo.OverlayCells`, which decodes ANSI SGR / Ultraviolet cell grids and preserves uncovered Kitty Unicode placeholder cells (`U+10EEEE`) and row `0` status/Kitty headers.

### 2. PTS-Locked Deterministic Modulation & `tuiffects` Stepping (Zero Wall-Clock Drift)

- **`transform/timeline-lfo@1` (`nodes/timeline_lfo.go`)** computes smoothstep `curtain` (`0..1` over `curtain_ms`) and post-curtain ramped sinusoidal `swirl_strength` (`0..2`) + `swirl_phase` directly from `pts_sec`, feeding two GPU-resident `gpu/filter@1` passes (`effect: swirl` and `effect: wipe_down` in `gpu.go`) with single-upload / single-download residency.
- **`transform/tuiffects@1` (`nodes/tuiffects_node.go`)** seeds `tuiffects` (`fx.NewRng(uint64(serial))`) and steps `targetTick = floor(elapsed_sec * 30)` deterministically from cue progress JSON. Rotating `scattered -> spray -> slide -> middle-out` (`preset: cycle_ntrick`) and alternating horizontal gradient stops (`palette: alternate_ntrick`) reproduces `ntrick`'s entrance choreography and sinusoidal `±float_cols` / `±float_rows` post-settlement drift identically under live playback, `ManualClock` tests, and backward PTS seeks.
- **`transform/toggle@1` (`nodes/toggle_node.go`)** cycles string states (`["kitty", "glyph"]`) on each `cue_sync.cue_enter` event into `surface/video@1`'s cold `mode` inlet, synchronized into `studio.Model` (`LastSurfaceMode`) and `nebula run`'s alternate-screen `ntpicture.Picture`.

### 3. Viewport-Independent `CellOverlay` & Passive Hot-Reload Latch Seeding

- `transform/tuiffects@1` emits a strictly bounded (`<= 256 KiB`, `DisallowUnknownFields`) `CellOverlay` JSON anchored to `(box_width, box_height)` rather than hardcoded terminal dimensions, allowing `surface/video@1`, Split-Pane Nebula Studio, and Browser WASM Studio (`?preset=lyric-fx`) to center and composite captions cleanly across live pane resizes.
- `Engine.Reload` (`reload.go`) passively seeds unset inlets on newly added or restarted nodes from surviving upstream nodes' `lastOutlets` (excluding transient `event` bangs and `texture` handles), so live Studio slider scrubbing on `cue_sync` or `lyrics_fx` immediately retains latched `srt.cues` and `mode_flip.value` state without restarting upstream sources.

## Rejected Alternatives

1. **Adding math/LFO expressions (`sin(pts * 0.85)`) or conditional expressions to `nodegraph.Spec` YAML**:
   - *Rejected*: Violates `AGENTS.md` Principle 1 ("The spec is a document, never a programming language"). Pushing modulation into `transform/timeline-lfo@1` and `transform/toggle@1` keeps `internal/nodegraph` 100% declarative and inspectable via typed Studio sliders.
2. **Rendering lyric text onto CPU `*image.RGBA` pixels before `ntpicture` encoding**:
   - *Rejected*: Rasterizing text into low-resolution video frames blurs glyphs under `glyph` half-block mode and forfeits crisp native terminal font rendering over Kitty graphics. Cell-level `OverlayCells` compositing keeps text razor-sharp across both Kitty and Glyph renderers.
3. **Driving `tuiffects` from an independent wall-clock `time.Ticker` inside the node**:
   - *Rejected*: Desynchronizes caption animations when video pauses, drops frames, scrubs backward, or runs under `ManualClock` in deterministic tests.
