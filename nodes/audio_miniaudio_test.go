// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build (darwin || linux || windows) && !ios && cgo && nebula_miniaudio

package nodes

import (
	"context"
	"math"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/ntaudio/output/miniaudio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestMiniaudioSinkContinuousStreamingNoPTSFlush(t *testing.T) {
	rawSink, err := newMiniaudioSinkWithOptions(miniaudio.Options{NullBackend: true})
	if err != nil {
		t.Fatalf("newMiniaudioSinkWithOptions: %v", err)
	}
	defer func() { _ = rawSink.Close() }()

	sink, ok := rawSink.(*miniaudioSink)
	if !ok {
		t.Fatalf("expected *miniaudioSink with NullBackend, got %T (%s)", rawSink, rawSink.Backend())
	}

	// Stream 16 blocks of 1024 frames @ 48 kHz (~341 ms of 440 Hz stereo sine) at real-time cadence.
	const sr = 48000
	const block = 1024
	left := make([]float32, block)
	right := make([]float32, block)
	var sampleIdx int
	for b := range 16 {
		for i := range block {
			ph := 2.0 * math.Pi * 440.0 * float64(sampleIdx) / float64(sr)
			sampleIdx++
			left[i] = float32(0.45 * math.Sin(ph))
			right[i] = float32(0.35 * math.Cos(ph))
		}
		if err := sink.WriteBlock(sr, left, right); err != nil {
			t.Fatalf("WriteBlock(%d): %v", b, err)
		}
		if b >= 2 {
			time.Sleep(18 * time.Millisecond)
		}
	}
	time.Sleep(80 * time.Millisecond)

	if flushes := sink.Flushes(); flushes > 1 {
		t.Fatalf("expected <= 1 initial generation flush (no backward-PTS discontinuity flushes), got %d", flushes)
	}
	if played := sink.PlayedFrames(); played < 4800 {
		t.Fatalf("expected miniaudio output to advance >= 4800 frames, got %d", played)
	}
	if peak := sink.RenderedPeak(); peak < 0.20 {
		t.Fatalf("expected non-silent rendered audio peak >= 0.20 at miniaudio callback, got %.4f", peak)
	}
}

func TestAudioSourceToAudioSurfaceLiveMiniaudioPipeline(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: live-miniaudio-pipeline
nodes:
  synth:
    type: source/audio@1
    params:
      autoplay: true
      block_frames: 1024
      fps: 30
      sample_rate: 48000
      source: synth:chords
  vu:
    type: surface/audio@1
    capabilities: ['audio:*']
    params:
      device: default
edges:
  - from: synth.pcm
    to: vu.pcm
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("audio:*")},
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	rawVU, ok := eng.Node("vu")
	if !ok {
		t.Fatal("missing vu node")
	}
	vuNode := rawVU.(*AudioSurfaceNode)
	// Swap hardware device for NullBackend in unit tests if no audio device is available,
	// or inspect whichever sink opened so CI and desktop machines both verify real PCM drain.
	if _, isNoop := vuNode.sink.(*noopFallbackMiniaudioSink); isNoop {
		nullSink, nErr := newMiniaudioSinkWithOptions(miniaudio.Options{NullBackend: true})
		if nErr != nil {
			t.Fatalf("fallback NullBackend failed: %v", nErr)
		}
		vuNode.sink = nullSink
	}
	maSink, ok := vuNode.sink.(*miniaudioSink)
	if !ok {
		t.Fatalf("expected *miniaudioSink on surface/audio@1, got %T", vuNode.sink)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if maSink.RenderedPeak() > 0.02 && maSink.PlayedFrames() > 4800 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	peak := maSink.RenderedPeak()
	played := maSink.PlayedFrames()
	flushes := maSink.Flushes()

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run: %v", err)
	}

	if flushes > 1 {
		t.Fatalf("expected <= 1 initial generation flush, got %d", flushes)
	}
	if played < 4800 || peak <= 0.02 {
		t.Fatalf("expected audible stereo playback (played >= 4800, peak > 0.02), got played=%d peak=%.4f", played, peak)
	}
}
