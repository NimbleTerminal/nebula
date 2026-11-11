// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

type noopNode struct{}

func (noopNode) Close() error { return nil }

type multiplyNode struct {
	noopNode
}

func (multiplyNode) OnInput(ctx context.Context, inlet string, val Value, state InletState, out Emitter) error {
	if inlet != "lhs" {
		return nil
	}
	lhs, _ := val.Number()
	rhs := 1.0
	if rv, ok := state.Get("rhs"); ok {
		rhs, _ = rv.Number()
	}
	prod, err := NumberValue(lhs * rhs)
	if err != nil {
		return err
	}
	return out.Emit(ctx, "out", prod)
}

type collectorNode struct {
	mu      sync.Mutex
	values  []float64
	frames  int
	closed  int
	isFrame bool
}

func (c *collectorNode) OnInput(_ context.Context, _ string, val Value, _ InletState, _ Emitter) error {
	n, _ := val.Number()
	c.mu.Lock()
	c.values = append(c.values, n)
	c.mu.Unlock()
	return nil
}

func (c *collectorNode) OnFrame(_ context.Context, _ FrameTick, state InletState, _ Emitter) error {
	v, ok := state.Get("in")
	if !ok {
		return nil
	}
	n, _ := v.Number()
	c.mu.Lock()
	c.frames++
	c.values = append(c.values, n)
	c.mu.Unlock()
	return nil
}

func (c *collectorNode) Close() error {
	c.mu.Lock()
	c.closed++
	c.mu.Unlock()
	return nil
}

func (c *collectorNode) snapshot() ([]float64, int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]float64(nil), c.values...), c.frames, c.closed
}

func registerTestMathNodes(t *testing.T) *Catalog {
	t.Helper()
	cat := NewCatalog()

	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("source/manual@1"),
			Outlets: []nodegraph.PortDef{
				{Name: "out", Type: nodegraph.TypeNumber},
			},
		},
		Factory: func(NodeInit) (Node, error) { return noopNode{}, nil },
	})

	// Leftmost inlet "lhs" is hot by default; second inlet "rhs" is cold by default.
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("transform/mul@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "lhs", Type: nodegraph.TypeNumber, Required: true},
				{Name: "rhs", Type: nodegraph.TypeNumber},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "out", Type: nodegraph.TypeNumber},
			},
		},
		Factory: func(NodeInit) (Node, error) { return multiplyNode{}, nil },
	})

	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("surface/ImmediateSink@1"[0:0] + "surface/immediate-sink@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeNumber, Required: true},
			},
		},
		FrameBound: false,
		Factory:    func(NodeInit) (Node, error) { return &collectorNode{}, nil },
	})

	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("surface/frame-sink@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeNumber, Required: true},
				{Name: "scale", Type: nodegraph.TypeNumber},
			},
		},
		FrameBound: true,
		Factory:    func(NodeInit) (Node, error) { return &collectorNode{isFrame: true}, nil },
	})

	return cat
}

