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

func TestM8GPUSpecCanonicalAndWalkthrough(t *testing.T) {
	spec, err := nodegraph.ParseYAML(defaultGraphYAML)
	if err != nil {
		t.Fatalf("ParseYAML(graph.yaml): %v", err)
	}
	canonical, err := nodegraph.MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML(graph.yaml): %v", err)
	}
	if !bytes.Equal(defaultGraphYAML, canonical) {
		t.Fatalf("graph.yaml is not in canonical YAML format;\ngot:\n%s\nwant:\n%s", defaultGraphYAML, canonical)
	}

	if _, err := nodegraph.Validate(spec, nodes.DefaultCatalog().Registry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	}); err != nil {
		t.Fatalf("Validate(graph.yaml): %v", err)
	}

	for _, mode := range []nebula.GPUBackendMode{nebula.GPUBackendSoftware, nebula.GPUBackendAuto} {
		t.Run(string(mode), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			var out, errOut bytes.Buffer
			if err := runM8Walkthrough(ctx, defaultGraphYAML, mode, &out, &errOut); err != nil {
				t.Fatalf("runM8Walkthrough(%s): %v\nstderr:\n%s", mode, err, errOut.String())
			}

			got := out.String()
			for _, want := range []string{
				"=== Step 1: Spec Validation & Fail-Closed GPU Capability Gate ===",
				"Zero-grant Policy blocked 'gpu' fail-closed: true",
				"=== Step 2: Zero-Copy GPU Compute -> 3D Diorama -> WGSL Bloom ===",
				"Boundary transfers: uploads=0 downloads=3",
				"=== Step 3: Live Hot-Reload WGSL Filter (bloom -> sobel) ===",
				"Total downloads=4 (still 1/frame)",
				"=== Step 4: Live Switch surface/nt3d@1 to 3D Terminal Wireframe ===",
				"Nebula M8 · 3D Diorama Wireframe",
			} {
				if !strings.Contains(got, want) {
					t.Fatalf("output for %s missing %q:\n%s", mode, want, got)
				}
			}
		})
	}
}
