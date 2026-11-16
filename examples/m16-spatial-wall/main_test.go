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

func TestM16SpatialWallCanonicalAndWalkthrough(t *testing.T) {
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
	if err := runM16Walkthrough(ctx, defaultGraphYAML, nebula.GPUBackendSoftware, &out); err != nil {
		t.Fatalf("runM16Walkthrough: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"[1/4] Concave 3D Cylinder Control-Room Wall",
		"Projected panels: 5 (shape=\"panel\"",
		"[2/4] Surgical Live Hot-Reload Across Plane & Camera-Tracking Billboard",
		"surface=plane     restarted=[spatial]",
		"surface=billboard restarted=[spatial]",
		"[3/4] Zero-Readback GPU Shader Wall via Stdlib graph/control-room-wall@1",
		"gpu_downloads=0",
		"Milestone 16 spatial projection verified",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("walkthrough output missing %q:\n%s", want, got)
		}
	}
}
