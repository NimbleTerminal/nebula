# Milestone 7 Design Note — `ntnodegraph` & Nebula MCP Server

- **Date:** 2026-11-12
- **Packages:** `nimbleterminal.dev/nebula/internal/nodegraph/ngmcp` (MIT), `nimbleterminal.dev/nebula/mcp`, `nimbleterminal.dev/nebula/studio`, `nimbleterminal.dev/nebula/cmd/nebula`, `nimbleterminal.dev/nebula/examples/m7-mcp`
- **Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goal

Milestone 7 delivers Model Context Protocol (MCP) authoring and execution tools so LLM coding agents can discover node types, inspect and validate declarative graphs, apply transactional topological patches, run bounded verification waves, and co-edit live graphs alongside humans in Nebula Studio:

> **Milestone 7 — MCP server:** Agent authoring tools (`list`, `read`, `validate`, `edit`, `run`).

### Outcome Summary
- **Extraction-clean MIT authoring core (`internal/nodegraph/ngmcp`)**: Pure-Go, zero-external-dependency MCP JSON-RPC 2.0 server and client (`ProtocolVersion = "2025-06-18"`, backward-compatible with `"2024-11-05"`) exposing `list`, `read`, `validate`, `edit`, and built-in `schema://ntnodegraph/v1` + `catalog://ntnodegraph/types` resources over bounded `io.Reader`/`io.Writer` streams (`TestNgmcpExtractionBoundaries`, `FuzzHandleJSON`, `FuzzDecodePatchOps`, `GOOS=js GOARCH=wasm`-clean).
- **Nebula runtime & workspace MCP layer (`mcp` + `nebula mcp`)**: Composes `ngmcp.Server` with `nodes.DefaultCatalog()` (enriching `list` with hot/cold inlet and `frame_bound` annotations), Sugiyama layered `auto_layout` (`editor.AutoLayoutOpsWith`), symlink-confined `FileStore` (`WorkspaceRoot`), fail-closed host `nebula.Policy` checks, and bounded runtime execution via `run` (supporting both one-shot waves and deterministic `ManualClock` synthetic `inject` tests).
- **Undoable Live Studio Co-Editing (`nebula edit --mcp-listen` + `nebula mcp --connect`)**: Exposes a loopback-only TCP (`127.0.0.1` / `[::1]`) or `0600` Unix socket from a running Nebula Studio session (`studio.RemoteBridge` routed onto Bubble Tea's UI loop via `Program.Send`), allowing an MCP agent to live-patch the open Studio graph with zero-restart hot reload while recording every agent transaction onto the human user's undo stack (`u`).

---

## 2. Key Design Decisions

### 2.1 Two-Layer Split (`internal/nodegraph/ngmcp` vs. `nebula/mcp`)
- **Choice:** Split MCP support cleanly across the `ntnodegraph` / `nebula` boundary:
  1. `internal/nodegraph/ngmcp` (`SPDX-License-Identifier: MIT`): imports **only** `internal/nodegraph` and Go standard library packages (zero OS, network, UI, or third-party SDK dependencies). Exposes `DocumentStore`, `PatchOp` batch decoding/application, `Server.RegisterTool`, `Server.RegisterResource`, and `TypeAnnotator` / `AutoLayoutFunc` / `PolicyCheckFunc` hooks.
  2. `mcp` (dual-licensed AGPL/Commercial): wires Nebula's `Catalog`, `Policy`, `FileStore`, `StudioStore`, `editor.AutoLayoutOpsWith`, and the `run` execution tool onto `ngmcp.Server`.
- **Why:** Honors Principles 2, 3, and 5 of `AGENTS.md`: when `internal/nodegraph` is extracted into `nimbleterminal.dev/ntnodegraph`, downstream Go applications immediately inherit a ready-to-embed MIT MCP authoring server (`ntnodegraph/ngmcp`) without pulling in Nebula's runtime, Bubble Tea, or third-party MCP SDK dependencies, and both layers compile cleanly to `GOOS=js GOARCH=wasm` for Milestone 9.

### 2.2 Declarative `PatchOp` Batching Instead of Raw YAML Text Surgery
- **Choice:** While `read` and `edit` always emit canonical diff-stable YAML (`spec_yaml`) for inspection, `edit` mutates graphs exclusively through bounded, strictly-typed JSON `PatchOp` arrays (`add_node`, `remove_node`, `set_param`, `delete_param`, `set_capabilities`, `move_node`, `set_node_label`, `set_node_collapsed`, `connect`, `disconnect`, `splice_node`, `put_group`, `remove_group`, `set_metadata`, `auto_layout`) translated directly into `nodegraph.EditOp` batches.
- **Why:**
  1. **Zero scripting in the spec (`AGENTS.md` Principle 1):** Every `PatchOp` maps 1:1 to a structural `nodegraph.EditOp`—no expressions, templates, or imperative logic ever enter the document.
  2. **Atomic multi-step topology transitions:** High-level `splice_node` (inferring compatible inlet/outlet ports from `Registry` when unambiguous) plus `auto_layout: true` lets an agent splice a filter into an active wire and lay out coordinates cleanly in a single atomic transaction without intermediate missing-inlet errors or manual `(x, y)` arithmetic.
  3. **Minimal Git diffs:** Canonical YAML re-encoding (`MarshalYAML`) guarantees deterministic map/edge ordering regardless of the order in which an LLM emitted ops.

### 2.3 Fail-Closed Host Capabilities & Symlink-Confined Persistence
- **Choice:**
  - Capability grants are configured **solely by the human host** at process startup (`nebula mcp --cap ...` or `nebula edit --cap ...`). Neither `validate`, `edit`, nor `run` accepts capability grant overrides in MCP tool arguments.
  - `FileStore` resolves every target relative to `WorkspaceRoot`, rejecting `..` escapes via `filepath.Rel` and verifying existing ancestors/targets via `filepath.EvalSymlinks` before reading or atomically renaming temp files.
  - `ListenLoopback` rejects non-loopback TCP bind addresses (`ErrNonLoopbackListen`, e.g. `0.0.0.0`) and restricts Unix sockets to `0600`.
- **Why:** An LLM connected over MCP is an untrusted caller with respect to host privileges (`AGENTS.md` Principle 4). Keeping `nebula.Policy` strictly host-owned prevents prompt-injected or hallucinating agents from granting themselves `net:*` access or reading/writing files outside the workspace directory.

### 2.4 Dual Execution Modes in `run` (`oneshot` + `manual_inject` + `studio_live`)
- **Choice:** `run` supports three bounded execution paths under a hard `MaxAllowedRunDuration` (`15s`) and `MaxCapturedLogBytes` (`64 KiB`) ceiling:
  1. **One-shot runtime wave (`oneshot`, default for file/inline specs):** Runs `Engine` with `StopAfterFirstRender: true` under the host's `Policy` and captures per-surface `TTY` text, frame dimensions, logs, diagnostics, and `Stats`.
  2. **Deterministic synthetic injection (`manual_inject`, when `inject` is supplied):** Drives `Engine` on `nebula.ManualClock` (`Engine.Inject` / `Engine.SendInput` + `Barrier` + `Advance`), letting agents unit-test downstream transforms/WASI nodes with synthetic JSON/scalar payloads in milliseconds without network dependencies.
  3. **Live Studio pulse (`studio_live`, default when attached to Nebula Studio):** Pulses live Studio sources via `RemoteBridge.TriggerAndSnapshot` and returns the live rendered surface preview and runtime counters.
- **Why:** Agents need both fast hermetic unit testing of filter/transform logic (`inject`) and end-to-end verification of live capability-authorized pipelines (`oneshot` / `studio_live`), without ever risking unbounded runaway processes over stdio.

### 2.5 Undoable Live Studio Co-Editing via `Program.Send`
- **Choice:** Route all `StudioStore` reads and commits through `studio.RemoteBridge` onto Bubble Tea's main UI goroutine via `tea.Program.Send`, applying spec updates through `editor.Model.ReplaceSpec`.
- **Why:** Mutating `editor.Model` or `studio.Model` directly from socket goroutines would race with interactive mouse drags, keyboard shortcuts, and `ntpicture` rasterization. Dispatching onto Bubble Tea's event loop eliminates all UI data races, triggers transactional `Engine.Reload` under Studio's `Policy`, refreshes the vector canvas immediately, and pushes the prior spec onto `editor.Model`'s undo stack so the human operator can undo (`u`) or redo (`Ctrl+R`) any MCP agent edit seamlessly.

---

## 3. Rejected Alternatives

1. **Pulling in a Third-Party MCP SDK Inside `internal/nodegraph`:**
   *Rejected.* Adding an external MCP SDK dependency to `internal/nodegraph` would bloat `ntnodegraph`'s extraction footprint and risk `GOOS=js GOARCH=wasm` incompatibilities from transitive transport dependencies (`net/http`, SSE servers, OS process spawners). MCP's JSON-RPC 2.0 tool/resource core is ~400 lines of pure Go stdlib code, giving us strict unknown-field decoding, explicit byte/batch limits, and native fuzzing (`FuzzHandleJSON`).
2. **Allowing MCP Clients to Pass `capabilities: [...]` Grants to `run`:**
   *Rejected.* Allowing the tool caller to authorize its own declared capabilities would defeat Nebula's fail-closed security model (`AGENTS.md` Principle 4). Capabilities may be *declared* on nodes in a spec via `edit`, but *granting* them is exclusively a host CLI/configuration decision.
3. **File-Polling Only Between `nebula mcp` and `nebula edit`:**
   *Rejected.* While `nebula run --watch` already handles disk-based hot reload, polling YAML files on disk would overwrite unsaved interactive Studio edits, lose live surface/reload telemetry in MCP responses, and bypass Studio's interactive undo stack. `nebula edit --mcp-listen` + `nebula mcp --connect` gives true shared-memory co-editing with zero file clobbering.
