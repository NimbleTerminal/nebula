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

	"github.com/charmbracelet/x/ansi"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestSubtitleSourceInlineWebVTTAndFailClosedCapabilities(t *testing.T) {
	cat := nodes.DefaultCatalog()

	// 1. Fail-closed filesystem checks match source/video@1.
	specMissingCap, err := nodegraph.ParseYAML([]byte(`version: 1
name: sub-missing-cap
nodes:
  srt:
    type: source/subtitles@1
    params:
      path: media/song.srt
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(specMissingCap, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{{Kind: "fs", Scope: "*"}},
		},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied when node omits fs capability, got %v", err)
	}

	specTraversal, err := nodegraph.ParseYAML([]byte(`version: 1
name: sub-traversal
nodes:
  srt:
    type: source/subtitles@1
    capabilities:
      - fs:*
    params:
      path: media/../../etc/passwd
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(specTraversal, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{{Kind: "fs", Scope: "*"}},
		},
	})
	if !errors.Is(err, nebula.ErrPathBlocked) {
		t.Fatalf("expected ErrPathBlocked on .. traversal, got %v", err)
	}

	// 2. Inline WebVTT + runtime data reload + --once termination compatibility.
	specInline, err := nodegraph.ParseYAML([]byte(`version: 1
name: sub-inline-vtt
nodes:
  srt:
    type: source/subtitles@1
    params:
      data: |
        WEBVTT

        intro
        00:00:00.250 --> 00:00:01.750
        <b>Hello</b> <i>Nebula</i>!

        chorus
        00:00:02.000 --> 00:00:04.000
        Never gonna give you up
      format: auto
      path: ""
  dbg:
    type: surface/log@1
edges:
  - from: srt.meta
    to: dbg.in
`))
	if err != nil {
		t.Fatalf("ParseYAML inline vtt: %v", err)
	}

	var logBuf bytes.Buffer
	eng, err := nebula.NewEngine(specInline, cat, nebula.EngineOptions{
		Output: &logBuf,
	})
	if err != nil {
		t.Fatalf("NewEngine inline vtt: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	rawSub, _ := eng.Node("srt")
	subNode, ok := rawSub.(*nodes.SubtitleSourceNode)
	if !ok || subNode == nil {
		t.Fatalf("expected *nodes.SubtitleSourceNode on srt")
	}
	// Wait for initial startup emission (or trigger deterministically) and drain via Barrier.
	for range 200 {
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier: %v", err)
		}
		if subNode.LastTable() != nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err := eng.SendInput(ctx, "srt", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("SendInput srt.trigger: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	tbl := subNode.LastTable()
	if tbl == nil || tbl.NumRows() != 2 {
		t.Fatalf("expected 2 parsed WebVTT cues, got table=%v", tbl)
	}
	textCol, _ := tbl.ColumnByName("text")
	if textCol.Strings[0] != "Hello Nebula!" {
		t.Fatalf("expected stripped markup %q, got %q", "Hello Nebula!", textCol.Strings[0])
	}

	// Hot runtime override via srt.data inlet.
	overrideSRT, _ := nebula.StringValue("1\n00:00:00,100 --> 00:00:01,100\nRuntime Cue One\n\n2\n00:00:01,200 --> 00:00:02,200\nRuntime Cue Two\n\n3\n00:00:02,300 --> 00:00:03,300\nRuntime Cue Three\n")
	if err := eng.SendInput(ctx, "srt", "data", overrideSRT); err != nil {
		t.Fatalf("SendInput srt.data: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after runtime override: %v", err)
	}
	if got := subNode.LastTable().NumRows(); got != 3 {
		t.Fatalf("expected 3 cues after runtime override, got %d", got)
	}

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run returned error: %v", err)
	}

	// 3. sandbox=true fails closed when confined ntvideo-worker binary does not exist.
	specSandboxMissing, err := nodegraph.ParseYAML([]byte(`version: 1
name: sub-sandbox-missing-worker
nodes:
  srt:
    type: source/subtitles@1
    params:
      path: synth:demo
      sandbox: true
      worker_path: /nonexistent/nebula-ntvideo-worker
`))
	if err != nil {
		t.Fatalf("ParseYAML sandbox: %v", err)
	}
	var diagCount int
	engSandbox, err := nebula.NewEngine(specSandboxMissing, cat, nebula.EngineOptions{
		StopAfterFirstRender: true,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Level == nebula.DiagError || d.Level == nebula.DiagFault {
				diagCount++
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine sandbox: %v", err)
	}
	sCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer sCancel()
	_ = engSandbox.Run(sCtx)
	if engSandbox.Stats().Errors == 0 && diagCount == 0 {
		t.Fatalf("expected fail-closed error when sandbox=true and worker binary is absent")
	}
}

func TestDeclarativeRickSequenceTimelineTuiffectsAndRendererToggle(t *testing.T) {
	for _, backend := range []nebula.GPUBackendMode{nebula.GPUBackendSoftware, nebula.GPUBackendAuto} {
		t.Run(string(backend), func(t *testing.T) {
			spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: m13-declarative-sequence-test
nodes:
  video:
    type: source/video@1
    params:
      fps: 0
      height: 48
      loop: true
      source: synth:cyber
      width: 80
  srt:
    type: source/subtitles@1
    params:
      path: synth:chorus
  cue_sync:
    type: transform/cue-sync@1
    params:
      entrance_ratio: 0.4
      lead_ms: 0
      max_entrance_ms: 1500
  timeline_mod:
    type: transform/timeline-lfo@1
    params:
      curtain_ms: 800
      swirl_amp: 1.8
      swirl_hz: 0.25
      swirl_ramp_ms: 1200
  swirl:
    type: gpu/filter@1
    capabilities:
      - gpu
    params:
      effect: swirl
      strength: 0
  curtain:
    type: gpu/filter@1
    capabilities:
      - gpu
    params:
      effect: wipe_down
      strength: 0
  lyrics_fx:
    type: transform/tuiffects@1
    params:
      box_height: 8
      box_width: 48
      float_cols: 2
      float_rows: 2
      palette: alternate_ntrick
      preset: cycle_ntrick
  mode_flip:
    type: transform/toggle@1
    params:
      emit_initial: true
      values:
        - kitty
        - glyph
  stage_out:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      columns: 48
      fit: cover
      hud: false
      max_rows: 16
      mode: kitty
      title: RICK STAGE
edges:
  - from: srt.cues
    to: cue_sync.cues
  - from: video.meta
    to: cue_sync.meta
  - from: video.meta
    to: timeline_mod.meta
  - from: timeline_mod.swirl_strength
    to: swirl.strength
  - from: timeline_mod.swirl_phase
    to: swirl.phase
  - from: timeline_mod.curtain
    to: curtain.strength
  - from: video.frame
    to: swirl.texture
  - from: swirl.texture
    to: curtain.texture
  - from: cue_sync.cue
    to: lyrics_fx.cue
  - from: lyrics_fx.overlay
    to: stage_out.overlay
  - from: cue_sync.cue_enter
    to: mode_flip.trigger
  - from: mode_flip.value
    to: stage_out.mode
  - from: curtain.texture
    to: stage_out.texture
  - from: video.meta
    to: stage_out.meta
`))
			if err != nil {
				t.Fatalf("ParseYAML: %v", err)
			}

			clk := nebula.NewManualClock(time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC))
			var (
				mu             sync.Mutex
				events         []nebula.FrameRenderEvent
				gotCues        bool
				gotInitialMode bool
			)

			eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
				Policy: nebula.Policy{
					Grants:     []nodegraph.Capability{{Kind: "gpu"}},
					GPUBackend: backend,
				},
				Clock: clk,
				Tap: nebula.TapConfig{
					WatchedNodes: map[string]string{
						"srt":       "cues",
						"mode_flip": "value",
					},
				},
				OnTap: func(ev nebula.OutletTapEvent) {
					mu.Lock()
					if ev.NodeID == "srt" && ev.Outlet == "cues" {
						gotCues = true
					}
					if ev.NodeID == "mode_flip" && ev.Outlet == "value" {
						gotInitialMode = true
					}
					mu.Unlock()
				},
				OnRender: func(ev nebula.FrameRenderEvent) {
					if ev.NodeID == "stage_out" && ev.Frame != nil {
						mu.Lock()
						events = append(events, ev)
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

			// Wait until both independent SourceNode startup emissions (srt.cues and
			// mode_flip.value) have been delivered to the coordinator before stepping PTS.
			waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
			for {
				if err := eng.Barrier(waitCtx); err != nil {
					waitCancel()
					t.Fatalf("initial Barrier: %v", err)
				}
				mu.Lock()
				ready := gotCues && gotInitialMode
				mu.Unlock()
				if ready {
					break
				}
				time.Sleep(time.Millisecond)
			}
			waitCancel()
			eng.ClearTap()

			stepAt := func(ptsSec float64) nebula.FrameRenderEvent {
				t.Helper()
				sv, _ := nebula.NumberValue(ptsSec)
				if err := eng.SendInput(ctx, "video", "seek", sv); err != nil {
					t.Fatalf("seek(%.3f): %v", ptsSec, err)
				}
				if err := eng.SendInput(ctx, "video", "trigger", nebula.BangValue()); err != nil {
					t.Fatalf("trigger(%.3f): %v", ptsSec, err)
				}
				if err := eng.Barrier(ctx); err != nil {
					t.Fatalf("Barrier(%.3f): %v", ptsSec, err)
				}
				_, _ = clk.Advance(ctx, 16*time.Millisecond)
				if err := eng.Barrier(ctx); err != nil {
					t.Fatalf("post-clock Barrier(%.3f): %v", ptsSec, err)
				}
				mu.Lock()
				defer mu.Unlock()
				if len(events) == 0 {
					t.Fatalf("no FrameRenderEvent captured at pts=%.3f", ptsSec)
				}
				return events[len(events)-1]
			}

			// 1. t = 0.05s: before first cue (0.15s), curtain is barely open (~1.1%), mode is initial "kitty", overlay inactive.
			evIntro := stepAt(0.05)
			if evIntro.RenderMode != "kitty" {
				t.Fatalf("t=0.05s: expected initial mode \"kitty\", got %q", evIntro.RenderMode)
			}
			if evIntro.Overlay != nil && evIntro.Overlay.Active {
				t.Fatalf("t=0.05s: expected inactive overlay before first cue, got %+v", evIntro.Overlay)
			}
			topIntro := evIntro.Frame.RGBA().RGBAAt(40, 2)
			botIntro := evIntro.Frame.RGBA().RGBAAt(40, 44)
			if botIntro.R > 24 || botIntro.G > 24 || botIntro.B > 36 {
				t.Fatalf("t=0.05s: expected unrevealed dark stage curtain at bottom row, got RGBA=%+v (top=%+v)", botIntro, topIntro)
			}

			// 2. t = 0.30s: cue #1 active ([♪♪♪]), mode flipped to "glyph", effect #1 = "scattered", curtain ~31.6% open.
			evCue1 := stepAt(0.30)
			if evCue1.RenderMode != "glyph" {
				t.Fatalf("t=0.30s: expected cue #1 enter to toggle mode to \"glyph\", got %q", evCue1.RenderMode)
			}
			if evCue1.Overlay == nil || !evCue1.Overlay.Active || evCue1.Overlay.Effect != "scattered" {
				t.Fatalf("t=0.30s: expected active \"scattered\" overlay on cue #1, got %+v", evCue1.Overlay)
			}
			if !strings.Contains(ansi.Strip(evCue1.TTY), "♪") {
				t.Fatalf("t=0.30s: expected glyph TTY view to include composited musical note overlay")
			}

			// 3. Step across cues #2, #3, #4 to verify 4-effect rotation (scattered -> spray -> slide -> middle-out)
			// and per-cue renderer alternation (glyph -> kitty -> glyph -> kitty) plus post-curtain swirl engagement.
			evCue2 := stepAt(1.50) // Cue 2: 1.35..3.15s
			if evCue2.RenderMode != "kitty" || evCue2.Overlay == nil || evCue2.Overlay.Effect != "spray" {
				t.Fatalf("t=1.50s: expected mode=\"kitty\" effect=\"spray\", got mode=%q ov=%+v", evCue2.RenderMode, evCue2.Overlay)
			}

			evCue3 := stepAt(3.40) // Cue 3: 3.25..5.20s
			if evCue3.RenderMode != "glyph" || evCue3.Overlay == nil || evCue3.Overlay.Effect != "slide" {
				t.Fatalf("t=3.40s: expected mode=\"glyph\" effect=\"slide\", got mode=%q ov=%+v", evCue3.RenderMode, evCue3.Overlay)
			}

			evCue4Early := stepAt(5.45) // Cue 4: 5.30..7.25s ("♪ Never gonna give you up ♪")
			if evCue4Early.RenderMode != "kitty" || evCue4Early.Overlay == nil || evCue4Early.Overlay.Effect != "middle-out" {
				t.Fatalf("t=5.45s: expected mode=\"kitty\" effect=\"middle-out\", got mode=%q ov=%+v", evCue4Early.RenderMode, evCue4Early.Overlay)
			}

			// 4. Settle & sinusoidal drift check within Cue 4 (after entrance window settles).
			evCue4SettledA := stepAt(6.20)
			evCue4SettledB := stepAt(7.15)
			if evCue4SettledA.Overlay == nil || evCue4SettledB.Overlay == nil || len(evCue4SettledA.Overlay.Cells) == 0 || len(evCue4SettledB.Overlay.Cells) == 0 {
				t.Fatalf("expected non-empty settled overlay cells in cue #4")
			}
			if evCue4SettledA.Overlay.Cells[0].X == evCue4SettledB.Overlay.Cells[0].X &&
				evCue4SettledA.Overlay.Cells[0].Y == evCue4SettledB.Overlay.Cells[0].Y {
				t.Fatalf("expected post-entrance sinusoidal drift between 6.20s and 7.15s, got identical cell[0]=(%d,%d)",
					evCue4SettledA.Overlay.Cells[0].X, evCue4SettledA.Overlay.Cells[0].Y)
			}

			// 5. Verify CompositeCellOverlay preserves Kitty \U0010eeee placeholder grid & row 0 header!
			kittyGrid := buildSyntheticKittyGrid(48, 16)
			composited := nebula.CompositeCellOverlay(kittyGrid, 48, 16, evCue4SettledA.Overlay)
			compRows := strings.Split(composited, "\n")
			if len(compRows) != 16 {
				t.Fatalf("expected 16 rows after CompositeCellOverlay, got %d", len(compRows))
			}
			if compRows[0] != strings.Split(kittyGrid, "\n")[0] {
				t.Fatalf("CompositeCellOverlay must never overwrite row 0 header")
			}
			plainComp := ansi.Strip(composited)
			if !strings.Contains(plainComp, "Never gonna give you up") {
				t.Fatalf("expected settled lyric text in composited Kitty grid, got:\n%s", plainComp)
			}
			if !strings.ContainsRune(plainComp, '\U0010eeee') {
				t.Fatalf("expected uncovered Kitty Unicode placeholders (U+10EEEE) to remain intact")
			}

			// 6. Non-linear backward seek determinism: jumping back to t=1.50s re-enters Cue 2 (canonical 0-based CueID "1").
			evSeekBack := stepAt(1.50)
			if evSeekBack.Overlay == nil || !evSeekBack.Overlay.Active || evSeekBack.Overlay.CueID != "1" {
				t.Fatalf("backward seek to 1.50s: expected CueID=\"1\", got %+v", evSeekBack.Overlay)
			}

			// 7. Single-upload / single-download GPU chain check: video.frame uploads once, swirl->curtain stays on GPU, stage_out downloads once.
			stats := eng.Stats()
			if stats.Errors != 0 {
				t.Fatalf("expected 0 engine errors, got %d", stats.Errors)
			}
			gpuStats := eng.GPUStats()
			if gpuStats.Uploads != gpuStats.Downloads || gpuStats.Uploads == 0 || gpuStats.RenderPasses != 2*gpuStats.Uploads {
				t.Fatalf("expected symmetric single-upload/single-download and 2 GPU filter passes per frame, got %+v", gpuStats)
			}

			cancel()
			if err := <-runDone; err != nil {
				t.Fatalf("Engine.Run error: %v", err)
			}
		})
	}
}

func TestTimelineLFOCurtainAndSwirlCurves(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: timeline-lfo-unit
nodes:
  lfo:
    type: transform/timeline-lfo@1
    params:
      curtain_ms: 800
      swirl_amp: 1.8
      swirl_hz: 0.5
      swirl_ramp_ms: 1000
  dbg:
    type: surface/log@1
edges:
  - from: lfo.curtain
    to: dbg.in
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	var (
		mu      sync.Mutex
		samples = make(map[string]float64)
	)
	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Tap: nebula.TapConfig{AllNodes: true},
		OnTap: func(ev nebula.OutletTapEvent) {
			if ev.NodeID == "lfo" {
				if n, ok := ev.Value.Number(); ok {
					mu.Lock()
					samples[ev.Outlet] = n
					mu.Unlock()
				}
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

	evalAt := func(pts float64) map[string]float64 {
		t.Helper()
		nv, _ := nebula.NumberValue(pts)
		if err := eng.SendInput(ctx, "lfo", "pts", nv); err != nil {
			t.Fatalf("SendInput pts=%v: %v", pts, err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]float64, len(samples))
		for k, v := range samples {
			out[k] = v
		}
		return out
	}

	// At 0.0s: curtain = 0, swirl_strength = 0.
	s0 := evalAt(0.0)
	if s0["curtain"] != 0 || s0["swirl_strength"] != 0 {
		t.Fatalf("pts=0.0: expected curtain=0 swirl_strength=0, got %+v", s0)
	}

	// At 0.4s (midpoint of 800ms smoothstep): curtain = 0.5, swirl_strength still 0.
	sMid := evalAt(0.4)
	if math.Abs(sMid["curtain"]-0.5) > 1e-6 || sMid["swirl_strength"] != 0 {
		t.Fatalf("pts=0.4: expected curtain=0.5 swirl_strength=0, got %+v", sMid)
	}

	// At 1.3s (0.5s after 0.8s curtain, halfway through 1000ms ramp): curtain = 1.0, swirl_strength = 0.9, sin(2*pi*0.5*0.5)=sin(pi/2)=1 -> swirl_signed = +0.9.
	sRamp := evalAt(1.3)
	if math.Abs(sRamp["curtain"]-1.0) > 1e-6 || math.Abs(sRamp["swirl_strength"]-0.9) > 1e-6 || math.Abs(sRamp["swirl_signed"]-0.9) > 1e-6 {
		t.Fatalf("pts=1.3: expected curtain=1.0 swirl_strength=0.9 swirl_signed=+0.9, got %+v", sRamp)
	}

	// At 2.3s (1.5s after curtain, full ramp): swirl_strength = 1.8, sin(2*pi*0.5*1.5)=sin(3*pi/2)=-1 -> swirl_signed = -1.8.
	sNeg := evalAt(2.3)
	if math.Abs(sNeg["swirl_strength"]-1.8) > 1e-6 || math.Abs(sNeg["swirl_signed"]+1.8) > 1e-6 {
		t.Fatalf("pts=2.3: expected swirl_strength=1.8 swirl_signed=-1.8, got %+v", sNeg)
	}

	cancel()
	<-runDone
}

func TestCellOverlayDecodeRejectsAdversarialPayloads(t *testing.T) {
	// Unknown field rejected (DisallowUnknownFields).
	if _, err := nebula.DecodeCellOverlayJSON([]byte(`{"version":1,"active":true,"evil":123}`)); err == nil {
		t.Fatalf("expected DecodeCellOverlayJSON to reject unknown JSON fields")
	}

	// Out-of-range box dimensions rejected when active.
	rawOversizedBox, _ := json.Marshal(map[string]any{
		"version":    1,
		"active":     true,
		"box_width":  9999,
		"box_height": 8,
	})
	if _, err := nebula.DecodeCellOverlayJSON(rawOversizedBox); err == nil {
		t.Fatalf("expected DecodeCellOverlayJSON to reject oversized box_width")
	}
}

func buildSyntheticKittyGrid(cols, rows int) string {
	line := "\x1b[38;2;0;0;42m" + strings.Repeat("\U0010eeee", cols) + "\x1b[0m"
	out := make([]string, rows)
	for i := range rows {
		out[i] = line
	}
	return strings.Join(out, "\n")
}
