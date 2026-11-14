// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func buildSubgraphTestCatalog(t *testing.T, offsetCreated *atomic.Int64, scaleCreated *atomic.Int64) *Catalog {
	t.Helper()
	cat := NewCatalog()
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("source/noop@1"),
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return noopNode{}, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("transform/scale@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeNumber},
				{Name: "scale", Type: nodegraph.TypeNumber},
			},
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
			Backends: []string{BackendName},
		},
		InletHot: map[string]bool{"in": true, "scale": false},
		Factory: func(NodeInit) (Node, error) {
			if scaleCreated != nil {
				scaleCreated.Add(1)
			}
			return &trackedScaleNode{}, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("transform/offset@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeNumber, Required: true}},
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
			Params:   []nodegraph.ParamDef{{Name: "offset", Type: nodegraph.ParamNumber, Default: 0.0}},
			Backends: []string{BackendName},
		},
		Factory: func(init NodeInit) (Node, error) {
			if offsetCreated != nil {
				offsetCreated.Add(1)
			}
			return &trackedOffsetNode{offset: init.Params.Float("offset", 0)}, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:           nodegraph.MustParseTypeID("gpu/mock-filter@1"),
			Inlets:       []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeNumber, Required: true}},
			Outlets:      []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
			Capabilities: []nodegraph.CapabilityRule{{Kind: "gpu"}},
			Backends:     []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return &trackedOffsetNode{offset: 100}, nil
		},
	})
	return cat
}

func TestEngineNestedSubgraphSendInputTapAndHotReload(t *testing.T) {
	var offsetCreated, scaleCreated atomic.Int64
	cat := buildSubgraphTestCatalog(t, &offsetCreated, &scaleCreated)

	var (
		sinkMu  sync.Mutex
		sinkOut []float64
	)
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/sink@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeNumber, Required: true}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return inputFuncNode(func(_ context.Context, _ string, v Value, _ InletState, _ Emitter) error {
				n, _ := v.Number()
				sinkMu.Lock()
				sinkOut = append(sinkOut, n)
				sinkMu.Unlock()
				return nil
			}), nil
		},
	})

	// Level-1 component: scale -> offset
	affineSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: affine
component_version: 1
nodes:
  sc:
    type: transform/scale@1
  off:
    type: transform/offset@1
    params:
      offset: 5
edges:
  - from: sc.out
    to: off.in
inlets:
  - name: x
    type: number
    target: sc.in
  - name: gain
    type: number
    target: sc.scale
outlets:
  - name: y
    type: number
    target: off.out
params:
  - name: bias
    type: number
    target: off.offset
