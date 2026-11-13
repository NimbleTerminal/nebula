// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/nt3d"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

type testInputNode struct {
	fn func(ctx context.Context, inlet string, val nebula.Value, state nebula.InletState, out nebula.Emitter) error
}

func (n testInputNode) OnInput(ctx context.Context, inlet string, val nebula.Value, state nebula.InletState, out nebula.Emitter) error {
	return n.fn(ctx, inlet, val, state, out)
}

func (n testInputNode) Close() error { return nil }

func TestGPUCapabilityFailClosed(t *testing.T) {
	cat := DefaultCatalog()

	// 1. Static validation rejects GPU/3D nodes omitting capabilities: [gpu].
	missingCapSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: missing-gpu-cap
nodes:
  gen:
    type: gpu/compute@1
edges: []
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, valErr := nodegraph.Validate(missingCapSpec, cat.Registry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	})
	if !errors.Is(valErr, nodegraph.ErrUndeclaredCapability) {
		t.Fatalf("expected ErrUndeclaredCapability when gpu/compute@1 omits capabilities: [gpu], got: %v", valErr)
	}

	// 2. Runtime Policy{} (zero value) denies declared [gpu] capability at NewEngine.
	declaredSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: zero-policy-denied
nodes:
  gen:
    type: gpu/compute@1
    capabilities: [gpu]
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      mode: discard
edges:
  - from: gen.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if _, err := nebula.NewEngine(declaredSpec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{}, // zero grants!
	}); !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied from zero-value Policy, got: %v", err)
	}

	// 3. Per-node scopedGPUHost isolation: an unprivileged custom node running
	// alongside a privileged gpu/compute@1 sibling MUST NOT access Host.GPU().
	customCat := DefaultCatalog()
	probeType := nodegraph.MustParseTypeID("transform/gpu-probe@1")
	var probeErr atomic.Value
	customCat.MustRegister(nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:      probeType,
			Inlets:  []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeEvent}},
			Outlets: []nodegraph.PortDef{},
		},
		InletHot: map[string]bool{"in": true},
		Factory: func(init nebula.NodeInit) (nebula.Node, error) {
			return testInputNode{fn: func(ctx context.Context, _ string, _ nebula.Value, _ nebula.InletState, _ nebula.Emitter) error {
				err := init.Host.GPU().Authorized()
				if err == nil {
					_, err = init.Host.GPU().RunCompute(ctx, "out", nebula.GPUComputeSpec{
						Kernel: "plasma", Palette: "nebula", Width: 32, Height: 32,
					})
				}
				probeErr.Store(err)
				return nil
			}}, nil
		},
	})

	mixedSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: per-node-gpu-isolation
nodes:
  gen:
    type: gpu/compute@1
    capabilities: [gpu]
  unpriv:
    type: transform/gpu-probe@1
edges: []
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
	eng, err := nebula.NewEngine(mixedSpec, customCat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Clock: clk,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	if err := eng.SendInput(ctx, "unpriv", "in", nebula.EventValue("check")); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	cancel()
	<-runDone

	gotErr, _ := probeErr.Load().(error)
	if !errors.Is(gotErr, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected unprivileged sibling node to get ErrCapabilityDenied from Host.GPU(), got: %v", gotErr)
	}
}

