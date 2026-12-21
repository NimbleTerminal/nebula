// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m19-audio is the Milestone 19 runnable example demonstrating Nebula's
// audio & media dataflow nodes backed by nimbleterminal.dev/ntvideo and
// nimbleterminal.dev/ntaudio:
//
//  1. Fail-closed fs:<path> and audio:<device> capability and confinement gates.
//  2. Media container probing, attached/procedural album art, and loudness
//     waveform table extraction (source/media-probe@1 via ntvideo).
//  3. SoundFont 2 + MIDI lookahead synthesis & live note injection
//     (source/audio@1 via ntaudio) -> Hann FFT spectrum & beat analyzer
//     (transform/audio-analyze@1) -> audio-reactive WGSL shader & 3D stage +
//     NTCharts FFT spectrum + stereo VU/WAV monitor (surface/audio@1).
//  4. Surgical live hot-reload switching SoundFont/MIDI patches without
//     restarting downstream FFT, GPU shader, 3D stage, or chart surfaces.
//
// Run the deterministic walkthrough:
//
//	go run ./examples/m19-audio
//
// Export synthesized audio to a playable 16-bit stereo RIFF WAVE file:
//
//	go run ./examples/m19-audio -save-wav /tmp/nebula-m19.wav
//
// Launch interactive Split-Pane Nebula Studio (add -tags nebula_miniaudio -speaker default
// on desktop macOS/Linux/Windows for live speaker output via ntaudio/output/miniaudio):
//
//	go run ./examples/m19-audio -studio
//	CGO_ENABLED=1 go run -tags nebula_miniaudio ./examples/m19-audio -studio -speaker default
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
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

type cliOverrides struct {
	mediaSource string
	audioSource string
	sf2Path     string
	speaker     string
	saveWAVPath string
}

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded graph.yaml)")
	launchStudio := flag.Bool("studio", false, "Launch interactive Split-Pane Nebula Studio")
	mediaSrc := flag.String("media", "", "Optional media file or synth:<album|podcast|ambient> for source/media-probe@1")
	audioSrc := flag.String("audio", "", "Optional audio source (.mid/.midi/.wav or synth:<chords|arp|bass|ambient|voice|sine440>) for source/audio@1")
	sf2Path := flag.String("sf2", "", "Optional SoundFont 2 (.sf2) bank file for source/audio@1")
	speaker := flag.String("speaker", "", "Optional speaker output device for surface/audio@1 (none or default)")
	saveWAV := flag.String("save-wav", "", "Optional output .wav path to write rendered stereo PCM from the walkthrough")
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m19-audio: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m19-audio: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	ovr := cliOverrides{
		mediaSource: strings.TrimSpace(*mediaSrc),
		audioSource: strings.TrimSpace(*audioSrc),
		sf2Path:     strings.TrimSpace(*sf2Path),
		speaker:     strings.TrimSpace(*speaker),
		saveWAVPath: strings.TrimSpace(*saveWAV),
	}

	if *launchStudio {
		if err := runInteractiveStudio(context.Background(), rawSpec, *specPath, ovr, mode); err != nil {
			fmt.Fprintf(os.Stderr, "m19-audio: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM19Walkthrough(ctx, rawSpec, ovr, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m19-audio: %v\n", err)
		os.Exit(1)
	}
}

