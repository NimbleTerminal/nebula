// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/ntaudio/output/offline"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestAudioBufferBoundsPreviewAndWAVRoundTrip(t *testing.T) {
	// Reject out-of-range sample rates, frame counts, and mismatched channel lengths.
	if _, err := nebula.NewAudioBuffer(4000, []float32{0}, []float32{0}, 0, 1); !errors.Is(err, nebula.ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue on low sample rate, got %v", err)
	}
	if _, err := nebula.NewAudioBuffer(48000, nil, nil, 0, 1); !errors.Is(err, nebula.ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue on empty samples, got %v", err)
	}
	if _, err := nebula.NewAudioBuffer(48000, []float32{0.1, 0.2}, []float32{0.1}, 0, 1); !errors.Is(err, nebula.ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue on mismatched L/R channel slices, got %v", err)
	}

	const nFrames = 512
	left := make([]float32, nFrames)
	right := make([]float32, nFrames)
	for i := range nFrames {
		ph := 2 * math.Pi * 440.0 * float64(i) / 48000.0
		left[i] = float32(0.5 * math.Sin(ph))
		right[i] = float32(0.25 * math.Cos(ph))
	}
	// Inject non-finite samples to verify fail-safe zero sanitization.
	left[7] = float32(math.NaN())
	right[11] = float32(math.Inf(1))

	buf, err := nebula.NewAudioBuffer(48000, left, right, 0.25, 3)
	if err != nil {
		t.Fatalf("NewAudioBuffer: %v", err)
	}
	// Mutating caller slice after construction must not affect immutable AudioBuffer.
	left[0] = 99
	lCopy, rCopy := buf.Stereo()
	if lCopy[0] == 99 {
		t.Fatalf("AudioBuffer failed to defensively copy input samples")
	}
	if math.IsNaN(float64(lCopy[7])) || math.IsInf(float64(rCopy[11]), 0) {
		t.Fatalf("AudioBuffer failed to sanitize NaN/Inf samples")
	}
	if buf.CombinedRMS() <= 0.1 || buf.CombinedPeak() <= 0.2 || buf.DBFS() >= 0 {
		t.Fatalf("unexpected level metrics rms=%v peak=%v dbfs=%v", buf.CombinedRMS(), buf.CombinedPeak(), buf.DBFS())
	}

	// Verify 16-bit stereo RIFF WAVE encoding round-trips through ntaudio/output/offline.ReadWAV.
	wavRaw, err := buf.WAVBytes()
	if err != nil {
		t.Fatalf("WAVBytes: %v", err)
	}
	decoded, err := offline.ReadWAV(bytes.NewReader(wavRaw), 4<<20)
	if err != nil {
		t.Fatalf("offline.ReadWAV: %v", err)
	}
	if decoded.SampleRate != 48000 || decoded.Channels != 2 || len(decoded.Left) != nFrames {
		t.Fatalf("unexpected decoded WAV header rate=%d ch=%d frames=%d", decoded.SampleRate, decoded.Channels, len(decoded.Left))
	}

	// Verify Value wrapping, Summary, and Studio tap preview formatting.
	val, err := nebula.AudioValue(buf)
	if err != nil {
		t.Fatalf("AudioValue: %v", err)
	}
	if got, ok := val.Audio(); !ok || got != buf {
		t.Fatalf("Value.Audio round-trip mismatch")
	}
	if !strings.Contains(val.Summary(), "audio/pcm") {
		t.Fatalf("unexpected Value.Summary: %q", val.Summary())
	}
	tty, lines, summary, num, hasNum := nebula.FormatValuePreview(context.Background(), val, 40, 4)
	if !hasNum || num <= 0 || len(lines) < 2 || tty == "" || summary == "" {
		t.Fatalf("expected numeric RMS and preview meter lines, got lines=%v num=%v hasNum=%v", lines, num, hasNum)
	}
}

