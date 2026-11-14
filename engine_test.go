// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nodegraph "nimbleterminal.dev/ntnodegraph"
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

type failingHybridSourceNode struct {
	host           HostServices
	panicInRun     bool
	inRun          atomic.Bool
	closedWhileRun atomic.Bool
	closeCount     atomic.Int32
	inputCount     atomic.Int32
}

func (n *failingHybridSourceNode) Run(_ context.Context, _ Emitter) error {
	n.inRun.Store(true)
	defer n.inRun.Store(false)
	n.host.Logf("hybrid source starting before failure")
	if n.panicInRun {
		panic("boom in SourceNode.Run")
	}
	return errors.New("fatal source startup failure")
}

func (n *failingHybridSourceNode) OnInput(context.Context, string, Value, InletState, Emitter) error {
	n.inputCount.Add(1)
	return nil
}

func (n *failingHybridSourceNode) Close() error {
	if n.inRun.Load() {
		n.closedWhileRun.Store(true)
	}
	n.closeCount.Add(1)
	return nil
}

type tickerTestSource struct{ noopNode }

func (tickerTestSource) Run(ctx context.Context, out Emitter) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_ = out.Emit(ctx, "out", BangValue())
		}
	}
}

func TestSourceFaultIsolationAndSingleThreadedDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name       string
		panicInRun bool
	}{
		{name: "source_panic", panicInRun: true},
		{name: "source_run_error", panicInRun: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat := registerTestMathNodes(t)
			var hybridInst *failingHybridSourceNode
			cat.MustRegister(NodeDescriptor{
				TypeDef: nodegraph.TypeDef{
					ID: nodegraph.MustParseTypeID("source/hybrid@1"),
					Inlets: []nodegraph.PortDef{
						{Name: "trigger", Type: nodegraph.TypeEvent},
					},
					Outlets: []nodegraph.PortDef{
						{Name: "out", Type: nodegraph.TypeNumber},
					},
				},
				Factory: func(init NodeInit) (Node, error) {
					hybridInst = &failingHybridSourceNode{
						host:       init.Host,
						panicInRun: tc.panicInRun,
					}
					return hybridInst, nil
				},
			})

			spec, err := nodegraph.ParseYAML([]byte(`
version: 1
name: source-fault-isolation
nodes:
  trig_src:
    type: source/manual@1
  hybrid:
    type: source/hybrid@1
  healthy_sink:
    type: surface/immediate-sink@1
  frame_sink:
    type: surface/frame-sink@1
edges:
  - from: trig_src.out
    to: hybrid.trigger
    kind: event
  - from: trig_src.out
    to: healthy_sink.in
  - from: hybrid.out
    to: frame_sink.in
`))
			if err != nil {
				t.Fatalf("ParseYAML: %v", err)
			}

			// Mutate an unsynchronized slice inside OnDiagnostic: under -race this
			// proves OnDiagnostic is strictly serialized on the coordinator goroutine.
			var diags []Diagnostic
			faultSeen := make(chan struct{})
			var faultClosed bool

			clk := NewManualClock(time.Time{})
			eng, err := NewEngine(spec, cat, EngineOptions{
				Clock: clk,
				OnDiagnostic: func(d Diagnostic) {
					diags = append(diags, d)
					if d.Level == DiagFault && !faultClosed {
						faultClosed = true
						close(faultSeen)
					}
				},
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- eng.Run(ctx) }()

			// Wait for the coordinator to process the source fault and synchronize.
			<-faultSeen
			if err := eng.Barrier(ctx); err != nil {
				t.Fatalf("Barrier: %v", err)
			}

			// 1. Source fault must have closed hybrid once (strictly after Run unwound) and marked it faulted.
			if hybridInst.closedWhileRun.Load() {
				t.Fatal("Close() raced with active SourceNode.Run")
			}
			if got := hybridInst.closeCount.Load(); got != 1 {
				t.Fatalf("closeCount after fault = %d, want 1", got)
			}
			if got := eng.Stats().FaultedNodes; got != 1 {
				t.Fatalf("FaultedNodes = %d, want 1", got)
			}

			// 2. Subsequent hot trigger deliveries to hybrid must be skipped, while healthy_sink keeps working.
			v7, _ := NumberValue(7)
			if err := eng.Inject(ctx, "trig_src", "out", v7); err != nil {
				t.Fatalf("Inject(7): %v", err)
			}
			if got := hybridInst.inputCount.Load(); got != 0 {
				t.Fatalf("faulted source received %d OnInput calls, want 0", got)
			}
			healthyNode, _ := eng.Node("healthy_sink")
			if vals, _, _ := healthyNode.(*collectorNode).snapshot(); !slices.Equal(vals, []float64{7}) {
				t.Fatalf("healthy_sink = %v, want [7]", vals)
			}

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Engine.Run exit: %v", err)
			}
			// Final shutdown must not double-close an already isolated source node.
			if got := hybridInst.closeCount.Load(); got != 1 {
				t.Fatalf("closeCount after shutdown = %d, want 1", got)
			}
			if len(diags) < 2 {
				t.Fatalf("expected both Logf info and DiagFault diagnostics, got %+v", diags)
			}
		})
	}

	// Verify StopAfterFirstRender (--once) does NOT hang when a downstream source faults
	// even while an upstream trigger timer keeps running.
	t.Run("auto_stop_when_upstream_timer_feeds_faulted_source", func(t *testing.T) {
		cat := registerTestMathNodes(t)
		cat.MustRegister(NodeDescriptor{
			TypeDef: nodegraph.TypeDef{
				ID: nodegraph.MustParseTypeID("source/tick@1"),
				Outlets: []nodegraph.PortDef{
					{Name: "out", Type: nodegraph.TypeEvent},
				},
			},
			Factory: func(NodeInit) (Node, error) { return tickerTestSource{}, nil },
		})
		cat.MustRegister(NodeDescriptor{
			TypeDef: nodegraph.TypeDef{
				ID: nodegraph.MustParseTypeID("source/dead-http@1"),
				Inlets: []nodegraph.PortDef{
					{Name: "trigger", Type: nodegraph.TypeEvent},
				},
				Outlets: []nodegraph.PortDef{
					{Name: "out", Type: nodegraph.TypeNumber},
				},
			},
			Factory: func(init NodeInit) (Node, error) {
				return &failingHybridSourceNode{
					host:       init.Host,
					panicInRun: true,
				}, nil
			},
		})

		spec, err := nodegraph.ParseYAML([]byte(`
version: 1
name: auto-stop-dead-branch
nodes:
  timer:
    type: source/tick@1
  dead:
    type: source/dead-http@1
  view:
    type: surface/frame-sink@1
edges:
  - from: timer.out
    to: dead.trigger
    kind: event
  - from: dead.out
    to: view.in
`))
		if err != nil {
			t.Fatalf("ParseYAML: %v", err)
		}

		eng, err := NewEngine(spec, cat, EngineOptions{
			StopAfterFirstRender: true,
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := eng.Run(ctx); err != nil {
			t.Fatalf("Engine.Run hung or failed: %v", err)
		}
		if eng.Stats().FaultedNodes != 1 {
			t.Fatalf("FaultedNodes = %d, want 1", eng.Stats().FaultedNodes)
		}
	})
}

type agentCoderTestNode struct {
	host  HostServices
	calls int
}

func (n *agentCoderTestNode) Close() error { return nil }

func (n *agentCoderTestNode) OnInput(ctx context.Context, inlet string, val Value, state InletState, out Emitter) error {
	n.calls++
	inStr, _ := val.StringVal()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://llm.example.com/v1/chat/completions", strings.NewReader(inStr))
	if err != nil {
		return err
	}
	resp, err := n.host.HTTPClient().Do(req)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	prevSVG := ""
	if prev, ok := state.Get("svg"); ok {
		prevSVG, _ = prev.StringVal()
	}
	return out.Emit(ctx, "svg", MustStringValue(fmt.Sprintf("%s|inlet=%s|prev=%s", string(body), inlet, prevSVG)))
}

type svgDocTestNode struct{}

func (svgDocTestNode) Close() error { return nil }

func (svgDocTestNode) OnInput(ctx context.Context, _ string, val Value, _ InletState, out Emitter) error {
	raw, _ := val.StringVal()
	normalized := "<svg>" + raw + "</svg>"
	if err := out.Emit(ctx, "svg", MustStringValue(normalized)); err != nil {
		return err
	}
	if !strings.Contains(raw, "inlet=repair") {
		return out.Emit(ctx, "error", MustStringValue("needs-repair"))
	}
	return nil
}

func TestAgentNamespaceColdInletFeedbackAndScopedHTTPClient(t *testing.T) {
	cat := NewCatalog()
	var coderInst *agentCoderTestNode

	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("agent/svg-coder@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "prompt", Type: nodegraph.TypeString},
				{Name: "svg", Type: nodegraph.TypeString},
				{Name: "repair", Type: nodegraph.TypeString},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "svg", Type: nodegraph.TypeString},
			},
			Capabilities: []nodegraph.CapabilityRule{
				{Kind: "net", RequireScope: true},
			},
		},
		InletHot: map[string]bool{
			"prompt": true,
			"svg":    false,
			"repair": true,
		},
		Factory: func(init NodeInit) (Node, error) {
			coderInst = &agentCoderTestNode{host: init.Host}
			return coderInst, nil
		},
	})
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("transform/svg-doc@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "svg", Type: nodegraph.TypeString, Required: true},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "svg", Type: nodegraph.TypeString},
				{Name: "error", Type: nodegraph.TypeString},
			},
		},
		Factory: func(NodeInit) (Node, error) { return svgDocTestNode{}, nil },
	})

	spec, err := nodegraph.ParseYAML([]byte(`
version: 1
name: svgpad-agent-loop
nodes:
  coder:
    type: agent/svg-coder@1
    capabilities: [net:llm.example.com]
  doc:
    type: transform/svg-doc@1
edges:
  - from: coder.svg
    to: doc.svg
  - from: doc.svg
    to: coder.svg
  - from: doc.error
    to: coder.repair
    kind: frame
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := NewManualClock(time.Unix(0, 0))
	var tapped []string
	eng, err := NewEngine(spec, cat, EngineOptions{
		Clock: clk,
		Policy: Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("net:llm.example.com")},
			HTTPTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("gen")),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
		Tap: TapConfig{
			WatchedNodes: map[string]string{"doc": "svg"},
		},
		OnTap: func(ev OutletTapEvent) {
			s, _ := ev.Value.StringVal()
			tapped = append(tapped, s)
		},
	})
	if err != nil {
		t.Fatalf("NewEngine with agent/* + cold-inlet feedback failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	// Wave 1: send prompt; doc emits normalized SVG into coder.svg (cold) and error onto frame edge.
	if err := eng.SendInput(ctx, "coder", "prompt", MustStringValue("draw")); err != nil {
		t.Fatalf("SendInput(prompt): %v", err)
	}
	if coderInst.calls != 1 {
		t.Fatalf("after wave 1: coder calls = %d, want 1 (cold svg inlet must not re-fire coder)", coderInst.calls)
	}
	if eng.Stats().ColdUpdates != 1 {
		t.Fatalf("ColdUpdates = %d, want 1", eng.Stats().ColdUpdates)
	}

	// Wave 2: advance 1 frame so doc.error -> coder.repair fires with latched cold svg state!
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	if coderInst.calls != 2 {
		t.Fatalf("after frame repair tick: coder calls = %d, want 2", coderInst.calls)
	}
	if len(tapped) != 2 || !strings.Contains(tapped[1], "prev=<svg>gen|inlet=prompt|prev=</svg>") {
		t.Fatalf("unexpected tapped doc.svg sequence: %v", tapped)
	}

	// Hot-inlet synchronous cycle (replacing frame edge with signal) must still be rejected!
	if _, err := eng.ApplyEdits(
		ctx,
		nodegraph.Disconnect(nodegraph.MustParsePortRef("doc.error"), nodegraph.MustParsePortRef("coder.repair"), "frame"),
		nodegraph.Connect(nodegraph.MustParsePortRef("doc.error"), nodegraph.MustParsePortRef("coder.repair"), "signal"),
	); !errors.Is(err, nodegraph.ErrCycleDetected) {
		t.Fatalf("hot-inlet signal cycle = %v, want ErrCycleDetected", err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Engine.Run: %v", err)
	}
}
