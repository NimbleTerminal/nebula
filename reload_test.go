// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

type sourceTrigger struct {
	val     float64
	emitted chan struct{}
}

type trackedSourceNode struct {
	id         int64
	trigCh     chan sourceTrigger
	starts     atomic.Int64
	closes     atomic.Int64
	runningNow atomic.Bool
	t          *testing.T
}

func (s *trackedSourceNode) Run(ctx context.Context, out Emitter) error {
	s.starts.Add(1)
	s.runningNow.Store(true)
	defer s.runningNow.Store(false)

	var seq float64
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case trig := <-s.trigCh:
			seq++
			_ = seq
			v, _ := NumberValue(trig.val)
			err := out.Emit(ctx, "out", v)
			close(trig.emitted)
			if err != nil {
				return err
			}
		}
	}
}

func (s *trackedSourceNode) Close() error {
	if s.runningNow.Load() {
		s.t.Errorf("SourceNode Close() called while Run() is still active")
	}
	s.closes.Add(1)
	return nil
}

type trackedScaleNode struct {
	id     int64
	closes atomic.Int64
}

func (n *trackedScaleNode) OnInput(ctx context.Context, inlet string, val Value, state InletState, out Emitter) error {
	if inlet != "in" {
		return nil
	}
	x, _ := val.Number()
	scale := 1.0
	if sv, ok := state.Get("scale"); ok {
		scale, _ = sv.Number()
	}
	res, _ := NumberValue(x * scale)
	return out.Emit(ctx, "out", res)
}

func (n *trackedScaleNode) Close() error {
	n.closes.Add(1)
	return nil
}

type trackedOffsetNode struct {
	id     int64
	offset float64
	closes atomic.Int64
}

func (n *trackedOffsetNode) OnInput(ctx context.Context, _ string, val Value, _ InletState, out Emitter) error {
	x, _ := val.Number()
	res, _ := NumberValue(x + n.offset)
	return out.Emit(ctx, "out", res)
}

func (n *trackedOffsetNode) Close() error {
	n.closes.Add(1)
	return nil
}

type trackedFrameSurface struct {
	id      int64
	closes  atomic.Int64
	mu      sync.Mutex
	renders []float64
}

func (s *trackedFrameSurface) OnFrame(_ context.Context, _ FrameTick, state InletState, _ Emitter) error {
	if v, ok := state.Get("in"); ok {
		n, _ := v.Number()
		s.mu.Lock()
		s.renders = append(s.renders, n)
		s.mu.Unlock()
	}
	return nil
}

func (s *trackedFrameSurface) snapshot() []float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]float64(nil), s.renders...)
}

func (s *trackedFrameSurface) Close() error {
	s.closes.Add(1)
	return nil
}

func TestHotReloadRewiresWithoutRestartingUnaffectedNodes(t *testing.T) {
	var nextID atomic.Int64
	trigCh := make(chan sourceTrigger)
	fireSource := func(val float64) {
		t.Helper()
		em := make(chan struct{})
		trigCh <- sourceTrigger{val: val, emitted: em}
		<-em
	}

	var (
		mu       sync.Mutex
		tapItems []float64
		addNodes []*trackedOffsetNode
	)

	cat := NewCatalog()
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("source/tracked@1"),
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return &trackedSourceNode{
				id:     nextID.Add(1),
				trigCh: trigCh,
				t:      t,
			}, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("source/cold@1"),
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) { return noopNode{}, nil },
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("transform/scale@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeNumber, Required: true},
				{Name: "scale", Type: nodegraph.TypeNumber},
			},
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return &trackedScaleNode{id: nextID.Add(1)}, nil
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
			off := init.Params.Float("offset", 0)
			n := &trackedOffsetNode{id: nextID.Add(1), offset: off}
			mu.Lock()
			addNodes = append(addNodes, n)
			mu.Unlock()
			return n, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/frame-cap@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeNumber, Required: true}},
			Backends: []string{BackendName},
		},
		FrameBound: true,
		Factory: func(NodeInit) (Node, error) {
			return &trackedFrameSurface{id: nextID.Add(1)}, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/tap@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeNumber, Required: true}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return inputFuncNode(func(_ context.Context, _ string, v Value, _ InletState, _ Emitter) error {
				f, _ := v.Number()
				mu.Lock()
				tapItems = append(tapItems, f)
				mu.Unlock()
				return nil
			}), nil
		},
	})

	initialSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: live-patch
