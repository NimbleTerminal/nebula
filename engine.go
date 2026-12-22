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
	"sync"
	"sync/atomic"
	"time"

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

const (
	defaultIngressBuffer   = 256
	defaultMaxStepsPerWave = 65536
	maxPendingAsyncDiags   = 4096
)

// Sentinel errors returned by Engine lifecycle operations.
var (
	ErrEngineAlreadyRun = errors.New("nebula: engine has already been run")
	ErrEngineStopped    = errors.New("nebula: engine is stopped")
	ErrWaveOverflow     = errors.New("nebula: signal evaluation wave exceeded step budget")
)

// DiagnosticLevel classifies runtime diagnostics.
type DiagnosticLevel string

const (
	DiagInfo  DiagnosticLevel = "info"
	DiagWarn  DiagnosticLevel = "warn"
	DiagError DiagnosticLevel = "error"
	DiagFault DiagnosticLevel = "fault"
)

// Diagnostic reports an isolated runtime log, edge coercion failure, node error,
// or unrecoverable node fault.
type Diagnostic struct {
	Time    time.Time
	Level   DiagnosticLevel
	NodeID  string
	Message string
	Err     error
}

// Stats snapshots live Engine execution counters.
type Stats struct {
	Frames         uint64
	Emitted        uint64
	Delivered      uint64
	ColdUpdates    uint64
	FrameCoalesced uint64
	SurfaceRenders uint64
	Reloads        uint64
	Errors         uint64
	FaultedNodes   uint64
}

// EngineOptions configures a Nebula Engine instance.
type EngineOptions struct {
	// Policy defines host capability grants and network safety bounds.
	// Zero value denies all capabilities (fail-closed).
	Policy Policy

	// Clock drives frame-synchronous delivery and surface rendering.
	// Nil defaults to a 60 Hz wall-clock TickerClock.
	Clock Clock

	// Backend optionally overrides BackendProfile() (for tests or specialized hosts).
	Backend *nodegraph.BackendProfile

	// Output receives synchronized output from surface and log nodes.
	// Nil defaults to io.Discard.
	Output io.Writer

	// IngressBuffer sets the channel capacity for asynchronous source emissions.
	IngressBuffer int

	// MaxStepsPerWave bounds synchronous signal/event deliveries in a single wave.
	MaxStepsPerWave int

	// StopAfterFirstRender stops Run cleanly once every reachable FrameBound
	// node in the graph has completed at least one frame render (or, if the
	// graph has no FrameBound nodes, once all SourceNodes exit).
	StopAfterFirstRender bool

	// OnDiagnostic receives structured runtime diagnostics.
	// Invoked synchronously on the Engine coordinator goroutine; callbacks may
	// mutate caller-owned state without locks and must not block on re-entrant
	// Engine.Inject, Engine.Barrier, or ManualClock.Advance calls.
	OnDiagnostic func(Diagnostic)

	// OnRender receives completed FrameRenderEvents from surface nodes.
	// Invoked synchronously on the Engine coordinator goroutine; callbacks must
	// not block on re-entrant Engine or ManualClock calls.
	OnRender func(FrameRenderEvent)

	// Tap optionally configures non-intrusive outlet inspection at startup.
	// May be updated dynamically at runtime via Engine.SetTap or Engine.ClearTap.
	Tap TapConfig

	// OnTap receives OutletTapEvents for outlets matching Tap (or SetTap).
	// Invoked synchronously on the Engine coordinator goroutine; callbacks must
	// not block on re-entrant Engine or ManualClock calls.
	OnTap func(OutletTapEvent)

	// TextureBridge optionally provides CPU<->GPU frame/texture conversions.
	// When nil and Policy grants "gpu", Engine automatically wires its GPURuntime.
	TextureBridge TextureBridge

	// GPURuntime optionally supplies an external GPURuntime; when nil, Engine
	// creates and owns a lazy GPURuntime configured with Policy.GPUBackend.
	GPURuntime *GPURuntime

	// NodeHost optionally overrides DefaultNodeHost() for compiling and
	// instantiating sandboxed WebAssembly (wasm/*) nodes.
	NodeHost NodeHost
}

type resolvedEdge struct {
	index         int
	from          nodegraph.PortRef
	to            nodegraph.PortRef
	fromType      nodegraph.DataType
	toType        nodegraph.DataType
	compatibility nodegraph.Compatibility
	coercion      nodegraph.CoercionKind
	kind          string
	toHot         bool
}

type frameSlot struct {
	present bool
	val     Value
}

type nodeRuntime struct {
	id           string
	desc         NodeDescriptor
	instance     Node
	sourceNode   SourceNode
	inputNode    InputNode
	frameNode    FrameNode
	outlets      map[string]nodegraph.DataType
	inlets       map[string]Value
	lastOutlets  map[string]Value
	sourceActive bool
	sourceCancel context.CancelFunc
	sourceDone   chan struct{}
	dirty        bool
	rendered     bool
	faulted      bool
	retired      bool
	closed       bool
}

func (nr *nodeRuntime) inletsSnapshot() InletState {
	cp := make(map[string]Value, len(nr.inlets))
	for k, v := range nr.inlets {
		cp[k] = v
	}
	return InletState{values: cp}
}

func (nr *nodeRuntime) closeOnce() error {
	if nr.closed || nr.instance == nil {
		return nil
	}
	nr.closed = true
	return nr.instance.Close()
}

type asyncEmission struct {
	nodeID string
	outlet string
	val    Value
	source *nodeRuntime
}

