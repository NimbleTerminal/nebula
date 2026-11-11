# Milestone 1 Design Note — `ntnodegraph` Spec and Model

**Date:** 2026-11-10  
**Package:** `nimbleterminal.dev/nebula/internal/nodegraph` (provisional home for `nimbleterminal.dev/ntnodegraph`)  
**Status:** Implemented & verified (`task ci`)

---

## 1. Context & Goals

Milestone 1 establishes the foundational node-graph specification format, static type system, node-type registry, validator, canonical JSON Schema, diff-stable serialization, structural diffing, and headless editing API inside `internal/nodegraph`—with zero UI and zero dependency on Nebula execution semantics.

The governing rule of the brief is: **the spec is a document, not a programming language.** Every design choice below pushes computation into node implementations and scheduling policy into runtime `BackendProfile`s.

---

## 2. Key Design Decisions

### 2.1 Pure Document Invariants & Strict Decoding
- **Choice:** `ParseYAML` and `ParseJSON` decode through strict wire structs (`KnownFields(true)` in YAML, `DisallowUnknownFields()` + token-level duplicate-key scanning in JSON), reject both YAML anchors (`&`) and aliases (`*`) as well as merge keys (`<<`) and multi-document streams, accept only canonical decimal integers within signed `int64` range (rejecting `010`/`0x10`/`0b10` base prefixes and integer tokens exceeding `int64` rather than silently rounding to `float64`), reject non-finite floats (`NaN`/`Inf`), and enforce explicit `ParseLimits` (`MaxBytes = 1 MiB`, `MaxNodes = 4096`, `MaxEdges = 16384`, `MaxGroups = 512`, `MaxDepth = 32` counted uniformly at one level per array or map container).
- **Why:** YAML anchors/aliases can act as a poor-man's macro/templating system and enable billion-laughs memory amplification on untrusted specs, while base-prefix rewriting (`010 -> 8`) and silent `int64 -> float64` precision loss mutate user values across round-trips. Rejecting all of them keeps LLM- and human-authored specs flat, lossless, and predictable.

### 2.2 Explicit, Conservative Port Compatibility & Coercion Table
- **Question:** In the canonical Hacker News example (`hn.body -> typeset.json`), `source/http@1`'s `body` outlet naturally emits `bytes`, while `wasm/neomantra.hn-typesetter@1`'s `json` inlet naturally expects `json`. Meanwhile, GPU passes in Milestone 8 emit `texture<rgba8>` that must cross to CPU `frame` inlets without extra adapter nodes, while nonsense wiring (`document -> number`) must be rejected statically.
- **Choice:** `CheckCompatibility(out, in)` classifies edges into four outcomes (`CompatIncompatible`, `CompatExact`, `CompatWildcard`, `CompatCoerce`) and records an explicit `CoercionKind` on `EdgeResolution` so runtimes execute boundary conversions in one auditable place:
  1. **Exact (`CompatExact`):** `T -> T` (including matching type parameters such as `frame<rgba8> -> frame<rgba8>`).
  2. **Wildcard (`CompatWildcard`):**
     - Any valid type `T` into `any` (`T -> any`). **`any -> T` is rejected** for concrete `T`: untyped outlets must pass through a typed transform node before entering a typed inlet.
     - Specialized type into unparameterized base (`B<p> -> B`, e.g., `frame<rgba8> -> frame`). The reverse (`frame -> frame<rgba8>`) and mismatched specializations (`frame<bgra8> -> frame<rgba8>`) are rejected.
  3. **Conservative Coercions (`CompatCoerce`):**
     - `bytes -> json` (`CoerceJSONParse`, syntax-checked UTF-8 JSON at delivery) and `bytes -> string` (`CoerceBytesUTF8`, valid UTF-8 check).
     - `string -> bytes`, `json -> bytes`, `json -> string`, and `number|bool|string -> json` (all total RFC 8259 / UTF-8 encodings).
     - `T -> event` (`CoerceEventTrigger` for unparameterized `event`, matching Max/MSP bang semantics where any arriving value can trigger an event inlet; `event` never coerces out to other types).
     - `texture -> frame` (`CoerceTextureDownload`) and `frame -> texture` (`CoerceFrameUpload`) when the inlet is unparameterized or both carry identical pixel-format parameters (`texture<rgba8> -> frame<rgba8>`).
  4. **Rejected:** All scalar cross-coercions (`string <-> number`, `number <-> bool`, `string <-> bool`) and all conversions between rich domain types (`document`, `table`, `frame`/`texture`, scalars).