nodes:
  src:
    type: source/tracked@1
  scale_src:
    type: source/cold@1
  mul:
    type: transform/scale@1
  surface:
    type: surface/frame-cap@1
edges:
  - from: src.out
    to: mul.in
  - from: scale_src.out
    to: mul.scale
  - from: mul.out
    to: surface.in
    kind: frame
`))
	if err != nil {
		t.Fatal(err)
	}

	clk := NewManualClock(time.Unix(0, 0))
	eng, err := NewEngine(initialSpec, cat, EngineOptions{Clock: clk})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	origSrc, _ := eng.Node("src")
	origMul, _ := eng.Node("mul")
	origSurf, _ := eng.Node("surface")
	srcInst := origSrc.(*trackedSourceNode)
	mulInst := origMul.(*trackedScaleNode)
	surfInst := origSurf.(*trackedFrameSurface)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	// Latch cold mul.scale = 3.0.
	v3, _ := NumberValue(3)
	if err := eng.Inject(ctx, "scale_src", "out", v3); err != nil {
		t.Fatal(err)
	}

	// Wave 1: 10 * 3 = 30.
	fireSource(10)
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if got := surfInst.snapshot(); !slices.Equal(got, []float64{30}) {
		t.Fatalf("wave 1 renders = %v, want [30]", got)
	}

	// Reload 1: Splice transform/offset@1 (+5) between src and mul, and add surface/tap@1!
	rep1, err := eng.ApplyEdits(
		ctx,
		nodegraph.AddNode("add", nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("transform/offset@1"),
			Params: map[string]any{"offset": 5.0},
		}),
		nodegraph.AddNode("tap", nodegraph.NodeSpec{
			Type: nodegraph.MustParseTypeID("surface/tap@1"),
		}),
		nodegraph.Disconnect(
			nodegraph.PortRef{Node: "src", Port: "out"},
			nodegraph.PortRef{Node: "mul", Port: "in"},
			"",
		),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "src", Port: "out"},
			nodegraph.PortRef{Node: "add", Port: "in"},
			"",
		),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "add", Port: "out"},
			nodegraph.PortRef{Node: "mul", Port: "in"},
			"",
		),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "mul", Port: "out"},
			nodegraph.PortRef{Node: "tap", Port: "in"},
			"",
		),
	)
	if err != nil {
		t.Fatalf("ApplyEdits 1: %v", err)
	}
	if !rep1.RuntimeChanged ||
		!slices.Equal(rep1.KeptNodes, []string{"mul", "scale_src", "src", "surface"}) ||
		!slices.Equal(rep1.AddedNodes, []string{"add", "tap"}) ||
		len(rep1.RestartedNodes) != 0 || len(rep1.RemovedNodes) != 0 {
		t.Fatalf("unexpected ReloadReport 1: %+v", rep1)
	}

	// Verify unaffected instances were NOT restarted or closed!
	if cur, _ := eng.Node("src"); cur != origSrc {
		t.Fatal("src instance was unexpectedly replaced")
	}
	if cur, _ := eng.Node("mul"); cur != origMul {
		t.Fatal("mul instance was unexpectedly replaced")
	}
	if cur, _ := eng.Node("surface"); cur != origSurf {
		t.Fatal("surface instance was unexpectedly replaced")
	}
	if srcInst.starts.Load() != 1 || srcInst.closes.Load() != 0 || mulInst.closes.Load() != 0 || surfInst.closes.Load() != 0 {
		t.Fatalf("unexpected start/close counts: srcStarts=%d srcCloses=%d mulCloses=%d surfCloses=%d",
			srcInst.starts.Load(), srcInst.closes.Load(), mulInst.closes.Load(), surfInst.closes.Load())
	}

	// Wave 2: cold mul.scale=3 MUST still be latched -> (10 + 5) * 3 = 45!
	fireSource(10)
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if got := surfInst.snapshot(); !slices.Equal(got, []float64{30, 45}) {
		t.Fatalf("wave 2 renders = %v, want [30 45]", got)
	}

	// Reload 2: Update add.params.offset from 5 -> 20 (restarts ONLY add!).
	rep2, err := eng.ApplyEdits(ctx, nodegraph.SetParam("add", "offset", 20.0))
	if err != nil {
		t.Fatalf("ApplyEdits 2: %v", err)
	}
	if !rep2.RuntimeChanged ||
		!slices.Equal(rep2.RestartedNodes, []string{"add"}) ||
		!slices.Equal(rep2.KeptNodes, []string{"mul", "scale_src", "src", "surface", "tap"}) {
		t.Fatalf("unexpected ReloadReport 2: %+v", rep2)
	}
	mu.Lock()
	if len(addNodes) != 2 || addNodes[0].closes.Load() != 1 || addNodes[1].closes.Load() != 0 {
		t.Fatalf("expected old add node closed once and new add node open: len=%d", len(addNodes))
	}
	mu.Unlock()

	// Queue Wave 3 BEFORE ticking the frame clock ((10 + 20) * 3 = 90 sits in frameMailbox!),
	// then perform Reload 3 (UI-only edit) and verify the pending frameMailbox value survives!
	fireSource(10)
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}

	rep3, err := eng.ApplyEdits(
		ctx,
		nodegraph.MoveNode("surface", 800, 240),
		nodegraph.PutGroup("g1", nodegraph.GroupSpec{Label: "Transforms", Nodes: []string{"add", "mul"}}),
	)
	if err != nil {
		t.Fatalf("ApplyEdits 3 (UI-only): %v", err)
	}
	if rep3.RuntimeChanged {
		t.Fatalf("expected UI-only edit RuntimeChanged=false, got true: %+v", rep3)
	}

	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if got := surfInst.snapshot(); !slices.Equal(got, []float64{30, 45, 90}) {
		t.Fatalf("wave 3 renders = %v, want [30 45 90]", got)
	}

	// Reload 4: Remove add and tap, rewiring src.out -> mul.in directly.
	rep4, err := eng.ApplyEdits(
		ctx,
		nodegraph.RemoveNode("add"),
		nodegraph.RemoveNode("tap"),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "src", Port: "out"},
			nodegraph.PortRef{Node: "mul", Port: "in"},
			"",
		),
	)
	if err != nil {
		t.Fatalf("ApplyEdits 4: %v", err)
	}
	if !slices.Equal(rep4.RemovedNodes, []string{"add", "tap"}) ||
		!slices.Equal(rep4.KeptNodes, []string{"mul", "scale_src", "src", "surface"}) {
		t.Fatalf("unexpected ReloadReport 4: %+v", rep4)
	}
	if _, exists := eng.Node("add"); exists {
		t.Fatal("removed node add still present in Engine.Node")
	}

	// Wave 4: 10 * 3 = 30 again, and src/mul/surface STILL have 0 restarts!
	fireSource(10)
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if got := surfInst.snapshot(); !slices.Equal(got, []float64{30, 45, 90, 30}) {
		t.Fatalf("wave 4 renders = %v, want [30 45 90 30]", got)
	}
	mu.Lock()
	gotTap := append([]float64(nil), tapItems...)
	mu.Unlock()
	if !slices.Equal(gotTap, []float64{45, 90}) {
		t.Fatalf("tap items = %v, want [45 90]", gotTap)
	}
	if eng.Stats().Reloads != 4 {
		t.Fatalf("Stats.Reloads = %d, want 4", eng.Stats().Reloads)
	}
	if srcInst.starts.Load() != 1 || srcInst.closes.Load() != 0 || mulInst.closes.Load() != 0 || surfInst.closes.Load() != 0 {
		t.Fatal("surviving nodes were unexpectedly restarted during hot reloads")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if srcInst.closes.Load() != 1 || mulInst.closes.Load() != 1 || surfInst.closes.Load() != 1 {
		t.Fatal("expected surviving nodes to Close exactly once on Engine shutdown")
	}
}

func TestHotReloadTransactionalRollbackAndFaultRecovery(t *testing.T) {
	var freshConstructedClosed atomic.Int64
	var got []string
	var mu sync.Mutex

	cat := NewCatalog()
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("source/in@1"),
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeString}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) { return noopNode{}, nil },
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("transform/flaky@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeString, Required: true}},
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeString}},
			Params:   []nodegraph.ParamDef{{Name: "mode", Type: nodegraph.ParamString, Default: "ok"}},
			Backends: []string{BackendName},
		},
		Factory: func(init NodeInit) (Node, error) {
			mode := init.Params.String("mode", "ok")
			if mode == "init_fail" {
				return nil, errors.New("boom in constructor")
			}
			return &closableTransform{
				onClose: func() { freshConstructedClosed.Add(1) },
				fn: func(ctx context.Context, v Value, out Emitter) error {
					if mode == "panic_runtime" {
						panic("kaboom")
					}
					s, _ := v.StringVal()
					return out.Emit(ctx, "out", MustStringValue(mode+":"+s))
				},
			}, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/collect@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeString, Required: true}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return inputFuncNode(func(_ context.Context, _ string, v Value, _ InletState, _ Emitter) error {
				s, _ := v.StringVal()
				mu.Lock()
				got = append(got, s)
				mu.Unlock()
				return nil
			}), nil
		},
	})

	baseSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: rollback-test
nodes:
  s:
    type: source/in@1
  t:
    type: transform/flaky@1
    params:
      mode: v1
  c:
    type: surface/collect@1
edges:
  - from: s.out
    to: t.in
  - from: t.out
    to: c.in
`))
	if err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(baseSpec, cat, EngineOptions{
		Clock: NewManualClock(time.Unix(0, 0)),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	// 1. Nil spec rejected.
	if _, err := eng.Reload(ctx, nil); !errors.Is(err, nodegraph.ErrInvalidSpec) {
		t.Fatalf("Reload(nil) = %v, want ErrInvalidSpec", err)
	}

	// 2. Cycle rejected without disturbing live graph.
	if _, err := eng.ApplyEdits(ctx, nodegraph.Connect(
		nodegraph.PortRef{Node: "t", Port: "out"},
		nodegraph.PortRef{Node: "t", Port: "in"},
		"",
	)); !errors.Is(err, nodegraph.ErrCycleDetected) {
		t.Fatalf("cycle reload = %v, want ErrCycleDetected", err)
	}

	// 3. Ungranted capability rejected fail-closed.
	if _, err := eng.ApplyEdits(
		ctx,
		nodegraph.SetCapabilities("s", nodegraph.MustParseCapability("net:evil.example.com")),
	); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("ungranted capability reload = %v, want ErrCapabilityDenied", err)
	}

	// 4. Constructor failure in batch cleans up earlier newly-constructed nodes in the same batch
	// AND leaves existing graph running untouched!
	freshConstructedClosed.Store(0)
	if _, err := eng.ApplyEdits(
		ctx,
		nodegraph.AddNode("a_good_temp", nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("transform/flaky@1"),
			Params: map[string]any{"mode": "temp"},
		}),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "s", Port: "out"},
			nodegraph.PortRef{Node: "a_good_temp", Port: "in"},
			"",
		),
		nodegraph.SetParam("t", "mode", "init_fail"),
	); err == nil {
		t.Fatal("expected constructor failure during reload")
	}
	if freshConstructedClosed.Load() != 1 {
		t.Fatalf("expected temporary node constructed before failure to be closed, got %d", freshConstructedClosed.Load())
	}

	// Existing v1 pipeline still processes messages cleanly!
	if err := eng.Inject(ctx, "s", "out", MustStringValue("still-alive")); err != nil {
		t.Fatal(err)
	}

	// 5. Switch t to panic_runtime, trigger a fatal fault isolating t, then hot-reload t to revived!
	if _, err := eng.ApplyEdits(ctx, nodegraph.SetParam("t", "mode", "panic_runtime")); err != nil {
		t.Fatal(err)
	}
	if err := eng.Inject(ctx, "s", "out", MustStringValue("trigger-fault")); err != nil {
		t.Fatal(err)
	}
	if eng.Stats().FaultedNodes != 1 {
		t.Fatalf("FaultedNodes = %d, want 1", eng.Stats().FaultedNodes)
	}
	if _, err := eng.ApplyEdits(ctx, nodegraph.SetParam("t", "mode", "revived")); err != nil {
		t.Fatal(err)
	}
	if err := eng.Inject(ctx, "s", "out", MustStringValue("back")); err != nil {
		t.Fatal(err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, []string{"v1:still-alive", "revived:back"}) {
		t.Fatalf("collected = %v, want [v1:still-alive revived:back]", got)
	}
}

