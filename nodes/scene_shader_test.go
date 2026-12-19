// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes_test

import (
	"context"
	"image/color"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nt3d"
	nt3dmath "nimbleterminal.dev/nt3d/math"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestGPUShaderComposableMultiPassAndRepairError(t *testing.T) {
	cat := nodes.DefaultCatalog()

	specYAML := `
version: 1
name: shadertoy-chain
nodes:
  buf_a:
    type: gpu/shader@1
    capabilities: [gpu]
    params:
      width: 64
      height: 48
      code: |
        let c = vec3<f32>(uv.x, uv.y, 0.5 + 0.5 * sin(uni.time));
        return vec4<f32>(c, 1.0);
  buf_b:
    type: gpu/shader@1
    capabilities: [gpu]
    params:
      width: 64
      height: 48
      feedback_mix: 0.25
      code: |
        let a = sample0(uv).rgb;
        let fb = sampleFeedback(uv).rgb;
        return vec4<f32>(mix(vec3<f32>(1.0) - a, fb, uni.params[0].w), 1.0);
  sink:
    type: surface/image@1
    params:
      mode: discard
edges:
  - from: buf_a.texture
    to: buf_b.ch0
  - from: buf_b.texture
    to: buf_b.feedback
    kind: frame
  - from: buf_b.texture
    to: sink.frame
`
	spec, err := nodegraph.ParseYAML([]byte(specYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	clk, err := nebula.NewTickerClock(120)
	if err != nil {
		t.Fatalf("NewTickerClock: %v", err)
	}

	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{{Kind: "gpu"}},
			GPUBackend: nebula.GPUBackendAuto,
		},
		Clock: clk,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var (
		mu       sync.Mutex
		shaderEr string
		frames   int
	)
	eng.SetTap(nebula.TapConfig{
		WatchedNodes: map[string]string{"buf_b": "*", "sink": "*"},
	}, func(ev nebula.OutletTapEvent) {
		mu.Lock()
		defer mu.Unlock()
		if ev.NodeID == "buf_b" && ev.Outlet == "error" {
			if s, ok := ev.Value.StringVal(); ok {
				shaderEr = s
			}
		}
		if ev.NodeID == "buf_b" && ev.Outlet == "texture" {
			frames++
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	if err := eng.SendInput(ctx, "buf_a", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("SendInput trigger: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		f := frames
		mu.Unlock()
		if f >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	gotFrames := frames
	mu.Unlock()
	if gotFrames < 1 {
		t.Fatalf("expected buf_b to emit at least 1 texture frame, got %d", gotFrames)
	}

	// Inject invalid WGSL onto buf_b.wgsl and verify naga diagnostics emit on error outlet without crashing Engine.
	badWGSL, _ := nebula.StringValue("let broken: vec4<f32> = 42.0; return broken;")
	if err := eng.SendInput(ctx, "buf_b", "wgsl", badWGSL); err != nil {
		t.Fatalf("SendInput bad wgsl: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		se := shaderEr
		mu.Unlock()
		if se != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	gotErr := shaderEr
	mu.Unlock()
	if !strings.Contains(strings.ToLower(gotErr), "wgsl") {
		t.Fatalf("expected WGSL validation error on buf_b.error, got %q", gotErr)
	}

	cancel()
	<-done
}

func TestSceneValueFeedsNT3DSurfaceAndCameraPose(t *testing.T) {
	cat := nodes.DefaultCatalog()

	var resolveCalls atomic.Int32
	lazyScene, err := nebula.NewLazyScene(nebula.SceneOptions{
		Format:          "sdf",
		Name:            "test-bracket",
		ObjectCountHint: 1,
		NormalizeToUnit: true,
	}, func(context.Context) ([]nebula.SceneObject, error) {
		resolveCalls.Add(1)
		g, bErr := nt3d.BuildCuboid(nt3d.Cuboid{
			Size:     nt3dmath.Vec3{X: 12, Y: 8, Z: 4},
			Color:    color.RGBA{R: 96, G: 212, B: 255, A: 255},
			Material: &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.45, Shininess: 48}},
		})
		if bErr != nil {
			return nil, bErr
		}
		return []nebula.SceneObject{{
			Name:      "bracket",
			Geometry:  g,
			Transform: nt3dmath.Identity(),
		}}, nil
	})
	if err != nil {
		t.Fatalf("NewLazyScene: %v", err)
	}
	scnVal, err := nebula.SceneValue(lazyScene)
	if err != nil {
		t.Fatalf("SceneValue: %v", err)
	}
	if scnVal.Type().String() != "scene<sdf>" {
		t.Fatalf("got type %s, want scene<sdf>", scnVal.Type())
	}
	if resolveCalls.Load() != 0 {
		t.Fatalf("expected lazy scene not to resolve before render, got %d", resolveCalls.Load())
	}

	specYAML := `
version: 1
name: custom-scene-surface
nodes:
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      renderer: software
      mode: discard
      width: 96
      height: 64
edges: []
`
	spec, err := nodegraph.ParseYAML([]byte(specYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	clk, err := nebula.NewTickerClock(120)
	if err != nil {
		t.Fatalf("NewTickerClock: %v", err)
	}

	var rendered atomic.Int32
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{{Kind: "gpu"}},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Clock: clk,
		OnRender: func(nebula.FrameRenderEvent) {
			rendered.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	if err := eng.SendInput(ctx, "view", "geometry", scnVal); err != nil {
		t.Fatalf("SendInput geometry: %v", err)
	}
	yaw := 75.0
	pitch := 30.0
	zoom := 0.8
	camVal, err := nebula.Camera3DValue(nebula.Camera3DPose{Yaw: &yaw, Pitch: &pitch, Zoom: &zoom})
	if err != nil {
		t.Fatalf("Camera3DValue: %v", err)
	}
	if err := eng.SendInput(ctx, "view", "camera", camVal); err != nil {
		t.Fatalf("SendInput camera: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && rendered.Load() < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	if rendered.Load() < 1 {
		t.Fatal("expected surface/nt3d@1 to render scene<sdf> geometry")
	}
	if resolveCalls.Load() != 1 {
		t.Fatalf("expected lazy scene resolver to run once and cache, got %d", resolveCalls.Load())
	}

	cancel()
	<-done
}
