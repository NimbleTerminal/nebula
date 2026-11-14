# Milestone 14 Design Note — Composable Subgraphs (`graph/*`) & Component Libraries

**Date:** 2026-11-13  
**Packages:** `internal/nodegraph`, `internal/nodegraph/editor`, `internal/nodegraph/ngmcp`, `nebula`, `nodes`, `mcp`, `studio`, `cmd/nebula`, `examples/m14-subgraphs`, `examples/m9-browser`

## Goals

Turn complex multi-node rigs—such as Milestone 13's PTS-locked lyric overlay and WGSL cinema stage—into reusable, versioned `graph/<name>@<major>` components that both humans (in Nebula Studio) and LLMs (via MCP and CLI) can discover, inspect, instantiate, extract, drill into, and share across native and `js/wasm` builds while strictly preserving `AGENTS.md` invariants:

1. **The spec remains a document, never a programming language** (zero expressions, interpolation, loops, or conditionals).
2. **`internal/nodegraph` stays MIT-licensed and zero-host-I/O** (`TestExtractionBoundaries`).
3. **Fail-closed capability roll-up and bounded recursion** across every subgraph boundary.
4. **Zero-copy GPU residency and surgical live hot-reload** across flattened component boundaries.

## Key Design Decisions

### 1. Declarative Boundary Ports & 1:1 Forwarded Parameters (`internal/nodegraph`)

- **Component Identity (`component_version` + `name`)**: Any valid `Spec` with `inlets`, `outlets`, `params`, or `component_version >= 1` synthesizes a first-class `TypeDef` (`graph/<name>@<major>`, defaulting `component_version` to `1`) via `SynthesizeComponentTypeDef` (`subgraph.go`).
- **1:1 & Fan-Out Boundary Wiring Without Expressions**:
  - `inlets` bind an outer port to either a single internal `target: <node>.<inlet>` or an explicit fan-out list `targets: [<node1>.<inlet>, <node2>.<inlet>]` (XOR-enforced in JSON Schema v1, `codec.go`, and `validate.go`).
  - `outlets` bind a single internal `target: <node>.<outlet>` to an outer port.
  - `params` forward static typed values (`string`, `int`, `number`, `bool`, `duration`, `strings`, `json`) 1:1 onto `target` XOR `targets: [<node>.<param>, ...]` with optional `default`, `required`, `min`, `max`, and `enum` metadata. No string templates (`${...}`) or math expressions exist anywhere in the spec.

### 2. Flatten-at-Load Expansion, Fail-Closed Capability Roll-Up, & Surgical Hot-Reload

- **Deterministic Flatten-at-Load (`Flatten`)**: `Flatten` expands `graph/*` instances up to `MaxSubgraphDepth = 8` (rejecting direct/indirect cycles and capping total concrete nodes/edges at `ParseLimits`) using deterministic `instance__inner` IDs (`collisionSafeJoinID` on collision) and records a `FlattenReport` (`NodeOrigins`, `InletTargets`, `OutletSources`, `InstanceNodes`).
- **Zero Mid-Subgraph GPU Readbacks**: Because `graph/cinema-stage@1` flattens into concrete `cinema__lfo`, `cinema__swirl`, and `cinema__curtain` nodes wired directly by `texture<rgba8>` edges before `Engine` execution, `GPURuntime` keeps intermediate textures in VRAM with zero boundary marshaling overhead.
- **Fail-Closed Capability Coverage**: `SynthesizeComponentTypeDef` rolls up internal static capabilities and `HostFromURLParam` rules (promoting exposed URL parameters so overriding an exposed `url` shifts the required `net:<host>` scope). Both `Validate` and `Flatten` require every outer `graph/*` node to explicitly declare `capabilities` covering all internal requirements (`OuterCapabilitiesCoverInner`), preventing capability hiding inside library components.
- **Surgical Flat-Diff Hot-Reload (`Engine.Reload`)**: `Engine` retains both the authoring `Spec` (`eng.Spec()`) and flattened concrete `flatSpec` (`eng.FlatSpec()`). On `Reload`, `Engine` diffs `oldFlat` vs `newFlat`: editing a single forwarded parameter on `lyrics` (`lyrics.params.preset = "decrypt"`) restarts only `lyrics__fx` while keeping sibling concrete nodes inside `lyrics` (`lyrics__sync`), `cinema` (`cinema__*`), and the root graph running uninterrupted. `Engine.SendInput`, `Engine.Inject`, and `Engine.SetTap` transparently resolve boundary ports on `graph/*` instances via `FlattenReport`.

