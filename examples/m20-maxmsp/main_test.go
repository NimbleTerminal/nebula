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

func TestM20MaxMSPCanonicalAndWalkthrough(t *testing.T) {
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
	if err := runM20Walkthrough(ctx, defaultGraphYAML, maxCLIOverrides{}, nebula.GPUBackendSoftware, &out); err != nil {
		t.Fatalf("runM20Walkthrough: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"[1/4] Max Control Layer: [metro] Transport -> 3-Track Euclidean [step-seq] & [lfo]",
		"CH1 dorian E(7,16)",
		"[2/4] MSP Signal Layer: Multi-Channel SF2 Rack -> [svf~] Filter & Ping-Pong Dub Delay",
		"svf_mode=lowpass",
		"[3/4] Jitter Audio-Visual Layer: FFT Uniforms -> WGSL Lissajous Scope, 3D Stage & [dac~]",
		"MSP [dac~] STEREO VU & DUB MONITOR",
		"[4/4] Live Max/MSP Patching: Surgical Hot-Reload Retuning Euclidean Hits & SVF Resonance",
		"E(11,16)",
		"Milestone 20 Max/MSP/Jitter generative sequencer, SVF dub delay, vector scope, and hot-reload verified.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("walkthrough output missing %q:\n%s", want, got)
		}
	}
}
