# Milestone 16: 3D Spatial Multi-Panel Projection (`ntlayout/spatial`)

**Date:** 2026-11-15
**Status:** Implemented

## Context & Goal

Milestone 15 introduced `surface/layout@1` (`ntlayout/term` + `ntlayout/px`), composing multi-stream Nebula pipelines into terminal cells and a single flat `frame<rgba8>`. `nimbleterminal.dev/ntlayout/spatial` provides pure-Go 2D-to-3D panel projection across curved `Cylinder`s (concave control rooms or convex columns), `Plane`s, and camera-facing `Billboard`s. Milestone 16 exposes `ntlayout/spatial` inside Nebula so declarative CSS Grid and Flexbox layouts project onto multi-panel 3D walls in `gpu/scene3d@1` and `surface/nt3d@1` without scripting or duplicating layout specs.

## Key Decisions

1. **Shared Single-Atlas Architecture (`surface/layout@1.boxes` + `.frame` $\rightarrow$ `transform/spatial-layout@1` $\rightarrow$ `gpu/scene3d@1`)**
   - `surface/layout@1` already solves the 2D `ArenaTree` and renders all slots into a single `frame<rgba8>`. Adding a zero-parameter `boxes` (`json`) outlet (`LayoutBoxesPayload`: `{width, height, slots}`) streams exact pixel/cell slot rectangles downstream.
   - `transform/spatial-layout@1` (pure CPU, zero host capabilities required) consumes `boxes`—or solves its own standalone `"ntlayout": "1"` `layout` param when `boxes` is unwired—via `ntlayout/spatial` (`Cylinder`, `Plane`, `Billboard`). Each slot becomes a 3D panel with an exact column-major `transform` (`spatial.Mat4` $\rightarrow$ `nt3dmath.Mat4`) and normalized `uv_rect = [u0, v0, u1, v1]` cropping into the single shared `albedo` texture atlas, plus a `panel_scale` (`0.95` default) creating physical air-gaps between curved monitors even when the 2D layout uses merged zero gaps.
   - It emits two outlets: `scene` (`json` `Scene3DPayload`) and `table` (`table` of 3D world coordinates, meter dimensions, UV crops, and recommended DPI).
   - Packaged `graph/control-room-wall@1` in `nodes/stdlib/control-room-wall.yaml` (`transform/spatial-layout@1` + `gpu/scene3d@1` + `gpu/filter@1` bloom) for single-node convenience.

2. **`Scene3DPayload` Extensions & Sleek 3D Monitor Bezels (`nodes/gpu_scene3d.go`)**
   - Added `shape: "quad"` (unit XY quad matching `spatial.BasisTransform`) and `shape: "panel"` (self-luminous front screen quad + lit metallic `#1e293b` 3D backplate cuboid at `Z = -0.024m` so orbiting behind curved walls shows hardware monitor casings instead of backface-culled air).
   - Added `transform: [16]float64` (validated finite, exact `[0, 0, 0, 1]` affine row, positive determinant verified against `nt3d.Scene.SetTransform`), `uv_rect: [u0, v0, u1, v1]`, `unlit: bool`, `target: [3]float64`, and `camera_pos: [3]float64`.

3. **`RGBA16Float` WebGPU UV Scratch & Emissive Screen Mode (`gpu.go`)**
   - Upgraded `GPURuntime`'s `uvScratch` render target in `RenderScene3D` from 8-bit `RGBA8Unorm` (which quantized interpolated atlas UVs to `1/255` steps across wide text dashboards) to `Float16: true` (`TextureFormatRGBA16Float`), preserving smooth sub-pixel UV interpolation across WebGPU fragments.
   - Extended `maskUV.b` in `sceneUVCompositeWGSL` to distinguish untextured occluders (`< 0.25`, e.g. 3D monitor bezels), self-luminous `unlit` screens (`0.25..0.75`), and Blinn-Phong lit textured meshes (`>= 0.75`).

## Rejected Alternatives

- **Emitting `scene` directly from `surface/layout@1` (Option B):** Avoids one node in the graph, but bloats `surface/layout@1` (already 12 parameters) with 3D cylinder/camera parameters, prevents slicing pure GPU shader or video streams (`gpu/compute@1`, `source/video@1`) that do not pass through `surface/layout@1`, and sits upstream of camera yaw/pitch for `Billboard` tracking.
- **Monolithic `gpu/layout-wall@1` node (Option C):** Would duplicate `surface/layout@1`'s 8 slot inlets and `nttypeset`/`nthtml` painters plus `gpu/scene3d@1`'s camera/lighting pipeline, require the `gpu` capability even for pure spatial math, and fail to enrich `Scene3DPayload` for MCP and other scene producers.
