# Milestone 4 Design Note — WebAssembly Hosting (`wasm/*`)

**Date:** 2026-11-12  
**Packages:** `nimbleterminal.dev/nebula`, `nimbleterminal.dev/nebula/nodes`, `nimbleterminal.dev/nebula/internal/wasmabi`, `nimbleterminal.dev/nebula/internal/wasmguests/...`, `nimbleterminal.dev/nebula/examples/m4-wasm-hn`  
**Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goal

Milestone 4 introduces sandboxed third-party and portable node execution in Nebula:

> *Host Go-compiled WASI modules under wazero via the Extism Go SDK. Port the Hacker News typesetter to `wasm/neomantra.hn-typesetter@1`. Same graph, same result. Capability declarations enforced.*

It also resolves the architecture's explicit **Milestone 4 Revisit Point**: benchmarking per-call Extism copy-serialization overhead on a realistic 30-story Hacker News graph to determine whether message-rate Extism memory handles suffice or whether a custom shared-memory `wazero` ABI is required immediately.

### Outcome Summary
- **Zero lines changed in `internal/nodegraph`** (`internal/nodegraph` remains pure MIT data-model/validation code with zero WASM, scheduler, or host I/O dependencies).
- **Single-line spec swap:** Replacing `transform/hn-typesetter@1` with `wasm/neomantra.hn-typesetter@1` in `examples/m4-wasm-hn/hn-frontpage-wasm.yaml` produces a 1-node `type` diff against Milestone 2's `hn-frontpage.yaml` and byte-for-byte identical HTML and rendered terminal surface output.
- **`GOOS=js GOARCH=wasm` gate preserved:** Nebula owns the `NodeHost` interface (`wasm_host.go`), binding `ExtismNodeHost` (`github.com/extism/go-sdk v1.7.1` + `github.com/tetratelabs/wazero v1.12.0`) on `!js` builds (`wasm_extism.go`) and a clean `ErrWASMHostUnavailable` stub on `js` builds (`wasm_js.go`) ready for Milestone 9's browser `WebAssembly.Instance` backend.

---

## 2. Key Design Decisions

### 2.1 Nebula-Owned `NodeHost` Seam & Build-Tag Isolation
- **Choice:** `EngineOptions.NodeHost` and `HostServices.NodeHost()` expose a runtime-neutral `NodeHost` interface (`Compile` -> `WASMCompiledModule` -> `Instantiate` -> `WASMInstance.Invoke`). `NewWASMNodeDescriptor` adapts any `WASMModuleConfig` into a standard `NodeDescriptor` (`InputNode` or `FrameNode`).
- **Why:**
  1. Neither `internal/nodegraph`, `cmd/nebula`, nor `examples/` ever import `extism` or `wazero` directly.
  2. `ExtismNodeHost` caches compiled `extism.CompiledPlugin` artifacts keyed by `(SHA-256, maxMemoryPages)` so multiple WASM nodes share compiled machine code while instantiating strictly isolated linear memories.
  3. Browser (`GOOS=js GOARCH=wasm`) builds compile cleanly without pulling in POSIX syscall dependencies from `wazero`.

### 2.2 `"nebula:host/v1"` Host Contract & Binary `WireValue` Codec
- **Guest exports (WASI preview 1 reactor `-buildmode=c-shared`, `() -> i32`):**
  - `nebula_init() -> i32` (optional): called once during `NewEngine` to validate and cache static parameters before graph startup.
  - `nebula_on_input() -> i32`: called when a hot inlet arrives; Extism input buffer holds the UTF-8 hot inlet name.
  - `nebula_on_frame() -> i32`: called on clock ticks when `FrameBound: true`; Extism input buffer holds 24-byte `FrameTick` (`seq:u64`, `now_unix_nano:i64`, `delta_nano:i64` little-endian).