type injectReq struct {
	em      asyncEmission
	toInlet bool
	inlet   string
	resp    chan error
}

type signalDelivery struct {
	nodeID string
	inlet  string
	val    Value
}

type sourceExitEvent struct {
	nodeID   string
	source   *nodeRuntime
	err      error
	panicked bool
}

// Engine executes a validated nodegraph.Spec in Nebula's push-based,
// frame-synchronous runtime model.
type Engine struct {
	stateMu             sync.RWMutex
	spec                *nodegraph.Spec
	flatSpec            *nodegraph.Spec
	flatReport          *nodegraph.FlattenReport
	subgraphTapAliases  map[nodegraph.PortRef][]nodegraph.PortRef
	report              *nodegraph.ValidationReport
	cat                 *Catalog
	backend             *nodegraph.BackendProfile
	opts                EngineOptions
	clock               Clock
	output              io.Writer
	wasmHost            NodeHost
	gpuRuntime          *GPURuntime
	ownsGPU             bool
	nodes               map[string]*nodeRuntime
	topoOrder           []string
	edges               []resolvedEdge
	outgoingByOutlet    map[nodegraph.PortRef][]int
	frameMailbox        []frameSlot
	reachableFrameNodes map[string]bool
	activeSources       int

	ingressCh          chan asyncEmission
	injectCh           chan injectReq
	reloadCh           chan reloadReq
	barrierCh          chan chan struct{}
	sourceExitNotifyCh chan struct{}
	exitMu             sync.Mutex
	pendingExits       []sourceExitEvent
	diagNotifyCh       chan struct{}
	diagMu             sync.Mutex
	pendingDiags       []Diagnostic
	tapMu              sync.RWMutex
	tapCfg             TapConfig
	tapFn              func(OutletTapEvent)
	tapActive          atomic.Bool
	tapSeq             atomic.Uint64
	tapLastSent        map[nodegraph.PortRef]time.Time
	tapReplayNotifyCh  chan struct{}
	stopCh             chan struct{}
	stopOnce           sync.Once
	doneCh             chan struct{} // closed once all nodes have been released
	started            atomic.Bool

	framesCount         atomic.Uint64
	emittedCount        atomic.Uint64
	deliveredCount      atomic.Uint64
	coldUpdatesCount    atomic.Uint64
	frameCoalescedCount atomic.Uint64
	surfaceRendersCount atomic.Uint64
	reloadsCount        atomic.Uint64
	errorsCount         atomic.Uint64
	faultedNodesCount   atomic.Uint64
}

// NewEngine validates spec against cat and BackendProfile(), enforces fail-closed
// host capability grants in opts.Policy, and constructs all native node instances.
func NewEngine(spec *nodegraph.Spec, cat *Catalog, opts EngineOptions) (*Engine, error) {
	if spec == nil {
		return nil, fmt.Errorf("%w: nil spec", nodegraph.ErrInvalidSpec)
	}
	if cat == nil {
		return nil, fmt.Errorf("%w: nil catalog", nodegraph.ErrInvalidSpec)
	}

	backend := opts.Backend
	if backend == nil {
		backend = cat.BackendProfile()
	}
	canonSpec := spec.Canonicalize()
	baseReg := cat.BaseRegistry()
	flatSpec, flatReport, err := nodegraph.Flatten(canonSpec, baseReg, cat.Library(), nodegraph.FlattenOptions{
		Backend: backend,
	})
	if err != nil {
		return nil, err
	}
	report, err := nodegraph.Validate(flatSpec, baseReg, nodegraph.ValidateOptions{Backend: backend})
	if err != nil {
		return nil, err
	}

	if err := VerifySpecCapabilities(canonSpec, opts.Policy); err != nil {
		return nil, err
	}
	if err := VerifySpecCapabilities(flatSpec, opts.Policy); err != nil {
		return nil, err
	}

	clk := opts.Clock
	if clk == nil {
		tc, err := NewTickerClock(DefaultFPS)
		if err != nil {
			return nil, err
		}
		clk = tc
	}
	if opts.IngressBuffer <= 0 {
		opts.IngressBuffer = defaultIngressBuffer
	}
	if opts.MaxStepsPerWave <= 0 {
		opts.MaxStepsPerWave = defaultMaxStepsPerWave
	}

	outWriter := io.Discard
	if opts.Output != nil {
		outWriter = wrapSyncWriter(opts.Output)
	}

	wasmHost := opts.NodeHost
	if wasmHost == nil {
		wasmHost = DefaultNodeHost()
	}

	gpuRT := opts.GPURuntime
	ownsGPU := false
	if gpuRT == nil {
		gpuRT = NewGPURuntime(opts.Policy.GPUBackend)
		ownsGPU = true
	}
	if opts.TextureBridge == nil && opts.Policy.Allows(nodegraph.Capability{Kind: "gpu"}) {
		opts.TextureBridge = gpuRT
	}

	eng := &Engine{
		spec:               canonSpec,
		flatSpec:           flatSpec,
		flatReport:         flatReport,
		subgraphTapAliases: buildSubgraphTapAliases(canonSpec, flatReport),
		report:             report,
		cat:                cat,
		backend:            backend,
		opts:               opts,
		clock:              clk,
		output:             outWriter,
		wasmHost:           wasmHost,
		gpuRuntime:         gpuRT,
		ownsGPU:            ownsGPU,
		nodes:              make(map[string]*nodeRuntime, len(flatSpec.Nodes)),
		topoOrder:          append([]string(nil), report.TopologicalOrder...),
		ingressCh:          make(chan asyncEmission, opts.IngressBuffer),
		injectCh:           make(chan injectReq),
		reloadCh:           make(chan reloadReq),
		barrierCh:          make(chan chan struct{}),
		sourceExitNotifyCh: make(chan struct{}, 1),
		diagNotifyCh:       make(chan struct{}, 1),
		tapReplayNotifyCh:  make(chan struct{}, 1),
		stopCh:             make(chan struct{}),
		doneCh:             make(chan struct{}),
	}
	if opts.OnTap != nil && !opts.Tap.isEmpty() {
		eng.SetTap(opts.Tap, opts.OnTap)
	}

	var constructed []*nodeRuntime
	cleanupConstructed := func() {
		for i := len(constructed) - 1; i >= 0; i-- {
			_ = constructed[i].closeOnce()
		}
		_ = eng.closeGPU()
	}

	for _, id := range eng.topoOrder {
		nr, err := eng.constructNodeRuntime(id, flatSpec.Nodes[id])
		if err != nil {
			cleanupConstructed()
			return nil, err
		}
		eng.nodes[id] = nr
		constructed = append(constructed, nr)
	}

	eng.edges, eng.outgoingByOutlet, eng.reachableFrameNodes = buildEdgeTables(report, eng.nodes)
	eng.frameMailbox = make([]frameSlot, len(eng.edges))

	return eng, nil
}

