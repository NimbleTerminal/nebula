// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"fmt"
	"sync"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// ReloadReport summarizes a completed live graph hot reload on an Engine.
// All node ID slices are sorted deterministically.
type ReloadReport struct {
	// Diff is the canonical structural diff between the previous and new Spec.
	Diff nodegraph.SpecDiff `json:"diff"`

	// RuntimeChanged is true when runtime topology, node types, parameters, or
	// capabilities changed (false for UI/name/description/group-only edits).
	RuntimeChanged bool `json:"runtime_changed"`

	// KeptNodes lists existing node IDs whose runtime instances remained live
	// without restart.
	KeptNodes []string `json:"kept_nodes,omitempty"`

	// AddedNodes lists newly instantiated node IDs.
	AddedNodes []string `json:"added_nodes,omitempty"`

	// RestartedNodes lists existing node IDs that were recreated because their
	// type, parameters, or capabilities changed.
	RestartedNodes []string `json:"restarted_nodes,omitempty"`

	// RemovedNodes lists torn-down node IDs removed from the graph.
	RemovedNodes []string `json:"removed_nodes,omitempty"`
}

type reloadReq struct {
	next *nodegraph.Spec
	ops  []nodegraph.EditOp
	resp chan reloadResp
}

type reloadResp struct {
	report ReloadReport
	err    error
}

// Spec returns a defensive canonical clone of the currently active graph Spec.
// Safe for concurrent use from any goroutine.
func (e *Engine) Spec() *nodegraph.Spec {
	e.stateMu.RLock()
	cp := e.spec.Clone()
	e.stateMu.RUnlock()
	return cp
}

// FlatSpec returns a defensive canonical clone of the flattened concrete graph
// Spec currently executing on the Engine.
func (e *Engine) FlatSpec() *nodegraph.Spec {
	e.stateMu.RLock()
	cp := e.flatSpec.Clone()
	e.stateMu.RUnlock()
	return cp
}

// FlattenReport returns the current subgraph expansion report for the active Spec.
func (e *Engine) FlattenReport() *nodegraph.FlattenReport {
	e.stateMu.RLock()
	r := e.flatReport
	e.stateMu.RUnlock()
	return r
}

// Reload transactionally validates next against the Engine's Catalog, BackendProfile,
// and fail-closed Policy, instantiates only added or runtime-modified nodes, and
// rewires the live running graph on the coordinator goroutine without restarting
// unaffected nodes.
//
// If validation, capability checks, or any new node constructor fails, Reload
// leaves the currently running graph completely untouched.
func (e *Engine) Reload(ctx context.Context, next *nodegraph.Spec) (ReloadReport, error) {
	if next == nil {
		return ReloadReport{}, fmt.Errorf("%w: nil spec", nodegraph.ErrInvalidSpec)
	}
	resp := make(chan reloadResp, 1)
	req := reloadReq{
		next: next.Canonicalize(),
		resp: resp,
	}
	return e.submitReload(ctx, req)
}

// ApplyEdits transactionally applies ops to the Engine's current live Spec on the
// coordinator goroutine and hot-reloads the resulting graph without restarting
// unaffected nodes. Concurrent ApplyEdits calls serialize cleanly without lost updates.
func (e *Engine) ApplyEdits(ctx context.Context, ops ...nodegraph.EditOp) (ReloadReport, error) {
	opsCopy := append([]nodegraph.EditOp(nil), ops...)
	resp := make(chan reloadResp, 1)
	req := reloadReq{
		ops:  opsCopy,
		resp: resp,
	}
	return e.submitReload(ctx, req)
}

func (e *Engine) submitReload(ctx context.Context, req reloadReq) (ReloadReport, error) {
	select {
	case e.reloadCh <- req:
	case <-e.stopCh:
		return ReloadReport{}, ErrEngineStopped
	case <-ctx.Done():
		return ReloadReport{}, ctx.Err()
	}
	select {
	case out := <-req.resp:
		return out.report, out.err
	case <-e.stopCh:
		return ReloadReport{}, ErrEngineStopped
	case <-ctx.Done():
		return ReloadReport{}, ctx.Err()
	}
}

func (e *Engine) handleReloadReq(
	runCtx context.Context,
	req reloadReq,
	sourceWG *sync.WaitGroup,
) (ReloadReport, error) {
	next := req.next
	if next == nil {
		var err error
		next, err = nodegraph.ApplyEdits(e.spec, req.ops...)
		if err != nil {
			return ReloadReport{}, err
		}
	}
	return e.applyReload(runCtx, next, sourceWG)
}