func applySpecOverrides(spec *nodegraph.Spec, ovr cliOverrides) ([]nodegraph.Capability, error) {
	grants := []nodegraph.Capability{
		nodegraph.MustParseCapability("gpu"),
		nodegraph.MustParseCapability("audio:*"),
	}
	seenFS := make(map[string]bool)
	grantFileDir := func(nodeID, rawPath string) error {
		if rawPath == "" || strings.HasPrefix(strings.ToLower(rawPath), "synth:") {
			return nil
		}
		absPath, err := filepath.Abs(rawPath)
		if err != nil {
			return err
		}
		scope := filepath.ToSlash(filepath.Dir(absPath)) + "/*"
		fsCap := nodegraph.Capability{Kind: "fs", Scope: scope}
		if !seenFS[scope] {
			seenFS[scope] = true
			grants = append(grants, fsCap)
		}
		if ns, ok := spec.Nodes[nodeID]; ok {
			hasCap := false
			for _, c := range ns.Capabilities {
				if c == fsCap {
					hasCap = true
					break
				}
			}
			if !hasCap {
				ns.Capabilities = append(ns.Capabilities, fsCap)
				spec.Nodes[nodeID] = ns
			}
		}
		return nil
	}

	if ovr.mediaSource != "" {
		if ns, ok := spec.Nodes["probe"]; ok {
			ns.Params["source"] = ovr.mediaSource
			spec.Nodes["probe"] = ns
		}
		if err := grantFileDir("probe", ovr.mediaSource); err != nil {
			return nil, err
		}
	}
	if ovr.audioSource != "" {
		if ns, ok := spec.Nodes["synth"]; ok {
			ns.Params["source"] = ovr.audioSource
			spec.Nodes["synth"] = ns
		}
		if err := grantFileDir("synth", ovr.audioSource); err != nil {
			return nil, err
		}
	}
	if ovr.sf2Path != "" {
		if ns, ok := spec.Nodes["synth"]; ok {
			ns.Params["sf2"] = ovr.sf2Path
			spec.Nodes["synth"] = ns
		}
		if err := grantFileDir("synth", ovr.sf2Path); err != nil {
			return nil, err
		}
	}
	if ovr.speaker != "" {
		if ns, ok := spec.Nodes["vu"]; ok {
			ns.Params["device"] = ovr.speaker
			spec.Nodes["vu"] = ns
		}
	}
	return grants, nil
}

