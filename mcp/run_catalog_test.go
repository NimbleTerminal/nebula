// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/mcp"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/ntnodegraph/ngmcp"
)

// coldFeedbackNodes wires two LFOs that modulate each other's cold depth inlet:
// a cycle that is legal only under the Catalog-bound BackendProfile.
const (
	coldFeedbackNodes = `
  metro: {type: source/metro@1}
  a: {type: transform/lfo@1}
  b: {type: transform/lfo@1}
  log: {type: surface/log@1}
`
	coldFeedbackEdges = `
  - {from: metro.tick, to: a.tick}
  - {from: metro.tick, to: b.tick}
  - {from: a.value, to: b.depth}
  - {from: b.value, to: a.depth}
  - {from: b.value, to: log.in}
`
)

func callServerTool(t *testing.T, tool string, args map[string]any) ngmcp.CallToolResult {
	t.Helper()
	srv, err := mcp.NewServer(mcp.Config{
		Catalog:       nodes.DefaultCatalog(),
		WorkspaceRoot: t.TempDir(),
		Policy:        nebula.Policy{},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	raw, ok := srv.HandleJSON(context.Background(), req)
	if !ok {
		t.Fatal("expected a JSON-RPC response")
	}
	var resp struct {
		Result ngmcp.CallToolResult `json:"result"`
		Error  json.RawMessage      `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("Unmarshal %s: %v", raw, err)
	}
	if len(resp.Error) > 0 || len(resp.Result.Content) == 0 {
		t.Fatalf("unexpected tools/call response: %s", raw)
	}
	return resp.Result
}

func TestRunInjectExecutesSubgraphComponents(t *testing.T) {
	res := callServerTool(t, "run", map[string]any{
		"spec": `
version: 1
name: inject-subgraph
nodes:
  metro: {type: source/metro@1}
  chart:
    type: graph/table-rollup-chart@1
    params: {group_by: k, value: v, op: sum, chart: bar, mode: raster}
edges:
  - {from: metro.tick, to: chart.in}
`,
		"inject": []map[string]any{{
			"node": "chart", "inlet": "in", "type": "json",
			"value": []map[string]any{{"k": "x", "v": 1}, {"k": "y", "v": 2}},
		}},
	})
	if res.IsError {
		t.Fatalf("run with inject rejected a graph/* component: %s", res.Content[0].Text)
	}
	var out struct {
		Mode  string       `json:"mode"`
		Stats nebula.Stats `json:"stats"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Mode != "manual_inject" || out.Stats.SurfaceRenders == 0 || out.Stats.Errors != 0 {
		t.Fatalf("injected value did not render through the subgraph: %s", res.Content[0].Text)
	}
}

func TestRunAcceptsColdInletFeedback(t *testing.T) {
	res := callServerTool(t, "run", map[string]any{
		"spec":   "version: 1\nname: cold-feedback\nnodes:" + coldFeedbackNodes + "edges:" + coldFeedbackEdges,
		"inject": []map[string]any{{"node": "metro", "outlet": "tick"}},
	})
	if res.IsError {
		t.Fatalf("run rejected cold-inlet feedback: %s", res.Content[0].Text)
	}
}

func TestValidateReportsNestedPolicyIssuesWithColdInletFeedback(t *testing.T) {
	res := callServerTool(t, "validate", map[string]any{
		"spec": "version: 1\nname: cold-feedback-gpu\nnodes:" + coldFeedbackNodes +
			"  plasma: {type: gpu/compute@1, capabilities: [gpu]}\n" +
			"  stage: {type: graph/cinema-stage@1, capabilities: [gpu]}\n" +
			"edges:" + coldFeedbackEdges +
			"  - {from: metro.tick, to: plasma.trigger}\n" +
			"  - {from: plasma.texture, to: stage.texture}\n",
	})
	if text := res.Content[0].Text; !strings.Contains(text, `node \"stage__`) {
		t.Fatalf("expected denied capabilities on nodes nested inside stage: %s", text)
	}
}
