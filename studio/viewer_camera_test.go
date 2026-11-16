// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package studio

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestStudioViewerRoutesMouseOrbitToUpstreamCameraInlet(t *testing.T) {
	cat := nodes.DefaultCatalog()
	var camHits atomic.Int32

	camSinkID := nodegraph.MustParseTypeID("transform/test-cam-render@1")
	cat.MustRegister(nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: camSinkID,
			Inlets: []nodegraph.PortDef{
				{Name: "camera", Type: nodegraph.TypeJSON},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "frame", Type: nodegraph.MustParseDataType("frame<rgba8>")},
			},
		},
		InletHot: map[string]bool{"camera": true},
		Factory: func(nebula.NodeInit) (nebula.Node, error) {
			return &camTestNode{hits: &camHits}, nil
		},
	})

	specYAML := `
version: 1
name: viewer-cam-route
nodes:
  rend:
    type: transform/test-cam-render@1
  view:
    type: surface/image@1
    params:
      mode: discard
edges:
  - from: rend.frame
    to: view.frame
`
	spec, err := nodegraph.ParseYAML([]byte(specYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := New(ctx, Config{
		InitialSpec: spec,
		Catalog:     cat,
		Layout:      LayoutSplit,
		Width:       120,
		Height:      36,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	_, _ = st.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	solved := st.ShellLayout()
	vwRect, ok := solved.OuterRect(st.shell.viewerID)
	if !ok {
		t.Fatal("missing viewer rect in Studio shell")
	}
	cx := vwRect.X + vwRect.Width/2
	cy := vwRect.Y + vwRect.Height/2

	_, _ = st.Update(tea.MouseClickMsg{X: cx, Y: cy, Button: tea.MouseLeft})
	_, _ = st.Update(tea.MouseMotionMsg{X: cx + 6, Y: cy - 4, Button: tea.MouseLeft})
	_, _ = st.Update(tea.MouseReleaseMsg{X: cx + 6, Y: cy - 4, Button: tea.MouseLeft})
	_, _ = st.Update(tea.MouseWheelMsg{X: cx, Y: cy, Button: tea.MouseWheelUp})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && camHits.Load() < 2 {
		time.Sleep(15 * time.Millisecond)
	}
	if camHits.Load() < 2 {
		t.Fatalf("expected Studio viewer drag+wheel to route Camera3DPose to rend.camera, got %d deliveries", camHits.Load())
	}
}

func TestStudioViewerSkipsNT3DQuadPresenterToOrbitScene3DAndIgnores2DShader(t *testing.T) {
	cat := nodes.DefaultCatalog()

	// 1. gpu/scene3d@1 -> gpu/filter@1 -> surface/nt3d@1 (mesh=quad) must skip
	//    the fullscreen quad presenter and target scene3d.
	sceneSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: viewer-cam-scene3d-behind-quad
nodes:
  scene3d:
    type: gpu/scene3d@1
    capabilities: [gpu]
    params:
      mesh: diorama
  bloom:
    type: gpu/filter@1
    capabilities: [gpu]
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      mesh: quad
      mode: discard
edges:
  - from: scene3d.texture
    to: bloom.texture
  - from: bloom.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML(scene3d): %v", err)
	}
	gpuCap, _ := nodegraph.ParseCapability("gpu")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stScene, err := New(ctx, Config{
		InitialSpec: sceneSpec,
		Catalog:     cat,
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{gpuCap},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Layout: LayoutSplit,
		Width:  120,
		Height: 36,
	})
	if err != nil {
		t.Fatalf("studio.New(scene3d): %v", err)
	}
	defer func() { _ = stScene.Shutdown() }()

	gotSceneTargets := stScene.resolveViewerCameraNodes()
	if len(gotSceneTargets) != 1 || gotSceneTargets[0] != "scene3d" {
		t.Fatalf("expected resolveViewerCameraNodes to target [scene3d] behind quad presenter, got %v", gotSceneTargets)
	}

	// 2. Pure 2D gpu/shader@1 -> surface/nt3d@1 (mesh=quad) must resolve nil
	//    camera targets so mouse drag does not turn a 2D shader into a 3D quad.
	shaderSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: viewer-cam-pure-2d-shader
nodes:
  sh:
    type: gpu/shader@1
    capabilities: [gpu]
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      mesh: quad
      mode: discard
edges:
  - from: sh.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML(shader): %v", err)
	}
	stShader, err := New(ctx, Config{
		InitialSpec: shaderSpec,
		Catalog:     cat,
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{gpuCap},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Layout: LayoutSplit,
		Width:  120,
		Height: 36,
	})
	if err != nil {
		t.Fatalf("studio.New(shader): %v", err)
	}
	defer func() { _ = stShader.Shutdown() }()

	if gotShaderTargets := stShader.resolveViewerCameraNodes(); len(gotShaderTargets) != 0 {
		t.Fatalf("expected nil camera targets for pure 2D shader -> quad presenter, got %v", gotShaderTargets)
	}
}

type camTestNode struct {
	hits *atomic.Int32
}

func (n *camTestNode) OnInput(_ context.Context, inlet string, val nebula.Value, _ nebula.InletState, _ nebula.Emitter) error {
	if inlet == "camera" {
		if raw, ok := val.JSON(); ok {
			if _, err := nebula.ParseCamera3DPose(raw); err == nil {
				n.hits.Add(1)
			}
		}
	}
	return nil
}

func (n *camTestNode) Close() error { return nil }
