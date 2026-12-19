// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m17-shader-scene is the Milestone 17 runnable example demonstrating:
//
//   - Composable multi-pass Shadertoy-style WGSL shaders via gpu/shader@1 with
//     upstream GPU channel sampling (ch0..ch2) and cycle-breaking temporal
//     ping-pong feedback (prism.texture -> prism.feedback, kind: frame) with
//     zero CPU readbacks mid-pipeline (Downloads == 0).
//   - Live pure-Go naga WGSL validation diagnostics emitted on gpu/shader@1.error
//     without faulting the running graph, followed by live WGSL hot-patch recovery.
//   - First-class immutable nebula.Scene ("scene" / "scene<sdf>") values with
//     lazy polygon materialization, bounding-box auto-fit (NormalizeToUnit),
//     thumbnail preview rendering (RenderPreviewFrame), and single-part camera
//     isolation (Camera3DPose.Object).
//   - Split-Pane Nebula Studio 3D Viewer mouse-drag orbit and scroll-wheel zoom
//     routing automatically past fullscreen surface/nt3d@1 quad presenters to
//     upstream 3D renderers.
//
// Run the deterministic 4-stage walkthrough:
//
//	go run ./examples/m17-shader-scene
//
// Or launch interactive Split-Pane Nebula Studio:
//
//	./bin/m17-shader-scene -studio
package main

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"image/color"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"nimbleterminal.dev/nt3d"
	nt3dmath "nimbleterminal.dev/nt3d/math"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

//go:embed graph.yaml
var defaultGraphYAML []byte

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded graph.yaml)")
	launchStudio := flag.Bool("studio", false, "Launch interactive Split-Pane Nebula Studio")
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m17-shader-scene: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m17-shader-scene: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	if *launchStudio {
		if err := runInteractiveStudio(context.Background(), rawSpec, *specPath, mode); err != nil {
			fmt.Fprintf(os.Stderr, "m17-shader-scene: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM17Walkthrough(ctx, rawSpec, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m17-shader-scene: %v\n", err)
		os.Exit(1)
	}
}

