# Milestone 11 Design Note — GPU Video Dataflow, Cinema WGSL Filters, & `surface/video@1`

- **Date:** 2026-11-13
- **Packages:** `nimbleterminal.dev/nebula`, `nimbleterminal.dev/nebula/nodes`, `nimbleterminal.dev/nebula/examples/m11-gpu-video`, `nimbleterminal.dev/nebula/examples/m9-browser`
- **Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goal

Milestone 8 introduced GPU-resident `texture<rgba8>` dataflow (`gpu/compute@1`, `gpu/scene3d@1`, `gpu/filter@1`, `surface/nt3d@1`), and Milestone 9 brought WebGPU/CPU Studio pipelines into the browser (`js/wasm`). Milestone 11 extends Nebula into continuous broadcast and cinema video processing: feeding live or file-backed video streams through multi-stage WGSL filter boxes (including two-input green-screen chroma-key compositing) into a dedicated video monitor surface (`surface/video@1`) or 3D scene textures (`gpu/scene3d@1`), with zero intermediate CPU readback and zero steady-state GPU texture allocation churn.

### Outcome Summary
- **Capability-Scoped `FileHost` (`node.go`, `policy.go`, `engine.go`)**: Adds `HostServices.FS()` (`AuthorizeRead`, `OpenRead`) enforcing two-tier `fs:<scope>` checks (declared on `NodeSpec.Capabilities` AND granted by `Policy.Grants`), `..`/NUL/backslash rejection, `filepath.EvalSymlinks` symlink-escape confinement, regular-file verification, and `os.SameFile` TOCTOU verification. Zero changes were required in `internal/nodegraph`.
- **Multi-Backend `source/video@1` (`nodes/video_*.go`)**:
  - **Native (`!js`)**: OS-confined `ffmpeg` RGBA8 pipe (`ntmediabox.VerifyBinary` + `ntmediabox.Command` Seatbelt/Landlock sandbox when supported by the outer host) and `CGO_ENABLED=0` `libmpv` software `"rgb0"` frame stepping via `goffi` dynamic loading (`nodes/video_decode_mpv.go`).
  - **Browser (`js/wasm`)**: Capability-scoped `Host.FetchHTTP` -> `Blob` `URL.createObjectURL` -> offscreen `<video muted playsInline>` + 2D `<canvas>` pixel extraction (`nodes/video_decode_js.go`), ensuring `<video src>` never bypasses Nebula's `net:<host>` policy.
  - **Universal Pure-Go (native + `js/wasm`)**: Streaming `YUV4MPEG2` (`.y4m` 4:2:0, 4:2:2, 4:4:4, mono; fuzz-hardened via `FuzzY4MVideoDecode`), full-canvas animated `.gif`, and 5 procedural broadcast/cinema reels (`synth:cyber`, `synth:smpte`, `synth:tunnel`, `synth:scope`, `synth:greenscreen`).
- **14-Preset WGSL Cinema Filter Box & Zero-Churn Texture Pooling (`gpu.go`, `nodes/gpu_filter.go`)**:
  - Expands `gpu/filter@1` from 7 to 14 WGSL + CPU-fallback effects by adding `chromatic`, `pixelate`, `grade` (cinema teal/orange S-curve), `sharpen`, `kaleidoscope`, `chroma_key` (matte spill suppression + composite over cold `aux` GPU texture), and `glitch` (phase-animated horizontal tear + RGB split), plus a cold `phase` inlet.
  - Adds `texPool` and `softPool` recycling (`GPUStats.ReusedTextures`) inside `GPURuntime`: evicted `ntgpuimage.Texture`s are returned to dimension/usage-keyed pools and reused via `Texture.Update` on `UploadFrame` and `acquireRenderTargetLocked` across `RunCompute`, `RunFilter`, and `RenderScene3D`.
- **Broadcast Video Monitor `surface/video@1` (`nodes/video_surface.go`)**: Frame-bound GPU presentation surface supporting `mode: auto|kitty|glyph|halfblock|discard`, `fit: contain|cover|fill` letterbox/pillarbox/crop fitting, SMPTE `HH:MM:SS:FF` + FPS/decoder/GPU HUD (`meta` cold inlet), in-place DECSET 2026 terminal rewind, and Studio/MCP `FrameRenderEvent` delivery.
- **Runnable Example & Browser Studio Preset (`examples/m11-gpu-video`, `examples/m9-browser`)**: Ships `m11-gpu-video` (`task example-m11`, plus `-video`, `-decoder`, `-effect`, `-frames` CLI flags for arbitrary local video clips) and the interactive `video-fx` preset (`?preset=video-fx`) in Browser Nebula Studio.

---

## 2. Key Design Decisions

