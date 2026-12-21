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

func TestM19AudioCanonicalAndWalkthrough(t *testing.T) {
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
	if err := runM19Walkthrough(ctx, defaultGraphYAML, cliOverrides{}, nebula.GPUBackendSoftware, &out); err != nil {
		t.Fatalf("runM19Walkthrough: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"[1/4] Fail-Closed Audio & Filesystem Capability Gates",
		"[2/4] Media Container Probe, Album Cover & Loudness Waveform (source/media-probe@1)",
		"[3/4] SoundFont 2 + MIDI Synth -> Hann FFT -> WGSL 3D Stage, NTCharts & VU Monitor",
		"audio_backend=ntaudio/sf2+seq",
		"NEBULA AUDIO & VU MONITOR",
		"[4/4] Surgical Live Audio Source Hot-Reload",
		`restarted=[synth] new_source="synth:arp"`,
		"Milestone 19 audio & media probe, SoundFont2 synthesis, FFT shader pipeline, and hot-reload verified.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("walkthrough output missing %q:\n%s", want, got)
		}
	}
}
