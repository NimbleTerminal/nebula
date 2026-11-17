// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// ToggleTransformID is the node type identifier for the event-driven state cycler.
var ToggleTransformID = nodegraph.MustParseTypeID("transform/toggle@1")

// ToggleTransformDescriptor returns the NodeDescriptor for transform/toggle@1.
func ToggleTransformDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          ToggleTransformID,
			Description: "Cycles deterministically across a bounded list of string states (such as kitty <-> glyph) on each trigger event.",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Advances to the next state in values and emits it (hot)."},
				{Name: "reset", Type: nodegraph.TypeEvent, Description: "Resets to state index 0 and emits it (hot)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "value", Type: nodegraph.TypeString, Description: "Current state string."},
				{Name: "index", Type: nodegraph.TypeNumber, Description: "Current zero-based state index."},
				{Name: "active", Type: nodegraph.TypeBool, Description: "Alternating boolean parity (index % 2 == 1)."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "values",
					Type:        nodegraph.ParamStrings,
					Default:     []string{"kitty", "glyph"},
					Description: "Ordered cycle of 2..16 non-empty string states.",
				},
				{
					Name:        "emit_initial",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Emit values[0] once at startup before the first trigger arrives.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"trigger": true,
			"reset":   true,
		},
		Factory: newToggleTransformNode,
	}
}

// ToggleTransformNode is the runtime instance for transform/toggle@1.
type ToggleTransformNode struct {
	values      []string
	emitInitial bool

	mu         sync.Mutex
	index      int
	interacted bool
}

func newToggleTransformNode(init nebula.NodeInit) (nebula.Node, error) {
	rawVals := init.Params.Strings("values", []string{"kitty", "glyph"})
	if len(rawVals) < 2 || len(rawVals) > 16 {
		return nil, fmt.Errorf("%w: transform/toggle values must contain 2..16 entries (got %d)", nodegraph.ErrInvalidParam, len(rawVals))
	}
	cleaned := make([]string, len(rawVals))
	for i, s := range rawVals {
		t := strings.TrimSpace(s)
		if t == "" || len(t) > 128 {
			return nil, fmt.Errorf("%w: transform/toggle values[%d] must be 1..128 non-space bytes", nodegraph.ErrInvalidParam, i)
		}
		cleaned[i] = t
	}
	return &ToggleTransformNode{
		values:      cleaned,
		emitInitial: init.Params.Bool("emit_initial", true),
	}, nil
}

func (n *ToggleTransformNode) emitState(ctx context.Context, idx int, out nebula.Emitter) error {
	sVal, err := nebula.StringValue(n.values[idx])
	if err != nil {
		return err
	}
	iVal, err := nebula.NumberValue(float64(idx))
	if err != nil {
		return err
	}
	bVal := nebula.BoolValue(idx%2 == 1)

	if err := out.Emit(ctx, "index", iVal); err != nil {
		return err
	}
	if err := out.Emit(ctx, "active", bVal); err != nil {
		return err
	}
	return out.Emit(ctx, "value", sVal)
}

// Run implements nebula.SourceNode so emit_initial=true seeds downstream cold
// mode latches (such as surface/video@1.mode = "kitty") before the first cue_enter.
func (n *ToggleTransformNode) Run(ctx context.Context, out nebula.Emitter) error {
	if n.emitInitial {
		n.mu.Lock()
		if n.interacted {
			n.mu.Unlock()
			return nil
		}
		idx := n.index
		n.mu.Unlock()
		if err := n.emitState(ctx, idx, out); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
	return nil
}

// OnInput implements nebula.InputNode.
func (n *ToggleTransformNode) OnInput(
	ctx context.Context,
	inlet string,
	_ nebula.Value,
	_ nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n.mu.Lock()
	switch inlet {
	case "trigger":
		n.index = (n.index + 1) % len(n.values)
	case "reset":
		n.index = 0
	default:
		n.mu.Unlock()
		return nil
	}
	n.interacted = true
	idx := n.index
	n.mu.Unlock()
	return n.emitState(ctx, idx, out)
}

// Close implements nebula.Node.
func (n *ToggleTransformNode) Close() error { return nil }