### 2.1 Capability-Scoped `FileHost` Before Any Native Media Subprocess or Library Touch
- **Choice:** Gate every local video path through `HostServices.FS().AuthorizeRead(path)` / `OpenRead(path)` at **both** `newVideoSourceNode` construction time and stream open time, resolving parent/target symlinks via `filepath.EvalSymlinks` and verifying `fsScopeCoversRealTarget` against both node capabilities and host `Policy.Grants`.
- **Why:**
  1. **Fail-closed before process spawn or `dlopen`:** Neither `ffmpeg` nor `libmpv` is ever invoked on an ungranted path or a symlink inside a granted directory (`fs:/clips/*`) pointing to `/etc/passwd`.
  2. **Transactional hot-reload safety:** Checking `FS().AuthorizeRead` inside `newVideoSourceNode` guarantees `Engine.Reload` / `ApplyEdits` rejects ungranted `source` edits atomically while keeping the prior video graph running uninterrupted.
  3. **macOS `/var -> /private/var` compatibility without weakening leaf confinement:** Resolving canonical directory prefixes while verifying leaf symlink targets reside inside the canonical scope handles macOS temporary directories seamlessly while still blocking leaf symlink escapes (`TestFileHostSymlinkEscapeBlocked`).

### 2.2 Multi-Tier `CGO_ENABLED=0` Video Decoding (`ffmpeg` + `ntmediabox`, `libmpv` `goffi`, Pure-Go `.y4m`/`.gif`/`synth:*`)
- **Choice:** Support `decoder: auto|ffmpeg|mpv|go` behind a narrow `videoFrameStream` interface (`NextFrame`, `Reset`, `Seek`, `Close`), keeping all builds strictly `CGO_ENABLED=0` and `GOWORK=off`.
- **Why:**
  1. **Real codec breadth with OS sandboxing:** `ntmediabox` (`v0.1.0`) verifies `ffmpeg` binary permissions and applies macOS Seatbelt / Linux Landlock process confinement (falling back cleanly after `VerifyBinary` when running inside an outer Seatbelt test sandbox where nested `sandbox_apply` is kernel-denied).
  2. **Pure-Go `libmpv` alternative without CGO:** Using `github.com/go-webgpu/goffi` (already in the dependency graph via `gogpu/wgpu`) to bind `libmpv`'s `"sw"` `"rgb0"` render context on a locked OS thread provides in-process seeking and decoding without violating `AGENTS.md` Principle 5 (`CGO_ENABLED=0`).
  3. **Hermetic CI, fuzzing, and `js/wasm` parity:** Built-in `.y4m`, `.gif`, and `synth:*` generators run identically on Linux/macOS/Windows CI and inside `GOOS=js GOARCH=wasm` with zero external binaries required.

### 2.3 Curated 14-Preset WGSL Shader Bank Over Inline Shader Source in YAML
- **Choice:** Add 7 fixed enum presets (`chromatic`, `pixelate`, `grade`, `sharpen`, `kaleidoscope`, `chroma_key`, `glitch`) parameterized by `strength`, `threshold`, `phase`, and `aux` (`texture<rgba8>`) rather than adding a `wgsl:` string parameter to `gpu/filter@1`.
- **Why:** Strictly enforces `AGENTS.md` Principle 1 (*"The spec is a document, never a programming language"*), ensures deterministic CPU software fallback parity for headless tests and non-WebGPU environments, and exposes clean enum dropdowns and numeric steppers in Nebula Studio's Inspector.

### 2.4 Eviction-Backed GPU Texture Pooling (`GPURuntime.texPool` / `softPool`)
- **Choice:** Intercept texture retirement in `GPURuntime.retireTextureLocked`: instead of immediately destroying evicted `ntgpuimage.Texture`s once producer/bridge VRAM rings rotate, cache up to 32 `(width, height, renderTarget)` textures in `texPool` (and `*image.NRGBA` buffers in `softPool`), reusing sampled textures via `wgpu.Queue.WriteTexture` (`tex.Update`) and render targets directly across `RunCompute`/`RunFilter`/`RenderScene3D`.
- **Why:** Continuous 24–60 fps video pipelines allocate 1 upload texture + N render-target textures every frame. Recycling evicted ring slots drops steady-state `wgpu.Device.CreateTexture` and 32-bit pixel slice allocations to **zero** after the initial ring warm-up (`GPUStats.ReusedTextures`, verified by `TestGPUTexturePoolingZeroChurn`).

---

## 3. Rejected Alternatives

1. **Inline WGSL Shader Strings in `gpu/filter@1` Params:**
   *Rejected.* Embedding shader source code in `graph.yaml` violates `AGENTS.md` Principle 1, breaks deterministic CPU software fallback parity, and expands the untrusted spec attack surface.
2. **Direct `<video src="https://...">` Loading in `js/wasm`:**
   *Rejected.* Setting `HTMLVideoElement.src` directly to a remote URL would let the browser's media stack follow cross-host redirects outside Nebula's `HostServices.FetchHTTP` capability policy. Fetching bytes through `Host.FetchHTTP` first and binding an in-memory `Blob` `objectURL` keeps browser media strictly fail-closed.
3. **CGO `ffmpeg` (`libavcodec`) Bindings:**
   *Rejected.* Violates `AGENTS.md` Principle 5 (`CGO_ENABLED=0` default build) and links complex C codec parsers directly into the Nebula host address space without process isolation.