### 3. Dual Standard + Confined Workspace Libraries (`nodes/stdlib` + `--lib`)

- **Embedded Standard Library (`nodes/stdlib/*.yaml`)**: `DefaultCatalog()` embeds and registers `graph/cinema-stage@1`, `graph/lyric-overlay@1`, and `graph/table-rollup-chart@1`, available identically in native CLI/Studio/MCP and browser `js/wasm` builds.
- **Confined Workspace Libraries (`nodes.LoadLibraryDir` / `SaveComponentToDir`)**: Repeatable `--lib <dir>` flags on `nebula catalog`, `validate`, `run`, `edit`, and `mcp` (plus automatic `<root>/lib` discovery in `nebula mcp`) load up to `MaxLibraryFiles = 256` component specs with `EvalSymlinks` confinement, topological cross-file dependency sorting, and atomic temp-file + rename persistence.

### 4. Full LLM (MCP) & Visual Studio Authoring Workflow

- **MCP (`ngmcp` + `nebula/mcp`)**: Exposes `catalog://ntnodegraph/library`, enriches `list` with library summaries, accepts `graph/<name>@<major>` in `read`, adds boundary `edit` PatchOps (`set_component_version`, `expose_inlet`, `remove_inlet`, `expose_outlet`, `remove_outlet`, `expose_param`, `remove_param`), and introduces the `component` tool (`list`, `inspect`, `register`, `extract` from `node_ids` or `group_id`). `Catalog.SharedRegistry()` keeps dynamically registered components immediately visible across Studio and attached MCP sessions.
- **Visual Editor & Nebula Studio (`internal/nodegraph/editor` + `studio`)**: Renders `graph/*` nodes with stacked teal (`#0D9488`) component backplates (`◈` glyph), displays boundary `⇥`/`⇤`/`⚙` badges on wired internal cards, supports `G` Group-to-Subgraph promotion, and provides breadcrumb drill-down navigation (`Enter` / double-click to drill in, `Backspace` / `Esc` / clickable `◂ Back` pill to ascend) where inner component edits transactionally hot-reload the running root `Engine` and roll back on capability denial.

## Rejected Alternatives

1. **Parameter expressions or string interpolation (`url: "https://${host}/feed"`, `gain: "master * 0.5"`)**:
   - *Rejected*: Violates `AGENTS.md` Principle 1. Multi-target `targets: [a.param, b.param]` covers shared static configuration cleanly, while dynamic scaling belongs in Go or WASI transform nodes (`transform/timeline-lfo@1`, etc.).
2. **Nested runtime `Engine` instances per `graph/*` node**:
   - *Rejected*: Duplicates frame-clock goroutines, complicates `kind: frame` cycle breaking across subgraph boundaries, and risks GPU texture boundary readbacks. Flatten-at-load with `FlattenReport` provenance achieves zero runtime overhead while preserving full authoring-level introspection, tapping, and surgical hot-reload.
3. **Implicitly inheriting inner capabilities without declaring them on the outer `graph/*` node**:
   - *Rejected*: Violates `AGENTS.md` Principle 4 (fail-closed capabilities). Requiring outer `graph/*` nodes to declare rolled-up capabilities ensures security reviewers and users inspecting a top-level graph YAML always see every network, filesystem, or GPU capability it can exercise.
