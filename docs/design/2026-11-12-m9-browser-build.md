# Milestone 9 Design Note — Browser Build & Nested WASI Hosting

- **Date:** 2026-11-12
- **Packages:** `nimbleterminal.dev/nebula`, `nimbleterminal.dev/nebula/nodes`, `nimbleterminal.dev/nebula/studio`, `nimbleterminal.dev/nebula/examples/m9-browser`, `web/`
- **Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goal

Milestone 9 completes the 9-milestone Nebula roadmap by compiling Nebula's push-based dataflow runtime, `ntnodegraph` visual editor, Split-Pane Nebula Studio, WebGPU/3D pipeline, and WASI preview 1 guest hosting directly to `GOOS=js GOARCH=wasm` running locally inside the NimbleTerminal browser stack (`booba` + `ntwebterm` / `ghostty-vt.wasm`):

> **Milestone 9 — Browser build:** Nebula and editor compiled to `js/wasm` running inside NT Browser.

### Outcome Summary
- **Browser WebAssembly Guest Host (`JSNodeHost` in `wasm_js.go`)**: Full nested WASI preview 1 guest hosting inside `GOOS=js GOARCH=wasm` backed by `globalThis.WebAssembly`. Unifies `wasm/neomantra.hn-typesetter@1` embedding across native (`Extism`/`wazero`) and browser (`JSNodeHost`) targets with byte-for-byte HTML, ANSI TTY, and RGBA8 pixel parity (`TestJSWASMHNTypesetterParityWithNativeGo`, `TestM4WASMHNExample`).
- **Zero-`BigInt` Pure-WASM `i64` ABI Trampoline (`buildABIBridgeWASM`)**: Synthesizes a tiny, deterministic WebAssembly v1 trampoline module at `Compile` time that lowers 64-bit `i64` parameters into `(lo: i32, hi: i32)` pairs and `i64` return values into an 8-byte scratch cell, completely avoiding Go 1.27 `wasm_exec.js` / `syscall/js` `BigInt` ref-table leaks and `bad type flag` panics while remaining compliant with strict browser Content-Security-Policy (`'wasm-unsafe-eval'`, zero JS `eval`/`new Function`).
- **Zero-Server Browser Nebula Studio (`examples/m9-browser`, `web/`)**: Runs Split-Pane Nebula Studio (`booba.Run` + `ntwebterm` + OSC 7501 `bubblehelp` Terminal Actions) 100% client-side in the browser with Kitty pixel graphics (`RenderVector` Bezier canvas + `surface/nt3d@1` / `surface/image@1` / `surface/nthtml@1`), WebGPU `navigator.gpu` (`ntgpuimage` async `requestAnimationFrame` pump + `software` CPU fallback), presets (`gpu-3d`, `wasm-hn`, `live-hn`), and canonical YAML `Ctrl+S` export (`localStorage` + `.yaml` Blob download via `studio.Config.OnSave`).
- **End-to-End Headless Browser Verification (`task test-wasm`, `task build-wasm-site`)**: Automated `go_js_wasm_exec` unit suite across all 10 runtime/editor/MCP/example packages plus headless Node `booba` bridge smoke tests (`scripts/check-site.mjs`, `scripts/smoke-wasm.mjs`) exercising `nebula-studio.wasm` on both `gpu-3d` and nested-WASI `wasm-hn`.

---

## 2. Key Design Decisions

### 2.1 Zero-Server Client-Side Execution via `booba` + `ntwebterm` + OSC 7501
- **Choice:** Compile `./examples/m9-browser` directly to `web/demos/nebula-studio.wasm` using `booba.Run` (`nimbleterminal.dev/booba v0.13.0`), stage `ntwebterm` + `ghostty-vt.wasm` + `wasm_exec.js` via `go tool booba-assets --no-index web/`, and expose clickable host toolbar controls via OSC 7501 Terminal Actions (`bubblehelp.NewModelWithFallback`).
- **Why:**
  1. **Single codebase across native TTY and browser:** The exact same Bubble Tea v2 `studio.Model`, `editor.Model`, `ntpicture` Kitty graphics encoder, and `nebula.Engine` run in native terminals and inside `ntwebterm` without browser-only UI forks.
  2. **Zero backend server:** Static file hosting serves the entire Studio (`index.html`, `ntwebterm`, `nebula-studio.wasm`), keeping untrusted graph edits, WASI sandboxes, and GPU rendering completely local to the user's browser tab.

### 2.2 Isolated Extism Handle Arena & Binary Section-5 Memory Ceiling in `JSNodeHost`
- **Choice:**
  1. Parse guest WASM sections in pure Go (`inspectAndCapWASMModule`) and rewrite Section 5 (`memory`) limits so `effectiveMax = min(declaredMax, MaxMemoryPages)` (default `1024` pages = 64 MiB) before passing bytes to `new WebAssembly.Module(...)`.
  2. Store Extism memory handles (`"extism:host/env"`) in a per-instance host-side byte-block arena (`ptr = blockID << 28`, capped at `32 MiB` live bytes per call, scrubbed at every `Invoke` exit) completely separate from the guest's WASI linear memory (`inst.exports.memory`).