func TestGPUPipelineZeroReadbackAndBoundaryCoercion(t *testing.T) {
	// 1. 4-stage GPU pipeline with mode: discard -> ZERO CPU uploads and ZERO CPU downloads!
	discardSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: gpu-zero-readback
nodes:
  gen:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: plasma
      palette: nebula
      width: 96
      height: 64
  scene:
    type: gpu/scene3d@1
    capabilities: [gpu]
    params:
      mesh: torus
      width: 96
      height: 64
  post:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: bloom
      strength: 0.75
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      mesh: quad
      mode: discard
edges:
  - from: gen.texture
    to: scene.albedo
  - from: scene.texture
    to: post.texture
  - from: post.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	runPipeline := func(t *testing.T, spec *nodegraph.Spec, backend nebula.GPUBackendMode, ticks int) (nebula.GPUStats, string, *nebula.Frame) {
		t.Helper()
		var outBuf bytes.Buffer
		clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
		eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
			Policy: nebula.Policy{
				Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
				GPUBackend: backend,
			},
			Clock:  clk,
			Output: &outBuf,
		})
		if err != nil {
			t.Fatalf("NewEngine(%s): %v", backend, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		runDone := make(chan error, 1)
		go func() { runDone <- eng.Run(ctx) }()

		for i := range ticks {
			if err := eng.SendInput(ctx, "gen", "trigger", nebula.EventValue(i)); err != nil {
				t.Fatalf("SendInput(%d): %v", i, err)
			}
			if err := eng.Barrier(ctx); err != nil {
				t.Fatalf("Barrier pre-advance(%d): %v", i, err)
			}
			if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
				t.Fatalf("Advance(%d): %v", i, err)
			}
			if err := eng.Barrier(ctx); err != nil {
				t.Fatalf("Barrier post-advance(%d): %v", i, err)
			}
		}

		if eng.Stats().Errors != 0 {
			t.Fatalf("expected 0 node errors, got %d", eng.Stats().Errors)
		}
		gpuStats := eng.GPUStats()
		var lastFrame *nebula.Frame
		if surfNode, ok := eng.Node("view"); ok {
			if nt3dSurf, ok := surfNode.(*NT3DSurface); ok {
				lastFrame = nt3dSurf.LastFrame()
			}
		}

		cancel()
		if err := <-runDone; err != nil {
			t.Fatalf("eng.Run: %v", err)
		}
		return gpuStats, outBuf.String(), lastFrame
	}

	statsDiscard, _, _ := runPipeline(t, discardSpec, nebula.GPUBackendAuto, 4)
	t.Logf("Auto GPU backend selected: backend=%q adapter=%q compute=%d render=%d",
		statsDiscard.Backend, statsDiscard.AdapterName, statsDiscard.ComputePasses, statsDiscard.RenderPasses)
	if statsDiscard.Uploads != 0 || statsDiscard.Downloads != 0 {
		t.Fatalf("expected 0 uploads and 0 downloads across discard GPU chain, got uploads=%d downloads=%d",
			statsDiscard.Uploads, statsDiscard.Downloads)
	}
	// 4 compute passes + 4 scene3d passes + 4 filter passes = 4 compute, 8 render passes!
	if statsDiscard.ComputePasses != 4 || statsDiscard.RenderPasses != 8 {
		t.Fatalf("expected 4 compute passes and 8 render passes (scene3d+filter), got %+v", statsDiscard)
	}

	// 2. Same 4-stage GPU pipeline with mode: glyph -> EXACTLY 1 boundary download per frame!
	glyphSpec, err := nodegraph.ApplyEdits(discardSpec,
		nodegraph.SetParam("view", "mode", "glyph"),
		nodegraph.SetParam("view", "columns", 32),
		nodegraph.SetParam("view", "title", "M8 GPU Chain"),
	)
	if err != nil {
		t.Fatalf("ApplyEdits: %v", err)
	}
	statsGlyph, ansiOut, lastFrame := runPipeline(t, glyphSpec, nebula.GPUBackendAuto, 3)
	if statsGlyph.Uploads != 0 || statsGlyph.Downloads != 3 {
		t.Fatalf("expected 0 uploads and exactly 3 boundary downloads (1 per frame), got uploads=%d downloads=%d",
			statsGlyph.Uploads, statsGlyph.Downloads)
	}
	if !strings.Contains(ansiOut, "M8 GPU Chain") || !strings.Contains(ansiOut, "\x1b[") {
		t.Fatalf("expected titled ANSI half-block output from surface/nt3d, got len=%d", len(ansiOut))
	}
	assertNonUniformFrame(t, lastFrame, 96, 64)

	// 3. Automatic TextureBridge boundary coercion:
	//    CPU Frame source -> gpu/filter@1 (invert) -> surface/image@1 (CPU frame consumer).
	customCat := DefaultCatalog()
	cpuFrameSrcID := nodegraph.MustParseTypeID("source/test-frame@1")
	customCat.MustRegister(nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:      cpuFrameSrcID,
			Inlets:  []nodegraph.PortDef{{Name: "bang", Type: nodegraph.TypeEvent}},
			Outlets: []nodegraph.PortDef{{Name: "frame", Type: nodegraph.MustParseDataType("frame<rgba8>")}},
		},
		InletHot: map[string]bool{"bang": true},
		Factory: func(_ nebula.NodeInit) (nebula.Node, error) {
			return testInputNode{fn: func(ctx context.Context, _ string, _ nebula.Value, _ nebula.InletState, out nebula.Emitter) error {
				img := image.NewRGBA(image.Rect(0, 0, 32, 24))
				for y := range 24 {
					for x := range 32 {
						img.SetRGBA(x, y, color.RGBA{R: 40, G: 120, B: 200, A: 255})
					}
				}
				fr, err := nebula.NewRGBAFrame(img)
				if err != nil {
					return err
				}
				fv, err := nebula.FrameValue(fr)
				if err != nil {
					return err
				}
				return out.Emit(ctx, "frame", fv)
			}}, nil
		},
	})

	coercionSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: gpu-boundary-coercion
