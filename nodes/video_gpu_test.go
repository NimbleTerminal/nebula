// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

func TestVideoSourceSynthPresetsAndSurfaceHUD(t *testing.T) {
	for _, preset := range nodes.SynthVideoPresets {
		t.Run(preset, func(t *testing.T) {
			spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: synth-%s-test
nodes:
  vid:
    type: source/video@1
    params:
      fps: 0
      height: 48
      source: synth:%s
      width: 80
  fx:
    type: gpu/filter@1
    capabilities:
      - gpu
    params:
      effect: grade
      strength: 0.7
      threshold: 0.5
  mon:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      columns: 36
      fit: contain
      hud: true
      max_rows: 14
      mode: halfblock
      title: STUDIO A
edges:
  - from: vid.frame
    to: fx.texture
  - from: fx.texture
    to: mon.texture
  - from: vid.meta
    to: mon.meta
`, preset, preset)))
			if err != nil {
				t.Fatalf("ParseYAML: %v", err)
			}

			clk := nebula.NewManualClock(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC))
			var outBuf bytes.Buffer
			var renderCount atomic.Int32

			eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
				Policy: nebula.Policy{
					Grants:     []nodegraph.Capability{{Kind: "gpu"}},
					GPUBackend: nebula.GPUBackendSoftware,
				},
				Clock:  clk,
				Output: &outBuf,
				OnRender: func(ev nebula.FrameRenderEvent) {
					if ev.Frame != nil {
						renderCount.Add(1)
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

			// Step 2 frames via trigger, then seek to 2.0s and step once more.
			for range 2 {
				if err := eng.SendInput(ctx, "vid", "trigger", nebula.BangValue()); err != nil {
					t.Fatalf("SendInput trigger: %v", err)
				}
				_ = eng.Barrier(ctx)
				_, _ = clk.Advance(ctx, 16*time.Millisecond)
				_ = eng.Barrier(ctx)
			}

			seekVal, _ := nebula.NumberValue(2.0)
			if err := eng.SendInput(ctx, "vid", "seek", seekVal); err != nil {
				t.Fatalf("SendInput seek: %v", err)
			}
			if err := eng.SendInput(ctx, "vid", "trigger", nebula.BangValue()); err != nil {
				t.Fatalf("SendInput trigger after seek: %v", err)
			}
			_ = eng.Barrier(ctx)
			_, _ = clk.Advance(ctx, 16*time.Millisecond)
			_ = eng.Barrier(ctx)

			if got := renderCount.Load(); got != 3 {
				t.Fatalf("expected 3 rendered frames, got %d", got)
			}
			if eng.Stats().Errors != 0 {
				t.Fatalf("expected 0 engine errors, got %d", eng.Stats().Errors)
			}

			ansiText := outBuf.String()
			if !strings.Contains(ansiText, "STUDIO A | TC 00:00:02:00 | 80x48 @ 24fps | dec:synth:"+preset) {
				t.Fatalf("expected SMPTE 00:00:02:00 HUD line in output, got:\n%s", ansiText)
			}
			if !strings.Contains(ansiText, "▄") && !strings.Contains(ansiText, "▀") {
				t.Fatalf("expected halfblock glyph output from surface/video@1")
			}

			cancel()
			if err := <-runDone; err != nil {
				t.Fatalf("Engine.Run: %v", err)
			}
		})
	}
}

func TestAllFourteenGPUFilterEffectsAndChromaKey(t *testing.T) {
	modes := []nebula.GPUBackendMode{nebula.GPUBackendSoftware, nebula.GPUBackendAuto}
	for _, backendMode := range modes {
		t.Run(string(backendMode), func(t *testing.T) {
			for _, effect := range nodes.GPUFilterEffects {
				t.Run(effect, func(t *testing.T) {
					videoSrc := "synth:cyber"
					if effect == "chroma_key" {
						videoSrc = "synth:greenscreen"
					}
					spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: filter-%s
nodes:
  backdrop:
    type: gpu/compute@1
    capabilities:
      - gpu
    params:
      height: 48
      kernel: plasma
      palette: nebula
      width: 64
  vid:
    type: source/video@1
    params:
      fps: 0
      height: 48
      source: %s
      width: 64
  fx:
    type: gpu/filter@1
    capabilities:
      - gpu
    params:
      effect: %s
      strength: 0.85
      threshold: 0.45
  mon:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      columns: 32
      fit: cover
      hud: false
      max_rows: 12
      mode: discard
edges:
  - from: backdrop.texture
    to: fx.aux
  - from: vid.frame
    to: fx.texture
  - from: fx.texture
    to: mon.texture
`, effect, videoSrc, effect)))
					if err != nil {
						t.Fatalf("ParseYAML: %v", err)
					}

					clk := nebula.NewManualClock(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC))
					var gotFrame *nebula.Frame
					eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
						Policy: nebula.Policy{
							Grants:     []nodegraph.Capability{{Kind: "gpu"}},
							GPUBackend: backendMode,
						},
						Clock: clk,
						OnRender: func(ev nebula.FrameRenderEvent) {
							if ev.Frame != nil {
								gotFrame = ev.Frame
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

					// Trigger backdrop compute first so aux holds a live GPU plasma texture.
					if err := eng.SendInput(ctx, "backdrop", "trigger", nebula.BangValue()); err != nil {
						t.Fatalf("trigger backdrop: %v", err)
					}
					_ = eng.Barrier(ctx)
					_, _ = clk.Advance(ctx, 16*time.Millisecond)
					_ = eng.Barrier(ctx)

					phaseVal, _ := nebula.NumberValue(1.35)
					if err := eng.SendInput(ctx, "fx", "phase", phaseVal); err != nil {
						t.Fatalf("set fx phase: %v", err)
					}
					if err := eng.SendInput(ctx, "vid", "trigger", nebula.BangValue()); err != nil {
						t.Fatalf("trigger vid: %v", err)
					}
					_ = eng.Barrier(ctx)
					_, _ = clk.Advance(ctx, 16*time.Millisecond)
					_ = eng.Barrier(ctx)

					if eng.Stats().Errors != 0 {
						t.Fatalf("expected 0 errors for effect %q, got %d", effect, eng.Stats().Errors)
					}
					if gotFrame == nil || gotFrame.Width() != 64 || gotFrame.Height() != 48 {
						t.Fatalf("expected 64x48 output frame for effect %q, got %v", effect, gotFrame)
					}

					if effect == "chroma_key" {
						// Top-left corner of synth:greenscreen is pure #00D818 green; chroma_key
						// must replace it with the plasma aux backdrop (non-zero blue/red, no pure green spill).
						rgba := gotFrame.RGBA()
						tl := rgba.RGBAAt(2, 2)
						if tl.G > 190 && tl.R < 20 && tl.B < 40 {
							t.Fatalf("chroma_key failed to composite green corner over plasma backdrop: got RGBA=%+v", tl)
						}
					}

					cancel()
					<-runDone
				})
			}
		})
	}
}