### 2.3 Separating `NodeUI` Metadata for Zero-Restart Hot Reload
- **Question:** Where should editor node labels and collapse states live—alongside `type`/`params` on `NodeSpec`, or inside `NodeSpec.UI`?
- **Choice:** All visual presentation fields (`x`, `y`, `label`, `collapsed`) live inside `NodeSpec.UI` (`*NodeUI`), and node groupings live in top-level `Spec.Groups`.
- **Why:** `nodegraph.Diff(before, after)` separates `NodeChange.RuntimeChanged()` (`TypeChanged || CapabilitiesChanged || len(ChangedParams) > 0`) from `NodeChange.UIChanged` and `SpecDiff.GroupsChanged`. In Milestone 5 & 6, dragging nodes, editing labels, or collapsing groups in the live visual editor produces `SpecDiff.HasRuntimeChanges() == false`, guaranteeing zero node restarts.

### 2.4 Declarative Capability Rules with URL Host Verification
- **Choice:** `TypeDef.Capabilities` uses declarative, JSON-serializable `CapabilityRule` structs (`Kind`, `Scope`, `RequireScope`, `HostFromURLParam`). When `HostFromURLParam` is set (for example `"url"` on `source/http@1`), `Validate` fails closed if the parameter is missing, empty, non-string, or lacks a valid hostname, and otherwise parses the URL via `net/url` (pure string parsing, zero sockets) to verify that the node's `capabilities` list covers `net:<hostname>`. `Capability.Covers` enforces strict subdomain wildcards (`net:*.firebaseio.com` covers `hacker-news.firebaseio.com` but never bare `firebaseio.com`), matching `ntbrowser/netpolicy`, and normalizes `fs:` scopes with slash-separated `path.Clean` while rejecting `..` traversal segments (`fs:/var/data/*` never covers `fs:/var/data/../secrets`).
- **Why:** Keeps `TypeDef` 100% serializable for editor palettes and MCP introspection (`Registry.CatalogJSON()`) without opaque Go closures, while catching undeclared, mismatched, or traversal-escaped host capabilities statically before any runtime starts.

### 2.5 Reserving `graph/` and Boundary Ports Without Implementing Subgraphs Yet
- **Choice:** `Spec` and `v1.schema.json` reserve top-level `inlets` and `outlets` (`[]ExposedPortSpec`) and the `graph/` namespace from Milestone 1. `Validate` checks exposed port types/targets and satisfies `Required` internal inlets when targeted by an exposed boundary inlet, while reporting `ErrUnresolvedSubgraph` if an unflattened `graph/*` node reaches backend validation.
- **Why:** Prevents any breaking schema change when flatten-at-load subgraphs are introduced around Milestone 6, while keeping runtimes completely unaware of subgraphs.

### 2.6 Extraction & `js/wasm` Guardrails
- **Choice:** `internal/nodegraph` imports zero Nebula packages and zero host/OS packages (`os`, `net`, `net/http`, `syscall`, `plugin`, `unsafe`), enforced by `TestExtractionBoundaries` and the `GOOS=js GOARCH=wasm` CI gate in `Taskfile.yml`.

---

## 3. Rejected Alternatives

1. **Hot/Cold Inlet Flags on `nodegraph.PortDef`:**
   *Rejected.* Hot and cold inlets are push-based Max/MSP execution semantics specific to Nebula. Material compilers (pull-based) and workflow engines (event-driven) do not use hot/cold inlets. Nebula will register hot/cold inlet metadata on its native/WASM runtime descriptors in Milestone 2 while mapping onto `nodegraph.TypeDef`.
2. **Preserving Arbitrary User Ordering of `edges` and `capabilities`:**
   *Rejected.* Preserving insertion order causes two semantically identical graphs edited by different tools (visual editor vs. LLM MCP edits) to produce noisy diffs. Sorting node keys, parameter keys, capabilities, group members, and edges (`From`, `To`, `Kind`) makes `MarshalYAML` and `MarshalJSON` strictly canonical and idempotent, while keeping existing lines untouched when adding or removing a node or edge.
3. **Go `reflect`/Struct-Tag JSON Schema Generation:**
   *Rejected.* Hand-authoring and embedding canonical `schema/v1.schema.json` (Draft 2020-12) gives exact regex patterns for `TypeID`, `PortRef`, `DataType`, and `Capability`—which generic struct reflectors cannot express—and is continuously verified against `MarshalJSON` outputs in `schema_test.go`.
