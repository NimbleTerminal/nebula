// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m20-maxmsp is the Milestone 20 runnable Max/MSP/Jitter-style
// generative AV patcher demonstrating declarative control-rate sequencing,
// LFO modulation, multi-channel SoundFont 2 fan-in synthesis, resonant SVF +
// ping-pong dub delay DSP, and Jitter WGSL vector oscilloscope visuals:
//
//  1. Max Control Layer: source/metro@1 BPM/swing clock driving three
//     phase-locked Euclidean/Dorian transform/step-seq@1 sequencers (7th
//     chords, pendulum pulse arp, fifth-pulse sub bass) and two tempo-locked
//     transform/lfo@1 modulators (filter cutoff sweep + stereo auto-pan).
//  2. MSP Signal Layer: three note streams fanning into source/audio@1
//     (synth:live 4-channel SoundFont 2 rack) -> transform/audio-delay@1
//     (trapezoidal [svf~] resonant lowpass + dotted-8th ping-pong dub delay).
//  3. Jitter Audio-Visual Layer: transform/audio-analyze@1 Hann FFT & beat
//     uniforms -> gpu/shader@1 Lissajous CRT vector oscilloscope with phosphor
//     feedback trails -> 3D orbit stage + [spectroscope~] + [dac~] VU monitor.
//  4. Live Max/MSP Patching: surgical hot-reload retuning Euclidean hit density
//     and SVF resonance without interrupting transport, delay tails, or GPU state.
//
// Run the deterministic walkthrough:
//
//	go run ./examples/m20-maxmsp
//
// Render 4 seconds of the generative dub-synth patch to a stereo WAV file:
//
//	go run ./examples/m20-maxmsp -save-wav /tmp/nebula-maxmsp.wav
//
// Launch interactive Split-Pane Nebula Studio with live speakers on desktop:
//
//	CGO_ENABLED=1 go run -tags nebula_miniaudio ./examples/m20-maxmsp -studio -speaker default
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	"nimbleterminal.dev/ntaudio/output/offline"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

//go:embed graph.yaml
var defaultGraphYAML []byte

type maxCLIOverrides struct {
	bpm         float64
	sf2Path     string
	speaker     string
	saveWAVPath string
}

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded graph.yaml)")
	launchStudio := flag.Bool("studio", false, "Launch interactive Split-Pane Nebula Studio Max/MSP patcher")
	bpmFlag := flag.Float64("bpm", 0, "Optional master [metro] BPM override (20..300)")
	sf2Path := flag.String("sf2", "", "Optional SoundFont 2 (.sf2) bank file for source/audio@1")
	speaker := flag.String("speaker", "", "Optional speaker output device for surface/audio@1 (none or default)")
	saveWAV := flag.String("save-wav", "", "Optional output .wav path to write rendered stereo PCM from the patch")
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m20-maxmsp: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m20-maxmsp: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	ovr := maxCLIOverrides{
		bpm:         *bpmFlag,
		sf2Path:     strings.TrimSpace(*sf2Path),
		speaker:     strings.TrimSpace(*speaker),
		saveWAVPath: strings.TrimSpace(*saveWAV),
	}

	if *launchStudio {
		if err := runInteractiveStudio(context.Background(), rawSpec, *specPath, ovr, mode); err != nil {
			fmt.Fprintf(os.Stderr, "m20-maxmsp: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM20Walkthrough(ctx, rawSpec, ovr, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m20-maxmsp: %v\n", err)
		os.Exit(1)
	}
}