func runInteractiveStudio(
	ctx context.Context,
	rawSpec []byte,
	specPath string,
	gpuBackend nebula.GPUBackendMode,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	if viewNode, ok := spec.Nodes["view"]; ok {
		viewNode.Params["mode"] = "auto"
		spec.Nodes["view"] = viewNode
	}
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec,
		SpecPath:    specPath,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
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

	st.Editor().SelectNode("prism")
	st.TriggerSources()
	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runM17Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	fmt.Fprintln(out, "=== Nebula Milestone 17: Composable WGSL Shaders, 3D Scene Values & Viewer Camera ===")

	cat := nodes.DefaultCatalog()
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}
	if _, err := nodegraph.Validate(spec, cat.SharedRegistry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	}); err != nil {
		return fmt.Errorf("validate spec: %w", err)
	}

	// -------------------------------------------------------------------------
	// Stage 1: Multi-pass WGSL Shadertoy chain + ping-pong temporal feedback.
	// -------------------------------------------------------------------------
	fmt.Fprintln(out, "\n[1/4] Multi-Pass Composable WGSL Shader Chain + Temporal Ping-Pong Feedback")
	clk := nebula.NewManualClock(time.Date(2026, 11, 16, 20, 0, 0, 0, time.UTC))
	var diagErr error
	var diagMu sync.Mutex
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Clock: clk,
		OnDiagnostic: func(d nebula.Diagnostic) {
			diagMu.Lock()
			defer diagMu.Unlock()
			if d.Err != nil && diagErr == nil {
				diagErr = fmt.Errorf("node %s: %s: %w", d.NodeID, d.Message, d.Err)
			}
		},
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
	})
	if err != nil {
		return fmt.Errorf("NewEngine: %w", err)
	}

	var (
		tapMu         sync.Mutex
		causticsCount int
		prismCount    int
		prismTex      nebula.TextureHandle
		bloomTex      nebula.TextureHandle
		lastShaderErr string
	)
	eng.SetTap(nebula.TapConfig{
		WatchedNodes: map[string]string{
			"caustics": "*",
			"prism":    "*",
			"bloom":    "texture",
		},
	}, func(ev nebula.OutletTapEvent) {
		tapMu.Lock()
		defer tapMu.Unlock()
		switch {
		case ev.NodeID == "caustics" && ev.Outlet == "texture":
			causticsCount++
		case ev.NodeID == "caustics" && ev.Outlet == "error":
			if s, ok := ev.Value.StringVal(); ok {
				lastShaderErr = "caustics: " + s
			}
		case ev.NodeID == "prism" && ev.Outlet == "texture":
			if t, ok := ev.Value.Texture(); ok {
				prismCount++
				prismTex = t
			}
		case ev.NodeID == "prism" && ev.Outlet == "error":
			if s, ok := ev.Value.StringVal(); ok {
				lastShaderErr = s
			}
		case ev.NodeID == "bloom" && ev.Outlet == "texture":
			if t, ok := ev.Value.Texture(); ok {
				bloomTex = t
			}
		}
	})

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()

	if err := eng.Barrier(runCtx); err != nil {
		return err
	}
	for range 4 {
		if err := eng.Inject(runCtx, "pulse", "tick", nebula.BangValue()); err != nil {
			return err
		}
		if _, err := clk.Advance(runCtx, 60*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
	}

	tapMu.Lock()
	cPasses := causticsCount
	pPasses := prismCount
	pTex := prismTex
	bTex := bloomTex
	sErr := lastShaderErr
	tapMu.Unlock()

	gpuStats := eng.GPUStats()
	if cPasses < 2 || pPasses < 2 || bTex.ID == 0 {
		diagMu.Lock()
		dErr := diagErr
		diagMu.Unlock()
		return fmt.Errorf("expected multi-pass shader + 3D stage renders, got caustics=%d prism=%d bloom=%+v shaderErr=%q diag=%v",
			cPasses, pPasses, bTex, sErr, dErr)
	}
	if gpuStats.Downloads != 0 {
		return fmt.Errorf("expected 0 mid-pipeline GPU downloads in discard mode, got %d", gpuStats.Downloads)
	}
	fmt.Fprintf(out, "  caustics_passes=%d prism_feedback_passes=%d prism_tex=%dx%d stage_tex=%dx%d gpu_downloads=%d\n",
		cPasses, pPasses, pTex.Width, pTex.Height, bTex.Width, bTex.Height, gpuStats.Downloads)

	// -------------------------------------------------------------------------
	// Stage 2: Live naga WGSL error diagnostics & hot-patch recovery.
	// -------------------------------------------------------------------------
	fmt.Fprintln(out, "\n[2/4] Live Pure-Go naga WGSL Diagnostics & Hot-Patch Recovery")
	brokenWGSL := `let bad: vec4<f32> = 42.0; return bad;`
	if err := eng.SendInput(runCtx, "prism", "wgsl", nebula.MustStringValue(brokenWGSL)); err != nil {
		return fmt.Errorf("SendInput broken wgsl: %w", err)
	}
	if _, err := clk.Advance(runCtx, 60*time.Millisecond); err != nil {
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		return err
	}

	tapMu.Lock()
	gotDiag := lastShaderErr
	beforeRecovery := prismCount
	tapMu.Unlock()
	if gotDiag == "" {
		return fmt.Errorf("expected live WGSL diagnostic on prism.error for invalid snippet")
	}
	if faults := eng.Stats().FaultedNodes; faults != 0 {
		return fmt.Errorf("expected 0 faulted nodes on live WGSL syntax/type error, got %d", faults)
	}

	recoveredWGSL := `let c = sample0(uv).rgb * vec3<f32>(0.85, 1.05, 1.2);
let fb = sampleFeedback(uv * 0.99 + vec2<f32>(0.005)).rgb;
return vec4<f32>(mix(c, fb, 0.5), 1.0);`
	if err := eng.SendInput(runCtx, "prism", "wgsl", nebula.MustStringValue(recoveredWGSL)); err != nil {
		return fmt.Errorf("SendInput recovered wgsl: %w", err)
	}
	for range 2 {
		if err := eng.Inject(runCtx, "pulse", "tick", nebula.BangValue()); err != nil {
			return err
		}
		if _, err := clk.Advance(runCtx, 60*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
	}
	tapMu.Lock()
	afterRecovery := prismCount
	tapMu.Unlock()
	if afterRecovery <= beforeRecovery {
		return fmt.Errorf("expected prism shader to resume emitting textures after valid WGSL hot-patch (%d -> %d)", beforeRecovery, afterRecovery)
	}
	fmt.Fprintf(out, "  diagnostic_captured=true faulted_nodes=%d recovered_passes=%d\n",
		eng.Stats().FaultedNodes, afterRecovery-beforeRecovery)

	// -------------------------------------------------------------------------
	// Stage 3: Lazy nebula.Scene (scene<sdf>) + NormalizeToUnit + Camera3DPose.
	// -------------------------------------------------------------------------
	fmt.Fprintln(out, "\n[3/4] Lazy nebula.Scene (scene<sdf>) Materialization, Preview & Camera3DPose Isolation")
	var resolveCalls atomic.Int32
	lazyScene, err := buildLazyCADPodScene(&resolveCalls)
	if err != nil {
		return fmt.Errorf("buildLazyCADPodScene: %w", err)
	}
	if lazyScene.ObjectCountHint() != 3 || resolveCalls.Load() != 0 {
		return fmt.Errorf("expected lazy scene hint=3 with 0 resolves before demand, got hint=%d resolves=%d",
			lazyScene.ObjectCountHint(), resolveCalls.Load())
	}

	thumb, err := lazyScene.RenderPreviewFrame(runCtx, 96, 64)
	if err != nil {
		return fmt.Errorf("RenderPreviewFrame: %w", err)
	}
	if resolveCalls.Load() != 1 {
		return fmt.Errorf("expected exactly 1 lazy mesh materialization on RenderPreviewFrame, got %d", resolveCalls.Load())
	}

	scnVal, err := nebula.SceneValue(lazyScene)
	if err != nil {
		return err
	}
	yaw, pitch, zoom := -36.0, 24.0, 0.85
	settled := true
	camVal, err := nebula.Camera3DValue(nebula.Camera3DPose{
		Yaw:     &yaw,
		Pitch:   &pitch,
		Zoom:    &zoom,
		Object:  "core_orb",
		Settled: &settled,
	})
	if err != nil {
		return err
	}
	if err := eng.SendInput(runCtx, "stage", "geometry", scnVal); err != nil {
		return err
	}
	if err := eng.SendInput(runCtx, "stage", "camera", camVal); err != nil {
		return err
	}
	for range 2 {
		if _, err := clk.Advance(runCtx, 60*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
	}
	if resolveCalls.Load() != 1 {
		return fmt.Errorf("expected cached lazy Scene objects across stage renders (resolves=1), got %d", resolveCalls.Load())
	}
	fmt.Fprintf(out, "  scene=%q format=scene<%s> parts=%d lazy_resolves=%d thumbnail=%dx%d isolated_part=%q\n",
		lazyScene.Name(), lazyScene.Format(), lazyScene.ObjectCountHint(), resolveCalls.Load(),
		thumb.Width(), thumb.Height(), "core_orb")

	cancelRun()
	if rErr := <-runDone; rErr != nil {
		return rErr
	}

	// -------------------------------------------------------------------------
	// Stage 4: Headless Studio 3D Viewer mouse-drag orbit & wheel zoom routing.
	// -------------------------------------------------------------------------
	fmt.Fprintln(out, "\n[4/4] Split-Pane Nebula Studio 3D Viewer Mouse Orbit & Wheel Zoom")
	studioSpec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	studioClk := nebula.NewManualClock(time.Date(2026, 11, 16, 20, 5, 0, 0, time.UTC))
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: studioSpec,
		Catalog:     cat,
		Clock:       studioClk,
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
		Mode:   editor.RenderGrid,
		Layout: studio.LayoutSplit,
		Width:  128,
		Height: 36,
	})
	if err != nil {
		return fmt.Errorf("studio.New: %w", err)
	}
	defer func() { _ = st.Shutdown() }()

	_, _ = st.Update(tea.WindowSizeMsg{Width: 128, Height: 36})
	if err := st.Engine().Barrier(ctx); err != nil {
		return err
	}
	beforeFrames := st.Engine().Stats().Frames

	vwRect, ok := st.ViewerRect()
	if !ok {
		return fmt.Errorf("missing Studio viewer pane rect")
	}
	cx := vwRect.X + vwRect.Width/2
	cy := vwRect.Y + vwRect.Height/2

	_, _ = st.Update(tea.MouseClickMsg{X: cx, Y: cy, Button: tea.MouseLeft})
	_, _ = st.Update(tea.MouseMotionMsg{X: cx + 9, Y: cy - 5, Button: tea.MouseLeft})
	_, _ = st.Update(tea.MouseReleaseMsg{X: cx + 9, Y: cy - 5, Button: tea.MouseLeft})
	_, _ = st.Update(tea.MouseWheelMsg{X: cx, Y: cy, Button: tea.MouseWheelUp})

	if _, err := studioClk.Advance(ctx, 60*time.Millisecond); err != nil {
		return err
	}
	if err := st.Engine().Barrier(ctx); err != nil {
		return err
	}
	_ = st.DrainEngineEvents()
	afterFrames := st.Engine().Stats().Frames
	if afterFrames <= beforeFrames {
		return fmt.Errorf("expected Studio 3D Viewer drag+wheel to drive new stage frames (%d -> %d)", beforeFrames, afterFrames)
	}
	fmt.Fprintf(out, "  viewer_rect=%dx%d@(%d,%d) stage_frames=%d->%d errors=%d\n",
		vwRect.Width, vwRect.Height, vwRect.X, vwRect.Y, beforeFrames, afterFrames, st.Engine().Stats().Errors)

	fmt.Fprintln(out, "\nMilestone 17 composable WGSL shaders, Scene values, and 3D viewer camera verified.")
	return nil
}

