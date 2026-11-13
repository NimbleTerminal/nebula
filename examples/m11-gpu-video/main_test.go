// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"context"
	"image"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

func TestM11GPUVideoSpecCanonicalAndWalkthrough(t *testing.T) {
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
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()

			var out, errOut bytes.Buffer
			if err := runM11Walkthrough(ctx, defaultGraphYAML, mode, &out, &errOut); err != nil {
				t.Fatalf("runM11Walkthrough(%s): %v\nstderr:\n%s", mode, err, errOut.String())
			}

			got := out.String()
			for _, want := range []string{
				"=== Step 1: Spec Validation & Fail-Closed GPU + Filesystem Capability Gates ===",
				"Zero-grant Policy blocked 'gpu' fail-closed: true",
				"Ungranted 'fs:/var/empty' video source blocked fail-closed: true",
				"=== Step 2: Broadcast Video -> WGSL Chroma Key -> Cinema Grade -> Bloom ===",
				"Passes: compute=6 render=18 | Boundary transfers: uploads=6 downloads=6",
				"=== Step 3: Live Hot-Reload Cinema Filter Box (chromatic + glitch) ===",
				"=== Step 4: Confined Y4M Video File -> WGSL Kaleidoscope -> 3D Cube Surface ===",
				"Nebula M11 · Y4M Reel -> Kaleidoscope -> 3D Video Cube",
			} {
				if !strings.Contains(got, want) {
					t.Fatalf("output for %s missing %q:\n%s", mode, want, got)
				}
			}
		})
	}
}

func TestM11CustomVideoSession(t *testing.T) {
	tmpDir := t.TempDir()
	clipPath := filepath.Join(tmpDir, "clip.y4m")
	frame := nodes.RenderSynthVideoFrame("cyber", 64, 36, 0, 0)
	y4mBytes, err := nodes.EncodeY4M([]*image.RGBA{frame, frame}, 24, 1)
	if err != nil {
		t.Fatalf("EncodeY4M: %v", err)
	}
	if err := os.WriteFile(clipPath, y4mBytes, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	if err := runCustomVideoSession(ctx, defaultGraphYAML, clipPath, "go", "crt", 3, nebula.GPUBackendSoftware, &out, &errOut); err != nil {
		t.Fatalf("runCustomVideoSession: %v\nstderr:\n%s", err, errOut.String())
	}
	if !strings.Contains(errOut.String(), "rendered 3 frames") {
		t.Fatalf("unexpected custom session telemetry: %s", errOut.String())
	}
}