type closableTransform struct {
	fn      func(context.Context, Value, Emitter) error
	onClose func()
}

func (c *closableTransform) OnInput(ctx context.Context, _ string, val Value, _ InletState, out Emitter) error {
	return c.fn(ctx, val, out)
}

func (c *closableTransform) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

type floodSourceNode struct {
	tag          string
	blockedReady chan struct{}
	readyOnce    sync.Once
}

func (f *floodSourceNode) Run(_ context.Context, out Emitter) error {
	// Deliberately pass context.Background() to Emit to prove asyncEmitter.doneCh
	// unblocks a retired SourceNode even when IngressBuffer is completely full!
	for i := 0; ; i++ {
		if i == 2 && f.blockedReady != nil {
			f.readyOnce.Do(func() { close(f.blockedReady) })
		}
		if err := out.Emit(context.Background(), "out", MustStringValue(f.tag)); err != nil {
			return err
		}
	}
}

func (f *floodSourceNode) Close() error { return nil }

func TestHotReloadSourceReplacementFullIngressNoDeadlock(t *testing.T) {
	blockedReady := make(chan struct{})
	var (
		mu       sync.Mutex
		postSwap []string
		swapped  atomic.Bool
	)

	cat := NewCatalog()
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("source/flood@1"),
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeString}},
			Params:   []nodegraph.ParamDef{{Name: "tag", Type: nodegraph.ParamString, Default: "v1"}},
			Backends: []string{BackendName},
		},
		Factory: func(init NodeInit) (Node, error) {
			tag := init.Params.String("tag", "v1")
			var ch chan struct{}
			if tag == "v1" {
				ch = blockedReady
			}
			return &floodSourceNode{tag: tag, blockedReady: ch}, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/sink@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeString, Required: true}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return inputFuncNode(func(_ context.Context, _ string, v Value, _ InletState, _ Emitter) error {
				if swapped.Load() {
					s, _ := v.StringVal()
					mu.Lock()
					if len(postSwap) < 8 {
						postSwap = append(postSwap, s)
					}
					mu.Unlock()
				}
				return nil
			}), nil
		},
	})

	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: flood-swap
