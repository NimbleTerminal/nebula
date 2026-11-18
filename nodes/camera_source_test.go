// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestCameraSourceFailClosedCapabilitiesAndDeviceValidation(t *testing.T) {
	cat := nodes.DefaultCatalog()

	// 1. Live camera device without capabilities declared on node fails closed.
	specNoCap, err := nodegraph.ParseYAML([]byte(`version: 1
name: cam-missing-cap
nodes:
  cam:
    type: source/camera@1
    params:
      device: video0
      format: YUYV
      height: 120
      width: 160
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(specNoCap, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("camera:*")},
		},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied when node omits camera capability, got %v", err)
	}

	// 2. Declared camera:video0 under zero-grant Policy fails closed.
	specWithCap, err := nodegraph.ParseYAML([]byte(`version: 1
name: cam-policy-denied
nodes:
  cam:
    type: source/camera@1
    capabilities:
      - camera:video0
    params:
      device: video0
      format: YUYV
      height: 120
      width: 160
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if _, err := nebula.NewEngine(specWithCap, cat, nebula.EngineOptions{}); !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied under zero-grant Policy, got %v", err)
	}

	// 3. Granting camera:video0 must NOT allow camera:video1.
	specVideo1, err := nodegraph.ParseYAML([]byte(`version: 1
name: cam-wrong-scope
nodes:
  cam:
    type: source/camera@1
    capabilities:
      - camera:video1
    params:
      device: video1
      format: YUYV
      height: 120
      width: 160
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(specVideo1, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("camera:video0")},
		},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied for video1 under camera:video0 grant, got %v", err)
	}

	// 4. Path-traversal device strings fail closed with ErrDeviceBlocked even under camera:*.
	specTraversal, err := nodegraph.ParseYAML([]byte(`version: 1
name: cam-traversal
nodes:
  cam:
    type: source/camera@1
    capabilities:
      - camera:*
    params:
      device: /dev/video0
      format: YUYV
      height: 120
      width: 160
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	_, err = nebula.NewEngine(specTraversal, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("camera:*")},
		},
	})
	if !errors.Is(err, nebula.ErrDeviceBlocked) {
		t.Fatalf("expected ErrDeviceBlocked on /dev/video0 path, got %v", err)
	}
}

func TestCameraSourceSynthGPUShaderPipelinePlayControlAndHotReload(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: cam-synth-gpu-shader
nodes:
  cam:
    type: source/camera@1
    params:
      autoplay: false
      device: synth:bars
      fps: 0
      height: 60
      width: 80
  lens:
    type: gpu/shader@1
    capabilities:
      - gpu
    params:
      code: |-
        let mirrored = vec2<f32>(1.0 - uv.x, uv.y);
        let c = sample0(mirrored);
        return vec4<f32>(c.rgb, 1.0);
      height: 60
      width: 80
  monitor:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      columns: 40
      fit: contain
      hud: true
      max_rows: 14
      mode: glyph
      title: CAMERA LAB
edges:
  - from: cam.frame
    to: lens.ch0
  - from: lens.texture
    to: monitor.texture
  - from: cam.meta
    to: monitor.meta
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC))
	var (
		mu       sync.Mutex
		renders  []nebula.FrameRenderEvent
		statuses []string
		metas    []map[string]any
	)
	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{{Kind: "gpu"}},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Clock: clk,
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{
				"cam": "*",
			},
		},
		OnTap: func(ev nebula.OutletTapEvent) {
			if ev.NodeID != "cam" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch ev.Outlet {
			case "status":
				if raw, ok := ev.Value.JSON(); ok {
					var payload map[string]any
					if json.Unmarshal(raw, &payload) == nil {
						if st, _ := payload["state"].(string); st != "" {
							statuses = append(statuses, st)
						}
					}
				}
			case "meta":
				if raw, ok := ev.Value.JSON(); ok {
					var payload map[string]any
					if json.Unmarshal(raw, &payload) == nil {
						metas = append(metas, payload)
					}
				}
			}
		},
		OnRender: func(ev nebula.FrameRenderEvent) {
			if ev.NodeID == "monitor" && ev.Frame != nil {
				mu.Lock()
				renders = append(renders, ev)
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

	// Wait for initial "idle" status emission from cam.Run.
	for range 200 {
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("initial Barrier: %v", err)
		}
		mu.Lock()
		n := len(statuses)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Send play=true -> starts synth:smpte camera and emits frame #1 on fps=0.
	if err := eng.SendInput(ctx, "cam", "play", nebula.BoolValue(true)); err != nil {
		t.Fatalf("SendInput play=true: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after play=true: %v", err)
	}
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after clock: %v", err)
	}

	mu.Lock()
	if len(renders) == 0 || len(metas) == 0 {
		mu.Unlock()
		t.Fatalf("expected rendered camera frame and meta, got renders=%d metas=%d", len(renders), len(metas))
	}
	firstMeta := metas[len(metas)-1]
	mu.Unlock()
	if firstMeta["backend"] != "synth:smpte" || firstMeta["width"] != float64(80) || firstMeta["height"] != float64(60) {
		t.Fatalf("unexpected camera meta: %+v", firstMeta)
	}

	// Pause camera via play=false, then hot-reload cam to synth:cyber!
	if err := eng.SendInput(ctx, "cam", "play", nebula.BoolValue(false)); err != nil {
		t.Fatalf("SendInput play=false: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after play=false: %v", err)
	}

	reloaded := spec.Clone()
	camSpec := reloaded.Nodes["cam"]
	camSpec.Params["device"] = "synth:cyber"
	reloaded.Nodes["cam"] = camSpec
	rep, err := eng.Reload(ctx, reloaded)
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if len(rep.RestartedNodes) != 1 || rep.RestartedNodes[0] != "cam" {
		t.Fatalf("expected only cam to restart on device change, got %+v", rep)
	}

	if err := eng.SendInput(ctx, "cam", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("SendInput trigger: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after reload trigger: %v", err)
	}
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after reload clock: %v", err)
	}

	rawCam, _ := eng.Node("cam")
	camNode := rawCam.(*nodes.CameraSourceNode)
	if camNode.ActiveBackend() != "synth:cyber" || camNode.EmittedFrames() != 1 {
		t.Fatalf("expected synth:cyber with 1 frame after reload, got backend=%q frames=%d",
			camNode.ActiveBackend(), camNode.EmittedFrames())
	}

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run returned error: %v", err)
	}
}
