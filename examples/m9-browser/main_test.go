// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"strings"
	"testing"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestM9BrowserPresetsCanonicalAndWalkthrough(t *testing.T) {
	cat := nodes.DefaultCatalog()
	valOpts := nodegraph.ValidateOptions{Backend: nebula.BackendProfile()}

	for _, p := range presets {
		t.Run(p.ID, func(t *testing.T) {
			spec, err := nodegraph.ParseYAML(p.SpecYAML)
			if err != nil {
				t.Fatalf("ParseYAML(%s): %v", p.ID, err)
			}
			if _, err := nodegraph.Validate(spec, cat.Registry(), valOpts); err != nil {
				t.Fatalf("Validate(%s) failed: %v", p.ID, err)
			}
			formatted, err := nodegraph.MarshalYAML(spec)
			if err != nil {
				t.Fatalf("MarshalYAML(%s): %v", p.ID, err)
			}
			if !bytes.Equal(bytes.TrimSpace(formatted), bytes.TrimSpace(p.SpecYAML)) {
				t.Fatalf("preset %s YAML is not canonical; expected:\n%s", p.ID, string(formatted))
			}
		})
	}

	var stdout, stderr bytes.Buffer
	if err := runMain([]string{"--demo", "--gpu-backend", "software"}, &stdout, &stderr); err != nil {
		t.Fatalf("runMain(--demo) failed: %v\nstderr: %s", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"[gpu-3d] WebGPU Compute & 3D Diorama Studio",
		"[shader-lab] Composable WGSL Shadertoy & 3D Orbit Studio",
		"[camera-fx] Live Camera & WGSL Lens Grade Studio",
		"[audio-fx] SoundFont 2 Synth, FFT Spectrum & Audio-Reactive WGSL Studio",
		"[max-msp] Max/MSP/Jitter Euclidean Synth, SVF Dub Delay & Vector Scope Studio",
		"[video-fx] GPU Video Compositor & Cinema FX Studio",
		"[lyric-fx] PTS Subtitles, tuiffects & Stage Curtain Studio",
		"[subgraphs] Composable Subgraphs & Component Library Studio",
		"[layout-apps] Multi-Surface Layout & 3D App Studio",
		"[wasm-hn] Nested WASI Hacker News & Dual-Surface Studio",
		"[charts] Tabular Dataflow & NTCharts Studio",
		"task build-wasm-site",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in walkthrough output:\n%s", want, out)
		}
	}
}