nodes:
  src:
    type: source/flood@1
    params:
      tag: v1
  sink:
    type: surface/sink@1
edges:
  - from: src.out
    to: sink.in
`))
	if err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(spec, cat, EngineOptions{
		Clock:         NewManualClock(time.Unix(0, 0)),
		IngressBuffer: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	<-blockedReady

	rep, err := eng.ApplyEdits(ctx, nodegraph.SetParam("src", "tag", "v2"))
	if err != nil {
		t.Fatalf("ApplyEdits(tag=v2): %v", err)
	}
	swapped.Store(true)
	if !slices.Equal(rep.RestartedNodes, []string{"src"}) {
		t.Fatalf("RestartedNodes = %v, want [src]", rep.RestartedNodes)
	}

	// Wait until v2 emits at least once, and verify NO v1 emissions leak after swap!
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(postSwap)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(postSwap) == 0 {
		t.Fatal("expected v2 emissions after swap")
	}
	for _, item := range postSwap {
		if item != "v2" {
			t.Fatalf("stale emission %q leaked after source replacement: %v", item, postSwap)
		}
	}
}

func TestHotReloadConcurrentApplyEditsAndSpecAccess(t *testing.T) {
	cat := NewCatalog()
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("source/s@1"),
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) { return noopNode{}, nil },
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/sink@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeNumber, Required: true}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return inputFuncNode(func(context.Context, string, Value, InletState, Emitter) error { return nil }), nil
		},
	})

	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: concurrent-edits
nodes:
  s:
    type: source/s@1
edges: []
`))
	if err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(spec, cat, EngineOptions{Clock: NewManualClock(time.Unix(0, 0))})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	const workers = 8
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sinkID := fmt.Sprintf("sink_%d", idx)
			_, err := eng.ApplyEdits(
				ctx,
				nodegraph.AddNode(sinkID, nodegraph.NodeSpec{Type: nodegraph.MustParseTypeID("surface/sink@1")}),
				nodegraph.Connect(
					nodegraph.PortRef{Node: "s", Port: "out"},
					nodegraph.PortRef{Node: sinkID, Port: "in"},
					"",
				),
			)
			if err != nil {
				t.Errorf("worker %d ApplyEdits: %v", idx, err)
				return
			}
			v, _ := NumberValue(float64(idx))
			if err := eng.Inject(ctx, "s", "out", v); err != nil {
				t.Errorf("worker %d Inject: %v", idx, err)
			}
			_ = eng.Spec()
			_, _ = eng.Node(sinkID)
			_ = eng.Stats()
		}(i)
	}
	wg.Wait()

	finalSpec := eng.Spec()
	if len(finalSpec.Nodes) != 1+workers {
		t.Fatalf("expected %d nodes (no lost concurrent ApplyEdits), got %d", 1+workers, len(finalSpec.Nodes))
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestWatchSpecFileAtomicRenameAndErrorRecovery(t *testing.T) {
	var (
		mu       sync.Mutex
		messages []string
		reloads  []ReloadReport
		watchErr []error
	)

	cat := NewCatalog()
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("source/s@1"),
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeString}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) { return noopNode{}, nil },
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/tag@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeString, Required: true}},
			Params:   []nodegraph.ParamDef{{Name: "prefix", Type: nodegraph.ParamString, Default: "v1"}},
			Backends: []string{BackendName},
		},
		Factory: func(init NodeInit) (Node, error) {
			pfx := init.Params.String("prefix", "v1")
			return inputFuncNode(func(_ context.Context, _ string, v Value, _ InletState, _ Emitter) error {
				s, _ := v.StringVal()
				mu.Lock()
				messages = append(messages, pfx+":"+s)
				mu.Unlock()
				return nil
			}), nil
		},
	})

	dir := t.TempDir()
	specPath := filepath.Join(dir, "live.yaml")
	v1YAML := []byte("version: 1\nname: watched\nnodes:\n  s:\n    type: source/s@1\n  out:\n    type: surface/tag@1\n    params:\n      prefix: v1\nedges:\n  - from: s.out\n    to: out.in\n")
	if err := os.WriteFile(specPath, v1YAML, 0o600); err != nil {
		t.Fatal(err)
	}

	spec1, err := nodegraph.ParseYAML(v1YAML)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := NewEngine(spec1, cat, EngineOptions{Clock: NewManualClock(time.Unix(0, 0))})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	watchDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	reloadSignal := make(chan struct{}, 8)
	errSignal := make(chan struct{}, 8)
	go func() {
		watchDone <- WatchSpecFile(ctx, eng, specPath, WatchOptions{
			Interval:     10 * time.Millisecond,
			InitialBytes: v1YAML,
			OnReload: func(r ReloadReport) {
				mu.Lock()
				reloads = append(reloads, r)
				mu.Unlock()
				select {
				case reloadSignal <- struct{}{}:
				default:
				}
			},
			OnError: func(err error) {
				mu.Lock()
				watchErr = append(watchErr, err)
				mu.Unlock()
				select {
				case errSignal <- struct{}{}:
				default:
				}
			},
		})
	}()

	atomicSave := func(data []byte) {
		t.Helper()
		tmp := filepath.Join(dir, ".live.yaml.tmp")
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, specPath); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Write invalid YAML via atomic rename -> OnError fires ONCE, graph stays live on v1!
	atomicSave([]byte("version: 1\nname: [broken yaml\n"))
	select {
	case <-errSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WatchSpecFile OnError")
	}
	time.Sleep(35 * time.Millisecond) // allow several poll ticks to confirm error is not spammed
	mu.Lock()
	errCount := len(watchErr)
	mu.Unlock()
	if errCount != 1 {
		t.Fatalf("expected broken file to report OnError once, got %d", errCount)
	}

	if err := eng.Inject(ctx, "s", "out", MustStringValue("during-error")); err != nil {
		t.Fatal(err)
	}

	// 2. Save valid v2 YAML via atomic rename -> WatchSpecFile recovers and reloads automatically!
	v2YAML := []byte("version: 1\nname: watched\nnodes:\n  s:\n    type: source/s@1\n  out:\n    type: surface/tag@1\n    params:\n      prefix: v2\nedges:\n  - from: s.out\n    to: out.in\n")
	atomicSave(v2YAML)
	select {
	case <-reloadSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WatchSpecFile OnReload")
	}

	if err := eng.Inject(ctx, "s", "out", MustStringValue("after-fix")); err != nil {
		t.Fatal(err)
	}

	cancel()
	if err := <-watchDone; err != nil {
		t.Fatalf("WatchSpecFile: %v", err)
	}
	if err := <-runDone; err != nil {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(messages, []string{"v1:during-error", "v2:after-fix"}) {
		t.Fatalf("messages = %v, want [v1:during-error v2:after-fix]", messages)
	}
	if len(reloads) != 1 || !slices.Equal(reloads[0].RestartedNodes, []string{"out"}) {
		t.Fatalf("unexpected watch reloads: %+v", reloads)
	}
}

