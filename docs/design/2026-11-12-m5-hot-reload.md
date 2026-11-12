# Milestone 5 Design Note — Live Hot Reload

**Date:** 2026-11-12  
**Packages:** `nimbleterminal.dev/nebula`, `nimbleterminal.dev/nebula/cmd/nebula`, `nimbleterminal.dev/nebula/examples/m5-hot-reload`  
**Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goal

Milestone 5 delivers live Max/MSP-style graph patching while Nebula is running:

> *Editing the spec while running rewires the graph without restarting unaffected nodes. This is the core Max experience and a first-class requirement.*

This milestone directly lays the live runtime foundation for **Milestone 6 (`ntnodegraph` visual editor)** and **Milestone 7 (MCP server)**, both of which mutate a running graph via declarative spec reloads and atomic `nodegraph.EditOp` batches.

### Outcome Summary
- **Zero lines changed in `internal/nodegraph`**: Milestone 1's `nodegraph.Diff` (`SpecDiff.HasRuntimeChanges()`, `NodeChange.RuntimeChanged()`) and `nodegraph.ApplyEdits` already express the exact structural delta needed for incremental hot reload, keeping `internal/nodegraph` pure MIT data-model code.
- **Zero-restart rewiring**: Adding, removing, or reconnecting edges (`signal`, `frame`, `event`), splicing new transforms/surfaces, or editing `ui` / `groups` / metadata leaves unaffected native Go and WASI WebAssembly nodes continuously running—preserving live `SourceNode` goroutines, cold `InletState` latches, WASI linear memory, and untouched `kind: frame` mailbox slots.
- **Transactional fail-closed safety**: Invalid specs, cycles, ungranted capabilities, or node constructor / WASI `nebula_init` failures roll back atomically before touching any running node, closing any temporary pre-constructed nodes and keeping the prior graph live.
- **CLI & file watching**: `nebula.WatchSpecFile` and `nebula run --watch` follow atomic editor rename-saves, report broken saves once without crashing the running pipeline, and recover automatically on the next valid save.

---

## 2. Key Design Decisions

### 2.1 Coordinator-Serialized `Reload` & `ApplyEdits`
- **Choice:** `Engine` exposes three live inspection/mutation methods safe from any goroutine before or during `Engine.Run`:
  - `Spec() *nodegraph.Spec` (returns a defensive `Clone()` under `stateMu.RLock()`)
  - `Reload(ctx context.Context, next *nodegraph.Spec) (ReloadReport, error)`
  - `ApplyEdits(ctx context.Context, ops ...nodegraph.EditOp) (ReloadReport, error)`
- **Why serialize `ApplyEdits` on the coordinator:** If two callers (e.g., Milestone 6's UI editor and Milestone 7's MCP tool) called `eng.Spec()` + `nodegraph.ApplyEdits` + `eng.Reload` off-thread concurrently, the second caller could overwrite the first caller's edit. Sending `ops` directly to the coordinator (`reloadReq`) applies `nodegraph.ApplyEdits(e.spec, e.catalog.Registry(), e.backendProfile(), ops...)` sequentially against the exact live spec.
- **Zero hot-path lock overhead:** `stateMu` is acquired for writes only during `applyReload` swaps and for reads only in external `Spec()` / `Node(id)` inspection. Hot-path message waves, cold-inlet latching, and 60 Hz frame ticks remain 100% single-owner on the coordinator goroutine with zero mutex acquisitions.

### 2.2 Node Survival vs. Restart Rules
Given `diff := nodegraph.Diff(e.spec, next)`:
1. **Metadata / UI-only fast path (`!diff.HasRuntimeChanges()`):**
   Moving nodes (`ui`), editing `groups`, or updating `name` / `metadata` swaps `e.spec` in place, increments `Stats.Reloads`, and returns `RuntimeChanged: false` with every node in `KeptNodes`—zero allocations of node runtimes or edge tables.
2. **Kept nodes (`id` in both specs and `!NodeChange.RuntimeChanged()`, plus not `faulted`):**
   - Retain the exact `*nodeRuntime` pointer, `Node` instance, `SourceNode` goroutine, and WASI `extism.Plugin` linear memory.
   - Recompute inbound/outbound edge tables against the new topology and retain cold `InletState` values for all inlets that still exist.
   - Retain pending `kind: frame` mailbox slots whose `(toNode, toPort)` still has at least one `kind: frame` edge in `next`, dropping disconnected frame slots so stale frames never fire on removed wires.