func (e *Engine) applyReload(
	runCtx context.Context,
	next *nodegraph.Spec,
	sourceWG *sync.WaitGroup,
) (ReloadReport, error) {
	if err := runCtx.Err(); err != nil {
		return ReloadReport{}, err
	}

	nextCanon := next.Canonicalize()
	baseReg := e.cat.BaseRegistry()
	nextFlat, nextFlatReport, err := nodegraph.Flatten(nextCanon, baseReg, e.cat.Library(), nodegraph.FlattenOptions{
		Backend: e.backend,
	})
	if err != nil {
		return ReloadReport{}, err
	}
	report, err := nodegraph.Validate(nextFlat, baseReg, nodegraph.ValidateOptions{
		Backend: e.backend,
	})
	if err != nil {
		return ReloadReport{}, err
	}
	if err := VerifySpecCapabilities(nextCanon, e.opts.Policy); err != nil {
		return ReloadReport{}, err
	}
	if err := VerifySpecCapabilities(nextFlat, e.opts.Policy); err != nil {
		return ReloadReport{}, err
	}

	// Drain any emissions queued before this reload under the existing topology.
	e.drainPendingAsync(runCtx)

	diff := nodegraph.Diff(e.spec, nextCanon)
	flatDiff := nodegraph.Diff(e.flatSpec, nextFlat)
	if !diff.HasRuntimeChanges() && !flatDiff.HasRuntimeChanges() {
		kept := nextFlat.SortedNodeIDs()
		e.stateMu.Lock()
		e.spec = nextCanon
		e.flatSpec = nextFlat
		e.flatReport = nextFlatReport
		e.subgraphTapAliases = buildSubgraphTapAliases(nextCanon, nextFlatReport)
		e.report = report
		e.stateMu.Unlock()
		e.reloadsCount.Add(1)
		return ReloadReport{
			Diff:           diff,
			RuntimeChanged: false,
			KeptNodes:      kept,
		}, nil
	}

	addedSet := make(map[string]bool, len(flatDiff.AddedNodes))
	for _, id := range flatDiff.AddedNodes {
		addedSet[id] = true
	}

	restartedSet := make(map[string]bool)
	var restartedList []string
	for _, mc := range flatDiff.ModifiedNodes {
		if mc.RuntimeChanged() {
			restartedSet[mc.ID] = true
			restartedList = append(restartedList, mc.ID)
		}
	}

	removedSet := make(map[string]bool, len(flatDiff.RemovedNodes))
	for _, id := range flatDiff.RemovedNodes {
		removedSet[id] = true
	}

	var keptList []string
	for _, id := range nextFlat.SortedNodeIDs() {
		if !addedSet[id] && !restartedSet[id] {
			keptList = append(keptList, id)
		}
	}

	// Transactional pre-construction: build all added and restarted nodes before
	// mutating any live state. If any constructor fails, close fresh instances and
	// leave the running graph untouched.
	freshNodes := make(map[string]*nodeRuntime, len(addedSet)+len(restartedSet))
	var freshOrder []*nodeRuntime
	cleanupFresh := func() {
		for i := len(freshOrder) - 1; i >= 0; i-- {
			_ = freshOrder[i].closeOnce()
		}
	}
	for _, id := range report.TopologicalOrder {
		if !addedSet[id] && !restartedSet[id] {
			continue
		}
		nr, cErr := e.constructNodeRuntime(id, nextFlat.Nodes[id])
		if cErr != nil {
			cleanupFresh()
			return ReloadReport{}, cErr
		}
		freshNodes[id] = nr
		freshOrder = append(freshOrder, nr)
	}

	// Build replacement node map preserving surviving *nodeRuntime pointers.
	nextNodes := make(map[string]*nodeRuntime, len(nextFlat.Nodes))
	for _, id := range keptList {
		nextNodes[id] = e.nodes[id]
	}
	for id, nr := range freshNodes {
		nextNodes[id] = nr
	}

	nextEdges, nextOutgoing, nextReachable := buildEdgeTables(report, nextNodes)

	// Carry over pending kind=frame mailbox values for edges whose endpoints survived untouched.
	type frameEdgeKey struct {
		from nodegraph.PortRef
		to   nodegraph.PortRef
	}
	oldMail := make(map[frameEdgeKey]Value)
	for i, oldEdge := range e.edges {
		if oldEdge.kind == EdgeKindFrame && e.frameMailbox[i].present {
			if nextNodes[oldEdge.from.Node] == e.nodes[oldEdge.from.Node] &&
				nextNodes[oldEdge.to.Node] == e.nodes[oldEdge.to.Node] {
				oldMail[frameEdgeKey{from: oldEdge.from, to: oldEdge.to}] = e.frameMailbox[i].val
			}
		}
	}
	nextMailbox := make([]frameSlot, len(nextEdges))
	for i, ne := range nextEdges {
		if ne.kind == EdgeKindFrame {
			if v, ok := oldMail[frameEdgeKey{from: ne.from, to: ne.to}]; ok {
				nextMailbox[i] = frameSlot{present: true, val: v}
			}
		}
	}

	// Passively seed unset inlet latches on added/restarted nodes from surviving
	// upstream nodes' last non-event, non-texture emissions so one-shot upstream
	// sources (such as source/subtitles@1 or transform/toggle@1) remain available
	// to restarted downstream transforms without firing extra reload waves.
	for _, ne := range nextEdges {
		if ne.fromType.Base == nodegraph.BaseEvent || ne.fromType.Base == nodegraph.BaseTexture ||
			ne.toType.Base == nodegraph.BaseEvent || ne.toType.Base == nodegraph.BaseTexture {
			continue
		}
		srcNR := nextNodes[ne.from.Node]
		dstNR := nextNodes[ne.to.Node]
		if srcNR == nil || dstNR == nil || srcNR != e.nodes[ne.from.Node] {
			continue
		}
		if _, alreadySet := dstNR.inlets[ne.to.Port]; alreadySet {
			continue
		}
		lastVal, hasLast := srcNR.lastOutlets[ne.from.Port]
		if !hasLast {
			continue
		}
		if coerced, cErr := CoerceValue(lastVal, ne.fromType, ne.toType, ne.compatibility, ne.coercion, nil); cErr == nil {
			dstNR.inlets[ne.to.Port] = coerced
		}
	}

	// Retire removed and restarted nodes in reverse topological order:
	// 1. Signal cancellation on all retired SourceNodes concurrently.
	// 2. Wait for each SourceNode goroutine to exit, then Close() its Node once.
	var toRetire []*nodeRuntime
	for i := len(e.topoOrder) - 1; i >= 0; i-- {
		id := e.topoOrder[i]
		if removedSet[id] || restartedSet[id] {
			if oldNR := e.nodes[id]; oldNR != nil {
				oldNR.retired = true
				if oldNR.sourceCancel != nil {
					oldNR.sourceCancel()
				}
				toRetire = append(toRetire, oldNR)
			}
		}
	}
	for _, oldNR := range toRetire {
		if oldNR.sourceDone != nil {
			<-oldNR.sourceDone
		}
		if closeErr := oldNR.closeOnce(); closeErr != nil {
			e.errorsCount.Add(1)
			e.emitDiagnostic(DiagError, oldNR.id, "Close failed during hot reload", closeErr)
		}
	}

	// Atomically swap live graph structures.
	e.stateMu.Lock()
	e.spec = nextCanon
	e.flatSpec = nextFlat
	e.flatReport = nextFlatReport
	e.subgraphTapAliases = buildSubgraphTapAliases(nextCanon, nextFlatReport)
	e.report = report
	e.nodes = nextNodes
	e.stateMu.Unlock()

	e.topoOrder = append([]string(nil), report.TopologicalOrder...)
	e.edges = nextEdges
	e.outgoingByOutlet = nextOutgoing
	e.frameMailbox = nextMailbox
	e.reachableFrameNodes = nextReachable

	// Reconcile retired source exit events before starting new sources.
	e.flushSourceExits()

	for _, id := range e.topoOrder {
		if _, isFresh := freshNodes[id]; isFresh {
			e.startSourceNode(runCtx, nextNodes[id], sourceWG)
		}
	}

	e.reloadsCount.Add(1)
	return ReloadReport{
		Diff:           diff,
		RuntimeChanged: true,
		KeptNodes:      keptList,
		AddedNodes:     append([]string(nil), flatDiff.AddedNodes...),
		RestartedNodes: restartedList,
		RemovedNodes:   append([]string(nil), flatDiff.RemovedNodes...),
	}, nil
}