func TestGPUTexturePoolingZeroChurn(t *testing.T) {
	for _, backendMode := range []nebula.GPUBackendMode{nebula.GPUBackendSoftware, nebula.GPUBackendAuto} {
		t.Run(string(backendMode), func(t *testing.T) {
			spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: gpu-video-pooling
nodes:
  vid:
    type: source/video@1
    params:
      fps: 0
      height: 64
      source: synth:tunnel
      width: 96
  grade:
    type: gpu/filter@1
    capabilities:
      - gpu
    params:
      effect: grade
      strength: 0.75
  bloom:
    type: gpu/filter@1
    capabilities:
      - gpu
    params:
      effect: bloom
      strength: 0.55
  mon:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      hud: false
      mode: discard
edges:
  - from: vid.frame
    to: grade.texture
  - from: grade.texture
    to: bloom.texture
  - from: bloom.texture
    to: mon.texture
`))
			if err != nil {
				t.Fatalf("ParseYAML: %v", err)
			}

			clk := nebula.NewManualClock(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC))
			eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
				Policy: nebula.Policy{
					Grants:     []nodegraph.Capability{{Kind: "gpu"}},
					GPUBackend: backendMode,
				},
				Clock: clk,
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runDone := make(chan error, 1)
			go func() { runDone <- eng.Run(ctx) }()

			for range 26 {
				if err := eng.SendInput(ctx, "vid", "trigger", nebula.BangValue()); err != nil {
					t.Fatalf("trigger: %v", err)
				}
				_ = eng.Barrier(ctx)
				_, _ = clk.Advance(ctx, 16*time.Millisecond)
				_ = eng.Barrier(ctx)
			}

			gs := eng.GPUStats()
			if eng.Stats().Errors != 0 {
				t.Fatalf("expected 0 errors, got %d", eng.Stats().Errors)
			}
			// Bridge ring depth is 16 and two filter rings have depth 4 each (max 24 live).
			if gs.LiveTextures > 24 {
				t.Fatalf("expected bounded LiveTextures <= 24, got %d (%+v)", gs.LiveTextures, gs)
			}
			if gs.ReusedTextures < 30 {
				t.Fatalf("expected >= 30 recycled textures from pool across 26 frames, got ReusedTextures=%d (%+v)", gs.ReusedTextures, gs)
			}

			cancel()
			<-runDone
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func buildTestAnimatedGIF(t *testing.T, w, h, frameCount int) []byte {
	t.Helper()
	pal := color.Palette{
		color.RGBA{R: 12, G: 18, B: 38, A: 255},
		color.RGBA{R: 245, G: 90, B: 42, A: 255},
		color.RGBA{R: 48, G: 215, B: 230, A: 255},
		color.RGBA{R: 250, G: 220, B: 65, A: 255},
	}
	anim := &gif.GIF{}
	for i := range frameCount {
		pm := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		for y := range h {
			for x := range w {
				pm.SetColorIndex(x, y, uint8((x/8+y/8+i)%len(pal)))
			}
		}
		anim.Image = append(anim.Image, pm)
		anim.Delay = append(anim.Delay, 5) // 50ms
		if i%2 == 0 {
			anim.Disposal = append(anim.Disposal, gif.DisposalBackground)
		} else {
			anim.Disposal = append(anim.Disposal, gif.DisposalPrevious)
		}
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func TestPureGoY4MAndGIFVideoPipelinesOverHTTPAndScene3D(t *testing.T) {
	var srcFrames []*image.RGBA
	for i := range 3 {
		srcFrames = append(srcFrames, nodes.RenderSynthVideoFrame("smpte", 48, 32, i, float64(i)/12.0))
	}
	y4mBytes, err := nodes.EncodeY4M(srcFrames, 12, 1)
	if err != nil {
		t.Fatalf("EncodeY4M: %v", err)
	}
	gifBytes := buildTestAnimatedGIF(t, 48, 32, 3)

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/clip.y4m":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"video/x-yuv4mpeg"}},
				Body:       io.NopCloser(bytes.NewReader(y4mBytes)),
				Request:    req,
			}, nil
		case "/clip.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/gif"}},
				Body:       io.NopCloser(bytes.NewReader(gifBytes)),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Request:    req,
			}, nil
		}
	})

	for _, tc := range []struct {
		name string
		url  string
	}{
		{name: "y4m", url: "https://media.nebula.example/clip.y4m"},
		{name: "gif", url: "https://media.nebula.example/clip.gif"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: http-video-%s
nodes:
  vid:
    type: source/video@1
    capabilities:
      - net:media.nebula.example
    params:
      decoder: go
      fps: 0
      height: 48
      loop: false
      source: %s
      width: 64
  fx:
    type: gpu/filter@1
    capabilities:
      - gpu
    params:
      effect: sharpen
      strength: 0.7
      threshold: 0.1
  cube:
    type: gpu/scene3d@1
    capabilities:
      - gpu
    params:
      height: 48
      mesh: cube
      width: 64
  mon2d:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      fit: fill
      hud: true
      mode: discard
  mon3d:
    type: surface/nt3d@1
    capabilities:
      - gpu
    params:
      mesh: quad
      mode: discard
  eof_log:
    type: surface/log@1
    params:
      prefix: EOF
edges:
  - from: vid.frame
    to: fx.texture
  - from: fx.texture
    to: mon2d.texture
  - from: vid.meta
    to: mon2d.meta
  - from: fx.texture
    to: cube.albedo
  - from: cube.texture
    to: mon3d.texture
  - from: vid.eof
    to: eof_log.in
`, tc.name, tc.url)))
			if err != nil {
				t.Fatalf("ParseYAML: %v", err)
			}

			clk := nebula.NewManualClock(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC))
			var logBuf bytes.Buffer
			var renders2D, renders3D atomic.Int32

			eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
				Policy: nebula.Policy{
					Grants: []nodegraph.Capability{
						{Kind: "gpu"},
						{Kind: "net", Scope: "media.nebula.example"},
					},
					HTTPTransport: transport,
					GPUBackend:    nebula.GPUBackendSoftware,
				},
				Clock:  clk,
				Output: &logBuf,
				OnRender: func(ev nebula.FrameRenderEvent) {
					switch ev.NodeID {
					case "mon2d":
						renders2D.Add(1)
					case "mon3d":
						renders3D.Add(1)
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

			// 3 frames + 4th trigger hits EOF on non-looping stream.
			for range 4 {
				if err := eng.SendInput(ctx, "vid", "trigger", nebula.BangValue()); err != nil {
					t.Fatalf("trigger: %v", err)
				}
				_ = eng.Barrier(ctx)
				_, _ = clk.Advance(ctx, 16*time.Millisecond)
				_ = eng.Barrier(ctx)
			}

			if renders2D.Load() != 3 || renders3D.Load() != 3 {
				t.Fatalf("expected 3 renders on both mon2d and mon3d, got 2d=%d 3d=%d", renders2D.Load(), renders3D.Load())
			}
			if !strings.Contains(logBuf.String(), "EOF") {
				t.Fatalf("expected EOF event logged after 3rd frame, got log=%q", logBuf.String())
			}

			cancel()
			<-runDone
		})
	}
}

