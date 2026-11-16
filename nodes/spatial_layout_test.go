// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestSpatialLayoutFromSurfaceBoxesIntoScene3D(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: spatial-wall-test
nodes:
  deck:
    type: surface/layout@1
    params:
      backend: px
      mode: discard
      width: 800
      height: 400
  spatial:
    type: transform/spatial-layout@1
    params:
      surface: cylinder
      shape: panel
      concave: true
      radius: 2.5
      arc_deg: 110
      panel_scale: 0.94
      units_per_meter: 320
  wall:
    type: gpu/scene3d@1
    capabilities: [gpu]
    params:
      width: 320
      height: 180
      distance: 3.1
      fov: 50
      spin: 0
      yaw: 0
      pitch: 12
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      renderer: software
      mode: discard
      mesh: quad
edges:
  - from: deck.boxes
    to: spatial.boxes
  - from: deck.frame
    to: wall.albedo
  - from: spatial.scene
    to: wall.scene
  - from: wall.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	cat := nodes.DefaultCatalog()
	clk := nebula.NewManualClock(time.Unix(1700000000, 0))
	gpuCap, _ := nodegraph.ParseCapability("gpu")
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Clock: clk,
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{gpuCap},
			GPUBackend: nebula.GPUBackendSoftware,
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var (
		capturedPlacements *nebula.Table
		capturedGeom       *nebula.Scene
		capturedScene      nodes.Scene3DPayload
	)
	eng.SetTap(nebula.TapConfig{
		WatchedNodes: map[string]string{"spatial": "*"},
	}, func(ev nebula.OutletTapEvent) {
		switch ev.Outlet {
		case "table":
			if tbl, ok := ev.Value.Table(); ok {
				capturedPlacements = tbl
			}
		case "geom":
			if scn, ok := ev.Value.Scene(); ok {
				capturedGeom = scn
			}
		case "scene":
			if raw, ok := ev.Value.JSON(); ok {
				var parsed nodes.Scene3DPayload
				if pErr := json.Unmarshal(raw, &parsed); pErr == nil {
					capturedScene = parsed
				}
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	for k, txt := range map[string]string{
		"slot_a": "CONTROL ROOM HEADER",
		"slot_b": "CLUSTER METRICS",
		"slot_c": "LIVE ALERTS",
		"slot_d": "STATUS NOMINAL",
	} {
		if err := eng.SendInput(ctx, "deck", k, nebula.MustStringValue(txt)); err != nil {
			t.Fatalf("SendInput %s: %v", k, err)
		}
	}
	for range 3 {
		if _, err := clk.Advance(ctx, 20*time.Millisecond); err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier after advance: %v", err)
		}
	}

	if capturedPlacements == nil || capturedPlacements.NumRows() != 4 {
		t.Fatalf("expected 4 spatial placements in table, got %+v", capturedPlacements)
	}
	if capturedGeom == nil || capturedGeom.Format() != "nt3d" {
		t.Fatalf("expected spatial.geom Scene(format=nt3d), got %+v", capturedGeom)
	}
	geomObjs, err := capturedGeom.Objects(ctx)
	if err != nil || len(geomObjs) != 8 {
		t.Fatalf("expected 8 lazy SceneObjects (4 panels + 4 bezels), got %d (err=%v)", len(geomObjs), err)
	}
	if thumb, err := capturedGeom.RenderPreviewFrame(ctx, 96, 64); err != nil || thumb == nil {
		t.Fatalf("RenderPreviewFrame on spatial.geom failed: %v", err)
	}
	if len(capturedScene.Objects) != 4 {
		t.Fatalf("expected 4 Scene3DObjects, got %d", len(capturedScene.Objects))
	}
	for i, obj := range capturedScene.Objects {
		if obj.Shape != "panel" {
			t.Fatalf("object[%d] shape=%q, want panel", i, obj.Shape)
		}
		if obj.Transform == nil || obj.UVRect == nil {
			t.Fatalf("object[%d] missing transform or uv_rect: %+v", i, obj)
		}
	}
	// Verify main (left) and sidebar (right) sit at distinct X/Y positions on the curved cylinder.
	mainPos := [3]float64{capturedScene.Objects[1].Transform[12], capturedScene.Objects[1].Transform[13], capturedScene.Objects[1].Transform[14]}
	sidePos := [3]float64{capturedScene.Objects[2].Transform[12], capturedScene.Objects[2].Transform[13], capturedScene.Objects[2].Transform[14]}
	dist := math.Hypot(mainPos[0]-sidePos[0], mainPos[1]-sidePos[1])
	if dist < 0.2 {
		t.Fatalf("expected curved cylinder horizontal separation >= 0.2m between main %v and sidebar %v, got %v", mainPos, sidePos, dist)
	}

	// Surgical live hot-reload across plane and billboard without restarting upstream deck!
	for _, surfMode := range []string{"plane", "billboard"} {
		rep, err := eng.ApplyEdits(ctx, nodegraph.SetParam("spatial", "surface", surfMode))
		if err != nil {
			t.Fatalf("ApplyEdits(%s): %v", surfMode, err)
		}
		if err := eng.SendInput(ctx, "deck", "slot_a", nebula.MustStringValue("HEADER "+surfMode)); err != nil {
			t.Fatalf("SendInput after %s reload: %v", surfMode, err)
		}
		for range 2 {
			_, _ = clk.Advance(ctx, 20*time.Millisecond)
			_ = eng.Barrier(ctx)
		}
		if len(rep.RestartedNodes) != 1 || rep.RestartedNodes[0] != "spatial" {
			t.Fatalf("expected only spatial restarted on %s hot-reload, got %+v", surfMode, rep)
		}
	}

	stats := eng.Stats()
	if stats.Errors != 0 || stats.FaultedNodes != 0 || stats.SurfaceRenders == 0 {
		t.Fatalf("unexpected engine stats: %+v", stats)
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Engine.Run exit: %v", err)
	}
}

func TestSpatialLayoutStandaloneShaderWallAndStdlibComponent(t *testing.T) {
	// Slice a pure GPU compute texture across a 6-panel 3x2 grid using graph/control-room-wall@1
	// with zero surface/layout@1 upstream!
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: standalone-shader-wall
nodes:
  pulse:
    type: source/timer@1
    params:
      interval: 50ms
  plasma:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: plasma
      width: 320
      height: 180
  wall:
    type: graph/control-room-wall@1
    capabilities: [gpu]
    params:
      surface: cylinder
      concave: false
      radius: 1.8
      arc_deg: 160
      panel_scale: 0.92
edges:
  - from: pulse.tick
    to: plasma.trigger
  - from: pulse.tick
    to: wall.trigger
  - from: plasma.texture
    to: wall.albedo
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	cat := nodes.DefaultCatalog()
	clk := nebula.NewManualClock(time.Unix(1700000000, 0))
	gpuCap, _ := nodegraph.ParseCapability("gpu")
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Clock: clk,
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{gpuCap},
			GPUBackend: nebula.GPUBackendSoftware,
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var (
		mu     sync.Mutex
		outTex nebula.TextureHandle
	)
	eng.SetTap(nebula.TapConfig{
		WatchedNodes: map[string]string{"wall": "texture"},
	}, func(ev nebula.OutletTapEvent) {
		if tex, ok := ev.Value.Texture(); ok {
			mu.Lock()
			outTex = tex
			mu.Unlock()
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier init: %v", err)
	}
	if err := eng.Inject(ctx, "pulse", "tick", nebula.BangValue()); err != nil {
		t.Fatalf("Inject pulse: %v", err)
	}
	for range 3 {
		if _, err := clk.Advance(ctx, 60*time.Millisecond); err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier: %v", err)
		}
	}

	mu.Lock()
	gotTex := outTex
	mu.Unlock()
	if gotTex.ID == 0 || gotTex.Width != 480 || gotTex.Height != 270 {
		t.Fatalf("expected 480x270 GPU texture from graph/control-room-wall@1, got %+v", gotTex)
	}
	if gpuStats := eng.GPUStats(); gpuStats.Downloads != 0 {
		t.Fatalf("expected zero mid-pipeline CPU readbacks (Downloads=0), got %+v", gpuStats)
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Engine.Run exit: %v", err)
	}
}