func (e *Engine) constructNodeRuntime(id string, ns nodegraph.NodeSpec) (*nodeRuntime, error) {
	desc, ok := e.cat.Lookup(ns.Type)
	if !ok {
		return nil, fmt.Errorf("node %q: %w: %s", id, nodegraph.ErrUnknownNodeType, ns.Type)
	}

	mergedParams := materializeDefaults(desc.TypeDef, ns.Params)
	host := &nodeHost{
		eng:     e,
		nodeID:  id,
		fetcher: newScopedHTTPFetcher(id, ns.Capabilities, e.opts.Policy),
		fs:      newScopedFileHost(id, ns.Capabilities, e.opts.Policy),
		camera:  newScopedCameraHost(id, ns.Capabilities, e.opts.Policy),
		audio:   newScopedAudioHost(id, ns.Capabilities, e.opts.Policy),
		gpu:     newScopedGPUHost(id, ns.Capabilities, e.opts.Policy, e.gpuRuntime),
	}
	inst, err := desc.Factory(NodeInit{
		ID:           id,
		Type:         ns.Type,
		Params:       NewParams(mergedParams),
		Capabilities: append([]nodegraph.Capability(nil), ns.Capabilities...),
		Host:         host,
	})
	if err != nil {
		return nil, fmt.Errorf("node %q (%s): %w", id, ns.Type, err)
	}
	if inst == nil {
		return nil, fmt.Errorf("node %q (%s): constructor returned nil Node", id, ns.Type)
	}

	outlets := make(map[string]nodegraph.DataType, len(desc.TypeDef.Outlets))
	for _, od := range desc.TypeDef.Outlets {
		outlets[od.Name] = od.Type
	}

	nr := &nodeRuntime{
		id:          id,
		desc:        desc,
		instance:    inst,
		outlets:     outlets,
		inlets:      make(map[string]Value, len(desc.TypeDef.Inlets)),
		lastOutlets: make(map[string]Value, len(desc.TypeDef.Outlets)),
	}
	if s, ok := inst.(SourceNode); ok {
		nr.sourceNode = s
	}
	if in, ok := inst.(InputNode); ok {
		nr.inputNode = in
	}
	if fn, ok := inst.(FrameNode); ok {
		nr.frameNode = fn
	}
	if desc.FrameBound && nr.frameNode == nil {
		_ = nr.closeOnce()
		return nil, fmt.Errorf("node %q (%s): FrameBound node does not implement FrameNode", id, ns.Type)
	}
	return nr, nil
}

func buildEdgeTables(
	report *nodegraph.ValidationReport,
	nodes map[string]*nodeRuntime,
) ([]resolvedEdge, map[nodegraph.PortRef][]int, map[string]bool) {
	edges := make([]resolvedEdge, len(report.Edges))
	outgoing := make(map[nodegraph.PortRef][]int)
	reachableFrameNodes := make(map[string]bool)
	for i, er := range report.Edges {
		targetNode := nodes[er.Edge.To.Node]
		re := resolvedEdge{
			index:         i,
			from:          er.Edge.From,
			to:            er.Edge.To,
			fromType:      er.OutletType,
			toType:        er.InletType,
			compatibility: er.Compatibility,
			coercion:      er.Coercion,
			kind:          er.EffectiveKind,
			toHot:         targetNode.desc.IsInletHot(er.Edge.To.Port),
		}
		edges[i] = re
		outgoing[re.from] = append(outgoing[re.from], i)
		if targetNode.desc.FrameBound && re.toHot {
			reachableFrameNodes[targetNode.id] = true
		}
	}
	return edges, outgoing, reachableFrameNodes
}

func materializeDefaults(td nodegraph.TypeDef, raw map[string]any) map[string]any {
	out := make(map[string]any, len(td.Params)+len(raw))
	for _, pd := range td.Params {
		if pd.Default != nil {
			out[pd.Name] = pd.Default
		}
	}
	for k, v := range raw {
		out[k] = v
	}
	return out
}

// Node returns the instantiated runtime Node for id, if present.
func (e *Engine) Node(id string) (Node, bool) {
	e.stateMu.RLock()
	nr, ok := e.nodes[id]
	e.stateMu.RUnlock()
	if !ok {
		return nil, false
	}
	return nr.instance, true
}