func buildLazyCADPodScene(resolveCalls *atomic.Int32) (*nebula.Scene, error) {
	type sdfMeta struct {
		PrimitiveCount int
		Units          string
	}
	return nebula.NewLazyScene(nebula.SceneOptions{
		Format:          "sdf",
		Name:            "BooleanGyroidPod",
		Payload:         sdfMeta{PrimitiveCount: 3, Units: "mm"},
		ObjectCountHint: 3,
		NormalizeToUnit: true,
	}, func(ctx context.Context) ([]nebula.SceneObject, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resolveCalls.Add(1)

		// Build 3 CAD-scale millimeter parts ([0..120] mm) so NormalizeToUnit
		// exercises real world-to-stage bounding-box normalization.
		hull, err := nt3d.BuildCylinder(nt3d.Cylinder{
			BottomRadius: 42.0,
			TopRadius:    34.0,
			Height:       24.0,
			Segments:     36,
			Color:        color.RGBA{R: 56, G: 189, B: 248, A: 255},
			Material:     &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.45, Shininess: 48}},
		})
		if err != nil {
			return nil, err
		}
		orb, err := nt3d.BuildSphere(nt3d.Sphere{
			Radius:   26.0,
			Segments: 32,
			Rings:    20,
			Color:    color.RGBA{R: 251, G: 146, B: 60, A: 255},
			Material: &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.75, Shininess: 96}},
		})
		if err != nil {
			return nil, err
		}
		ring, err := nt3d.BuildTorus(nt3d.Torus{
			MajorRadius: 54.0,
			MinorRadius: 7.5,
			Segments:    40,
			Sides:       20,
			Color:       color.RGBA{R: 167, G: 139, B: 250, A: 255},
			Material:    &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.6, Shininess: 64}},
		})
		if err != nil {
			return nil, err
		}

		return []nebula.SceneObject{
			{
				Name:      "pod_hull",
				Geometry:  hull,
				Transform: nt3dmath.Translation(nt3dmath.Vec3{Z: -22.0}),
				Color:     color.RGBA{R: 56, G: 189, B: 248, A: 255},
				Textured:  true,
			},
			{
				Name:      "core_orb",
				Geometry:  orb,
				Transform: nt3dmath.Translation(nt3dmath.Vec3{Z: 12.0}),
				Color:     color.RGBA{R: 251, G: 146, B: 60, A: 255},
				Textured:  true,
			},
			{
				Name:      "ring_fin",
				Geometry:  ring,
				Transform: nt3dmath.Translation(nt3dmath.Vec3{Z: 8.0}),
				Color:     color.RGBA{R: 167, G: 139, B: 250, A: 255},
				Textured:  false,
			},
		}, nil
	})
}
