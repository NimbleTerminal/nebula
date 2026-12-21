// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestMaxMSPGenerativePatchMultiTrackFanInDubDelayAndJitterPipeline(t *testing.T) {
	specYAML := []byte(`version: 1
name: m20-maxmsp-generative-test
nodes:
  metro:
    type: source/metro@1
    params:
      autoplay: false
      bar_steps: 8
      bpm: 124
      subdiv: 4
      swing: 0.08
  seq_chords:
    type: transform/step-seq@1
    params:
      channel: 0
      chord: seventh
      dur_ms: 420
      hits: 2
      mode: euclidean
      program: 0
      root: 50
      scale: dorian
      steps: 8
      velocity: 96
  seq_arp:
    type: transform/step-seq@1
    params:
      channel: 1
      chord: single
      dur_ms: 170
      hits: 5
      mode: arp_pendulum
      octaves: 2
      program: 1
      root: 62
      rotate: 1
      scale: dorian
      steps: 8
      velocity: 104
  seq_bass:
    type: transform/step-seq@1
    params:
      channel: 2
      chord: single
      dur_ms: 240
      hits: 3
      mode: fifth_pulse
      octaves: 1
      program: 2
      root: 38
      scale: minor_pentatonic
      steps: 8
      velocity: 112
  sweep_lfo:
    type: transform/lfo@1
    params:
      max: 4800
      min: 480
      period_steps: 8
      shape: triangle
  pan_lfo:
    type: transform/lfo@1
    params:
      max: 0.75
      min: -0.75
      period_steps: 8
      shape: sine
  synth:
    type: source/audio@1
    params:
      autoplay: false
      block_frames: 1024
      fps: 0
      sample_rate: 48000
      source: synth:live
  dub_fx:
    type: transform/audio-delay@1
    params:
      cutoff_hz: 1800
      delay_ms: 42
      drive: 1.25
      feedback: 0.55
      filter_mode: lowpass
      mix: 0.45
      ping_pong: true
      resonance: 0.45
  fft:
    type: transform/audio-analyze@1
    params:
      bands: 12
      fft_size: 1024
  jit_scope:
    type: gpu/shader@1
    capabilities: [gpu]
    params:
      code: |-
        let bass = uni.params[0].x;
        let mid = uni.params[0].y;
        let p = uv * 2.0 - vec2<f32>(1.0);
        let liss = abs(sin(p.x * (3.0 + bass * 4.0) + uni.time) - p.y * (1.5 + mid));
        let trace = smoothstep(0.08, 0.0, liss);
        return vec4<f32>(vec3<f32>(0.1, 0.9, 0.85) * trace, 1.0);
      height: 64
      width: 96
  jit_screen:
    type: surface/video@1
    capabilities: [gpu]
    params:
      columns: 36
      max_rows: 10
      mode: glyph
      title: JITTER SCOPE
  dac:
    type: surface/audio@1
    params:
      columns: 52
      device: none
      title: MSP DAC MONITOR
edges:
  - from: dub_fx.pcm
    to: dac.pcm
  - from: dub_fx.pcm
    to: fft.pcm
  - from: fft.spectrum
    to: dac.spectrum
  - from: fft.uniforms
    to: jit_scope.uniforms
  - from: jit_scope.texture
    to: jit_screen.texture
  - from: metro.step
    to: pan_lfo.step
  - from: metro.step
    to: seq_arp.step
  - from: metro.step
    to: seq_bass.step
  - from: metro.step
    to: seq_chords.step
  - from: metro.step
    to: sweep_lfo.step
  - from: pan_lfo.value
    to: seq_arp.pan
  - from: seq_arp.note
    to: synth.note
  - from: seq_bass.note
    to: synth.note
  - from: seq_chords.note
    to: synth.note
  - from: sweep_lfo.value
    to: dub_fx.cutoff_hz
  - from: synth.meta
    to: dac.info
  - from: synth.pcm
    to: dub_fx.pcm
`)

	spec, err := nodegraph.ParseYAML(specYAML)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC))
	var (
		mu          sync.Mutex
		barsSeen    int
		notesByChan = make(map[int]int)
		arpGrids    []string
		lfoValues   []float64
		delayStates []nodes.AudioDelayState
		dacRenders  int
		jitRenders  int
		diagErr     error
	)

	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{{Kind: "gpu"}},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Clock: clk,
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{
				"metro":      "bar",
				"seq_chords": "note",
				"seq_arp":    "*",
				"seq_bass":   "note",
				"sweep_lfo":  "value",
				"dub_fx":     "state",
			},
		},
		OnTap: func(ev nebula.OutletTapEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.NodeID + "." + ev.Outlet {
			case "metro.bar":
				barsSeen++
			case "seq_chords.note", "seq_arp.note", "seq_bass.note":
				if raw, ok := ev.Value.JSON(); ok {
					var p nodes.StepSeqNotePayload
					if json.Unmarshal(raw, &p) == nil {
						notesByChan[p.Chan]++
					}
				}
			case "seq_arp.grid":
				if s, ok := ev.Value.StringVal(); ok {
					arpGrids = append(arpGrids, s)
				}
			case "sweep_lfo.value":
				if v, ok := ev.Value.Number(); ok {
					lfoValues = append(lfoValues, v)
				}
			case "dub_fx.state":
				if raw, ok := ev.Value.JSON(); ok {
					var st nodes.AudioDelayState
					if json.Unmarshal(raw, &st) == nil {
						delayStates = append(delayStates, st)
					}
				}
			}
		},
		OnRender: func(ev nebula.FrameRenderEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.NodeID {
			case "dac":
				dacRenders++
			case "jit_screen":
				jitRenders++
			}
		},
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				mu.Lock()
				if diagErr == nil {
					diagErr = d.Err
				}
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	// Step 9 metro ticks (1 full 8-step bar + step 0 of bar 2) and render 1 audio block per step.
	for range 9 {
		if err := eng.SendInput(ctx, "metro", "trigger", nebula.BangValue()); err != nil {
			t.Fatalf("SendInput metro trigger: %v", err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier after metro: %v", err)
		}
		if err := eng.SendInput(ctx, "synth", "trigger", nebula.BangValue()); err != nil {
			t.Fatalf("SendInput synth trigger: %v", err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier after synth: %v", err)
		}
		_, _ = clk.Advance(ctx, 16*time.Millisecond)
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier after clock: %v", err)
		}
	}

	mu.Lock()
	dErr := diagErr
	gotBars := barsSeen
	ch0, ch1, ch2 := notesByChan[0], notesByChan[1], notesByChan[2]
	grids := append([]string(nil), arpGrids...)
	lfos := append([]float64(nil), lfoValues...)
	states := append([]nodes.AudioDelayState(nil), delayStates...)
	gotDAC := dacRenders
	gotJit := jitRenders
	mu.Unlock()

	if dErr != nil {
		t.Fatalf("unexpected engine diagnostic error: %v", dErr)
	}
	if gotBars != 2 {
		t.Fatalf("expected 2 bar downbeat bangs across 9 steps (bar_steps=8), got %d", gotBars)
	}
	if ch0 < 2 || ch1 < 5 || ch2 < 3 {
		t.Fatalf("expected multi-channel Euclidean note fan-in (ch0>=2, ch1>=5, ch2>=3), got ch0=%d ch1=%d ch2=%d", ch0, ch1, ch2)
	}
	if len(grids) != 9 || !strings.Contains(grids[0], "E(5,8)") || !strings.Contains(grids[0], "[") {
		t.Fatalf("unexpected step-seq LED grid output (count=%d): %v", len(grids), grids)
	}
	minLFO, maxLFO := math.Inf(1), math.Inf(-1)
	for _, v := range lfos {
		minLFO = min(minLFO, v)
		maxLFO = max(maxLFO, v)
	}
	if maxLFO-minLFO < 2000 {
		t.Fatalf("expected sweep_lfo to sweep across 480..4800 Hz, got min=%v max=%v", minLFO, maxLFO)
	}

	maxDelayRMS := 0.0
	minCutoff, maxCutoff := math.Inf(1), math.Inf(-1)
	for _, st := range states {
		maxDelayRMS = max(maxDelayRMS, st.RMS)
		minCutoff = min(minCutoff, st.CutoffHz)
		maxCutoff = max(maxCutoff, st.CutoffHz)
	}
	if maxDelayRMS <= 0.005 {
		t.Fatalf("expected non-silent multi-channel synth:live + dub-delay audio RMS, got %v", maxDelayRMS)
	}
	if maxCutoff <= minCutoff {
		t.Fatalf("expected LFO-modulated SVF cutoff to move across steps, got min=%v max=%v", minCutoff, maxCutoff)
	}
	if gotDAC < 9 || gotJit < 1 {
		t.Fatalf("expected DAC and Jitter surface renders, got dac=%d jit=%d", gotDAC, gotJit)
	}

	// Verify silent tail rings out through ping-pong dub delay after notes stop!
	// Advance past note gate duration without firing new metro notes.
	var tailRMS float64
	for i := range 24 {
		if err := eng.SendInput(ctx, "synth", "trigger", nebula.BangValue()); err != nil {
			t.Fatalf("tail synth trigger: %v", err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("tail barrier: %v", err)
		}
		if i == 23 {
			mu.Lock()
			tailRMS = delayStates[len(delayStates)-1].RMS
			mu.Unlock()
		}
	}
	if tailRMS <= 0 || math.IsNaN(tailRMS) || math.IsInf(tailRMS, 0) {
		t.Fatalf("expected finite dub-delay echo tail RMS > 0, got %v", tailRMS)
	}

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run error: %v", err)
	}
}