// Stats returns an atomic snapshot of live execution counters.
func (e *Engine) Stats() Stats {
	return Stats{
		Frames:         e.framesCount.Load(),
		Emitted:        e.emittedCount.Load(),
		Delivered:      e.deliveredCount.Load(),
		ColdUpdates:    e.coldUpdatesCount.Load(),
		FrameCoalesced: e.frameCoalescedCount.Load(),
		SurfaceRenders: e.surfaceRendersCount.Load(),
		Reloads:        e.reloadsCount.Load(),
		Errors:         e.errorsCount.Load(),
		FaultedNodes:   e.faultedNodesCount.Load(),
	}
}

// GPUStats returns a snapshot of the Engine's GPURuntime adapter, residency,
// pass, upload, and download telemetry counters.
func (e *Engine) GPUStats() GPUStats {
	if e.gpuRuntime == nil {
		return GPUStats{}
	}
	return e.gpuRuntime.Stats()
}

func (e *Engine) closeGPU() error {
	if !e.ownsGPU || e.gpuRuntime == nil {
		return nil
	}
	return e.gpuRuntime.Close()
}

// Stop requests graceful deterministic shutdown of a running Engine. It does
// not wait for shutdown, and does not release the nodes of an Engine that was
// never run; use Close for that.
func (e *Engine) Stop() {
	e.stopOnce.Do(func() {
		close(e.stopCh)
	})
}

// Close stops the Engine and returns once all of its nodes have been released.
// Callers that construct an Engine but may not reach Run must call Close to
// avoid leaking node resources. If the Engine was never run, Close closes its
// nodes itself, returns the first close error, and any later Run returns
// ErrEngineAlreadyRun; otherwise it waits for Run, which reports close errors.
//
// Close is idempotent and safe for concurrent use, but must not be called from
// a node or an Engine callback, since those run while Run is still in progress.
func (e *Engine) Close() error {
	e.Stop()
	if !e.started.CompareAndSwap(false, true) {
		<-e.doneCh
		return nil
	}
	defer close(e.doneCh)
	return e.releaseNodes()
}