- **Why:**
  1. **Engine-enforced 64 MiB ceiling:** Rewriting Section 5 makes V8/JavaScriptCore/SpiderMonkey reject `memory.grow` past 64 MiB directly inside the WASM VM (`TestJSWASMFaultOOMTextureAndHotReload/fault_oom`), matching native `wazero.WithMemoryLimitPages`.
  2. **Zero guest-heap aliasing:** Nebula's PDK (`internal/wasmguests/pdk`) accesses Extism handles exclusively via `alloc`/`free`/`length`/`load_u64`/`load_u8`/`store_u64`/`store_u8`. Keeping handles out of guest linear memory prevents heap corruption and catches out-of-bounds or use-after-free handle operations in $O(1)$ time as `ErrFatalNode`.

### 2.3 Synthesized Pure-WASM `i64` ABI Trampoline (`buildABIBridgeWASM`)
- **Choice:** At `Compile` time, inspect the guest module's Section 1 (`Type`) and Section 2 (`Import`) signatures and synthesize a ~300-byte WebAssembly v1 `jsBridgeMod` alongside `jsMod`:
  - Every host import taking or returning `i64` (`extism:host/env.*`, `nebula:host/v1.*`, `wasi_snapshot_preview1.clock_time_get`) is exported by `jsBridgeMod` with its exact guest WASM signature, splitting each `i64` argument via `i32.wrap_i64` / `i64.shr_u(..., 32)` into two `i32` JS `Number`s and loading `i64` return values from a fixed 1-page scratch cell (`retView`).
  - Unsupported WASI preview 1 syscalls (`path_open`, `fd_seek`, `poll_oneoff`, etc.) are emitted directly inside `jsBridgeMod` as 2-instruction pure-WASM stubs returning `EBADF` (`8`) or `ENOSYS` (`52`) without crossing into JS or Go.
  - Every `js.FuncOf` callback is wrapped in a panic recovery guard (`bindFunc`) so a Go panic can never unwind across Go's `js/wasm` `_resume` stack boundary.
- **Why:**
  1. **Eliminates Go `wasm_exec.js` `BigInt` hazards:** Go 1.27's `wasm_exec.js` `storeValue` assigns `typeFlag = 0` (`typeFlagNone`) to JavaScript `BigInt` values, causing `(js.Value).Type()` to panic with `"bad type flag"` and omitting `finalizeRef` GC finalizers (leaking every unique `BigInt` in `this._values` forever). Lowering `i64` to `(i32, i32)` inside WebAssembly ensures **zero** `BigInt`s ever enter `wasm_exec.js`.
  2. **Strict CSP compatibility:** Synthesizing standard WASM bytecode uses `WebAssembly.Module` (`'wasm-unsafe-eval'`), avoiding `eval` / `new Function` (`'unsafe-eval'`).

### 2.4 Deadlock-Safe Synchronous Guest HTTP vs Async Browser `source/http@1`
- **Choice:** Tag `JSNodeHost.Invoke` contexts with `withSyncWASMCall(ctx)` in `policy.go`:
  - Capability and URL/scheme checks still run first and fail closed (`ErrCapabilityDenied`).
  - Custom synchronous `Policy.HTTPTransport` implementations execute normally in tests and embedded hosts.
  - Default browser `http.DefaultTransport` (which awaits an async JS `fetch()` Promise on the single-threaded Go `js/wasm` event loop) is rejected cleanly with an actionable message directing browser graphs to wire `source/http@1` upstream into the WASM node's inlet (`live-hn-studio.yaml`).
- **Why:** Calling an async JS Promise from inside a synchronous guest WASM host import without JSPI would deadlock the browser's single thread; `source/http@1` runs in its own Go goroutine outside guest WASM stacks and streams fetched bytes cleanly into `wasm/neomantra.hn-typesetter@1`.

---

## 3. Rejected Alternatives

1. **Backend WebSocket / PTY Server for Browser Studio:**
   *Rejected.* Requiring a server-side Go process to stream terminal bytes over WebSockets adds server deployment cost, network latency on 60 Hz canvas drags, and server-side multi-tenant sandboxing risk. Compiling Nebula Studio directly to `js/wasm` inside `booba` + `ntwebterm` runs locally at native frame rates from static files.
2. **JavaScript `new Function(...)` Wrappers for `BigInt` Lowering:**
   *Rejected.* Dynamically evaluating JS source strings requires `'unsafe-eval'` in Content-Security-Policy headers, which security-hardened deployments forbid. Generating a tiny WebAssembly v1 trampoline binary uses the exact same `'wasm-unsafe-eval'` capability already required to instantiate WASM modules.
3. **Sharing Guest WASI Linear Memory for Extism Handles:**
   *Rejected.* Carve-outs or bump allocators inside `inst.exports.memory` risk colliding with the guest Go/Rust WASI allocator or having pointers invalidated across `memory.grow` detachments. A separate host-managed handle table is simpler, faster, and memory-safe.