`))
	if err != nil {
		t.Fatalf("ParseYAML affine: %v", err)
	}
	if _, err := cat.RegisterSubgraph(affineSpec, "stdlib"); err != nil {
		t.Fatalf("RegisterSubgraph affine: %v", err)
	}

	// Level-2 component: fan-out inlet feeding two affine instances (one returns a, one returns b)
	dualSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: dual-affine
component_version: 1
nodes:
  left:
    type: graph/affine@1
    params:
      bias: 10
  right:
    type: graph/affine@1
    params:
      bias: 20
inlets:
  - name: gain
    type: number
    targets: [left.gain, right.gain]
  - name: x
    type: number
    targets: [left.x, right.x]
outlets:
  - name: left_y
    type: number
    target: left.y
  - name: right_y
    type: number
    target: right.y
params:
  - name: right_bias
    type: number
    target: right.bias
`))
	if err != nil {
		t.Fatalf("ParseYAML dual-affine: %v", err)
	}
	if _, err := cat.RegisterSubgraph(dualSpec, "stdlib"); err != nil {
		t.Fatalf("RegisterSubgraph dual-affine: %v", err)
	}

	rootYAML := `version: 1
name: root-subgraph-test
nodes:
  rig:
    type: graph/dual-affine@1
    params:
      right_bias: 100
  sink:
    type: surface/sink@1
edges:
  - from: rig.right_y
    to: sink.in
`
	rootSpec, err := nodegraph.ParseYAML([]byte(rootYAML))
	if err != nil {
		t.Fatalf("ParseYAML root: %v", err)
	}

	clk := NewManualClock(time.Unix(0, 0))
	eng, err := NewEngine(rootSpec, cat, EngineOptions{Clock: clk})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if eng.FlatSpec() == nil || eng.FlattenReport() == nil {
		t.Fatalf("expected non-nil FlatSpec and FlattenReport")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	gainVal, _ := NumberValue(3)
	if err := eng.SendInput(ctx, "rig", "gain", gainVal); err != nil {
		t.Fatalf("SendInput gain: %v", err)
	}
	xVal, _ := NumberValue(4)
	if err := eng.SendInput(ctx, "rig", "x", xVal); err != nil {
		t.Fatalf("SendInput x: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier 1: %v", err)
	}

	// right_y = 4 * 3 + 100 = 112; left_y = 4 * 3 + 10 = 22
	sinkMu.Lock()
	gotSink := append([]float64(nil), sinkOut...)
	sinkMu.Unlock()
	if !slices.Equal(gotSink, []float64{112}) {
		t.Fatalf("sink output = %v, want [112]", gotSink)
	}

	// Attach outlet tap directly to top-level graph/* node "rig" with ReplayCached: true.
	var (
		tapMu     sync.Mutex
		tapEvents []OutletTapEvent
	)
	eng.SetTap(TapConfig{
		WatchedNodes: map[string]string{"rig": "*"},
		ReplayCached: true,
	}, func(ev OutletTapEvent) {
		tapMu.Lock()
		tapEvents = append(tapEvents, ev)
		tapMu.Unlock()
	})
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after SetTap: %v", err)
	}

	tapMu.Lock()
	gotTap := append([]OutletTapEvent(nil), tapEvents...)
	tapEvents = nil
	tapMu.Unlock()
	if len(gotTap) != 2 {
		t.Fatalf("replay tap events on graph/* node = %d, want 2: %+v", len(gotTap), gotTap)
	}
	gotByOutlet := make(map[string]string, 2)
	for _, ev := range gotTap {
		if ev.NodeID != "rig" {
			t.Fatalf("tap NodeID = %q, want \"rig\"", ev.NodeID)
		}
		gotByOutlet[ev.Outlet] = ev.Summary
	}
	if gotByOutlet["left_y"] == "" || gotByOutlet["right_y"] == "" {
		t.Fatalf("expected replay summaries for both left_y and right_y, got %+v", gotByOutlet)
	}

	// Hot-reload changing ONLY rig.params.right_bias from 100 -> 200:
	// Only rig__right__off should restart; rig__left__sc, rig__left__off, rig__right__sc, and sink must stay alive!
	beforeScale := scaleCreated.Load()
	beforeOffset := offsetCreated.Load()

	nextRootSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: root-subgraph-test
nodes:
  rig:
    type: graph/dual-affine@1
    params:
      right_bias: 200
  sink:
    type: surface/sink@1
edges:
  - from: rig.right_y
    to: sink.in
