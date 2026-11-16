# Milestone 17: First-Class 3D `Scene` Values, Composable WGSL Shaders (`gpu/shader@1`), & 3D Viewer Camera Routing

**Date:** 2026-11-16
**Status:** Implemented

## Context & Goal

Through Milestone 16, Nebula's 3D pipeline relied on built-in procedural shapes (`torus`, `sphere`, `cube`, `cylinder`, `cone`, `diorama`) or JSON `Scene3DPayload` object lists, while custom GPU shaders were limited to fixed built-in presets in `gpu/compute@1` and `gpu/filter@1`. Downstream 3D CAD/SDF and creative-coding workflows (`sdfcad`, Shadertoy-style multi-pass procedural synthesis, and interactive 3D inspection in Nebula Studio) needed three cohesive primitives without adding scripting to `ntnodegraph`:

1. A first-class `scene` (`scene<format>`) port data type and immutable `nebula.Scene` runtime value supporting both eager triangle meshes and lazy polygon materialization (such as `scene<sdf>`).
2. A programmable, composable WGSL node (`gpu/shader@1`) supporting multi-channel GPU texture inputs (`ch0`..`ch2`), cycle-breaking temporal ping-pong feedback (`feedback`), and live pure-Go `naga` error diagnostics without faulting the graph.
3. Interactive mouse-drag orbit, pan, wheel zoom, double-click reset, and settle signaling in Split-Pane Nebula Studio's 3D Viewer routed cleanly to upstream 3D camera inlets via a bounded `Camera3DPose` JSON contract.

## Key Decisions

1. **Immutable `nebula.Scene` (`scene` / `scene<format>`) with Lazy Materialization (`scene.go`)**
   - Added `BaseScene` (`TypeScene`) in `nimbleterminal.dev/ntnodegraph` (`scene` accepts any `scene<format>` specialization such as `scene<sdf>`, `scene<nt3d>`, or `scene<gltf>`, mirroring `document<html|markdown>` and `frame<rgba8>`).
   - `nebula.NewScene` and `nebula.NewLazyScene` carry an optional format-specific immutable `Payload` (e.g., an analytical SDF tree for exact raymarching or 2D slicing) alongside cached `Objects(ctx) ([]SceneObject, error)` resolution (context cancellation errors are never cached), `NormalizeToUnit` world-bounds auto-fitting, and pure-Go `Scene.RenderPreviewFrame` thumbnail rendering for Studio tap/card previews.
   - Wired `geometry` (`scene`) inlets onto `gpu/scene3d@1` and `surface/nt3d@1`, plus a lazy `geom` (`scene`) outlet onto `transform/spatial-layout@1` and `graph/control-room-wall@1`.

2. **Composable Shadertoy-Style `gpu/shader@1` & Pure-Go `naga` Validation (`gpu_shader.go`, `nodes/gpu_shader.go`)**
   - `gpu/shader@1` accepts either a concise `shade(uv)` WGSL snippet (wrapped automatically with `uni: ShaderUniforms`, `sample0`..`sample2`, `sampleFeedback`, `fbm`, `palette`, `rot2d`) or a full `@fragment` / `@compute` WGSL module, bounded to `MaxWGSLShaderBytes` (`256 KiB`) and cached in a 16-entry SHA-256 LRU pipeline ring on `GPURuntime`.
   - `nebula.ValidateWGSL` parses, lowers, and validates WGSL in pure Go via `github.com/gogpu/naga` (`CGO_ENABLED=0`, `js/wasm`-clean) before GPU compilation. Syntax or type errors on live `wgsl` or `uniforms` inputs emit structured diagnostics on the `error` (`string`) outlet rather than faulting or stopping the node.
   - Marking `feedback` (`texture<rgba8>`) as a cold inlet (`InletHot["feedback"] = false`) pairs with `GPURuntime`'s 4-slot per-producer VRAM ring and `kind: frame` cycle-breaking edges (`echo.texture -> echo.feedback`) for zero-copy temporal trails and reaction-diffusion loops.

3. **Bounded `Camera3DPose` Contract & Presenter-Aware Studio Viewer Routing (`scene.go`, `studio/viewer_camera.go`)**
   - Standardized `nebula.Camera3DPose` (`yaw`, `pitch`, `zoom`, `distance`, `pan_x`, `pan_y`, `fov`, `projection`, `object`, `settled`, `reset`) with strict `8 KiB` fail-closed JSON validation (`DisallowUnknownFields`, finite range checks, non-null object check) and gave `camera` inlet poses highest priority over static `Scene3DPayload` cameras in `gpu/scene3d@1`.
   - `Model.resolveViewerCameraNodes` runs a bounded 8-hop reverse-edge BFS from the active tapped node or rendered surface to locate upstream `camera: json` sinks (`gpu/scene3d@1`, `surface/nt3d@1`, `transform/spatial-layout@1`), explicitly walking past `surface/nt3d@1` nodes configured as fullscreen 2D GPU texture presenters (`mesh: "quad"` with an incoming `texture` edge and no 3D `geometry`/`scene`/`trigger` edges) so mouse drag/wheel orbits upstream 3D scenes without hijacking pure 2D `gpu/shader@1` pipelines.
   - Dragging dispatches interactive poses (`settled: false`), and a `150ms` post-drag/wheel debounce tick dispatches `settled: true` so progressive SDF/raymarching nodes can refine full-resolution frames on rest.

## Rejected Alternatives

- **Embedding WGSL expressions or camera math inside `ntnodegraph` YAML:** Violates Core Principle #1 (*"The spec is a document, never a programming language"*). Keeping WGSL inside `gpu/shader@1`'s `code` parameter / `wgsl` string port preserves pure declarative topology.
- **Serializing full triangle meshes over JSON between nodes:** Multi-megabyte vertex/index arrays per frame destroy 60 Hz frame budgets; passing immutable in-memory `*nebula.Scene` handles (and GPU-resident `TextureHandle`s) keeps steady-state 3D + shader composition zero-copy.
- **Stopping Studio camera BFS unconditionally at `surface/nt3d@1`:** Because `surface/nt3d@1` defaults to `mesh: "quad"` to present upstream `gpu/scene3d@1 -> gpu/filter@1` textures via `ntpicture`, targeting `surface/nt3d@1.camera` in `quad` mode would switch `presentQuad` off and spin a flat postcard instead of orbiting `gpu/scene3d@1`.