func TestHotColdInletsAndSignalVsFrameCoalescing(t *testing.T) {
	cat := registerTestMathNodes(t)
	spec, err := nodegraph.ParseYAML([]byte(`
version: 1
name: hot-cold-and-edges
nodes:
  lhs_src:
    type: source/manual@1
  rhs_src:
    type: source/manual@1
  mul:
    type: transform/mul@1
  sig_sink:
    type: surface/immediate-sink@1
  frm_edge_sink:
    type: surface/immediate-sink@1
  frm_bound_sink:
    type: surface/frame-sink@1
edges:
  - from: lhs_src.out
    to: mul.lhs
  - from: rhs_src.out
    to: mul.rhs
  - from: mul.out
    to: sig_sink.in
    kind: signal
  - from: mul.out
    to: frm_edge_sink.in
    kind: frame
  - from: mul.out
    to: frm_bound_sink.in
    kind: signal
  - from: rhs_src.out
    to: frm_bound_sink.scale
    kind: signal
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := NewManualClock(time.Time{})
	eng, err := NewEngine(spec, cat, EngineOptions{Clock: clk})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- eng.Run(ctx)
	}()

	mustNum := func(v float64) Value {
		nv, err := NumberValue(v)
		if err != nil {
			t.Fatal(err)
		}
		return nv
	}

	// 1. Cold inlet updates on mul.rhs and frm_bound_sink.scale must NOT trigger evaluation.
	if err := eng.Inject(ctx, "rhs_src", "out", mustNum(3)); err != nil {
		t.Fatalf("Inject(rhs=3): %v", err)
	}
	if err := eng.Inject(ctx, "rhs_src", "out", mustNum(5)); err != nil {
		t.Fatalf("Inject(rhs=5): %v", err)
	}

	sigSinkNode, _ := eng.Node("sig_sink")
	sigSink := sigSinkNode.(*collectorNode)
	frmEdgeNode, _ := eng.Node("frm_edge_sink")
	frmEdgeSink := frmEdgeNode.(*collectorNode)
	frmBoundNode, _ := eng.Node("frm_bound_sink")
	frmBoundSink := frmBoundNode.(*collectorNode)

	if vals, _, _ := sigSink.snapshot(); len(vals) != 0 {
		t.Fatalf("cold inlet unexpectedly triggered mul -> sig_sink: %v", vals)
	}
	// Advance a frame tick: cold update on frm_bound_sink.scale must NOT mark it dirty either.
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if vals, frames, _ := frmBoundSink.snapshot(); len(vals) != 0 || frames != 0 {
		t.Fatalf("cold inlet marked FrameBound sink dirty: vals=%v frames=%d", vals, frames)
	}

	// 2. Emit 3 values onto hot inlet mul.lhs BEFORE the next frame tick:
	//    mul computes 2*5=10, 4*5=20, 6*5=30.
	//    - sig_sink (signal edge) must receive ALL THREE [10, 20, 30] immediately.
	//    - frm_edge_sink (frame edge) and frm_bound_sink (FrameBound surface) must receive
	//      NOTHING until the frame clock ticks, then ONLY [30] (the latest)!
	for _, v := range []float64{2, 4, 6} {
		if err := eng.Inject(ctx, "lhs_src", "out", mustNum(v)); err != nil {
			t.Fatalf("Inject(lhs=%v): %v", v, err)
		}
	}

	if got, _, _ := sigSink.snapshot(); !slices.Equal(got, []float64{10, 20, 30}) {
		t.Fatalf("sig_sink before tick = %v, want [10 20 30]", got)
	}
	if got, _, _ := frmEdgeSink.snapshot(); len(got) != 0 {
		t.Fatalf("frm_edge_sink fired before frame tick: %v", got)
	}
	if got, _, _ := frmBoundSink.snapshot(); len(got) != 0 {
		t.Fatalf("frm_bound_sink fired before frame tick: %v", got)
	}

	// Now advance 1 frame tick: coalesced value 30 flushes to both frame consumers.
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}

	if got, _, _ := frmEdgeSink.snapshot(); !slices.Equal(got, []float64{30}) {
		t.Fatalf("frm_edge_sink after tick = %v, want [30]", got)
	}
	if got, frames, _ := frmBoundSink.snapshot(); !slices.Equal(got, []float64{30}) || frames != 1 {
		t.Fatalf("frm_bound_sink after tick = %v (frames=%d), want [30] (frames=1)", got, frames)
	}

	// Advancing another idle frame tick must NOT re-render clean frm_bound_sink.
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if _, frames, _ := frmBoundSink.snapshot(); frames != 1 {
		t.Fatalf("clean FrameBound sink re-rendered on idle tick: frames=%d", frames)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Engine.Run exit error: %v", err)
	}
	if _, _, closed := sigSink.snapshot(); closed != 1 {
		t.Fatalf("expected Close() called exactly once, got %d", closed)
	}
	if err := eng.Run(context.Background()); !errors.Is(err, ErrEngineAlreadyRun) {
		t.Fatalf("second Run() = %v, want ErrEngineAlreadyRun", err)
	}
}

type accumFeedbackNode struct {
	noopNode
}

func (accumFeedbackNode) OnInput(ctx context.Context, inlet string, val Value, state InletState, out Emitter) error {
	cur, _ := val.Number()
	prev := 0.0
	switch inlet {
	case "seed":
		if pv, ok := state.Get("feedback"); ok {
			prev, _ = pv.Number()
		}
	case "feedback":
		prev = 1.0
	}
	next, err := NumberValue(cur + prev)
	if err != nil {
		return err
	}
	return out.Emit(ctx, "out", next)
}

func TestFrameEdgeBreaksFeedbackCycleAndFaultIsolation(t *testing.T) {
	cat := registerTestMathNodes(t)
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("transform/accum@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "seed", Type: nodegraph.TypeNumber, Required: true},
				{Name: "feedback", Type: nodegraph.TypeNumber},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "out", Type: nodegraph.TypeNumber},
			},
		},
		InletHot: map[string]bool{
			"seed":     true,
			"feedback": true,
		},
		Factory: func(NodeInit) (Node, error) { return accumFeedbackNode{}, nil },
	})

	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("transform/panicker@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeNumber, Required: true},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "out", Type: nodegraph.TypeNumber},
			},
		},
		Factory: func(NodeInit) (Node, error) {
			return panicNode{}, nil
		},
	})

	spec, err := nodegraph.ParseYAML([]byte(`
version: 1
name: feedback-and-isolation
nodes:
  src:
    type: source/manual@1
  acc:
    type: transform/accum@1
  bad:
    type: transform/panicker@1
  sink:
    type: surface/immediate-sink@1
edges:
  - from: src.out
    to: acc.seed
  - from: acc.out
    to: acc.feedback
    kind: frame
  - from: acc.out
    to: sink.in
  - from: src.out
    to: bad.in
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := NewManualClock(time.Time{})
	eng, err := NewEngine(spec, cat, EngineOptions{Clock: clk})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	v10, _ := NumberValue(10)
	if err := eng.Inject(ctx, "src", "out", v10); err != nil {
		t.Fatalf("Inject(10): %v", err)
	}

	// Panicking sibling "bad" must be isolated without crashing "acc -> sink"!
	if eng.Stats().FaultedNodes != 1 {
		t.Fatalf("FaultedNodes = %d, want 1", eng.Stats().FaultedNodes)
	}

	sinkNode, _ := eng.Node("sink")
	sink := sinkNode.(*collectorNode)
	if got, _, _ := sink.snapshot(); !slices.Equal(got, []float64{10}) {
		t.Fatalf("sink initial = %v, want [10]", got)
	}

	// Each frame tick advances the feedback loop by exactly 1 step: 11, then 12.
	for _, wantSeq := range [][]float64{{10, 11}, {10, 11, 12}} {
		if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := sink.snapshot(); !slices.Equal(got, wantSeq) {
			t.Fatalf("sink after frame feedback = %v, want %v", got, wantSeq)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run exit: %v", err)
	}
}

type panicNode struct{ noopNode }

func (panicNode) OnInput(context.Context, string, Value, InletState, Emitter) error {
	panic("simulated WASM/node fault")
}