- **Host imports (`"nebula:host/v1"`, passing Extism memory handles `i64` freed immediately after copy):**
  - `read_inlet(name_ptr: i64) -> val_ptr: i64`: reads any hot or cold inlet from `InletState` (`0` if unpopulated).
  - `write_outlet(name_ptr: i64, val_ptr: i64) -> status: i32`: validates outlet existence/compatibility and **stages** the `Value` on the call context; staged values are emitted downstream only if the guest returns `StatusOK (0)`.
  - `get_param(name_ptr: i64) -> json_ptr: i64`: returns deterministic JSON bytes for a static node parameter (`0` if unset).
  - `log(level: i32, msg_ptr: i64)`: routes guest `info`/`warn`/`error` diagnostics through `EngineOptions.OnDiagnostic`.
  - `fetch_http(req_ptr: i64) -> resp_ptr: i64`: delegates outbound HTTP `GET`/`HEAD` through `HostServices.FetchHTTP` so per-node capability checks, DNS/IP literal SSRF blocking, redirect re-verification, and 16 MiB body limits apply identically to WASM and native Go nodes.
- **Value serialization & `Frame` prohibition:**
  - `internal/wasmabi` defines a compact, bounded (`MaxWireBytes = 16 MiB`), deterministic binary envelope (`NBL1` magic + 1-byte tag + scalar/byte slices) covering `bool`, `number`, `string`, `bytes`, `json`, `document`, `event`, and `texture`.
  - Raw CPU `Frame` buffers are **explicitly forbidden** from crossing the WASM linear-memory boundary (`ErrFrameCopyForbidden`), whereas GPU `TextureHandle` values cross by lightweight 26-byte handle (`ID`, `Width`, `Height`, `Format`).

### 2.3 Fail-Closed Sandbox Confinement & Fault Isolation
- **Blocking Extism's built-in HTTP bypass:** `extism/go-sdk` exposes `extism:host/env.http_request` backed by `http.DefaultClient`, which would bypass Nebula's SSRF dialer if `Manifest.AllowedHosts` were populated. `ExtismNodeHost` hard-wires `AllowedHosts: nil`, `AllowedPaths: nil`, and `MaxHttpResponseBytes: 0`, causing any guest call to `extism:host/env.http_request` to trap immediately and forcing all network I/O through `nebula:host/v1.fetch_http`.
- **Zero ambient WASI authority:** Every module runs with an empty `wazero.NewFSConfig()`, empty environment/args, and `io.Discard` stdout/stderr.
- **Bounded memory, timeouts, and trap recovery:** `wazero.NewRuntimeConfig().WithCloseOnContextDone(true).WithMemoryLimitPages(maxPages)` enforces a 64 MiB default linear-memory ceiling (`1024` pages) and preempts infinite loops on per-call timeout (`DefaultWASMCallTimeout = 5s`) or engine cancellation.
- **Clean status codes vs fatal faults:** Recoverable guest errors return `StatusError (100)`, `StatusUnknownPort (101)`, or `StatusCapabilityDenied (102)` without corrupting WASI reactor state. By contrast, WASM traps (`rc = 1`, e.g., `unreachable`, OOM, timeout), Go WASI `panic` (`*sys.ExitError` `proc_exit(2)`), or `StatusFatal (109)` discard any staged outlets, close the poisoned `extism.Plugin` instance, and return `ErrFatalNode` so the coordinator marks only that node `faulted` while sibling pipelines continue running.

### 2.4 Pure-Go WASI Guest PDK & Reproducible Reactor Artifacts
- **Choice:** `internal/wasmguests/pdk` uses standard Go 1.24+ `//go:wasmimport` and `//go:wasmexport` directives with zero `unsafe` pointers or TinyGo toolchain requirements. `internal/tools/buildwasm` compiles `hn-typesetter` and `testprobe` deterministically (`GOOS=wasip1 GOARCH=wasm -buildmode=c-shared -trimpath -buildvcs=false -ldflags="-s -w -buildid="`) into reproducible `.wasm.gz` assets (`~1.3 MB` gzipped) verified in CI via `task wasm-guests-check`.

---

## 3. Milestone 4 Revisit Point — Empirical Benchmark Analysis

Measured on Apple M5 Max (`darwin/arm64`, `GOWORK=off CGO_ENABLED=0`, 30-story Hacker News JSON payload = `5,838 B`):