`))
	if err != nil {
		t.Fatalf("ParseYAML nextRoot: %v", err)
	}
	rep, err := eng.Reload(ctx, nextRootSpec)
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !slices.Equal(rep.RestartedNodes, []string{"rig__right__off"}) {
		t.Fatalf("RestartedNodes = %v, want [rig__right__off]", rep.RestartedNodes)
	}
	for _, kept := range []string{"rig__left__sc", "rig__left__off", "rig__right__sc", "sink"} {
		if !slices.Contains(rep.KeptNodes, kept) {
			t.Fatalf("expected %q in KeptNodes %v", kept, rep.KeptNodes)
		}
	}
	if scaleCreated.Load() != beforeScale {
		t.Fatalf("scale nodes recreated (%d -> %d), want 0 recreated", beforeScale, scaleCreated.Load())
	}
	if offsetCreated.Load() != beforeOffset+1 {
		t.Fatalf("offset nodes created = %d, want %d (only rig__right__off)", offsetCreated.Load(), beforeOffset+1)
	}

	// Because rig__right__sc stayed alive with its cached cold inlet gain=3, sending x=5 yields 5*3 + 200 = 215!
	xVal2, _ := NumberValue(5)
	if err := eng.SendInput(ctx, "rig", "x", xVal2); err != nil {
		t.Fatalf("SendInput x after reload: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after reload: %v", err)
	}

	sinkMu.Lock()
	gotSinkAfter := append([]float64(nil), sinkOut...)
	sinkMu.Unlock()
	if !slices.Equal(gotSinkAfter, []float64{112, 215}) {
		t.Fatalf("sink output after reload = %v, want [112 215]", gotSinkAfter)
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Engine.Run exit: %v", err)
	}
}

func TestEngineSubgraphFailClosedCapabilities(t *testing.T) {
	cat := buildSubgraphTestCatalog(t, nil, nil)

	gpuComp, err := nodegraph.ParseYAML([]byte(`version: 1
name: gpu-stage
component_version: 1
nodes:
  filt:
    type: gpu/mock-filter@1
    capabilities: [gpu]
inlets:
  - name: in
    type: number
    target: filt.in
    required: true
outlets:
  - name: out
    type: number
    target: filt.out
`))
	if err != nil {
		t.Fatalf("ParseYAML gpu-stage: %v", err)
	}
	td, err := cat.RegisterSubgraph(gpuComp, "stdlib")
	if err != nil {
		t.Fatalf("RegisterSubgraph gpu-stage: %v", err)
	}
	if len(td.Capabilities) != 1 || td.Capabilities[0].Kind != "gpu" {
		t.Fatalf("synthesized capabilities = %+v, want [gpu]", td.Capabilities)
	}

	// 1. Outer spec omits capabilities: [gpu] -> rejected by spec validation!
	missingCapSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: missing-cap
nodes:
  stage:
    type: graph/gpu-stage@1
`))
	if err != nil {
		t.Fatalf("ParseYAML missing-cap: %v", err)
	}
	// Supply dummy input or non-required check: stage.in is required so wire a node or test capability error:
	_ = missingCapSpec
	missingCapWired, err := nodegraph.ParseYAML([]byte(`version: 1
name: missing-cap-wired
nodes:
  src:
    type: source/noop@1
  stage:
    type: graph/gpu-stage@1
edges:
  - from: src.out
    to: stage.in
`))
	if err != nil {
		t.Fatalf("ParseYAML missing-cap-wired: %v", err)
	}
	if _, err := NewEngine(missingCapWired, cat, EngineOptions{
		Policy: Policy{Grants: []nodegraph.Capability{{Kind: "gpu"}}},
	}); err == nil {
		t.Fatalf("expected NewEngine to reject graph/gpu-stage@1 instance without capabilities: [gpu]")
	}

	// 2. Outer spec declares capabilities: [gpu], but zero-value Policy grants nothing -> ErrCapabilityDenied!
	declaredSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: declared-cap
nodes:
  src:
    type: source/noop@1
  stage:
    type: graph/gpu-stage@1
    capabilities: [gpu]
edges:
  - from: src.out
    to: stage.in
`))
	if err != nil {
		t.Fatalf("ParseYAML declared-cap: %v", err)
	}
	if _, err := NewEngine(declaredSpec, cat, EngineOptions{}); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied, got: %v", err)
	}

	// 3. Outer spec declares capabilities: [gpu] AND Policy grants gpu -> succeeds!
	if _, err := NewEngine(declaredSpec, cat, EngineOptions{
		Policy: Policy{Grants: []nodegraph.Capability{{Kind: "gpu"}}},
	}); err != nil {
		t.Fatalf("expected NewEngine with gpu grant to succeed, got: %v", err)
	}
}
