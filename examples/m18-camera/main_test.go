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

func TestM18CameraCanonicalAndWalkthrough(t *testing.T) {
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
	if err := runM18Walkthrough(ctx, defaultGraphYAML, nebula.GPUBackendSoftware, &out); err != nil {
		t.Fatalf("runM18Walkthrough: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"[1/4] Fail-Closed Camera Capability & Device Confinement Gates",
		"[2/4] Camera Frame -> WGSL Lens Grade & Swirl -> 3D Stage Pipeline",
		"camera_backend=synth:smpte",
		"[3/4] Runtime Acquisition Gate (play=false / play=true)",
		`status.state="paused"`,
		"[4/4] Surgical Live Camera Source Hot-Reload",
		`restarted=[cam] new_backend="synth:cyber"`,
		"Milestone 18 camera source, capability gates, WGSL lens pipeline, and hot-reload verified.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("walkthrough output missing %q:\n%s", want, got)
		}
	}
}
