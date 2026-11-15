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
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestM15LayoutAppsGraphCanonicalAndWalkthrough(t *testing.T) {
	cat := nodes.DefaultCatalog()
	spec, err := nodegraph.ParseYAML(defaultGraphYAML)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if _, err := nodegraph.Validate(spec, cat.SharedRegistry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	}); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	formatted, err := nodegraph.MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	if !bytes.Equal(bytes.TrimSpace(formatted), bytes.TrimSpace(defaultGraphYAML)) {
		t.Fatalf("graph.yaml is not canonical; expected:\n%s", string(formatted))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var out bytes.Buffer
	if err := runM15Walkthrough(ctx, defaultGraphYAML, nebula.GPUBackendSoftware, &out); err != nil {
		t.Fatalf("runM15Walkthrough: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"[1/4] Fail-Closed Capability Gate & Static Graph Validation",
		"[2/4] Multi-Surface Composition (Terminal Cells + Pixel Frame + 3D Wall)",
		"NEBULA OPS DECK",
		"Pixel surface composed:  640x360 rgba8",
		"[3/4] Responsive Viewport Breakpoint (<74ch) & Runtime $vars Override",
		"Narrow viewport solved: 68x23 cells",
		"[4/4] Surgical Live Hot-Reload of Layout Chrome",
		"restarted=[app]",
		"Milestone 15 verification complete.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("walkthrough output missing %q:\n%s", want, got)
		}
	}
}
