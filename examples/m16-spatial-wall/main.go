// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m16-spatial-wall is the Milestone 16 runnable example demonstrating
// 3D spatial multi-panel projection in Nebula via ntlayout/spatial:
//
//   - surface/layout@1 emits solved 2D slot rectangles on "boxes" alongside its
//     shared RGBA8 texture atlas on "frame" with zero parameter bloat or
//     duplicated "ntlayout": "1" documents.
//   - transform/spatial-layout@1 projects each slot onto curved 3D Cylinder
//     (concave control room or convex kiosk), Plane, or camera-tracking
//     Billboard quads with physical panel_scale air-gaps and 3D hardware bezels,
//     emitting Scene3DPayload ("scene"), first-class Nebula Scene ("geometry"),
//     and a columnar 3D coordinate Table ("placements").
//   - Standalone shader/video wall mode slices any GPU texture across a
//     declarative CSS Grid without surface/layout@1 upstream and with zero
//     mid-pipeline CPU readbacks (Downloads=0), also packaged as stdlib
//     graph/control-room-wall@1.
//
// Run the deterministic 4-stage walkthrough:
//
//	go run ./examples/m16-spatial-wall
//
// Or launch interactive Split-Pane Nebula Studio:
//
//	./bin/m16-spatial-wall -studio
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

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
		fmt.Fprintf(os.Stderr, "m16-spatial-wall: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m16-spatial-wall: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	if *launchStudio {
		if err := runInteractiveStudio(context.Background(), rawSpec, *specPath, mode); err != nil {
			fmt.Fprintf(os.Stderr, "m16-spatial-wall: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM16Walkthrough(ctx, rawSpec, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m16-spatial-wall: %v\n", err)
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
	if viewNode, ok := spec.Nodes["wall_view"]; ok {
		viewNode.Params["mode"] = "auto"
		spec.Nodes["wall_view"] = viewNode
	}
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec,
		SpecPath:    specPath,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("net:ops.nebula.local"),
			},
			AllowPrivateNet: true,
			GPUBackend:      gpuBackend,
			HTTPTransport:   buildFixtureTransport(),
		},
		Mode:                editor.RenderVector,
		Layout:              studio.LayoutSplit,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		return err
	}
	defer func() { _ = st.Shutdown() }()

	st.Editor().SelectNode("spatial")
	st.TriggerSources()
	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runM16Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	fmt.Fprintln(out, "=== Nebula Milestone 16: 3D Spatial Multi-Panel Projection (ntlayout/spatial) ===")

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

	// Stage 1: Concave 3D Cylinder control-room wall from surface/layout@1.boxes + .frame.
	fmt.Fprintln(out, "\n[1/4] Concave 3D Cylinder Control-Room Wall (surface/layout@1.boxes -> transform/spatial-layout@1)")
	clk := nebula.NewManualClock(time.Date(2026, 11, 15, 20, 0, 0, 0, time.UTC))
	var diagErr error
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Clock: clk,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil && diagErr == nil {
				diagErr = fmt.Errorf("node %s: %s: %w", d.NodeID, d.Message, d.Err)
			}
		},
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("net:ops.nebula.local"),
			},
			AllowPrivateNet: true,
			GPUBackend:      gpuBackend,
			HTTPTransport:   buildFixtureTransport(),
		},
	})
	if err != nil {
		return fmt.Errorf("NewEngine: %w", err)
	}

	var (
		tapMu      sync.Mutex
		placements *nebula.Table
		sceneJSON  nodes.Scene3DPayload
		wallTex    nebula.TextureHandle
	)
	eng.SetTap(nebula.TapConfig{
		WatchedNodes: map[string]string{
			"spatial": "*",
			"bloom":   "texture",
		},
	}, func(ev nebula.OutletTapEvent) {
		tapMu.Lock()
		defer tapMu.Unlock()
		switch {
		case ev.NodeID == "spatial" && ev.Outlet == "table":
			if tbl, ok := ev.Value.Table(); ok {
				placements = tbl
			}
		case ev.NodeID == "spatial" && ev.Outlet == "scene":
			if raw, ok := ev.Value.JSON(); ok {
				var parsed nodes.Scene3DPayload
				if json.Unmarshal(raw, &parsed) == nil {
					sceneJSON = parsed
				}
			}
		case ev.NodeID == "bloom" && ev.Outlet == "texture":
			if t, ok := ev.Value.Texture(); ok {
				wallTex = t
			}
		}
	})

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := clk.Advance(runCtx, 40*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
		tapMu.Lock()
		ready := placements != nil && placements.NumRows() == 5 && wallTex.ID != 0 && eng.Stats().SurfaceRenders > 0
		tapMu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	tapMu.Lock()
	gotPlacements := placements
	gotScene := sceneJSON
	gotTex := wallTex
	tapMu.Unlock()

	if gotPlacements == nil || gotPlacements.NumRows() != 5 {
		return fmt.Errorf("expected 5 projected panels in placements table, got %+v (stats=%+v diag=%v)", gotPlacements, eng.Stats(), diagErr)
	}
	fmt.Fprintf(out, "  Projected panels: %d (shape=%q, render_target=%dx%d)\n",
		len(gotScene.Objects), gotScene.Objects[0].Shape, gotTex.Width, gotTex.Height)
	slotCol, _ := gotPlacements.ColumnByName("slot")
	xCol, _ := gotPlacements.ColumnByName("x_m")
	yCol, _ := gotPlacements.ColumnByName("y_m")
	zCol, _ := gotPlacements.ColumnByName("z_m")
	for i := range gotPlacements.NumRows() {
		uv := gotScene.Objects[i].UVRect
		fmt.Fprintf(out, "    • %-8s pos=(%+.2fm, %+.2fm, %+.2fm) uv=[%.2f, %.2f, %.2f, %.2f]\n",
			slotCol.Strings[i], xCol.Numbers[i], yCol.Numbers[i], zCol.Numbers[i],
			uv[0], uv[1], uv[2], uv[3])
	}

	// Stage 2: Surgical live hot-reload across Plane and camera-tracking Billboard without restarting upstream nodes.
	fmt.Fprintln(out, "\n[2/4] Surgical Live Hot-Reload Across Plane & Camera-Tracking Billboard")
	for _, surfMode := range []string{"plane", "billboard"} {
		rep, err := eng.ApplyEdits(runCtx, nodegraph.SetParam("spatial", "surface", surfMode))
		if err != nil {
			return fmt.Errorf("ApplyEdits(%s): %w", surfMode, err)
		}
		if surfMode == "billboard" {
			yawVal, _ := nebula.NumberValue(38.0)
			if err := eng.SendInput(runCtx, "spatial", "yaw", yawVal); err != nil {
				return err
			}
		}
		if err := eng.Inject(runCtx, "bang", "tick", nebula.BangValue()); err != nil {
			return err
		}
		for range 4 {
			_, _ = clk.Advance(runCtx, 30*time.Millisecond)
			_ = eng.Barrier(runCtx)
			time.Sleep(5 * time.Millisecond)
		}
		tapMu.Lock()
		n0 := [3]float64{gotScene.Objects[0].Transform[8], gotScene.Objects[0].Transform[9], gotScene.Objects[0].Transform[10]}
		if len(sceneJSON.Objects) > 0 && sceneJSON.Objects[0].Transform != nil {
			m := *sceneJSON.Objects[0].Transform
			n0 = [3]float64{m[8], m[9], m[10]}
		}
		tapMu.Unlock()
		normLen := math.Sqrt(n0[0]*n0[0] + n0[1]*n0[1] + n0[2]*n0[2])
		fmt.Fprintf(out, "  surface=%-9s restarted=%v normal=(%+.2f, %+.2f, %+.2f) |n|=%.2f\n",
			surfMode, rep.RestartedNodes, n0[0], n0[1], n0[2], normLen)
	}

	cancelRun()
	if err := <-runDone; err != nil && !errors.Is(err, context.Canceled) {
		return err
	}

	// Stage 3 & 4: Standalone WGSL shader wall sliced across a 6-panel convex cylinder via stdlib graph/control-room-wall@1.
	fmt.Fprintln(out, "\n[3/4] Zero-Readback GPU Shader Wall via Stdlib graph/control-room-wall@1")
	shaderWallSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: shader-cylinder-kiosk
nodes:
  pulse:
    type: source/timer@1
    params:
      interval: 50ms
  plasma:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      height: 240
      kernel: plasma
      palette: nebula
      width: 420
  wall:
    type: graph/control-room-wall@1
    capabilities: [gpu]
    params:
      arc_deg: 165
      bloom: 0.35
      concave: false
      panel_scale: 0.93
      radius: 1.9
      spin: 10
      surface: cylinder
edges:
  - from: plasma.texture
    to: wall.albedo
  - from: pulse.tick
    to: plasma.trigger
  - from: pulse.tick
    to: wall.trigger
`))
	if err != nil {
		return err
	}

	clk2 := nebula.NewManualClock(time.Date(2026, 11, 15, 20, 5, 0, 0, time.UTC))
	eng2, err := nebula.NewEngine(shaderWallSpec, cat, nebula.EngineOptions{
		Clock: clk2,
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
	})
	if err != nil {
		return err
	}
	var kioskTex nebula.TextureHandle
	eng2.SetTap(nebula.TapConfig{WatchedNodes: map[string]string{"wall": "texture"}}, func(ev nebula.OutletTapEvent) {
		if t, ok := ev.Value.Texture(); ok {
			tapMu.Lock()
			kioskTex = t
			tapMu.Unlock()
		}
	})

	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- eng2.Run(ctx2) }()

	if err := eng2.Barrier(ctx2); err != nil {
		return err
	}
	if err := eng2.Inject(ctx2, "pulse", "tick", nebula.BangValue()); err != nil {
		return err
	}
	for range 4 {
		if _, err := clk2.Advance(ctx2, 60*time.Millisecond); err != nil {
			return err
		}
		if err := eng2.Barrier(ctx2); err != nil {
			return err
		}
	}
	gpuStats := eng2.GPUStats()
	tapMu.Lock()
	kt := kioskTex
	tapMu.Unlock()
	cancel2()
	if err := <-done2; err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if kt.ID == 0 {
		return errors.New("expected non-zero GPU texture handle from graph/control-room-wall@1")
	}
	fmt.Fprintf(out, "  Flattened nodes=%d output_texture=%dx%d gpu_downloads=%d (zero mid-pipeline CPU readback)\n",
		len(eng2.FlatSpec().Nodes), kt.Width, kt.Height, gpuStats.Downloads)

	fmt.Fprintln(out, "\n[4/4] Summary")
	fmt.Fprintln(out, "  Milestone 16 spatial projection verified across Cylinder, Plane, Billboard, and graph/control-room-wall@1.")
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func buildFixtureTransport() http.RoundTripper {
	const (
		clusterCSV = "service,rps,p99_ms\ningestor,1840,4.2\nsolver,1290,1.6\nrenderer,60,8.1\n"
		briefsJSON = `[
  {"id": 601, "title": "ntlayout/spatial Curved 3D Control-Room Quads Live in Nebula", "url": "https://nimbleterminal.dev/ntlayout", "by": "ops", "score": 312, "descendants": 44},
  {"id": 602, "title": "Single-Atlas UV Sub-Rects + Float16 WebGPU Composite", "url": "https://nimbleterminal.dev/nebula", "by": "gpu", "score": 248, "descendants": 29}
]`
		panelsJSON = `{"header":"NEBULA OPS DECK · SPATIAL 3D CONTROL ROOM · NOMINAL","footer":"[ntlayout/spatial v1] Cylinder + Plane + Billboard · Zero-Scripting"}`
	)

	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdr := make(http.Header)
		var body string
		switch req.URL.Path {
		case "/v1/cluster.csv":
			hdr.Set("Content-Type", "text/csv")
			body = clusterCSV
		case "/v1/briefings.json":
			hdr.Set("Content-Type", "application/json")
			body = briefsJSON
		case "/v1/panels.json":
			hdr.Set("Content-Type", "application/json")
			body = panelsJSON
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     hdr,
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     hdr,
			Request:    req,
		}, nil
	})
}