| Benchmark | Implementation | Latency / Wave | Host Heap / Wave | Host Allocs / Wave | Share of 16.67 ms (60 Hz) |
|---|---|---:|---:|---:|---:|
| `BenchmarkHNTypesetterNativeVsWASM` | `transform/hn-typesetter@1` (Native Go) | `41.1 µs` | `69.5 KB` | `416` | `0.25%` |
| `BenchmarkHNTypesetterNativeVsWASM` | `wasm/neomantra.hn-typesetter@1` (Extism/wazero WASI) | `2.73 ms` | `742.9 KB` | `332` | `16.4%` |
| `BenchmarkFullHNGraphWaveNativeVsWASM` | Native Full Wave (`bytes -> json -> typeset -> nthtml`) | `1.23 ms` | `3.65 MB` | `6,878` | `7.4%` |
| `BenchmarkFullHNGraphWaveNativeVsWASM` | WASM Full Wave (`bytes -> json -> wasm -> nthtml`) | `3.85 ms` | `4.32 MB` | `6,773` | `23.1%` |

### Decision on Extism vs Custom Shared-Memory `wazero` ABI
1. **Keep Extism Go SDK (`v1.7.1`) for Milestone 4+ message-rate WASM nodes.** A full 30-story Hacker News wave—including `bytes -> json` coercion, WASI JSON parsing + HTML typesetting, and full `nthtml` DOM/CSS/TTY surface rendering—completes in **3.85 ms** (`< 24%` of a single 60 Hz frame budget) for work triggered at HTTP-poll or user-input cadence.
2. **Where the 2.69 ms / 743 KB overhead comes from:**
   - Inside the guest, standard Go WASI `encoding/json` reflection and `WithCloseOnContextDone(true)` preemption checks account for ~2.2 ms.
   - Across the boundary, each Extism handle operation (`CallWithContext`, `AllocWithContext`, `LengthWithContext`, `FreeWithContext`) invokes Extism's embedded kernel module via `wazero`, allocating ~64 KB of temporary host WASM call-stack state per nested call (~11 calls -> ~743 KB/op).
3. **Architectural validation:**
   - That exact per-call cost empirically confirms Nebula's decision to **forbid CPU `Frame` copies** (`ErrFrameCopyForbidden`) while passing GPU `TextureHandle`s by 26-byte value.
   - Because `NodeHost` is a private Nebula seam, a direct zero-copy `wazero` `NodeHost` can be added later for high-frequency micro-event/DSP workloads without changing `internal/nodegraph`, node YAML specs, or `NewWASMNodeDescriptor`.

---

## 4. Rejected Alternatives

1. **Go `plugin` Package (`.so` / `.dylib` Dynamic Loading):**
   *Rejected.* Violates Core Principle #5 (`CGO_ENABLED=0`, no `plugin` package), provides zero memory or capability sandboxing, and cannot run on `js/wasm` or cross-platform builds.
2. **Allowing Guests to Call `extism:host/env.http_request` via `Manifest.AllowedHosts`:**
   *Rejected.* `extism/go-sdk` executes `http_request` through Go's default `http.DefaultClient`, which would bypass Nebula's private-network SSRF dialer, redirect capability re-checks, and `Policy.HTTPTransport` hermetic testing hooks. Routing all guest HTTP through `nebula:host/v1.fetch_http` enforces one security path everywhere.
3. **Requiring TinyGo to Build Guest WASM Modules:**
   *Rejected.* Standard Go (`GOOS=wasip1 GOARCH=wasm -buildmode=c-shared`) builds reactor modules directly with the existing Go toolchain (`CGO_ENABLED=0`), sharing `internal/hntypeset` and `internal/wasmabi` with zero external compiler dependencies and reproducible `--check` verification in CI.
4. **Copying Raw RGBA `Frame` Pixel Buffers Across WASM Linear Memory:**
   *Rejected.* Copying multi-megabyte frames at 60 Hz across Extism memory handles would saturate frame time and GC pressure; visual pipelines keep pixel buffers on host surfaces or pass lightweight `TextureHandle` descriptors.