func applyMaxOverrides(spec *nodegraph.Spec, ovr maxCLIOverrides) ([]nodegraph.Capability, error) {
	grants := []nodegraph.Capability{
		nodegraph.MustParseCapability("gpu"),
		nodegraph.MustParseCapability("audio:*"),
	}
	if ovr.bpm >= 20 && ovr.bpm <= 300 {
		if ns, ok := spec.Nodes["metro"]; ok {
			ns.Params["bpm"] = ovr.bpm
			spec.Nodes["metro"] = ns
		}
	}
	if ovr.sf2Path != "" {
		absPath, err := filepath.Abs(ovr.sf2Path)
		if err != nil {
			return nil, err
		}
		scope := filepath.ToSlash(filepath.Dir(absPath)) + "/*"
		fsCap := nodegraph.Capability{Kind: "fs", Scope: scope}
		grants = append(grants, fsCap)
		if ns, ok := spec.Nodes["synth"]; ok {
			ns.Params["sf2"] = ovr.sf2Path
			ns.Capabilities = append(ns.Capabilities, fsCap)
			spec.Nodes["synth"] = ns
		}
	}
	if ovr.speaker != "" {
		if ns, ok := spec.Nodes["dac"]; ok {
			ns.Params["device"] = ovr.speaker
			spec.Nodes["dac"] = ns
		}
	}
	return grants, nil
}

