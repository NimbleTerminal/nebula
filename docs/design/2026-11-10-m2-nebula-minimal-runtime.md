# Milestone 2 Design Note — Nebula Minimal Runtime

**Date:** 2026-11-10  
**Packages:** `nimbleterminal.dev/nebula`, `nimbleterminal.dev/nebula/nodes`  
**Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goals

Milestone 2 delivers the minimal native Nebula dataflow runtime consuming `internal/nodegraph` specs without adding any timing, push/pull, or I/O concepts to `internal/nodegraph`. Specifically, Milestone 2 runs the Hacker News pipeline (`source/http@1 -> transform/hn-typesetter@1 -> surface/nthtml@1`) from a YAML spec on disk while establishing Max/MSP hot and cold inlets, `signal` / `frame` / `event` edge delivery policies, a 60 Hz frame clock, fail-closed host capability enforcement, and node fault isolation.

---

## 2. Key Design Decisions

### 2.1 Single Coordinator Actor Loop + Supervised Source Goroutines
- **Choice:** `nebula.Engine` executes all graph routing, inlet state updates, synchronous `signal`/`event` waves, and frame-tick flushes inside a single deterministic coordinator goroutine, while autonomous `SourceNode`s (`source/http@1`, `source/timer@1`) run in supervised background goroutines that push onto a bounded `ingressCh`. In-loop `OnInput` and `OnFrame` evaluations emit via a synchronous slice-backed `loopEmitter` rather than writing back onto `ingressCh`.
- **Why:**
  1. **Zero data races and zero lock ordering hazards** across inlet state maps, `frame` edge mailboxes, and `FrameBound` dirty flags.
  2. **Self-deadlock impossibility:** A node emitting many messages inside `OnInput` or `OnFrame` never blocks on a channel read only by the coordinator itself.
  3. **Single-threaded observer callbacks:** Source exit/fault events and background `HostServices.Logf` messages are funneled back to the coordinator loop so `OnDiagnostic` and `OnRender` both run strictly single-threaded on the coordinator goroutine, and faulting sources are marked `faulted`, closed after `Run` unwinds, and isolated identically to `OnInput`/`OnFrame` faults.
  4. **Hot-reload readiness (Milestone 5):** Keeping all live topology and inlet state owned by one coordinator loop means `Reload(newSpec)` in Milestone 5 will swap routing tables atomically between waves without pausing or locking dozens of per-edge goroutines.

### 2.2 Keeping Hot/Cold Inlets and `FrameBound` Scheduling in `NodeDescriptor`
- **Choice:** `nebula.NodeDescriptor` wraps `nodegraph.TypeDef` with `InletHot map[string]bool` and `FrameBound bool`. `IsInletHot` implements Max/MSP's rule: `TypeDef.Inlets[0]` is hot (`true`) and `TypeDef.Inlets[1:]` are cold (`false`) unless explicitly overridden in `InletHot`.
- **Why:** `internal/nodegraph` stays 100% free of push-based execution concepts so pull-based material compilers and event-driven workflow engines can share the same `TypeDef` schema. Cold arrivals update `InletState` in place (`Stats.ColdUpdates`) without invoking `OnInput` or marking `FrameBound` surfaces dirty.

### 2.3 `signal`, `frame`, and `event` Edges + `frame` Cycle Breaking
- **Choice:**
  - `signal` edges deliver every emitted `Value` in canonical FIFO wave order (bounded by `MaxStepsPerWave = 65,536`). When targeting a `FrameBound` surface (`surface/nthtml@1`), hot arrivals update the surface's inlet state and set `dirty = true`, coalescing actual rendering onto the next `Clock` tick (default 60 Hz).
  - `frame` edges latch only the latest `Value` per edge slot until the next `Clock` tick, dropping older values (`Stats.FrameCoalesced`). `BackendProfile()` declares `CycleBreakingEdgeKinds: ["frame"]`, allowing feedback loops across `frame` edges while statically rejecting zero-delay synchronous `signal`/`event` cycles.
  - `event` edges carry trigger/bang semantics (`BangValue` / `EventValue`).
  - `ManualClock` + `Engine.Inject` + `Engine.Barrier` allow deterministic, sleep-free unit tests of frame boundaries and feedback loops.

### 2.4 Portable `Document` Representation Backed by Real `nthtml` & `nttypeset`
- **Question:** Should `nebula.Document` wrap an in-memory `*nthtml.Result` pointer or constrained HTML/CSS markup bytes with lazy host-side parsing?
- **Choice:** `nebula.Document` stores immutable UTF-8 constrained HTML/CSS bytes (`NewDocument`) alongside a lazy, mutex-guarded `*nthtml/document.Document` cache, and `surface/nthtml@1` renders it through `nimbleterminal.dev/nthtml/document` (`TTY` mode) and `nimbleterminal.dev/nthtml/typeset` + `nttypeset` (`raster` RGBA8 frame mode).
- **Why:** In Milestone 4, `transform/hn-typesetter@1` will be compiled to `GOOS=wasip1 GOARCH=wasm` behind an Extism-style byte ABI where Go pointers cannot cross linear memory. Using constrained HTML/CSS bytes as the wire format means native Go nodes (M2) and sandboxed WASI nodes (M4) produce the exact same `document` payload with zero adapter glue.

### 2.5 Two-Gate Fail-Closed Capability & SSRF Enforcement
- **Choice:** Zero-value `nebula.Policy{}` grants nothing.
  1. **Load-time gate:** `VerifySpecCapabilities` checks every node's declared capabilities against `Policy.Grants` before instantiating any node.
  2. **Call-time per-node gate (`scopedHTTPFetcher`):** Each node receives a `HostServices` bound only to the intersection of *that node's* declared `net:` capabilities and `Policy.Grants` (so sibling node grants never bleed across nodes). Every request and redirect target (capped at 5 redirects, blocking `https -> http` downgrades) is re-authorized, response bodies are capped (`DefaultMaxResponseBytes = 4 MiB`), and native `DialContext` vets resolved `netip.Addr`s against loopback, RFC 1918, link-local (`169.254.0.0/16`), CGNAT, multicast, and IPv6 transition ranges (NAT64, 6to4, Teredo, IPv4-compatible, matching `ntbrowser/netpolicy`) unless `AllowPrivateNet` is explicitly set.

---

## 3. Rejected Alternatives

1. **Goroutine-per-Node with Buffered Go Channels per Edge:**
   *Rejected.* Spawning goroutines and Go channels per edge obscures `frame` coalescing (dropping older buffered items requires racy select-drain loops), complicates deterministic topological frame evaluation, and makes live hot-reload rewiring (Milestone 5) prone to deadlocks and dropped in-flight state.
2. **Allowing Nodes to Call `net/http.DefaultClient` Directly:**
   *Rejected.* Direct socket access by native nodes would bypass host redirect vetting, private-IP SSRF protections, per-node capability isolation, and `Policy.HTTPTransport` hermetic testing, and would diverge from the WASI host-I/O model coming in Milestone 4.
3. **Enabling `wasm/` and `gpu/` Namespaces in `BackendProfile()` Prematurely:**
   *Rejected.* Guiding Principle #5 states that a runtime announces only the node types and namespaces it can actually execute today. `BackendProfile()` declares `source`, `transform`, and `surface` in Milestone 2; `wasm` will be added in Milestone 4 and `gpu` in Milestone 8.