func TestVideoCapabilitiesFailClosed(t *testing.T) {
	cat := nodes.DefaultCatalog()

	// 1. Node missing fs capability declaration for local file path.
	specNoNodeFS, err := nodegraph.ParseYAML([]byte(`version: 1
name: missing-node-fs
nodes:
  vid:
    type: source/video@1
    params:
      source: clips/demo.y4m
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(specNoNodeFS, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{{Kind: "fs", Scope: "*"}},
		},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied when node omits fs capability, got %v", err)
	}

	// 2. Node declares fs capability, but host Policy grants nothing (zero-value fail-closed).
	specWithNodeFS, err := nodegraph.ParseYAML([]byte(`version: 1
name: ungranted-policy-fs
nodes:
  vid:
    type: source/video@1
    capabilities:
      - fs:clips/*
    params:
      source: clips/demo.y4m
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(specWithNodeFS, cat, nebula.EngineOptions{})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied when policy omits fs grant, got %v", err)
	}

	// 3. Path traversal ".." rejected even when fs:* is granted.
	specTraversal, err := nodegraph.ParseYAML([]byte(`version: 1
name: path-traversal
nodes:
  vid:
    type: source/video@1
    capabilities:
      - fs:*
    params:
      source: clips/../../etc/passwd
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

	// 4. Remote HTTP video without net:<host> declaration fails closed.
	specNoNet, err := nodegraph.ParseYAML([]byte(`version: 1
name: missing-net
nodes:
  vid:
    type: source/video@1
    params:
      source: https://cdn.example.com/reel.y4m
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(specNoNet, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{{Kind: "net", Scope: "*"}},
		},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied when node omits net capability, got %v", err)
	}
}