nodes:
  src:
    type: source/test-frame@1
  inv:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: invert
      strength: 1.0
  img:
    type: surface/image@1
    params:
      mode: glyph
      columns: 16
edges:
  - from: src.frame
    to: inv.texture
  - from: inv.texture
    to: img.frame
`))
	if err != nil {
		t.Fatalf("ParseYAML coercionSpec: %v", err)
	}
	var imgOut bytes.Buffer
	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
	eng, err := nebula.NewEngine(coercionSpec, customCat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: nebula.GPUBackendAuto,
		},
		Clock:  clk,
		Output: &imgOut,
	})
	if err != nil {
		t.Fatalf("NewEngine coercion: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	if err := eng.SendInput(ctx, "src", "bang", nebula.EventValue("go")); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	_ = eng.Barrier(ctx)
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	_ = eng.Barrier(ctx)

	cStats := eng.GPUStats()
	if cStats.Uploads != 1 || cStats.Downloads != 1 {
		t.Fatalf("expected 1 boundary Upload (frame->texture) and 1 boundary Download (texture->frame), got %+v", cStats)
	}
	imgNode, _ := eng.Node("img")
	gotFrame := imgNode.(*ImageSurface).LastFrame()
	if gotFrame == nil {
		t.Fatal("expected ImageSurface.LastFrame() to be populated after boundary download")
	}
	// Original RGB (40, 120, 200) inverted at strength 1.0 -> ~(215, 135, 55).
	pix := gotFrame.RGBA().Pix
	r, g, b := int(pix[0]), int(pix[1]), int(pix[2])
	if absInt(r-215) > 3 || absInt(g-135) > 3 || absInt(b-55) > 3 {
		t.Fatalf("unexpected inverted RGB pixel (%d, %d, %d), want ~(215, 135, 55)", r, g, b)
	}

	cancel()
	<-runDone
}

func TestGPUTextureRingBoundedVRAMAndColdInletSafety(t *testing.T) {
	// Emit a static texture ONCE from static_bg into blend.aux (cold inlet),
	// then run hot_fg -> blend.texture -> view for 40 ticks.
	// Verify:
	//   1. LiveTextures stays strictly bounded (<= 12) instead of growing linearly to 80+!
	//   2. RetiredTextures >= 60 proves ring eviction is reclaiming GPU memory!
	//   3. static_bg's cold texture latched on blend.aux is NEVER evicted (0 NodeErrors)!
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: gpu-ring-safety
nodes:
  static_bg:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: cellular
      palette: amber
      width: 64
      height: 64
  hot_fg:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: waves
      palette: viridis
      width: 64
      height: 64
  blend:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: blend
      strength: 0.5
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      mesh: quad
      mode: discard
edges:
  - from: static_bg.texture
    to: blend.aux
  - from: hot_fg.texture
    to: blend.texture
  - from: blend.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
	eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: nebula.GPUBackendAuto,
		},
		Clock: clk,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	// Fire static_bg ONCE to populate cold inlet blend.aux.
	if err := eng.SendInput(ctx, "static_bg", "trigger", nebula.EventValue("once")); err != nil {
		t.Fatalf("SendInput static_bg: %v", err)
	}
	_ = eng.Barrier(ctx)
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	_ = eng.Barrier(ctx)

	// Now drive hot_fg for 40 frames without ever re-triggering static_bg.
	for i := range 40 {
		if err := eng.SendInput(ctx, "hot_fg", "trigger", nebula.EventValue(i)); err != nil {
			t.Fatalf("SendInput hot_fg(%d): %v", i, err)
		}
		_ = eng.Barrier(ctx)
		_, _ = clk.Advance(ctx, 16*time.Millisecond)
		_ = eng.Barrier(ctx)
	}

	if eng.Stats().Errors != 0 {
		t.Fatalf("expected 0 Errors (static cold texture must stay alive), got %d", eng.Stats().Errors)
	}
	gs := eng.GPUStats()
	if gs.LiveTextures > 12 {
		t.Fatalf("expected bounded VRAM ring (LiveTextures <= 12), got LiveTextures=%d (%+v)", gs.LiveTextures, gs)
	}
	if gs.RetiredTextures < 60 {
		t.Fatalf("expected >= 60 retired ring textures after 40 frames, got RetiredTextures=%d (%+v)", gs.RetiredTextures, gs)
	}

	cancel()
	<-runDone
}

func TestGPUTemporalFeedbackFrameEdge(t *testing.T) {
	// Connect trail.texture back to trail.aux via kind: frame for temporal motion trails!
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: gpu-temporal-feedback
nodes:
  gen:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: plasma
      width: 64
      height: 48
      speed: 3.0
  trail:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: blend
      strength: 0.45
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      mesh: quad
      mode: glyph
      columns: 24
edges:
  - from: gen.texture
    to: trail.texture
  - from: trail.texture
    to: trail.aux
    kind: frame
  - from: trail.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	var outBuf bytes.Buffer
	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
	eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: nebula.GPUBackendAuto,
		},
		Clock:  clk,
		Output: &outBuf,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	for i := range 5 {
		if err := eng.SendInput(ctx, "gen", "trigger", nebula.EventValue(i)); err != nil {
			t.Fatalf("SendInput(%d): %v", i, err)
		}
		_ = eng.Barrier(ctx)
		_, _ = clk.Advance(ctx, 16*time.Millisecond)
		_ = eng.Barrier(ctx)
	}

	if eng.Stats().Errors != 0 {
		t.Fatalf("expected 0 Errors across kind: frame temporal feedback loop, got %d", eng.Stats().Errors)
	}
	if eng.GPUStats().RenderPasses != 5 {
		t.Fatalf("expected 5 temporal blend render passes, got %d", eng.GPUStats().RenderPasses)
	}
	viewNode, _ := eng.Node("view")
	assertNonUniformFrame(t, viewNode.(*NT3DSurface).LastFrame(), 64, 48)

	cancel()
	<-runDone
}

func TestGPUBackendsAndAllPresets(t *testing.T) {
	// Verify ParseGPUBackendMode coverage.
	for _, tc := range []struct {
		raw  string
		want nebula.GPUBackendMode
	}{
		{"", nebula.GPUBackendAuto},
		{"auto", nebula.GPUBackendAuto},
		{"wgpu", nebula.GPUBackendWGPU},
		{"webgpu", nebula.GPUBackendWGPU},
		{"software", nebula.GPUBackendSoftware},
		{"cpu", nebula.GPUBackendSoftware},
	} {
		got, err := nebula.ParseGPUBackendMode(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("ParseGPUBackendMode(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}
	if _, err := nebula.ParseGPUBackendMode("vulkan-only"); err == nil {
		t.Fatal("expected error for unknown GPU backend mode")
	}

	backends := []nebula.GPUBackendMode{nebula.GPUBackendSoftware, nebula.GPUBackendAuto}
	kernels := []string{"plasma", "waves", "cellular", "mandelbrot", "heatmap"}
	palettes := []string{"nebula", "amber", "viridis", "mono"}
	effects := []string{"bloom", "sobel", "crt", "tonemap", "vignette", "invert", "blend"}
	meshes := []string{"torus", "sphere", "cube", "cylinder", "cone", "diorama"}

	for _, backend := range backends {
		t.Run(string(backend), func(t *testing.T) {
			rt := nebula.NewGPURuntime(backend)
			defer func() {
				if err := rt.Close(); err != nil {
					t.Errorf("rt.Close: %v", err)
				}
			}()

			ctx := context.Background()
			// Sweep all kernels, palettes, effects, and 3D meshes in 7 iterations!
			steps := len(effects)
			for i := range steps {
				kernel := kernels[i%len(kernels)]
				palette := palettes[i%len(palettes)]
				effect := effects[i%len(effects)]
				mesh := meshes[i%len(meshes)]

				compTex, err := rt.RunCompute(ctx, "test:comp", nebula.GPUComputeSpec{
					Kernel:    kernel,
					Palette:   palette,
					Width:     64,
					Height:    48,
					Phase:     float32(i) * 0.4,
					Scale:     4.0,
					DataCount: 6,
					Values:    [16]float32{0.15, 0.85, 0.35, 0.95, 0.55, 0.25},
				})
				if err != nil {
					t.Fatalf("RunCompute(%s/%s): %v", kernel, palette, err)
				}

				cfg := scene3DConfig{
					mesh:       mesh,
					width:      64,
					height:     48,
					fovDeg:     45,
					distance:   3.2,
					yawDeg:     32 + float64(i)*15,
					pitchDeg:   22,
					spinDeg:    12,
					background: color.RGBA{R: 12, G: 18, B: 34, A: 255},
					grid:       true,
				}
				litFrame, uvFrame, err := buildNT3DSceneFrames(cfg, uint64(i), nil, nil, nil, true, nil)
				if err != nil {
					t.Fatalf("buildNT3DSceneFrames(%s): %v", mesh, err)
				}

				sceneTex, err := rt.RenderScene3D(ctx, "test:scene", nebula.GPUScene3DSpec{
					LitFrame: litFrame,
					UVFrame:  uvFrame,
					Albedo:   compTex,
					AlbedoSoftware: func(albedoImg *image.NRGBA) (nt3d.Frame, error) {
						tex3d, tErr := nt3d.NewTexture(albedoImg)
						if tErr != nil {
							return nt3d.Frame{}, tErr
						}
						f, _, sErr := buildNT3DSceneFrames(cfg, uint64(i), nil, nil, nil, false, tex3d)
						return f, sErr
					},
				})
				if err != nil {
					t.Fatalf("RenderScene3D(%s): %v", mesh, err)
				}

				filtTex, err := rt.RunFilter(ctx, "test:filter", nebula.GPUFilterSpec{
					Effect:    effect,
					Input:     sceneTex,
					Aux:       compTex,
					Strength:  0.65,
					Threshold: 0.45,
				})
				if err != nil {
					t.Fatalf("RunFilter(%s): %v", effect, err)
				}

				fr, err := rt.DownloadTexture(filtTex, "rgba8")
				if err != nil {
					t.Fatalf("ReadTexture(%s): %v", effect, err)
				}
				assertNonUniformFrame(t, fr, 64, 48)
			}

			// If Auto resolved to hardware wgpu on this host, verify strict GPUBackendWGPU works too!
			if backend == nebula.GPUBackendAuto && rt.Stats().Backend == nebula.GPUBackendWGPU {
				strictRT := nebula.NewGPURuntime(nebula.GPUBackendWGPU)
				if _, err := strictRT.RunCompute(ctx, "strict:comp", nebula.GPUComputeSpec{
					Kernel: "plasma", Palette: "nebula", Width: 32, Height: 32, Scale: 4.0,
				}); err != nil {
					t.Fatalf("GPUBackendWGPU RunCompute failed despite Auto selecting wgpu: %v", err)
				}
				_ = strictRT.Close()
			}
		})
	}
}

func TestScene3DJSONValidationAndNT3DModes(t *testing.T) {
	// 1. Reject invalid/unbounded Scene3DPayload JSON inputs.
	badPayloads := []string{
		``,
		`{"unknown_field": 1}`,
		`{"mesh": "torus", "mesh": "cube"}`, // duplicate key!
		`{"mesh": "torus"} {"extra": 1}`,    // trailing token!
		`{"mesh": "teapot"}`,                // unsupported mesh!
		`{"background": "not-hex"}`,
		`{"objects": [{"shape": "cube", "scale": [0, 1, 1]}]}`,
		`{"objects": [{"shape": "cube", "position": [999, 0, 0]}]}`,
	}
	for _, bad := range badPayloads {
		if _, err := ParseScene3DPayload([]byte(bad)); err == nil {
			t.Fatalf("expected ParseScene3DPayload to reject %q", bad)
		}
	}

	// 2. Test surface/nt3d@1 direct 3D rendering in both raster ("software") and "wireframe" modes,
	//    plus JSON data into gpu/compute@1 ("heatmap").
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: nt3d-surface-modes
nodes:
  heat:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: heatmap
      palette: amber
      width: 64
      height: 64
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      renderer: software
      mesh: diorama
      mode: glyph
      width: 96
      height: 64
      columns: 40
      max_rows: 16
edges:
  - from: heat.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	var outBuf bytes.Buffer
	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
	eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: nebula.GPUBackendAuto,
		},
		Clock:  clk,
		Output: &outBuf,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	// Feed HN-style JSON array into heatmap compute node + custom Scene3D JSON into surface/nt3d!
	hnScores := []byte(`[{"score": 420}, {"score": 180}, {"score": 95}, {"score": 310}]`)
	sceneJSON := []byte(`{
		"yaw": 48,
		"pitch": 26,
		"background": "#101828",
		"objects": [
			{"name": "pedestal", "shape": "cylinder", "position": [0, -0.4, 0], "scale": [1.2, 0.4, 1.2], "color": "#38bdf8"},
			{"name": "orb", "shape": "sphere", "position": [0, 0.5, 0], "scale": [0.8, 0.8, 0.8], "textured": true}
		]
	}`)
	hnVal, err := nebula.JSONValue(hnScores)
	if err != nil {
		t.Fatal(err)
	}
	sceneVal, err := nebula.JSONValue(sceneJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.SendInput(ctx, "heat", "data", hnVal); err != nil {
		t.Fatalf("SendInput heat.data: %v", err)
	}
	if err := eng.SendInput(ctx, "view", "scene", sceneVal); err != nil {
		t.Fatalf("SendInput view.scene: %v", err)
	}
	_ = eng.Barrier(ctx)
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	_ = eng.Barrier(ctx)

	viewNode, _ := eng.Node("view")
	assertNonUniformFrame(t, viewNode.(*NT3DSurface).LastFrame(), 96, 64)

	// Hot-reload surface/nt3d@1 to renderer: "wireframe" -> produces Braille/ASCII wireframe TTY!
	outBuf.Reset()
	if _, err := eng.ApplyEdits(ctx,
		nodegraph.SetParam("view", "renderer", "wireframe"),
		nodegraph.SetParam("view", "title", "Wireframe Diorama"),
	); err != nil {
		t.Fatalf("ApplyEdits(wireframe): %v", err)
	}
	if err := eng.SendInput(ctx, "view", "trigger", nebula.EventValue("spin")); err != nil {
		t.Fatalf("SendInput view.trigger: %v", err)
	}
	_ = eng.Barrier(ctx)
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	_ = eng.Barrier(ctx)

	wireOut := outBuf.String()
	if !strings.Contains(wireOut, "Wireframe Diorama") || len(strings.TrimSpace(wireOut)) < 30 {
		t.Fatalf("expected non-empty Braille/ASCII wireframe output, got: %q", wireOut)
	}
	viewAfter, _ := eng.Node("view")
	if viewAfter.(*NT3DSurface).LastFrame() != nil {
		t.Fatal("expected LastFrame() to be nil in wireframe mode")
	}

	cancel()
	<-runDone
}

func assertNonUniformFrame(t *testing.T, fr *nebula.Frame, wantW, wantH int) {
	t.Helper()
	if fr == nil {
		t.Fatal("expected non-nil rendered Frame")
	}
	if fr.Width() != wantW || fr.Height() != wantH {
		t.Fatalf("Frame dimensions = %dx%d, want %dx%d", fr.Width(), fr.Height(), wantW, wantH)
	}
	pix := fr.RGBA().Pix
	distinct := make(map[[3]uint8]struct{}, 32)
	for i := 0; i+3 < len(pix); i += 4 {
		distinct[[3]uint8{pix[i], pix[i+1], pix[i+2]}] = struct{}{}
		if len(distinct) >= 8 {
			return
		}
	}
	t.Fatalf("expected shaded/lit non-uniform image (>= 8 distinct colors), got only %d distinct colors", len(distinct))
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
