// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

func TestM7MCPSpecCanonicalAndDemoWalkthrough(t *testing.T) {
	spec, err := nodegraph.ParseYAML(baselineMCPYAML)
	if err != nil {
		t.Fatalf("ParseYAML(hn-mcp.yaml): %v", err)
	}
	canonical, err := nodegraph.MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML(hn-mcp.yaml): %v", err)
	}
	if !bytes.Equal(baselineMCPYAML, canonical) {
		t.Fatalf("hn-mcp.yaml is not in canonical YAML format;\ngot:\n%s\nwant:\n%s", baselineMCPYAML, canonical)
	}

	if _, err := nodegraph.Validate(spec, nodes.DefaultCatalog().Registry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	}); err != nil {
		t.Fatalf("Validate(hn-mcp.yaml): %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	var out bytes.Buffer
	if err := runM7Demo(ctx, hermeticHNTransport(), &out); err != nil {
		t.Fatalf("runM7Demo: %v", err)
	}

	got := out.String()
	for _, want := range []string{
		"=== Step 1: MCP Handshake & Discovery ===",
		"Tools:  [component edit list read run validate]",
		"=== Step 2: Read Baseline Graph ===",
		"=== Step 3: Transactional MCP Graph Patch ===",
		"AddedNodes: [audit filter]",
		"=== Step 4: Static Validation & Fail-Closed Capability Policy ===",
		"Ungranted capability 'net:ungranted.example.com' blocked fail-closed: true",
		"=== Step 5: Bounded MCP Wave Execution ===",
		"Show HN: Authoring Declarative Media Graphs Over MCP Without Scripting",
		"Live Co-Editing Between Humans and MCP Agents in Terminal Studio",
		"=== Step 6: Live Studio Co-Editing & Human Undo ===",
		`reverted MCP edit back to filter.keyword="MCP"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("m7 demo output missing %q:\n%s", want, got)
		}
	}
}