func FuzzHotReload(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11})
	f.Add([]byte{3, 3, 7, 2, 9, 1, 5, 4, 8, 6, 0, 2, 11, 10})
	f.Add([]byte{6, 5, 6, 5, 1, 8, 2, 7, 4, 9})

	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 64 {
			program = program[:64]
		}

		var constructed, closed atomic.Int64
		makeTracked := func(fn func(context.Context, Value, Emitter) error) Node {
			constructed.Add(1)
			var once sync.Once
			return &closableTransform{
				fn: fn,
				onClose: func() {
					once.Do(func() { closed.Add(1) })
				},
			}
		}

		cat := NewCatalog()
		cat.MustRegister(NodeDescriptor{
			TypeDef: nodegraph.TypeDef{
				ID:       nodegraph.MustParseTypeID("source/s@1"),
				Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeString}},
				Backends: []string{BackendName},
			},
			Factory: func(NodeInit) (Node, error) {
				return makeTracked(func(context.Context, Value, Emitter) error { return nil }), nil
			},
		})
		cat.MustRegister(NodeDescriptor{
			TypeDef: nodegraph.TypeDef{
				ID:       nodegraph.MustParseTypeID("transform/t@1"),
				Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeString}, {Name: "tag", Type: nodegraph.TypeString}},
				Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeString}},
				Params:   []nodegraph.ParamDef{{Name: "mode", Type: nodegraph.ParamString, Default: "ok"}},
				Backends: []string{BackendName},
			},
			Factory: func(init NodeInit) (Node, error) {
				mode := init.Params.String("mode", "ok")
				if mode == "init_fail" {
					return nil, errors.New("init_fail")
				}
				return makeTracked(func(ctx context.Context, v Value, out Emitter) error {
					if mode == "err" {
						return errors.New("recoverable error")
					}
					s, _ := v.StringVal()
					return out.Emit(ctx, "out", MustStringValue(mode+":"+s))
				}), nil
			},
		})
		cat.MustRegister(NodeDescriptor{
			TypeDef: nodegraph.TypeDef{
				ID:       nodegraph.MustParseTypeID("surface/frame@1"),
				Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeString}},
				Backends: []string{BackendName},
			},
			FrameBound: true,
			Factory: func(NodeInit) (Node, error) {
				constructed.Add(1)
				var once sync.Once
				return &trackedFrameSink{onClose: func() { once.Do(func() { closed.Add(1) }) }}, nil
			},
		})

		baseSpec, err := nodegraph.ParseYAML([]byte("version: 1\nname: fuzz\nnodes:\n  s:\n    type: source/s@1\n  t0:\n    type: transform/t@1\n  f0:\n    type: surface/frame@1\nedges:\n  - from: s.out\n    to: t0.in\n  - from: t0.out\n    to: f0.in\n    kind: frame\n"))
		if err != nil {
			t.Fatal(err)
		}

		clock := NewManualClock(time.Unix(0, 0))
		eng, err := NewEngine(baseSpec, cat, EngineOptions{
			Clock: clock,
			Policy: Policy{
				Grants: []nodegraph.Capability{
					nodegraph.MustParseCapability("net:allowed.example.com"),
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- eng.Run(ctx) }()

		nodePool := []string{"t0", "t1", "t2"}
		modes := []string{"ok", "alt", "err", "init_fail"}

		for i, op := range program {
			beforeYAML, err := nodegraph.MarshalYAML(eng.Spec())
			if err != nil {
				t.Fatal(err)
			}
			target := nodePool[int(op>>4)%len(nodePool)]
			mode := modes[int(op>>6)%len(modes)]

			var rep ReloadReport
			var reloadErr error
			didReload := false

			switch op % 12 {
			case 0:
				_ = eng.Inject(ctx, "s", "out", MustStringValue("msg"))
			case 1:
				_, _ = clock.Advance(ctx, 16*time.Millisecond)
				_ = eng.Barrier(ctx)
			case 2:
				didReload = true
				rep, reloadErr = eng.ApplyEdits(ctx,
					nodegraph.AddNode(target, nodegraph.NodeSpec{
						Type:   nodegraph.MustParseTypeID("transform/t@1"),
						Params: map[string]any{"mode": mode},
					}),
					nodegraph.Connect(
						nodegraph.PortRef{Node: "s", Port: "out"},
						nodegraph.PortRef{Node: target, Port: "in"},
						"",
					),
				)
			case 3:
				didReload = true
				rep, reloadErr = eng.ApplyEdits(ctx, nodegraph.RemoveNode(target))
			case 4:
				didReload = true
				rep, reloadErr = eng.ApplyEdits(ctx, nodegraph.SetParam(target, "mode", mode))
			case 5:
				didReload = true
				rep, reloadErr = eng.ApplyEdits(ctx, nodegraph.MoveNode("s", float64(i), float64(op)))
			case 6:
				didReload = true
				capStr := "net:allowed.example.com"
				if op&0x10 != 0 {
					capStr = "net:denied.example.com"
				}
				rep, reloadErr = eng.ApplyEdits(ctx, nodegraph.SetCapabilities("s", nodegraph.MustParseCapability(capStr)))
			case 7:
				didReload = true
				rep, reloadErr = eng.ApplyEdits(ctx, nodegraph.Connect(
					nodegraph.PortRef{Node: target, Port: "out"},
					nodegraph.PortRef{Node: "f0", Port: "in"},
					"frame",
				))
			case 8:
				didReload = true
				rep, reloadErr = eng.ApplyEdits(ctx, nodegraph.Disconnect(
					nodegraph.PortRef{Node: target, Port: "out"},
					nodegraph.PortRef{Node: "f0", Port: "in"},
					"frame",
				))
			case 9:
				// Attempt feedback signal cycle (must fail closed cleanly).
				didReload = true
				rep, reloadErr = eng.ApplyEdits(ctx, nodegraph.Connect(
					nodegraph.PortRef{Node: target, Port: "out"},
					nodegraph.PortRef{Node: target, Port: "in"},
					"signal",
				))
			case 10:
				// Inject on cold inlet if target exists.
				_ = eng.Inject(ctx, "s", "out", MustStringValue("cold"))
			case 11:
				didReload = true
				rep, reloadErr = eng.Reload(ctx, eng.Spec())
			}

			if didReload {
				afterSpec := eng.Spec()
				afterYAML, err := nodegraph.MarshalYAML(afterSpec)
				if err != nil {
					t.Fatal(err)
				}
				if reloadErr != nil {
					if string(afterYAML) != string(beforeYAML) {
						t.Fatalf("failed reload mutated live spec:\nbefore:\n%s\nafter:\n%s", beforeYAML, afterYAML)
					}
				} else {
					gotActive := slices.Concat(rep.KeptNodes, rep.AddedNodes, rep.RestartedNodes)
					slices.Sort(gotActive)
					wantActive := make([]string, 0, len(afterSpec.Nodes))
					for id := range afterSpec.Nodes {
						wantActive = append(wantActive, id)
					}
					slices.Sort(wantActive)
					if !slices.Equal(gotActive, wantActive) {
						t.Fatalf("active partition mismatch: got %v, want %v", gotActive, wantActive)
					}
				}
			}
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run: %v", err)
		}
		if got, want := closed.Load(), constructed.Load(); got != want {
			t.Fatalf("node lifecycle leak: closed=%d constructed=%d", got, want)
		}
	})
}

type trackedFrameSink struct {
	onClose func()
}

func (s *trackedFrameSink) OnFrame(context.Context, FrameTick, InletState, Emitter) error {
	return nil
}

func (s *trackedFrameSink) Close() error {
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}