3. **Restarted nodes (`TypeChanged`, `CapabilitiesChanged`, `ChangedParams`, or previously `faulted`):**
   - Newly constructed from `Catalog` (including fresh capability-scoped `HostServices` and WASI `nebula_init`) *before* any live node is stopped.
   - Reviving a previously `faulted` node on reload lets users fix a bad parameter or transient guest fault by saving the spec without restarting unaffected siblings.
4. **Transactional rollback:**
   - Validation (`Validate` + `VerifySpecCapabilities`) and construction of all `AddedNodes` + `RestartedNodes` happen up front in deterministic sorted ID order.
   - If any constructor fails, every newly constructed temporary node is immediately `Close()`d in reverse order and `applyReload` returns the error with `e.spec`, `e.nodes`, and live sources completely untouched.

### 2.3 Deadlock-Free `SourceNode` Retirement & Stale-Event Isolation
Replacing or removing a live `SourceNode` while messages are in flight introduces three concurrency hazards that Nebula handles explicitly:
1. **Draining pre-reload emissions first:** Before swapping topology, `drainQueuedIngress()` processes buffered emissions already sitting in `ingressCh` under the *old* routing table so pre-reload events are delivered deterministically.
2. **Unblocking full-ingress emitters (`asyncEmitter.doneCh`):** If a chatty `SourceNode` blocks on a full `ingressCh` while calling `out.Emit(context.Background(), ...)`, waiting for `<-oldNR.sourceDone` on the coordinator would deadlock unless `Emit` also selects on per-node cancellation. Each `SourceNode` gets its own `nodeCtx, cancel := context.WithCancel(runCtx)` wired into `asyncEmitter.doneCh`, guaranteeing `oldNR.sourceCancel()` unblocks `Emit` immediately (`ErrEngineStopped`) so `Run` exits before `oldNR.closeOnce()` runs in reverse topological order.
3. **Pointer-tagged `asyncEmission` and unbounded `pendingExits`:**
   - Tagging `asyncEmission` and `sourceExitEvent` with `source *nodeRuntime` + `source.retired` ensures any residual emission or exit notification from a retired `"hn"` source is silently discarded rather than routed through or faulting a newly started `"hn"` replacement.
   - Replacing a fixed-size `sourceExitCh` with mutex-queued `pendingExits` + 1-buffered `sourceExitNotifyCh` prevents exit-channel saturation regardless of how many sources are added and removed over long-running editing sessions.

### 2.4 `WatchSpecFile` & `nebula run --watch`
- **Choice:** `WatchSpecFile` polls the spec path at a configurable interval (`DefaultWatchInterval = 150ms`), reads at most `DefaultMaxSpecBytes + 1` bytes (`1 MiB`), and compares SHA-256 content digests before parsing (`ParseJSON` for `.json`, `ParseYAML` otherwise) and calling `eng.Reload`.
- **Why bounded SHA-256 polling:**
  1. Follows atomic write-temp + `os.Rename` saves (`vim`, Neovim, VS Code, `nebula fmt -w`) seamlessly without losing inode watches.
  2. Tracks `lastAttemptedSum` separately from the last valid reload so saving a broken YAML file invokes `OnError` **once** while the live graph keeps running, and restoring the prior valid content triggers a clean reload if needed.
  3. Uses 100% pure Go `os` / `crypto/sha256` with zero platform-specific `kqueue`/`inotify` dependencies, keeping `GOOS=js GOARCH=wasm` builds green.

---

## 3. Rejected Alternatives

1. **Full-Graph Restart on Spec Edit:**
   *Rejected.* Restarting the entire `Engine` resets `source/http` poll timers, drops latched cold-inlet state (causing blank surfaces until upstream sources emit again), and destroys stateful WASI guest linear memory—violating the core Max/MSP live-patching requirement.
2. **Mutating `Params` In-Place Inside Running Nodes:**
   *Rejected.* Mutating parameter maps while `SourceNode` goroutines or WASI guests read parameters would introduce data races or require invasive locking/reload hooks on every node implementation. Treating static `params` / `capabilities` / `type` changes as per-node restarts while routing live runtime controls through cold inlets keeps node implementations simple, immutable-by-construction, and race-free.
3. **Single-Inode `fsnotify` Watcher for `WatchSpecFile`:**
   *Rejected.* Watching a single file path with `kqueue`/`inotify` breaks on editors that save via atomic temp-file rename unless parent directories are watched with platform-specific edge cases, and pulls OS-specific watcher packages into the core module. Bounded (`<= 1 MiB`) SHA-256 polling at `150ms` costs microseconds per check, works identically across macOS/Linux/Windows/`js/wasm`, and handles atomic renames natively.