func TestAudioNodesFailClosedCapabilities(t *testing.T) {
	cat := nodes.DefaultCatalog()

	// 1. source/media-probe@1 local path without fs capability fails closed.
	probeNoCap, err := nodegraph.ParseYAML([]byte(`version: 1
name: probe-no-fs
nodes:
  probe:
    type: source/media-probe@1
    params:
      source: track.wav
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if _, err := nebula.NewEngine(probeNoCap, cat, nebula.EngineOptions{}); !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied for ungranted media-probe path, got %v", err)
	}

	// 2. source/audio@1 local .mid or .sf2 path without fs capability fails closed.
	audioNoCap, err := nodegraph.ParseYAML([]byte(`version: 1
name: audio-no-fs
nodes:
  synth:
    type: source/audio@1
    params:
      fps: 0
      sf2: bank.sf2
      source: synth:chords
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if _, err := nebula.NewEngine(audioNoCap, cat, nebula.EngineOptions{}); !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied for ungranted sf2 path, got %v", err)
	}

	// 3. surface/audio@1 non-"none" speaker device requires both node declaration and Policy grant.
	spkMissingNodeCap, err := nodegraph.ParseYAML([]byte(`version: 1
name: spk-no-node-cap
nodes:
  src:
    type: source/audio@1
    params:
      autoplay: false
      fps: 0
      source: synth:sine440
  out:
    type: surface/audio@1
    params:
      device: default
edges:
  - from: src.pcm
    to: out.pcm
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(spkMissingNodeCap, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("audio:*")},
		},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied when surface/audio@1 omits audio capability, got %v", err)
	}

	// 4. Granting audio:default must NOT allow audio:usb.
	spkWrongScope, err := nodegraph.ParseYAML([]byte(`version: 1
name: spk-wrong-scope
nodes:
  src:
    type: source/audio@1
    params:
      autoplay: false
      fps: 0
      source: synth:sine440
  out:
    type: surface/audio@1
    capabilities:
      - audio:usb
    params:
      device: usb
edges:
  - from: src.pcm
    to: out.pcm
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(spkWrongScope, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("audio:default")},
		},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied for usb under audio:default grant, got %v", err)
	}

	// 5. Path-traversal audio device strings fail closed with ErrAudioBlocked even under audio:*.
	spkTraversal, err := nodegraph.ParseYAML([]byte(`version: 1
name: spk-traversal
nodes:
  src:
    type: source/audio@1
    params:
      autoplay: false
      fps: 0
      source: synth:sine440
  out:
    type: surface/audio@1
    capabilities:
      - audio:*
    params:
      device: /dev/dsp
edges:
  - from: src.pcm
    to: out.pcm
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(spkTraversal, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("audio:*")},
		},
	})
	if !errors.Is(err, nebula.ErrAudioBlocked) {
		t.Fatalf("expected ErrAudioBlocked on /dev/dsp device string, got %v", err)
	}
}

func TestAudioReactivePipelineSynthAnalyzeShaderChartsSurfaceAndHotReload(t *testing.T) {
	specYAML := []byte(`version: 1
name: m19-audio-reactive-test
nodes:
  probe:
    type: source/media-probe@1
    params:
      columns: 32
      max_cover_size: 96
      source: synth:album
  synth:
    type: source/audio@1
    params:
      autoplay: false
      block_frames: 1024
      fps: 0
      sample_rate: 44100
      source: synth:chords
  analyze:
    type: transform/audio-analyze@1
    params:
      bands: 12
      beat_threshold: 1.15
      feedback_mix: 0.7
      fft_size: 1024
      smoothing: 0.35
  viz:
    type: gpu/shader@1
    capabilities:
      - gpu
    params:
      code: |-
        let bass = uni.params[0].x;
        let mid = uni.params[0].y;
        let treb = uni.params[0].z;
        let center = vec2<f32>(0.5, 0.5);
        let d = length(uv - center);
        let ring = smoothstep(0.04, 0.0, abs(d - (0.18 + bass * 0.25)));
        let base = sample0(uv).rgb * (0.65 + 0.55 * mid);
        let glow = vec3<f32>(0.15 + bass, 0.55 + mid * 0.4, 0.95) * ring + vec3<f32>(0.0, 0.2, 0.35) * treb;
        return vec4<f32>(clamp(base + glow, vec3<f32>(0.0), vec3<f32>(1.0)), 1.0);
      height: 64
      width: 96
  screen:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      columns: 36
      max_rows: 12
      mode: glyph
      title: AUDIO SHADER
  eq_chart:
    type: surface/ntcharts@1
    params:
      chart: bar
      columns: 44
      rows: 10
      title: LIVE FFT SPECTRUM
      x: label
      y: magnitude
  monitor:
    type: surface/audio@1
    params:
      columns: 56
      device: none
      emit_wav: true
      title: NEBULA VU MONITOR
edges:
  - from: probe.cover
    to: viz.ch0
  - from: probe.info
    to: monitor.info
  - from: synth.pcm
    to: analyze.pcm
  - from: synth.pcm
    to: monitor.pcm
  - from: analyze.spectrum
    to: eq_chart.data
  - from: analyze.spectrum
    to: monitor.spectrum
  - from: analyze.uniforms
    to: viz.uniforms
  - from: viz.texture
    to: screen.texture
`)

	spec, err := nodegraph.ParseYAML(specYAML)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	var (
		mu             sync.Mutex
		probeInfo      nodes.MediaProbeInfo
		gotCover       bool
		waveformRows   int
		audioMetas     []nodes.AudioSourceMeta
		uniformsSeen   []nodes.AudioUniformsPayload
		wavChunks      [][]byte
		screenRenders  int
		chartRenders   int
		monitorRenders int
		lastMonitorTTY string
		diagErr        error
	)

	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{{Kind: "gpu"}},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Clock: clk,
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{
				"probe":   "*",
				"synth":   "meta",
				"analyze": "uniforms",
				"monitor": "wav",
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
				if frm, ok := ev.Value.Frame(); ok && frm.Width() > 0 && frm.Height() > 0 {
					gotCover = true
				}
			case "probe.waveform":
				if tbl, ok := ev.Value.Table(); ok {
					waveformRows = tbl.NumRows()
				}
			case "synth.meta":
				if raw, ok := ev.Value.JSON(); ok {
					var m nodes.AudioSourceMeta
					if json.Unmarshal(raw, &m) == nil {
						audioMetas = append(audioMetas, m)
					}
				}
			case "analyze.uniforms":
				if raw, ok := ev.Value.JSON(); ok {
					var u nodes.AudioUniformsPayload
					if json.Unmarshal(raw, &u) == nil {
						uniformsSeen = append(uniformsSeen, u)
					}
				}
			case "monitor.wav":
				if b, ok := ev.Value.Bytes(); ok {
					wavChunks = append(wavChunks, b)
				}
			}
		},
		OnRender: func(ev nebula.FrameRenderEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.NodeID {
			case "screen":
				screenRenders++
			case "eq_chart":
				chartRenders++
			case "monitor":
				monitorRenders++
				lastMonitorTTY = ev.TTY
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

	waitForCondition(t, 5*time.Second, func() bool {
		_ = eng.Barrier(ctx)
		mu.Lock()
		defer mu.Unlock()
		return gotCover && waveformRows == 32 && probeInfo.Tags.Title != ""
	}, "media-probe startup emission")

	// Inject a live MIDI chord event onto synth.note and step 4 audio blocks + frame ticks.
	if err := eng.SendInput(ctx, "synth", "note", mustJSONVal(t, `{"notes":[60,64,67,72],"vel":112,"dur_ms":450}`)); err != nil {
		t.Fatalf("SendInput live chord note: %v", err)
	}
	for range 4 {
		if err := eng.SendInput(ctx, "synth", "trigger", nebula.BangValue()); err != nil {
			t.Fatalf("SendInput synth trigger: %v", err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier: %v", err)
		}
		_, _ = clk.Advance(ctx, 16*time.Millisecond)
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier after clock advance: %v", err)
		}
	}

	mu.Lock()
	if diagErr != nil {
		mu.Unlock()
		t.Fatalf("unexpected engine diagnostic error: %v", diagErr)
	}
	if len(audioMetas) < 4 || len(uniformsSeen) < 4 || len(wavChunks) < 4 ||
		screenRenders < 1 || chartRenders < 1 || monitorRenders < 1 {
		mu.Unlock()
		t.Fatalf("incomplete pipeline outputs: metas=%d uniforms=%d wavs=%d screen=%d chart=%d monitor=%d",
			len(audioMetas), len(uniformsSeen), len(wavChunks), screenRenders, chartRenders, monitorRenders)
	}
	maxRMS := 0.0
	for _, m := range audioMetas {
		if m.RMS > maxRMS {
			maxRMS = m.RMS
		}
	}
	firstWAV := wavChunks[len(wavChunks)-1]
	monTTY := lastMonitorTTY
	lastUni := uniformsSeen[len(uniformsSeen)-1]
	mu.Unlock()

	if maxRMS <= 0.001 {
		t.Fatalf("expected non-silent SoundFont2 synthesis RMS, got %v", maxRMS)
	}
	if lastUni.Params[3] != 0.7 {
		t.Fatalf("expected feedback_mix=0.7 in uniforms.params[3], got %v", lastUni.Params[3])
	}
	wavDecoded, err := offline.ReadWAV(bytes.NewReader(firstWAV), 4<<20)
	if err != nil {
		t.Fatalf("surface/audio@1 wav chunk failed offline.ReadWAV: %v", err)
	}
	if wavDecoded.SampleRate != 44100 || len(wavDecoded.Left) != 1024 {
		t.Fatalf("unexpected emitted WAV chunk rate=%d frames=%d", wavDecoded.SampleRate, len(wavDecoded.Left))
	}
	if !strings.Contains(monTTY, "NEBULA VU MONITOR") || !strings.Contains(monTTY, "L ") || !strings.Contains(monTTY, "R ") {
		t.Fatalf("unexpected surface/audio@1 TTY monitor render:\n%s", monTTY)
	}

	// Surgical hot-reload: switch synth from synth:chords -> synth:arp without restarting analyze/viz/surfaces.
	reloadedSpec := spec.Clone()
	synthSpec := reloadedSpec.Nodes["synth"]
	synthSpec.Params["source"] = "synth:arp"
	reloadedSpec.Nodes["synth"] = synthSpec

	rep, err := eng.Reload(ctx, reloadedSpec)
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if len(rep.RestartedNodes) != 1 || rep.RestartedNodes[0] != "synth" {
		t.Fatalf("expected surgical reload restarting only [synth], got %+v", rep)
	}
	if err := eng.SendInput(ctx, "synth", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("SendInput reloaded synth trigger: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after reload: %v", err)
	}

	waitForCondition(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range audioMetas {
			if m.Source == "synth:arp" {
				return true
			}
		}
		return false
	}, "reloaded synth:arp meta emission")

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run error: %v", err)
	}
}

func mustJSONVal(t *testing.T, raw string) nebula.Value {
	t.Helper()
	v, err := nebula.JSONValue([]byte(raw))
	if err != nil {
		t.Fatalf("JSONValue(%s): %v", raw, err)
	}
	return v
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}
