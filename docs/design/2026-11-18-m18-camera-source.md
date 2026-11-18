# Milestone 18 — Live Camera Capture (`source/camera@1` via `ntcamera`)

**Date:** 2026-11-18  
**Status:** Implemented (`nebula`, `nodes`, `cmd/nebula`, `examples/m18-camera`, `examples/m9-browser`)

## Summary

Milestone 18 integrates [`nimbleterminal.dev/ntcamera`](../../ntcamera) into Nebula's core node catalog as `source/camera@1` (`nodes/camera_source.go`, `nodes/camera_capture_native.go`, `nodes/camera_capture_js.go`), guarded by a fail-closed per-node `camera:<scope>` capability (`HostServices.Camera()`, `scopedCameraHost` in `policy.go`), while keeping `ntcamera` strictly MIT-licensed and Nebula-unaware.

## Key Decisions

1. **Unidirectional Dependency (`nebula` -> `ntcamera`)**
   - **Choice:** `ntcamera` and `ntcamera/browser` remain pure MIT media libraries with zero knowledge of Nebula (`Engine`, `Catalog`, `Value`), and `nebula/nodes` provides the `source/camera@1` adapter registered in `RegisterCore()`.
   - **Why:** Preserves `ntcamera`'s MIT license boundary, avoids module cycles, and makes `source/camera@1` available out-of-the-box in `nebula run`, `nebula edit` (Studio), `nebula mcp`, Browser Nebula Studio (`nebula-studio.wasm`), and downstream `nebula-apps` instruments without custom builds.

2. **Two-Tier Fail-Closed `camera:<scope>` Capability & Host-Only Worker Paths**
   - **Choice:** Added `"camera"` to `BackendProfile().Capabilities` (`backend.go`) and `CameraHost.AuthorizeDevice` (`node.go`, `policy.go`, `engine.go`). Non-`synth:*` devices require both a matching `NodeSpec.Capabilities` declaration (`camera:video0`, `camera:default`, or `camera:*`) and a matching `Policy.Grants` entry (`--cap camera:video0` / `--cap camera:*`), rejecting path-traversal strings (`/dev/video0`, `../video0`, `*`, whitespace/control chars) with `ErrDeviceBlocked`. Confined helper executable overrides (`CameraWorkerPath`, `CameraStagePath`, CLI `--camera-worker` / `--camera-stage`) live exclusively on host `Policy`, never in untrusted YAML `params`.
   - **Why:** Prevents sibling capability bleed and ensures an untrusted spec granted `--cap camera:video0` can never execute arbitrary host binaries via spec parameters.

3. **Portable Cross-Platform Defaults (`device: default`, `format: auto`, `synth:bars`)**
   - **Choice:** `format: auto` resolves automatically to `"BGRA"` on macOS (`darwin` AVFoundation worker), `"YUYV"` on Linux (`V4L2` MMAP worker), and browser `<video>`/`<canvas>` RGBA readback under `GOOS=js GOARCH=wasm`. `device: default` maps to `"default"` on macOS, `"video0"` on Linux, and `DeviceID: ""` in `ntcamera/browser.Options`. `device: synth:bars` (default) renders animated SMPTE color bars in pure Go with zero capabilities required.
   - **Why:** One declarative YAML graph works unchanged across macOS, Linux, Browser WebAssembly, and headless CI.

4. **Non-Blocking Browser Permission Lifecycle & Track Disposal**
   - **Choice:** Under `js/wasm`, `browserCameraDriver` opens `ntcamera/browser.Open` on a background goroutine (keeping Studio's 30 FPS UI responsive while the browser's `getUserMedia` permission prompt is open), paces frame polling via `nebula.SleepYield` (`setTimeout`), stops `MediaStream` tracks immediately on `play=false`, and cancels in-flight permission contexts on `Close()` / hot-reload so late grants never leak active camera tracks.

## Rejected Alternatives

- **`ntcamera` importing `nebula` to export `NodeDescriptor` directly:** *Rejected.* Violates unidirectional `nt*` dependency discipline, introduces a module cycle if `nebula` includes camera support by default, and crosses the MIT vs AGPL+Exception license boundary.
- **Exposing `worker_path` / `stage_path` in `source/camera@1` YAML `params`:** *Rejected.* An untrusted graph spec must never influence which binary `os/exec` launches on the host.
- **WASI guest implementation (`wasm/camera`):** *Rejected.* WASI Preview 1 guests are hermetically sandboxed without `/dev/videoN` `ioctl`/MMAP descriptors or browser `navigator.mediaDevices.getUserMedia` access.