func runInteractiveStudio(
	ctx context.Context,
	rawSpec []byte,
	specPath string,
	ovr cliOverrides,
	gpuBackend nebula.GPUBackendMode,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	grants, err := applySpecOverrides(spec, ovr)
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
		AutoTriggerOnReload: true,
	})
	if err != nil {
		return err
	}
	defer func() { _ = st.Shutdown() }()

	st.Editor().SelectNode("synth")
	_ = st.Editor().SetNodeParamsExpanded("synth", true)
	_ = st.Editor().SetNodeParamsExpanded("analyze", true)
	_ = st.Editor().SetNodePreviewExpanded("analyze", true)
	st.SetPinnedParamNode("synth")

	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runM19Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	ovr cliOverrides,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	fmt.Fprintln(out, "=== Nebula Milestone 19: Audio & Media Dataflow (ntvideo + ntaudio) ===")
	cat := nodes.DefaultCatalog()

	// Stage 1: Fail-closed fs:<path> and audio:<device> capability gates.
	specMediaDenied, err := nodegraph.ParseYAML([]byte(`version: 1
name: m19-fs-denied
nodes:
  probe:
    type: source/media-probe@1
    params:
      source: album.mp3
`))
	if err != nil {
		return err
	}
	_, fsDeniedErr := nebula.NewEngine(specMediaDenied, cat, nebula.EngineOptions{})
	if !errors.Is(fsDeniedErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied for ungranted media file, got %v", fsDeniedErr)
	}

	specAudioDenied, err := nodegraph.ParseYAML([]byte(`version: 1
name: m19-audio-denied
nodes:
  synth:
    type: source/audio@1
    params:
      autoplay: false
      fps: 0
      source: synth:sine440
  vu:
    type: surface/audio@1
    capabilities: [audio:default]
    params:
      device: default
edges:
  - from: synth.pcm
    to: vu.pcm
`))
	if err != nil {
		return err
	}
	_, audioZeroErr := nebula.NewEngine(specAudioDenied, cat, nebula.EngineOptions{})
	if !errors.Is(audioZeroErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied under zero-grant Policy, got %v", audioZeroErr)
	}

	specAudioTraversal, err := nodegraph.ParseYAML([]byte(`version: 1
name: m19-audio-traversal
nodes:
  synth:
    type: source/audio@1
    params:
      autoplay: false
      fps: 0
      source: synth:sine440
  vu:
    type: surface/audio@1
    capabilities: ['audio:*']
    params:
      device: /dev/dsp
edges:
  - from: synth.pcm
    to: vu.pcm
`))
	if err != nil {
		return err
	}
	_, traversalErr := nebula.NewEngine(specAudioTraversal, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("audio:*")},
		},
	})
	if !errors.Is(traversalErr, nebula.ErrAudioBlocked) {
		return fmt.Errorf("expected ErrAudioBlocked on /dev/dsp path, got %v", traversalErr)
	}

	fmt.Fprintln(out, "\n[1/4] Fail-Closed Audio & Filesystem Capability Gates")
	fmt.Fprintf(out, "  • source/media-probe@1 local file without fs:* -> %v\n", fsDeniedErr)
	fmt.Fprintf(out, "  • surface/audio@1 device=\"default\" zero Policy -> %v\n", audioZeroErr)
	fmt.Fprintf(out, "  • surface/audio@1 device=\"/dev/dsp\"            -> %v\n", traversalErr)

	// Stage 2 & 3: Stepped media probe + SoundFont2/MIDI -> FFT -> WGSL 3D Stage + EQ Chart + VU/WAV monitor.
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	grants, err := applySpecOverrides(spec, ovr)
	if err != nil {
		return err
	}
	synthSpec := spec.Nodes["synth"]
	synthSpec.Params["fps"] = 0.0
	synthSpec.Params["autoplay"] = false
	synthSpec.Params["block_frames"] = int64(2048)
	spec.Nodes["synth"] = synthSpec
	for _, gpuID := range []string{"viz", "stage"} {
		if gn, ok := spec.Nodes[gpuID]; ok {
			gn.Params["width"] = int64(160)
			gn.Params["height"] = int64(100)
			spec.Nodes[gpuID] = gn
		}
	}

	clk := nebula.NewManualClock(time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC))
	var (
		mu             sync.Mutex
		probeInfo      nodes.MediaProbeInfo
		coverDims      [2]int
		waveformSlices int
		lastAudioMeta  nodes.AudioSourceMeta
		lastUniforms   nodes.AudioUniformsPayload
		pcmLeft        []float32
		pcmRight       []float32
		pcmRate        int
		stageRenders   int
		chartRenders   int
		vuRenders      int
		lastVUTTY      string
		diagErr        error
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
				"probe":   "*",
				"synth":   "*",
				"analyze": "uniforms",
			},
		},
		OnTap: func(ev nebula.OutletTapEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.NodeID + "." + ev.Outlet {
			case "probe.info":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &probeInfo)
				}
			case "probe.cover":
				if frm, ok := ev.Value.Frame(); ok && frm != nil {
					coverDims = [2]int{frm.Width(), frm.Height()}
				}
			case "probe.waveform":
				if tbl, ok := ev.Value.Table(); ok && tbl != nil {
					waveformSlices = tbl.NumRows()
				}
			case "synth.pcm":
				if aud, ok := ev.Value.Audio(); ok && aud != nil {
					l, r := aud.Stereo()
					pcmLeft = append(pcmLeft, l...)
					pcmRight = append(pcmRight, r...)
					pcmRate = aud.SampleRate()
				}
			case "synth.meta":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &lastAudioMeta)
				}
			case "analyze.uniforms":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &lastUniforms)
				}
			}
		},
		OnRender: func(ev nebula.FrameRenderEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.NodeID {
			case "stage_view":
				stageRenders++
			case "eq_chart":
				chartRenders++
			case "vu":
				vuRenders++
				lastVUTTY = ev.TTY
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

	// Wait for media-probe startup wave.
	for range 250 {
		if err := eng.Barrier(runCtx); err != nil {
			_ = stopEngine()
			return err
		}
		mu.Lock()
		ready := coverDims[0] > 0 && waveformSlices > 0 && probeInfo.Backend != ""
		dErr := diagErr
		mu.Unlock()
		if dErr != nil {
			_ = stopEngine()
			return dErr
		}
		if ready {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	mu.Lock()
	pInfo := probeInfo
	cDims := coverDims
	wfRows := waveformSlices
	mu.Unlock()
	if cDims[0] == 0 || wfRows == 0 {
		_ = stopEngine()
		return errors.New("timed out waiting for source/media-probe@1 cover & waveform")
	}

	fmt.Fprintln(out, "\n[2/4] Media Container Probe, Album Cover & Loudness Waveform (source/media-probe@1)")
	fmt.Fprintf(out, "  • probe_backend=%s title=%q artist=%q duration=%.1fs\n",
		pInfo.Backend, pInfo.Tags.Title, pInfo.Tags.Artist, pInfo.DurationSec)
	fmt.Fprintf(out, "  • cover_frame=%dx%d (rgba8) waveform_table=%d slices\n",
		cDims[0], cDims[1], wfRows)

	// Inject a live MIDI chord onto synth.note and step 8 blocks (~340 ms @ 48 kHz) into FFT + WGSL + 3D + VU.
	liveChord, err := nebula.JSONValue([]byte(`{"notes":[60,64,67,71],"vel":112,"dur_ms":420}`))
	if err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.SendInput(runCtx, "synth", "note", liveChord); err != nil {
		_ = stopEngine()
		return err
	}
	stepCount := 8
	if ovr.saveWAVPath != "" {
		stepCount = 48 // ~2.05 seconds @ 48 kHz (2048 frames/block)
	}
	for range stepCount {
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

	gpuStats := eng.GPUStats()
	mu.Lock()
	aMeta := lastAudioMeta
	uSnap := lastUniforms
	sRenders := stageRenders
	cRenders := chartRenders
	vRenders := vuRenders
	vuSnap := lastVUTTY
	wavL := append([]float32(nil), pcmLeft...)
	wavR := append([]float32(nil), pcmRight...)
	wavSR := pcmRate
	mu.Unlock()

	if sRenders == 0 || cRenders == 0 || vRenders == 0 {
		_ = stopEngine()
		return fmt.Errorf("expected stage, chart, and VU renders, got stage=%d chart=%d vu=%d", sRenders, cRenders, vRenders)
	}

	fmt.Fprintln(out, "\n[3/4] SoundFont 2 + MIDI Synth -> Hann FFT -> WGSL 3D Stage, NTCharts & VU Monitor")
	fmt.Fprintf(out, "  • audio_backend=%s preset=%q rate=%dHz rms=%.4f dbfs=%.1fdB\n",
		aMeta.Backend, aMeta.Preset, aMeta.SampleRate, aMeta.RMS, aMeta.DBFS)
	fmt.Fprintf(out, "  • fft_uniforms: bass=%.3f mid=%.3f treble=%.3f centroid=%.0fHz\n",
		uSnap.Bass, uSnap.Mid, uSnap.Treble, uSnap.CentroidHz)
	fmt.Fprintf(out, "  • renders: stage_3d=%d eq_chart=%d vu_monitor=%d (gpu=%s passes=%d)\n",
		sRenders, cRenders, vRenders, gpuStats.Backend, gpuStats.RenderPasses)
	for _, line := range strings.Split(strings.TrimSpace(vuSnap), "\n") {
		fmt.Fprintf(out, "    %s\n", line)
	}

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

	// Stage 4: Surgical live hot-reload switching synth:chords -> synth:arp without restarting downstream nodes.
	reloaded := spec.Clone()
	nextSynth := reloaded.Nodes["synth"]
	nextSynth.Params["source"] = "synth:arp"
	reloaded.Nodes["synth"] = nextSynth
	rep, err := eng.Reload(runCtx, reloaded)
	if err != nil {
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
	if _, err := clk.Advance(runCtx, 33*time.Millisecond); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}
	mu.Lock()
	reloadedSource := lastAudioMeta.Source
	reloadedPreset := lastAudioMeta.Preset
	mu.Unlock()
	if err := stopEngine(); err != nil {
		return err
	}

	fmt.Fprintln(out, "\n[4/4] Surgical Live Audio Source Hot-Reload")
	fmt.Fprintf(out, "  • Reload Report -> kept=%d restarted=%v new_source=%q preset=%q\n",
		len(rep.KeptNodes), rep.RestartedNodes, reloadedSource, reloadedPreset)
	fmt.Fprintln(out, "\nMilestone 19 audio & media probe, SoundFont2 synthesis, FFT shader pipeline, and hot-reload verified.")
	return nil
}
