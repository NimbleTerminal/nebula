# Standalone `ntnodegraph` Extraction & Agent Runtime Hooks

**Date:** 2026-11-14

## Context

From Milestone 1 onward, `internal/nodegraph`, `internal/nodegraph/editor`, and
`internal/nodegraph/ngmcp` were developed under `SPDX-License-Identifier: MIT`
and guarded by `TestExtractionBoundaries` so they could be extracted cleanly
into `nimbleterminal.dev/ntnodegraph` once composable subgraphs (`graph/*`)
stabilized. Downstream consumers such as `nimbleterminal.dev/nebula-apps`
(`svgpad`, `llm`) now require public access to `ntnodegraph`, `editor`, and
`ngmcp`, alongside `"agent"` namespace support and capability-scoped streaming
HTTP client injection in `nebula`.

## Key Decisions

1. **Clean module split (`nimbleterminal.dev/ntnodegraph`)**
   - Extracted the root spec/type/codec/validator/subgraph package (`package ntnodegraph`),
     `ntnodegraph/editor`, and `ntnodegraph/ngmcp` into `/Users/evan/projects/ntnodegraph`
     with a minimal pure-Go dependency graph (`yaml/v3`, `jsonschema/v6`,
     `bubbletea/v2`, `lipgloss/v2`, `rasterx`, `ntcanvas`, `ntfonts`,
     `ntpicture`) and zero `wazero`, `wgpu`, `nt3d`, `ntvideo`, or host OS/network
     imports.
2. **Backend-neutral cold-inlet cycle breaking (`BackendProfile.CycleBreakingEdge`)**
   - Agentic patches (e.g., `coder.svg -> doc.svg` paired with normalized draft
     feedback `doc.svg -> coder.svg`) wire feedback into cold (state-only)
     inlets while routing hot-inlet repair/critique loops over `kind: frame`.
   - Rather than leaking push-dataflow hot/cold inlet concepts into `ntnodegraph`
     `PortDef`, `BackendProfile` exposes an optional `CycleBreakingEdge`
     predicate, and `nebula.Catalog.BackendProfile()` binds it to
     `!desc.IsInletHot(edge.To.Port)`. Hot-inlet synchronous cycles remain
     strictly rejected.
3. **Capability-scoped `HostServices.HTTPClient() *http.Client`**
   - Added `HTTPClient() *http.Client` to `nebula.HostServices`, backed by a
     per-node `scopedRoundTripper` that authorizes every request and redirect
     target against the node's declared `net:<host>` capabilities, `Policy`
     grants, HTTPS-downgrade checks, cross-host `Authorization`/`Cookie`
     stripping, and `newSafeHTTPTransport` DNS/IP SSRF guards—without imposing
     `FetchHTTP`'s GET-only restriction or 4 MiB buffered body cap on streaming
     LLM SSE sessions.

## Rejected Alternatives

- **Re-exporting `internal/nodegraph` via Go type aliases inside `nebula`:**
  Rejected because `nebula` is dual-licensed (`AGPL-3.0-only` + linking
  exception / commercial), whereas standalone tools and MIT libraries need to
  import `nimbleterminal.dev/ntnodegraph` directly under MIT without pulling in
  `nebula`'s runtime dependencies.
- **Adding `Cold bool` to `ntnodegraph.PortDef`:**
  Rejected to preserve Principle 2 (`ntnodegraph` knows nothing about push vs
  pull scheduling).
