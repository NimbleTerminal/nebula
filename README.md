# Nebula — Realtime media & agentic dataflow runtime for Bubble Tea, WebGPU & Go

<p>
    <a href="https://pkg.go.dev/nimbleterminal.dev/nebula"><img src="https://pkg.go.dev/badge/nimbleterminal.dev/nebula.svg" alt="Go Reference"></a>
    <a href="https://github.com/NimbleTerminal/nebula/actions/workflows/ci.yml"><img src="https://github.com/NimbleTerminal/nebula/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
    <a href="./LICENSE"><img src="https://img.shields.io/badge/license-AGPL--3.0%20%2B%20Linking%20Exception%20%7C%20Commercial-blue.svg" alt="License: AGPL-3.0 + Linking Exception | Commercial"></a>
    <a href="./CODE_OF_CONDUCT.md"><img src="https://img.shields.io/badge/Contributor%20Covenant-2.1-4baaaa.svg" alt="Code Of Conduct"></a>
</p>

Wire data sources, native Go and sandboxed WASI WebAssembly transforms, LLM/vision
agents (`agent/*`), zero-readback WebGPU compute & 3D passes, and rich
[Bubble Tea v2](https://github.com/charmbracelet/bubbletea) surfaces declaratively—without
turning the graph specification into a programming language. **Nebula**
(`nimbleterminal.dev/nebula`) is a Max/MSP-style, push-based, frame-synchronous
runtime in pure Go (`CGO_ENABLED=0`) that runs identically in native terminals
and client-side `GOOS=js GOARCH=wasm` browser sessions.

- **[`ntnodegraph`](https://github.com/NimbleTerminal/ntnodegraph)** (MIT) provides
  the declarative `Spec` document model, static port type system, composable
  flatten-at-load subgraphs (`graph/*`), structural diff & patch engine,
  dual-mode Bubble Tea visual node editor (`RenderVector` Kitty/half-block +
  `RenderGrid` `ntcanvas`), and zero-I/O Model Context Protocol (`MCP`) authoring core.
- **[`ntlayout`](https://github.com/NimbleTerminal/ntlayout)** (MIT) solves 2D CSS
  Grid Level 1, Flexbox Level 1, and Block box geometry with cumulative grid
  rounding (`round.ToGrid`), powering Nebula Studio's responsive IDE shell chrome
  (`studio/shell.ntlayout.json`) and the `surface/layout@1` multi-stream terminal
  + pixel + 3D app compositor.
- **`nebula`, `nodes`, `studio`, & `mcp`** execute graphs under a fail-closed
  capability policy (`net:<host>`, `fs:<path>`, `camera:<device>`, `audio:<device>`,
  `gpu`) with Max/MSP hot/cold inlets, `signal`/`frame`/`event` edges, nested
  WASI Preview 1 sandboxes (`wazero` natively, `globalThis.WebAssembly` in
  `js/wasm`), zero-readback WebGPU `texture<rgba8>` rings (`ntgpuimage`, `nt3d`,
  `gogpu/wgpu` + CPU fallback), PTS-locked video, camera, audio & subtitle
  pipelines (`ntvideo`, `ntcamera`, `ntaudio`, `tuiffects`), columnar
  `nebula.Table` charting (`ntcharts`), non-intrusive `Engine.SetTap` outlet
  probing, surgical live hot-reload, Split-Pane Nebula Studio (`booba` +
  `ntwebterm`), and live MCP co-editing.

[Changelog](./CHANGELOG.md) · [Architecture & Invariants](./AGENTS.md) · [Design Notes](./docs/design/) · [Browser Studio (`task serve-wasm-site`)](./examples/m9-browser/)

<p>
  <img src="docs/media/demo.gif" alt="Interactive Split-Pane Nebula Studio showcase: ntlayout multi-surface Ops Deck + 3D Ops Wall, composable graph/* subgraphs with PTS-locked tuiffects subtitles, and 3D diorama live editing" width="840">
</p>

## Install

Requires Go 1.27.0 or later (`go.mod` pins `toolchain go1.27.5` for builds and
`govulncheck`).

```sh
go get nimbleterminal.dev/nebula@latest
```

When embedding `nebula` or `nebula/studio` in a downstream Go module, include
the same temporary `replace` directives in your application's `go.mod` (Go does
not inherit replacements from dependencies):

```go
replace github.com/srwiley/rasterx => github.com/neomantra/rasterx v0.1.1
replace github.com/gogpu/wgpu => github.com/neomantra/wgpu v0.0.0-20261231001708-26d2e1f81ad8
replace github.com/charmbracelet/ultraviolet => github.com/neomantra/ultraviolet v0.0.0-20261231014519-868b075fce4e
```

## Packages

| Package | Description |
| --- | --- |
| `nimbleterminal.dev/nebula` | Push-based, frame-synchronous `Engine`, `Catalog`, `Value`, columnar `Table`, stereo `AudioBuffer` (`audio/pcm`) & 3D `Scene` (`Camera3DPose`), fail-closed `Policy` (`net:*`, `fs:*`, `camera:*`, `audio:*`, `gpu` + SSRF dial guards), `NodeHost` WASI runtime (`Extism`/`wazero` & `JSNodeHost`), `GPURuntime` (`wgpu`, `naga` WGSL validation + CPU fallback), `SetTap` outlet probing, and surgical `Reload` / `WatchSpecFile`. |
| `nimbleterminal.dev/nebula/nodes` | Built-in node catalog (`source/{http,timer,metro,video,camera,media-probe,audio,subtitles}`, `transform/{hn-typesetter,filter,table,aggregate,step-seq,lfo,audio-delay,audio-analyze,cue-sync,tuiffects,timeline-lfo,toggle,spatial-layout}`, `wasm/neomantra.hn-typesetter`, `gpu/{compute,shader,scene3d,filter}`, `surface/{layout,nthtml,ntcharts,image,video,audio,nt3d,log}`) plus embedded `graph/*` component `stdlib`. |
| `nimbleterminal.dev/nebula/studio` | Split-Pane Nebula Studio Bubble Tea v2 IDE (`studio.Model`) combining the live `ntnodegraph/editor` canvas, `ntlayout` responsive shell & draggable splitter, interactive 3D Viewer orbit/pan/zoom camera routing, `ntimgui` Parameter & Tap Dock, A/B wipe comparison, and `RemoteBridge` MCP co-editing. |
| `nimbleterminal.dev/nebula/mcp` | Capability-gated Model Context Protocol server (`mcp.Server`, `FileStore`, `StudioStore`, loopback TCP & stdio transports) adding bounded `run` wave execution and live Studio patching onto `ntnodegraph/ngmcp`. |
| `./cmd/nebula` | CLI tool (`run`, `edit`, `mcp`, `validate`, `catalog`, `fmt`, `diff`, `schema`, `version`). |

## Quick Start

Requires Go 1.27.0+ and [Task](https://taskfile.dev).

```sh
# Build library, bin/nebula CLI, and all Milestone 1–20 examples
task build

# Launch interactive Split-Pane Nebula Studio or run milestone walkthroughs
task studio
task example-m20        # Max/MSP/Jitter [metro] -> Euclidean [step-seq] + [lfo] -> SF2 + SVF dub delay + Lissajous scope
task example-m19        # ntvideo media probe/cover + ntaudio SoundFont2/MIDI -> FFT -> WGSL 3D stage
task example-m18        # live camera capture (source/camera@1 via ntcamera) -> WGSL lens -> 3D stage
task example-m17        # composable WGSL Shadertoy + lazy 3D Scene + Studio orbit camera
task example-m16        # ntlayout/spatial 3D Cylinder/Plane/Billboard control-room wall
task example-m15        # ntlayout multi-surface app composition (term + px + 3D wall)
task example-m14        # composable subgraphs (graph/*), component libraries & hot-reload
task example-m13        # PTS-locked SRT subtitles, tuiffects animations & stage shaders
task example-m11        # GPU video compositor, chroma-key & 16-preset WGSL filter box
task example-m10        # columnar nebula.Table dataflow & ntcharts OHLCV/bar surfaces
task example-m8         # zero-copy WebGPU compute, 3D nt3d diorama & bloom post-FX

# Build, smoke-test, and serve client-side Browser Nebula Studio (12 presets, zero backend)
task build-wasm-site
task serve-wasm-site    # http://127.0.0.1:8000/web/
task record-demo        # re-record docs/media/demo.gif via ntrecord

# Inspect node catalog, validate, format, edit, serve MCP, or run graph specs via the CLI
./bin/nebula catalog
./bin/nebula edit --cap gpu examples/m11-gpu-video/graph.yaml
./bin/nebula edit --cap gpu examples/m8-gpu-3d/graph.yaml
./bin/nebula edit --mcp-listen 127.0.0.1:9777 --cap net:hacker-news.firebaseio.com examples/m6-editor/hn-studio.yaml
./bin/nebula mcp --connect 127.0.0.1:9777
./bin/nebula validate examples/m4-wasm-hn/hn-frontpage-wasm.yaml
./bin/nebula diff examples/m2-hn-runtime/hn-frontpage.yaml examples/m4-wasm-hn/hn-frontpage-wasm.yaml
./bin/nebula run --watch --cap net:hacker-news.firebaseio.com examples/m4-wasm-hn/hn-frontpage-wasm.yaml
./bin/nebula fmt examples/m2-hn-runtime/hn-frontpage.yaml
./bin/nebula schema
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

- [x] **Milestone 1 — Spec and model:** `ntnodegraph` types, YAML/JSON codecs, validator, Draft 2020-12 JSON Schema, headless edit & diff API, round-trip & fuzz tests (`examples/m1-hn-spec`, [design note](docs/design/2026-11-10-m1-nodegraph-spec-and-model.md)).
- [x] **Milestone 2 — Nebula minimal runtime:** Native Go nodes (`source/http@1`, `source/timer@1`, `transform/hn-typesetter@1`, `surface/nthtml@1`, `surface/log@1`), hot/cold inlets, 60 Hz frame clock, `signal`/`frame`/`event` edges, fail-closed host capability & SSRF policy, Hacker News graph into `surface/nthtml` (`examples/m2-hn-runtime`, [design note](docs/design/2026-11-10-m2-nebula-minimal-runtime.md)).
- [x] **Milestone 3 — The fourth-node test:** Spliced `transform/filter@1` and fanned out to a second visual surface (`surface/image@1` backed by `ntpicture` Kitty graphics + half-block glyphs) purely via spec edits with zero scheduler/model changes (`examples/m3-fourth-node`, [design note](docs/design/2026-11-11-m3-fourth-node-test.md)).
- [x] **Milestone 4 — WASM hosting:** WASI preview 1 node execution under Extism/wazero behind `NodeHost`, `"nebula:host/v1"` host ABI, `wasm/neomantra.hn-typesetter@1` parity, fail-closed capability & sandbox enforcement, and call-overhead benchmarks (`examples/m4-wasm-hn`, [design note](docs/design/2026-11-12-m4-wasm-hosting.md)).
- [x] **Milestone 5 — Hot reload:** Live graph rewiring without restarting unaffected native or WASI nodes, transactional rollback, and `--watch` file reloading (`examples/m5-hot-reload`, [design note](docs/design/2026-11-12-m5-hot-reload.md)).
- [x] **Milestone 6 — `ntnodegraph` editor:** Dual-mode MIT visual editor (`ntnodegraph/editor`, `RenderVector` Kitty/half-block + `RenderGrid` `GraphemeGrid`) wired live to a running Nebula instance via Split-Pane Nebula Studio (`studio`, `nebula edit`, `examples/m6-editor`, [design note](docs/design/2026-11-12-m6-nodegraph-editor.md)).
- [x] **Milestone 7 — MCP server:** MIT-licensed `ntnodegraph` authoring MCP core (`ntnodegraph/ngmcp`: `list`, `read`, `validate`, `edit`) + Nebula runtime & live Studio co-editing MCP server (`mcp`, `nebula mcp`, `nebula edit --mcp-listen`, `examples/m7-mcp`: adds fail-closed `run` and undoable live Studio patching, [design note](docs/design/2026-11-12-m7-mcp-server.md)).
- [x] **Milestone 8 — GPU and 3D:** Pure-Go WebGPU (`ntgpuimage` / `nt3d` / `gogpu/wgpu` + deterministic CPU fallback) `GPURuntime` & `TextureBridge`, zero-readback `texture<rgba8>` rings, `gpu/compute@1`, `gpu/scene3d@1`, `gpu/filter@1`, and `surface/nt3d@1` (`examples/m8-gpu-3d`, Browser Studio `gpu-3d` preset, [design note](docs/design/2026-11-12-m8-gpu-and-3d.md)).
- [x] **Milestone 9 — Browser build:** Nebula, `ntnodegraph` editor, WebGPU/3D surfaces, and nested WASI preview 1 guest hosting (`JSNodeHost`) compiled to `js/wasm` running client-side inside NT Browser (`booba` + `ntwebterm`, `examples/m9-browser`, `web/`, [design note](docs/design/2026-11-12-m9-browser-build.md)).
- [x] **Milestone 10 — Tabular dataflow & `ntcharts`:** First-class immutable columnar `nebula.Table` (`ColumnString`, `ColumnNumber`, `ColumnBool`, `ColumnTime`), WASM `TagTable` binary wire ABI & PDK, declarative `transform/table@1` & `transform/aggregate@1` nodes, and multi-family terminal + RGBA8 raster charting via `surface/ntcharts@1` (`examples/m10-charts`, Browser Studio `charts` preset, [design note](docs/design/2026-11-12-m10-tabular-and-ntcharts.md)).
- [x] **Milestone 11 — GPU video dataflow & cinema filters:** Capability-scoped `FileHost` (`fs:<path>` with symlink-escape confinement), multi-backend `source/video@1` (`ntmediabox`-sandboxed `ffmpeg`, `CGO_ENABLED=0` `libmpv` via `goffi`, browser `<video>`, pure-Go `.y4m`/`.gif`/`synth:*`), 14-preset WGSL `gpu/filter@1` (`chroma_key`, `grade`, `glitch`, `chromatic`, `pixelate`, `sharpen`, `kaleidoscope`, etc.) with zero-churn `GPURuntime` texture pooling, and broadcast `surface/video@1` (`examples/m11-gpu-video`, Browser Studio `video-fx` preset, [design note](docs/design/2026-11-13-m11-gpu-video-pipeline.md)).
- [x] **Milestone 12 — Parameter drawers, `ntimgui` dock, & intermediate outlet taps:** Collapsible inline card parameter controls (`w`/`W`) and live on-card thumbnail/value preview drawers (`o`/`O`) in MIT `ntnodegraph/editor`, zero-overhead runtime `Engine.SetTap` & cached outlet replay (`GPURuntime.ReadTexturePreview`, `FormatValuePreview`), and Studio's `ntimgui` Parameter & Tap Dock with node pinning (`ctrl+p`), Follow-Selection Viewer tapping (`t`/`T`), and A/B split-screen comparison (`m`) (`examples/m12-inspector-tap`, [design note](docs/design/2026-11-13-m12-params-and-tap-previews.md)).
- [x] **Milestone 13 — PTS-locked subtitles, `tuiffects` cell overlays, & stage shaders:** Bounded SRT/WebVTT ingestion & `CueCursor` synchronization via `ntvideo` (`source/subtitles@1`, `transform/cue-sync@1`, optional `ntmediabox` confined worker parsing), PTS-locked `tuiffects` entrance & drift animations (`transform/tuiffects@1`, `CellOverlay`, `ntvideo.OverlayCells` preserving Kitty placeholders), `transform/timeline-lfo@1` + WGSL `swirl` & `wipe_down` stage shaders, and per-cue `transform/toggle@1` Kitty ⇄ Glyph renderer switching (`examples/m13-rick-subtitles`, Browser Studio `lyric-fx` preset, [design note](docs/design/2026-11-13-m13-subtitles-and-tuiffects.md)).
- [x] **Milestone 14 — Composable subgraphs (`graph/*`) & component libraries:** Declarative flatten-at-load subgraphs (`component_version`, single/fan-out `inlets`, `outlets`, 1:1 `params` forwarding), fail-closed capability roll-up, embedded `nodes/stdlib` (`graph/cinema-stage@1`, `graph/lyric-overlay@1`, `graph/table-rollup-chart@1`) + confined `--lib` workspace libraries, MCP `component` tool (`list`/`inspect`/`register`/`extract`) & `catalog://ntnodegraph/library`, editor Group-to-Subgraph promotion (`G`) & breadcrumb drill-down (`Enter`/`Backspace`), and surgical hot-reload across flattened boundaries (`examples/m14-subgraphs`, Browser Studio `subgraphs` preset, [design note](docs/design/2026-11-13-m14-composable-subgraphs.md)).
- [x] **Milestone 15 — `ntlayout` Studio shell & `surface/layout@1` app composition:** Declarative `"ntlayout": "1"` Grid + Flexbox Studio shell chrome (`studio/shell.ntlayout.json`, `studio/shell_layout.go`) with `$right-pane` splitter, `$dock-rows` inspector sizing, and `< 76ch` single-pane responsive collapse, plus multi-stream `surface/layout@1` (`nodes/layout_surface.go`, `FuzzLayoutSurface`) composing `string`/ANSI, `table`, `document`, `json`, and `frame<rgba8>` streams across `term` (merged box-drawing borders) and `px` (`frame<rgba8>`) backends into downstream 3D GPU scenes (`examples/m15-layout-apps`, Browser Studio `layout-apps` preset, [design note](docs/design/2026-11-15-m15-ntlayout-studio-and-surface-composition.md)).
- [x] **Milestone 16 — 3D spatial multi-panel projection (`ntlayout/spatial`):** `surface/layout@1.boxes` slot-geometry outlet, `transform/spatial-layout@1` (`Cylinder` concave/convex, `Plane`, camera-tracking `Billboard` with `panel_scale` air-gaps and standalone shader/video wall mode, `FuzzSpatialLayout`), `Scene3DPayload` `panel`/`quad` 3D bezel meshes + column-major `transform` + `uv_rect` sub-atlas crops, `RGBA16Float` WebGPU UV pass, and stdlib `graph/control-room-wall@1` (`examples/m16-spatial-wall`, [design note](docs/design/2026-11-15-m16-spatial-multi-panel-projection.md)).
- [x] **Milestone 17 — 3D `Scene` values, composable WGSL `gpu/shader@1`, & 3D Viewer camera:** First-class `scene` (`scene<format>`) port type and immutable `nebula.Scene` (`NewScene`, `NewLazyScene`, `NormalizeToUnit`, `RenderPreviewFrame`), programmable Shadertoy-style `gpu/shader@1` (`ch0`..`ch2`, cycle-breaking `feedback`, pure-Go `naga` `ValidateWGSL` diagnostics on `error`, `FuzzGPUShaderAndCameraPose`), bounded `Camera3DPose` JSON wire contract, and presenter-aware Split-Pane Studio 3D Viewer mouse-drag orbit/pan/zoom routing (`examples/m17-shader-scene`, Browser Studio `shader-lab` preset, [design note](docs/design/2026-11-16-m17-scene-wgsl-shader-and-viewer-camera.md)).
- [x] **Milestone 18 — Live camera capture (`source/camera@1` via `ntcamera`):** Capability-scoped `CameraHost` (`camera:<device>` / `camera:*`, `ErrDeviceBlocked`, host-only `--camera-worker`/`--camera-stage`), `source/camera@1` (`nodes/camera_source.go`, `FuzzCameraSource`) streaming RGBA8 frames across confined Linux V4L2 (`YUYV`/`UYVY`), macOS AVFoundation (`BGRA`), browser `getUserMedia` (`ntcamera/browser` with immediate `play=false` / `Close()` track release), and zero-capability `synth:bars` test signals directly into WGSL shaders and 3D stages (`examples/m18-camera`, Browser Studio `camera-fx` preset, [design note](docs/design/2026-11-18-m18-camera-source.md)).
- [x] **Milestone 19 — Audio & media probe (`ntvideo` + `ntaudio`):** First-class immutable stereo `nebula.AudioBuffer` (`audio/pcm`) & fail-closed `AudioHost` (`audio:<device>` / `audio:*`, `ErrAudioBlocked`), `source/media-probe@1` (`ntvideo.Probe` tags/streams, `ntvideo.Cover` album art `frame<rgba8>`, `ntvideo.Waveform` loudness table + pure-Go WAV & `synth:*`), `source/audio@1` (`ntaudio/inst/sf2` SoundFont 2 + `seq.Sequencer` MIDI lookahead, live `note` JSON chord ring, WAV & oscillators), `transform/audio-analyze@1` (Hann radix-2 FFT `spectrum` table, beat detector, and `gpu/shader@1`-compatible `uniforms`), and `surface/audio@1` (stereo peak-hold VU/EQ monitor, RIFF WAVE export, browser WebAudio, and opt-in `-tags nebula_miniaudio` speaker output; `FuzzAudioNodes`, `examples/m19-audio`, Browser Studio `audio-fx` preset, [design note](docs/design/2026-12-21-m19-audio-and-media-probe.md)).
- [x] **Milestone 20 — Max/MSP/Jitter generative control, SVF dub delay, & vector scope:** Master BPM/swing `source/metro@1`, `[live.step]`-style Euclidean polyrhythm & scale-quantized `transform/step-seq@1` (with live on-card LED step strips), tempo-locked `transform/lfo@1`, multi-channel live SoundFont 2 fan-in rack (`source/audio@1` `synth:live` with `prog`/`pan`), and trapezoidal resonant `[svf~]` + ping-pong tape dub delay `transform/audio-delay@1` driving a WGSL Lissajous CRT vector oscilloscope (`FuzzMaxMSPNodes`, `examples/m20-maxmsp`, Browser Studio `max-msp` preset, [design note](docs/design/2026-12-21-m20-maxmsp-generative-av.md)).

## Open Collaboration

Run `task ci` before submitting changes. It checks Go formatting, module
tidiness, dependency checksums, `golangci-lint`, `govulncheck`, `go vet`,
`CGO_ENABLED=0` and race-enabled unit tests, `GOOS=js GOARCH=wasm` builds and
Node execution tests, headless Browser Nebula Studio smoke checks across all
eleven offline presets, reproducible WASI Preview 1 guest builds, third-party
notices, and bounded fuzzing across all fifteen fuzz targets. It requires Go
1.27.0+, a C compiler for the race detector, [Task](https://taskfile.dev), and
Node.js.

```sh
task check              # vet, no-cgo & -race tests, js/wasm tests, site smoke checks, WASI guests & notices
task lint               # golangci-lint across all packages
task fuzz               # 15 fuzz targets, 5s each (override with DURATION=30s)
task ci                 # full CI preflight matching GitHub Actions
```

Contributions and feedback are welcome. Please follow our
[Code of Conduct](./CODE_OF_CONDUCT.md).

- [Report an issue](https://github.com/NimbleTerminal/nebula/issues)
- [Submit a pull request](https://github.com/NimbleTerminal/nebula/pulls)

## Acknowledgements

Inspired by [Cycling '74 Max/MSP](https://cycling74.com/),
[Pure Data](https://puredata.info/), and TouchDesigner. Built on
[`ntnodegraph`](https://github.com/NimbleTerminal/ntnodegraph),
[`ntlayout`](https://github.com/NimbleTerminal/ntlayout),
[`ntgpuimage`](https://github.com/NimbleTerminal/ntgpuimage),
[`nt3d`](https://github.com/NimbleTerminal/nt3d),
[`ntvideo`](https://github.com/NimbleTerminal/ntvideo),
[`ntcamera`](https://github.com/NimbleTerminal/ntcamera),
[`ntaudio`](https://github.com/NimbleTerminal/ntaudio),
[`ntmediabox`](https://github.com/NimbleTerminal/ntmediabox),
[`ntpicture`](https://github.com/NimbleTerminal/ntpicture),
[`nthtml`](https://github.com/NimbleTerminal/nthtml),
[`nttypeset`](https://github.com/NimbleTerminal/nttypeset),
[`ntfonts`](https://github.com/NimbleTerminal/ntfonts),
[`ntcanvas`](https://github.com/NimbleTerminal/ntcanvas),
[`ntimgui`](https://github.com/NimbleTerminal/ntimgui),
[`ntcharts`](https://github.com/NimbleMarkets/ntcharts),
[`booba`](https://github.com/NimbleTerminal/booba),
[Charm](https://charm.land)'s Bubble Tea and Lip Gloss,
[`gogpu/wgpu`](https://github.com/gogpu/wgpu),
[`extism`](https://extism.org/) & [`wazero`](https://wazero.io/), and
[`tuiffects`](https://github.com/Gaurav-Gosain/tuiffects), with
[Kitty](https://sw.kovidgoyal.net/kitty/) and [Ghostty](https://ghostty.org)
graphics support.

## License

Dual-licensed under `AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial` — see [LICENSE](./LICENSE) and [LICENSE-COMMERCIAL.md](./LICENSE-COMMERCIAL.md).
Standalone sibling modules [`nimbleterminal.dev/ntnodegraph`](https://github.com/NimbleTerminal/ntnodegraph) and [`nimbleterminal.dev/ntlayout`](https://github.com/NimbleTerminal/ntlayout) are licensed under the MIT License.
Third-party dependency and browser runtime notices are recorded in [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md).

Copyright (c) 2026 [Neomantra Corp](https://www.neomantra.com). All rights reserved.

----
Made with :heart: and :fire: by the team behind [Nimble Terminal](https://nimbleterminal.dev).
