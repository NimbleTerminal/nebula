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

func TestM17ShaderSceneCanonicalAndWalkthrough(t *testing.T) {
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
	if err := runM17Walkthrough(ctx, defaultGraphYAML, nebula.GPUBackendSoftware, &out); err != nil {
		t.Fatalf("runM17Walkthrough: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"[1/4] Multi-Pass Composable WGSL Shader Chain + Temporal Ping-Pong Feedback",
		"gpu_downloads=0",
		"[2/4] Live Pure-Go naga WGSL Diagnostics & Hot-Patch Recovery",
		"diagnostic_captured=true faulted_nodes=0",
		"[3/4] Lazy nebula.Scene (scene<sdf>) Materialization, Preview & Camera3DPose Isolation",
		"format=scene<sdf> parts=3 lazy_resolves=1",
		"[4/4] Split-Pane Nebula Studio 3D Viewer Mouse Orbit & Wheel Zoom",
		"Milestone 17 composable WGSL shaders, Scene values, and 3D viewer camera verified.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("walkthrough output missing %q:\n%s", want, got)
		}
	}
}