// releaseNodes closes all nodes in reverse topological order, then the owned
// GPURuntime, returning the first error.
func (e *Engine) releaseNodes() error {
	var firstErr error
	for i := len(e.topoOrder) - 1; i >= 0; i-- {
		if err := e.nodes[e.topoOrder[i]].closeOnce(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := e.closeGPU(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// Inject synchronously emits val from (nodeID, outlet) into the running Engine
// and waits until the resulting immediate signal/event wave finishes.
func (e *Engine) Inject(ctx context.Context, nodeID, outlet string, val Value) error {
	resp := make(chan error, 1)
	req := injectReq{
		em:   asyncEmission{nodeID: nodeID, outlet: outlet, val: val},
		resp: resp,
	}
	select {
	case e.injectCh <- req:
	case <-e.stopCh:
		return ErrEngineStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-resp:
		return err
	case <-e.stopCh:
		return ErrEngineStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SendInput delivers val directly to a named inlet on nodeID on the coordinator
// goroutine (for example, pulsing a source node's "trigger" event inlet during
// interactive studio sessions).
func (e *Engine) SendInput(ctx context.Context, nodeID, inlet string, val Value) error {
	resp := make(chan error, 1)
	req := injectReq{
		em:      asyncEmission{nodeID: nodeID, val: val},
		toInlet: true,
		inlet:   inlet,
		resp:    resp,
	}
	select {
	case e.injectCh <- req:
	case <-e.stopCh:
		return ErrEngineStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-resp:
		return err
	case <-e.stopCh:
		return ErrEngineStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Barrier waits until all asynchronous emissions currently queued on the Engine
// have been processed by the coordinator loop.
func (e *Engine) Barrier(ctx context.Context) error {
	ack := make(chan struct{})
	select {
	case e.barrierCh <- ack:
	case <-e.stopCh:
		return ErrEngineStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-e.stopCh:
		return ErrEngineStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run starts the frame clock and all SourceNodes, drives message routing and
// frame rendering until ctx is canceled or Stop() is called, and closes all
// nodes deterministically before returning.
func (e *Engine) Run(ctx context.Context) error {
	if !e.started.CompareAndSwap(false, true) {
		return ErrEngineAlreadyRun
	}
	defer close(e.doneCh)
	defer e.Stop()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	go func() {
		select {
		case <-e.stopCh:
			cancelRun()
		case <-runCtx.Done():
		}
	}()

	tickCh := e.clock.Start(runCtx)

	var sourceWG sync.WaitGroup
	for _, id := range e.topoOrder {
		e.startSourceNode(runCtx, e.nodes[id], &sourceWG)
	}

loop:
	for {
		if e.shouldAutoStop(e.activeSources == 0) {
			break loop
		}

		select {
		case <-runCtx.Done():
			break loop

		case <-e.sourceExitNotifyCh:
			e.drainPendingAsync(runCtx)

		case <-e.diagNotifyCh:
			e.flushAsyncDiags()

		case <-e.tapReplayNotifyCh:
			e.replayTappedOutlets(runCtx)
			e.flushAsyncDiags()

		case req := <-e.injectCh:
			err := e.handleInject(runCtx, req)
			e.flushAsyncDiags()
			req.resp <- err

		case req := <-e.reloadCh:
			rep, err := e.handleReloadReq(runCtx, req, &sourceWG)
			e.flushAsyncDiags()
			req.resp <- reloadResp{report: rep, err: err}

		case em := <-e.ingressCh:
			_ = e.processEmissionWave(runCtx, em)
			e.flushAsyncDiags()

		case ack := <-e.barrierCh:
			e.drainPendingAsync(runCtx)
			close(ack)

		case tick, ok := <-tickCh:
			if !ok {
				break loop
			}
			e.drainPendingAsync(runCtx)
			e.processFrameTick(runCtx, tick)
			e.flushAsyncDiags()
		}
	}

	cancelRun()
	e.Stop()
	sourceWG.Wait()
	e.drainExitsAndDiags()

	return e.releaseNodes()
}

func (e *Engine) startSourceNode(runCtx context.Context, nr *nodeRuntime, sourceWG *sync.WaitGroup) {
	if nr == nil || nr.sourceNode == nil || nr.faulted {
		return
	}
	nodeCtx, nodeCancel := context.WithCancel(runCtx)
	nr.sourceActive = true
	nr.sourceCancel = nodeCancel
	nr.sourceDone = make(chan struct{})
	e.activeSources++
	sourceWG.Add(1)
	em := &asyncEmitter{eng: e, nr: nr, doneCh: nodeCtx.Done()}
	go func(n *nodeRuntime, ctx context.Context, emitter Emitter) {
		defer sourceWG.Done()
		e.runSourceSupervised(ctx, n, emitter)
	}(nr, nodeCtx, em)
}

func buildSubgraphTapAliases(
	authoring *nodegraph.Spec,
	flatReport *nodegraph.FlattenReport,
) map[nodegraph.PortRef][]nodegraph.PortRef {
	if authoring == nil || flatReport == nil || len(flatReport.OutletSources) == 0 {
		return nil
	}
	aliases := make(map[nodegraph.PortRef][]nodegraph.PortRef)
	for outerRef, concreteSrc := range flatReport.OutletSources {
		if _, isTopLevel := authoring.Nodes[outerRef.Node]; !isTopLevel {
			continue
		}
		aliases[concreteSrc] = append(aliases[concreteSrc], outerRef)
	}
	if len(aliases) == 0 {
		return nil
	}
	for k, list := range aliases {
		slices.SortFunc(list, nodegraph.ComparePortRef)
		aliases[k] = slices.Compact(list)
	}
	return aliases
}

func (e *Engine) handleInject(ctx context.Context, req injectReq) error {
	em := req.em
	if req.toInlet {
		if !em.val.Valid() {
			return fmt.Errorf("node %q inlet %q: %w", em.nodeID, req.inlet, ErrInvalidValue)
		}
		targets := []nodegraph.PortRef{{Node: em.nodeID, Port: req.inlet}}
		if _, isConcrete := e.nodes[em.nodeID]; !isConcrete {
			if outerSpec, isGraphNode := e.spec.Nodes[em.nodeID]; isGraphNode && outerSpec.Type.Namespace == nodegraph.NamespaceGraph {
				mapped, hasPort := e.flatReport.InletTargets[nodegraph.PortRef{Node: em.nodeID, Port: req.inlet}]
				if !hasPort || len(mapped) == 0 {
					return fmt.Errorf("node %q: %w: inlet %q", em.nodeID, nodegraph.ErrUnknownPort, req.inlet)
				}
				targets = mapped
			} else {
				return fmt.Errorf("%w: %q", nodegraph.ErrUnknownNode, em.nodeID)
			}
		}
		valType := em.val.Type()
		var signalQueue []signalDelivery
		for _, target := range targets {
			nr, ok := e.nodes[target.Node]
			if !ok {
				return fmt.Errorf("%w: %q", nodegraph.ErrUnknownNode, target.Node)
			}
			inDef, hasIn := nr.desc.TypeDef.Inlet(target.Port)
			if !hasIn {
				return fmt.Errorf("node %q: %w: inlet %q", target.Node, nodegraph.ErrUnknownPort, target.Port)
			}
			compat, coerce, err := nodegraph.CheckCompatibility(valType, inDef.Type)
			if err != nil || compat == nodegraph.CompatIncompatible {
				return fmt.Errorf("node %q inlet %q: %w", target.Node, target.Port, nodegraph.ErrTypeMismatch)
			}
			coerced, err := CoerceValue(em.val, valType, inDef.Type, compat, coerce, e.opts.TextureBridge)
			if err != nil {
				return err
			}
			e.deliverToTarget(nr, target.Port, nr.desc.IsInletHot(target.Port), coerced, &signalQueue)
		}
		return e.drainSignalWave(ctx, &signalQueue)
	}

	nr, ok := e.nodes[em.nodeID]
	if !ok {
		if outerSpec, isGraphNode := e.spec.Nodes[em.nodeID]; isGraphNode && outerSpec.Type.Namespace == nodegraph.NamespaceGraph {
			srcRef, hasOut := e.flatReport.OutletSources[nodegraph.PortRef{Node: em.nodeID, Port: em.outlet}]
			if !hasOut {
				return fmt.Errorf("node %q: %w: outlet %q", em.nodeID, nodegraph.ErrUnknownPort, em.outlet)
			}
			em.nodeID = srcRef.Node
			em.outlet = srcRef.Port
			nr, ok = e.nodes[em.nodeID]
		}
		if !ok {
			return fmt.Errorf("%w: %q", nodegraph.ErrUnknownNode, em.nodeID)
		}
	}
	if err := validateOutletEmission(nr, em.outlet, em.val); err != nil {
		return err
	}
	return e.processEmissionWave(ctx, em)
}

func (e *Engine) shouldAutoStop(sourcesExited bool) bool {
	if !e.opts.StopAfterFirstRender {
		return false
	}
	if len(e.reachableFrameNodes) > 0 {
		allSettled := true
		var liveReachable map[string]bool
		for id := range e.reachableFrameNodes {
			nr := e.nodes[id]
			if nr == nil || nr.rendered || nr.faulted {
				continue
			}
			if e.hasPendingFrameWork() {
				allSettled = false
				break
			}
			if liveReachable == nil {
				liveReachable = e.computeLiveSourceReachability()
			}
			if liveReachable[id] {
				allSettled = false
				break
			}
		}
		if allSettled {
			return true
		}
		if sourcesExited && !e.hasPendingFrameWork() {
			return true
		}
		return false
	}
	return sourcesExited
}

func (e *Engine) computeLiveSourceReachability() map[string]bool {
	visited := make(map[string]bool, len(e.nodes))
	var queue []string
	for _, id := range e.topoOrder {
		nr := e.nodes[id]
		if nr != nil && nr.sourceActive && !nr.faulted {
			visited[id] = true
			queue = append(queue, id)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, re := range e.edges {
			if re.from.Node != cur {
				continue
			}
			next := e.nodes[re.to.Node]
			if next == nil || next.faulted || visited[next.id] {
				continue
			}
			visited[next.id] = true
			queue = append(queue, next.id)
		}
	}
	return visited
}

func (e *Engine) hasPendingFrameWork() bool {
	if len(e.ingressCh) > 0 || e.hasPendingSourceExits() {
		return true
	}
	for i := range e.frameMailbox {
		if e.frameMailbox[i].present {
			return true
		}
	}
	for _, id := range e.topoOrder {
		if e.nodes[id].dirty {
			return true
		}
	}
	return false
}

func (e *Engine) drainPendingAsync(ctx context.Context) {
	for {
		progressed := false
		for {
			select {
			case em := <-e.ingressCh:
				_ = e.processEmissionWave(ctx, em)
				progressed = true
			default:
				goto drainedIngress
			}
		}
	drainedIngress:
		select {
		case <-e.tapReplayNotifyCh:
			e.replayTappedOutlets(ctx)
			progressed = true
		default:
		}
		if e.flushSourceExits() {
			progressed = true
		}
		e.flushAsyncDiags()
		if !progressed {
			return
		}
	}
}

func (e *Engine) drainExitsAndDiags() {
	e.flushSourceExits()
	e.flushAsyncDiags()
}

func (e *Engine) enqueueSourceExit(ev sourceExitEvent) {
	e.exitMu.Lock()
	e.pendingExits = append(e.pendingExits, ev)
	e.exitMu.Unlock()
	select {
	case e.sourceExitNotifyCh <- struct{}{}:
	default:
	}
}

func (e *Engine) hasPendingSourceExits() bool {
	e.exitMu.Lock()
	n := len(e.pendingExits)
	e.exitMu.Unlock()
	return n > 0
}

func (e *Engine) flushSourceExits() bool {
	e.exitMu.Lock()
	if len(e.pendingExits) == 0 {
		e.exitMu.Unlock()
		return false
	}
	batch := e.pendingExits
	e.pendingExits = nil
	e.exitMu.Unlock()

	for _, ev := range batch {
		e.handleSourceExit(ev)
	}
	return true
}

func (e *Engine) handleSourceExit(ev sourceExitEvent) {
	src := ev.source
	if src == nil {
		return
	}
	if src.sourceActive {
		src.sourceActive = false
		e.activeSources--
	}
	if src.retired || e.nodes[ev.nodeID] != src {
		if ev.panicked {
			e.errorsCount.Add(1)
			e.emitDiagnostic(DiagFault, ev.nodeID, "retired source fatal fault during shutdown", ev.err)
		}
		return
	}
	if ev.err == nil || errors.Is(ev.err, context.Canceled) || errors.Is(ev.err, ErrEngineStopped) {
		return
	}
	if src.faulted {
		return
	}
	src.faulted = true
	closeErr := src.closeOnce()
	e.faultsCounterAdd()

	msg := "source exited with error; node isolated"
	if ev.panicked || errors.Is(ev.err, ErrFatalNode) {
		msg = "source fatal fault; node isolated"
	}
	e.emitDiagnostic(DiagFault, src.id, msg, ev.err)
	if closeErr != nil {
		e.errorsCount.Add(1)
		e.emitDiagnostic(DiagError, src.id, "Close failed during source isolation", closeErr)
	}
}

func (e *Engine) runSourceSupervised(ctx context.Context, nr *nodeRuntime, out Emitter) {
	var (
		exitErr  error
		panicked bool
	)
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			exitErr = fmt.Errorf("%w: source panic: %v", ErrFatalNode, r)
		}
		e.enqueueSourceExit(sourceExitEvent{
			nodeID:   nr.id,
			source:   nr,
			err:      exitErr,
			panicked: panicked,
		})
		close(nr.sourceDone)
	}()
	exitErr = nr.sourceNode.Run(ctx, out)
}

func (e *Engine) processEmissionWave(ctx context.Context, root asyncEmission) error {
	if root.source != nil && (root.source.retired || e.nodes[root.nodeID] != root.source) {
		return nil
	}
	var signalQueue []signalDelivery
	e.routeEmission(ctx, root, &signalQueue)
	return e.drainSignalWave(ctx, &signalQueue)
}

func (e *Engine) routeEmission(ctx context.Context, em asyncEmission, signalQueue *[]signalDelivery) {
	e.emittedCount.Add(1)
	if srcNR := e.nodes[em.nodeID]; srcNR != nil {
		srcNR.lastOutlets[em.outlet] = em.val
	}
	if e.tapActive.Load() {
		e.maybeEmitTap(ctx, em.nodeID, em.outlet, em.val, false)
	}
	edgeIndices := e.outgoingByOutlet[nodegraph.PortRef{Node: em.nodeID, Port: em.outlet}]
	for _, idx := range edgeIndices {
		re := e.edges[idx]
		target := e.nodes[re.to.Node]
		if target == nil || target.faulted {
			continue
		}

		coerced, err := CoerceValue(
			em.val,
			re.fromType,
			re.toType,
			re.compatibility,
			re.coercion,
			e.opts.TextureBridge,
		)
		if err != nil {
			e.errorsCount.Add(1)
			e.emitDiagnostic(
				DiagError,
				em.nodeID,
				fmt.Sprintf("edge %s -> %s coercion failed", re.from, re.to),
				err,
			)
			continue
		}

		if re.kind == EdgeKindFrame {
			if e.frameMailbox[idx].present {
				e.frameCoalescedCount.Add(1)
			}
			e.frameMailbox[idx] = frameSlot{present: true, val: coerced}
			continue
		}

		e.deliverToTarget(target, re.to.Port, re.toHot, coerced, signalQueue)
	}
}

func (e *Engine) deliverToTarget(
	target *nodeRuntime,
	inlet string,
	isHot bool,
	val Value,
	signalQueue *[]signalDelivery,
) {
	if target.faulted {
		return
	}
	if !isHot {
		target.inlets[inlet] = val
		e.coldUpdatesCount.Add(1)
		return
	}

	if target.desc.FrameBound {
		if target.dirty {
			e.frameCoalescedCount.Add(1)
		}
		target.inlets[inlet] = val
		target.dirty = true
		return
	}

	*signalQueue = append(*signalQueue, signalDelivery{
		nodeID: target.id,
		inlet:  inlet,
		val:    val,
	})
}

func (e *Engine) drainSignalWave(ctx context.Context, signalQueue *[]signalDelivery) error {
	steps := 0
	for len(*signalQueue) > 0 {
		if steps >= e.opts.MaxStepsPerWave {
			e.errorsCount.Add(1)
			e.emitDiagnostic(DiagError, "", "signal wave step limit exceeded", ErrWaveOverflow)
			*signalQueue = nil
			return ErrWaveOverflow
		}
		steps++
		item := (*signalQueue)[0]
		*signalQueue = (*signalQueue)[1:]

		target := e.nodes[item.nodeID]
		if target == nil || target.faulted {
			continue
		}
		target.inlets[item.inlet] = item.val
		e.deliveredCount.Add(1)

		if target.inputNode == nil {
			continue
		}
		le := &loopEmitter{nr: target}
		err := e.invokeInputSafe(ctx, target, item.inlet, item.val, le)
		if err != nil {
			e.handleNodeError(target, "OnInput", err)
			continue
		}
		for _, outEm := range le.emitted {
			e.routeEmission(ctx, outEm, signalQueue)
		}
	}
	return nil
}

func (e *Engine) processFrameTick(ctx context.Context, tick FrameTick) {
	var signalQueue []signalDelivery

	// 1. Flush latched "frame" edges in canonical order.
	for i := range e.edges {
		if !e.frameMailbox[i].present {
			continue
		}
		val := e.frameMailbox[i].val
		e.frameMailbox[i] = frameSlot{}

		re := e.edges[i]
		target := e.nodes[re.to.Node]
		if target == nil || target.faulted {
			continue
		}
		e.deliverToTarget(target, re.to.Port, re.toHot, val, &signalQueue)
	}

	// 2. Drain any non-FrameBound transforms triggered by frame edges so their
	// outputs reach downstream FrameBound surfaces on this same frame tick.
	_ = e.drainSignalWave(ctx, &signalQueue)

	// 3. Evaluate dirty FrameBound nodes in deterministic topological order.
	for _, id := range e.topoOrder {
		nr := e.nodes[id]
		if !nr.desc.FrameBound || !nr.dirty || nr.faulted {
			continue
		}
		nr.dirty = false
		e.deliveredCount.Add(1)

		le := &loopEmitter{nr: nr}
		err := e.invokeFrameSafe(ctx, nr, tick, le)
		if err != nil {
			e.handleNodeError(nr, "OnFrame", err)
			continue
		}
		nr.rendered = true
		for _, outEm := range le.emitted {
			e.routeEmission(ctx, outEm, &signalQueue)
		}
		_ = e.drainSignalWave(ctx, &signalQueue)
	}

	e.framesCount.Add(1)
}

func (e *Engine) invokeInputSafe(ctx context.Context, nr *nodeRuntime, inlet string, val Value, out Emitter) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: panic: %v", ErrFatalNode, r)
		}
	}()
	return nr.inputNode.OnInput(ctx, inlet, val, nr.inletsSnapshot(), out)
}

func (e *Engine) invokeFrameSafe(ctx context.Context, nr *nodeRuntime, tick FrameTick, out Emitter) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: panic: %v", ErrFatalNode, r)
		}
	}()
	return nr.frameNode.OnFrame(ctx, tick, nr.inletsSnapshot(), out)
}

func (e *Engine) handleNodeError(nr *nodeRuntime, stage string, err error) {
	if errors.Is(err, ErrFatalNode) {
		nr.faulted = true
		_ = nr.closeOnce()
		e.faultsCounterAdd()
		e.emitDiagnostic(DiagFault, nr.id, stage+" fatal fault; node isolated", err)
		return
	}
	e.errorsCount.Add(1)
	e.emitDiagnostic(DiagError, nr.id, stage+" error", err)
}

func (e *Engine) faultsCounterAdd() {
	e.errorsCount.Add(1)
	e.faultedNodesCount.Add(1)
}

func (e *Engine) emitDiagnostic(level DiagnosticLevel, nodeID, msg string, err error) {
	if e.opts.OnDiagnostic == nil {
		return
	}
	e.opts.OnDiagnostic(Diagnostic{
		Time:    time.Now(),
		Level:   level,
		NodeID:  nodeID,
		Message: msg,
		Err:     err,
	})
}

func validateOutletEmission(nr *nodeRuntime, outlet string, val Value) error {
	declared, ok := nr.outlets[outlet]
	if !ok {
		return fmt.Errorf("node %q: %w: outlet %q", nr.id, nodegraph.ErrUnknownPort, outlet)
	}
	if !val.Valid() {
		return fmt.Errorf("node %q outlet %q: %w", nr.id, outlet, ErrInvalidValue)
	}
	if !matchesDeclaredOutlet(val.Type(), declared) {
		return fmt.Errorf("node %q outlet %q: %w: emitted %q, declared %q",
			nr.id, outlet, ErrInvalidValue, val.Type(), declared)
	}
	return nil
}

type loopEmitter struct {
	nr      *nodeRuntime
	emitted []asyncEmission
}

func (l *loopEmitter) Emit(_ context.Context, outlet string, val Value) error {
	if err := validateOutletEmission(l.nr, outlet, val); err != nil {
		return err
	}
	l.emitted = append(l.emitted, asyncEmission{
		nodeID: l.nr.id,
		outlet: outlet,
		val:    val,
	})
	return nil
}

type asyncEmitter struct {
	eng    *Engine
	nr     *nodeRuntime
	doneCh <-chan struct{}
}

func (a *asyncEmitter) Emit(ctx context.Context, outlet string, val Value) error {
	if err := validateOutletEmission(a.nr, outlet, val); err != nil {
		return err
	}
	msg := asyncEmission{
		nodeID: a.nr.id,
		outlet: outlet,
		val:    val,
		source: a.nr,
	}
	select {
	case a.eng.ingressCh <- msg:
		return nil
	case <-a.doneCh:
		return context.Canceled
	case <-a.eng.stopCh:
		return ErrEngineStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

type nodeHost struct {
	eng     *Engine
	nodeID  string
	fetcher *scopedHTTPFetcher
	fs      *scopedFileHost
	camera  *scopedCameraHost
	audio   *scopedAudioHost
	gpu     *scopedGPUHost
}

func (h *nodeHost) FetchHTTP(ctx context.Context, method, rawURL string) (HTTPResponse, error) {
	return h.fetcher.Fetch(ctx, method, rawURL)
}

func (h *nodeHost) HTTPClient() *http.Client {
	return h.fetcher.HTTPClient()
}

func (h *nodeHost) FS() FileHost {
	return h.fs
}

func (h *nodeHost) Camera() CameraHost {
	return h.camera
}

func (h *nodeHost) Audio() AudioHost {
	return h.audio
}

func (h *nodeHost) GPU() GPUHost {
	return h.gpu
}

func (h *nodeHost) Output() io.Writer {
	return h.eng.output
}

func (h *nodeHost) NotifyRender(ev FrameRenderEvent) {
	ev.NodeID = h.nodeID
	h.eng.surfaceRendersCount.Add(1)
	if h.eng.opts.OnRender != nil {
		h.eng.opts.OnRender(ev)
	}
}

func (e *Engine) enqueueAsyncDiagnostic(level DiagnosticLevel, nodeID, msg string, err error) {
	if e.opts.OnDiagnostic == nil {
		return
	}
	d := Diagnostic{
		Time:    time.Now(),
		Level:   level,
		NodeID:  nodeID,
		Message: msg,
		Err:     err,
	}
	e.diagMu.Lock()
	if len(e.pendingDiags) < maxPendingAsyncDiags {
		e.pendingDiags = append(e.pendingDiags, d)
	}
	e.diagMu.Unlock()
	select {
	case e.diagNotifyCh <- struct{}{}:
	default:
	}
}

func (e *Engine) flushAsyncDiags() {
	e.diagMu.Lock()
	if len(e.pendingDiags) == 0 {
		e.diagMu.Unlock()
		return
	}
	batch := e.pendingDiags
	e.pendingDiags = nil
	e.diagMu.Unlock()

	if e.opts.OnDiagnostic == nil {
		return
	}
	for _, d := range batch {
		e.opts.OnDiagnostic(d)
	}
}

func (h *nodeHost) Logf(format string, args ...any) {
	h.eng.enqueueAsyncDiagnostic(DiagInfo, h.nodeID, fmt.Sprintf(format, args...), nil)
}

func (h *nodeHost) LogLevel(level DiagnosticLevel, msg string) {
	h.eng.enqueueAsyncDiagnostic(level, h.nodeID, msg, nil)
}

func (h *nodeHost) NodeHost() NodeHost {
	return h.eng.wasmHost
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type fdSyncWriter struct {
	syncWriter
	fd uintptr
}

func (f *fdSyncWriter) Fd() uintptr { return f.fd }

func wrapSyncWriter(w io.Writer) io.Writer {
	if fw, ok := w.(interface{ Fd() uintptr }); ok {
		return &fdSyncWriter{
			syncWriter: syncWriter{w: w},
			fd:         fw.Fd(),
		}
	}
	return &syncWriter{w: w}
}