func runInteractiveStudio(
	ctx context.Context,
	rawSpec []byte,
	specPath string,
	ovr maxCLIOverrides,
	gpuBackend nebula.GPUBackendMode,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	grants, err := applyMaxOverrides(spec, ovr)
	if err != nil {
		return err
	}

	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec,
		SpecPath:    specPath,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants:     grants,
			GPUBackend: gpuBackend,
		},
		Mode:                editor.RenderVector,
		Layout:              studio.LayoutSplit,
		AutoTriggerOnReload: false,
	})
	if err != nil {
		return err
	}
	defer func() { _ = st.Shutdown() }()

	// Open Max/MSP-style inline sliders (w) and live LED step-sequencer previews (o) right on the canvas cards!
	st.Editor().SelectNode("dub_fx")
	for _, id := range []string{"metro", "seq_arp", "dub_fx"} {
		_ = st.Editor().SetNodeParamsExpanded(id, true)
	}
	for _, id := range []string{"seq_chords", "seq_arp", "seq_bass"} {
		_ = st.Editor().SetNodePreviewExpanded(id, true)
	}
	st.SetPinnedParamNode("dub_fx")

	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runM20Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	ovr maxCLIOverrides,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	fmt.Fprintln(out, "=== Nebula Milestone 20: Max/MSP/Jitter Generative Synth, Dub Delay & Vector Scope ===")
	cat := nodes.DefaultCatalog()

	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	grants, err := applyMaxOverrides(spec, ovr)
	if err != nil {
		return err
	}

	// Switch metro and synth to deterministic manual-stepped mode for the walkthrough.
	metroSpec := spec.Nodes["metro"]
	metroSpec.Params["autoplay"] = false
	spec.Nodes["metro"] = metroSpec

	synthSpec := spec.Nodes["synth"]
	synthSpec.Params["autoplay"] = false
	synthSpec.Params["fps"] = 0.0
	// At 122 BPM 16th-notes (~122.95 ms/step), 3 blocks of 1968 frames @ 48 kHz = 123 ms/step!
	synthSpec.Params["block_frames"] = int64(1968)
	spec.Nodes["synth"] = synthSpec

	for _, gpuID := range []string{"jit_scope", "jit_stage"} {
		if gn, ok := spec.Nodes[gpuID]; ok {
			gn.Params["width"] = int64(160)
			gn.Params["height"] = int64(100)
			spec.Nodes[gpuID] = gn
		}
	}

	clk := nebula.NewManualClock(time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC))
	var (
		mu          sync.Mutex
		barsSeen    int
		notesByChan = make(map[int]int)
		lastGrids   = make(map[string]string)
		minCutoff   = 1e9
		maxCutoff   = 0.0
		lastDelaySt nodes.AudioDelayState
		lastUni     nodes.AudioUniformsPayload
		pcmLeft     []float32
		pcmRight    []float32
		pcmRate     int
		jitRenders  int
		eqRenders   int
		dacRenders  int
		lastDACTTY  string
		diagErr     error
	)

	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     grants,
			GPUBackend: gpuBackend,
		},
		Clock:  clk,
		Output: io.Discard,
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{
				"metro":      "bar",
				"seq_chords": "*",
				"seq_arp":    "*",
				"seq_bass":   "*",
				"dub_fx":     "*",
				"fft":        "uniforms",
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
			case "seq_chords.grid", "seq_arp.grid", "seq_bass.grid":
				if s, ok := ev.Value.StringVal(); ok {
					lastGrids[ev.NodeID] = s
				}
			case "dub_fx.pcm":
				if aud, ok := ev.Value.Audio(); ok && aud != nil {
					l, r := aud.Stereo()
					pcmLeft = append(pcmLeft, l...)
					pcmRight = append(pcmRight, r...)
					pcmRate = aud.SampleRate()
				}
			case "dub_fx.state":
				if raw, ok := ev.Value.JSON(); ok {
					if json.Unmarshal(raw, &lastDelaySt) == nil {
						if lastDelaySt.CutoffHz < minCutoff {
							minCutoff = lastDelaySt.CutoffHz
						}
						if lastDelaySt.CutoffHz > maxCutoff {
							maxCutoff = lastDelaySt.CutoffHz
						}
					}
				}
			case "fft.uniforms":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &lastUni)
				}
			}
		},
		OnRender: func(ev nebula.FrameRenderEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.NodeID {
			case "jit_view":
				jitRenders++
			case "eq_scope":
				eqRenders++
			case "dac":
				dacRenders++
				lastDACTTY = ev.TTY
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
		return err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()
	stopEngine := func() error {
		cancelRun()
		return <-runDone
	}

	totalSteps := 16
	blocksPerStep := 2
	if ovr.saveWAVPath != "" {
		totalSteps = 32 // 2 full 16-step bars (~3.94 seconds @ 122 BPM)
		blocksPerStep = 3
	}

	for range totalSteps {
		if err := eng.SendInput(runCtx, "metro", "trigger", nebula.BangValue()); err != nil {
			_ = stopEngine()
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			_ = stopEngine()
			return err
		}
		for range blocksPerStep {
			if err := eng.SendInput(runCtx, "synth", "trigger", nebula.BangValue()); err != nil {
				_ = stopEngine()
				return err
			}
			if err := eng.Barrier(runCtx); err != nil {
				_ = stopEngine()
				return err
			}
			if _, err := clk.Advance(runCtx, 33*time.Millisecond); err != nil {
				_ = stopEngine()
				return err
			}
			if err := eng.Barrier(runCtx); err != nil {
				_ = stopEngine()
				return err
			}
		}
	}

	gpuStats := eng.GPUStats()
	mu.Lock()
	dErr := diagErr
	gotBars := barsSeen
	ch0, ch1, ch2 := notesByChan[0], notesByChan[1], notesByChan[2]
	gridChords := lastGrids["seq_chords"]
	gridArp := lastGrids["seq_arp"]
	gridBass := lastGrids["seq_bass"]
	cLo, cHi := minCutoff, maxCutoff
	dlySnap := lastDelaySt
	uniSnap := lastUni
	jRenders, eRenders, dRenders := jitRenders, eqRenders, dacRenders
	dacSnap := lastDACTTY
	wavL := append([]float32(nil), pcmLeft...)
	wavR := append([]float32(nil), pcmRight...)
	wavSR := pcmRate
	mu.Unlock()

	if dErr != nil {
		_ = stopEngine()
		return dErr
	}
	if jRenders == 0 || eRenders == 0 || dRenders == 0 {
		_ = stopEngine()
		return fmt.Errorf("expected Jitter, EQ, and DAC renders, got jit=%d eq=%d dac=%d", jRenders, eRenders, dRenders)
	}

	fmt.Fprintln(out, "\n[1/4] Max Control Layer: [metro] Transport -> 3-Track Euclidean [step-seq] & [lfo]")
	fmt.Fprintf(out, "  • transport_steps=%d bar_downbeats=%d note_triggers=(ch0_chords=%d ch1_arp=%d ch2_bass=%d)\n",
		totalSteps, gotBars, ch0, ch1, ch2)
	for _, g := range []string{gridChords, gridArp, gridBass} {
		for _, line := range strings.Split(strings.TrimSpace(g), "\n") {
			fmt.Fprintf(out, "    %s\n", line)
		}
	}

	fmt.Fprintln(out, "\n[2/4] MSP Signal Layer: Multi-Channel SF2 Rack -> [svf~] Filter & Ping-Pong Dub Delay")
	fmt.Fprintf(out, "  • svf_mode=%s lfo_cutoff_sweep=%.0f..%.0fHz resonance=%.2f\n",
		dlySnap.FilterMode, cLo, cHi, dlySnap.Resonance)
	fmt.Fprintf(out, "  • ping_pong=%v delay=%.0fms feedback=%.2f mix=%.2f output_rms=%.4f\n",
		dlySnap.PingPong, dlySnap.DelayMs, dlySnap.Feedback, dlySnap.Mix, dlySnap.RMS)
	if ovr.saveWAVPath != "" && len(wavL) > 0 {
		var wavBuf bytes.Buffer
		if err := offline.WriteWAV(&wavBuf, wavSR, wavL, wavR, offline.WAVPCM16); err != nil {
			_ = stopEngine()
			return fmt.Errorf("encode WAV: %w", err)
		}
		if err := os.WriteFile(ovr.saveWAVPath, wavBuf.Bytes(), 0o644); err != nil {
			_ = stopEngine()
			return fmt.Errorf("write %s: %w", ovr.saveWAVPath, err)
		}
		fmt.Fprintf(out, "  • saved_wav=%s (%d frames @ %d Hz, %d B)\n",
			ovr.saveWAVPath, len(wavL), wavSR, wavBuf.Len())
	}

	fmt.Fprintln(out, "\n[3/4] Jitter Audio-Visual Layer: FFT Uniforms -> WGSL Lissajous Scope, 3D Stage & [dac~]")
	fmt.Fprintf(out, "  • fft_uniforms: bass=%.3f mid=%.3f treble=%.3f centroid=%.0fHz\n",
		uniSnap.Bass, uniSnap.Mid, uniSnap.Treble, uniSnap.CentroidHz)
	fmt.Fprintf(out, "  • renders: jit_3d_scope=%d eq_spectroscope=%d msp_dac=%d (gpu=%s passes=%d)\n",
		jRenders, eRenders, dRenders, gpuStats.Backend, gpuStats.RenderPasses)
	for _, line := range strings.Split(strings.TrimSpace(dacSnap), "\n") {
		fmt.Fprintf(out, "    %s\n", line)
	}

	// Stage 4: Live Max/MSP patching — retune Euclidean arp density E(7,16) -> E(11,16) and SVF resonance 0.46 -> 0.78!
	reloaded := spec.Clone()
	nextArp := reloaded.Nodes["seq_arp"]
	nextArp.Params["hits"] = int64(11)
	reloaded.Nodes["seq_arp"] = nextArp
	nextDub := reloaded.Nodes["dub_fx"]
	nextDub.Params["resonance"] = 0.78
	reloaded.Nodes["dub_fx"] = nextDub

	rep, err := eng.Reload(runCtx, reloaded)
	if err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.SendInput(runCtx, "metro", "trigger", nebula.BangValue()); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.SendInput(runCtx, "synth", "trigger", nebula.BangValue()); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}

	mu.Lock()
	reloadedGrid := strings.Split(lastGrids["seq_arp"], "\n")[0]
	reloadedRes := lastDelaySt.Resonance
	mu.Unlock()
	if err := stopEngine(); err != nil {
		return err
	}

	fmt.Fprintln(out, "\n[4/4] Live Max/MSP Patching: Surgical Hot-Reload Retuning Euclidean Hits & SVF Resonance")
	fmt.Fprintf(out, "  • Reload Report -> kept=%d restarted=%v arp=%q svf_res=%.2f\n",
		len(rep.KeptNodes), rep.RestartedNodes, reloadedGrid, reloadedRes)
	fmt.Fprintln(out, "\nMilestone 20 Max/MSP/Jitter generative sequencer, SVF dub delay, vector scope, and hot-reload verified.")
	return nil
}
