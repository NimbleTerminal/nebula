// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"math"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// TimelineLFOID is the node type identifier for the PTS-locked envelope & LFO modulator.
var TimelineLFOID = nodegraph.MustParseTypeID("transform/timeline-lfo@1")

// TimelineLFODescriptor returns the NodeDescriptor for transform/timeline-lfo@1.
func TimelineLFODescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          TimelineLFOID,
			Description: "Computes frame-accurate smoothstep intro curtain progress and ramped sinusoidal swirl modulation from video PTS (meta or pts).",
			Inlets: []nodegraph.PortDef{
				{Name: "meta", Type: nodegraph.TypeJSON, Description: "Upstream source/video@1 telemetry JSON carrying pts_sec (hot)."},
				{Name: "pts", Type: nodegraph.TypeNumber, Description: "Direct playback timestamp in seconds >= 0 (hot)."},
				{Name: "swirl_amp", Type: nodegraph.TypeNumber, Description: "Dynamic swirl amplitude override 0..2 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "curtain", Type: nodegraph.TypeNumber, Description: "Smoothstep top-down curtain reveal progress 0..1 over curtain_ms."},
				{Name: "swirl_strength", Type: nodegraph.TypeNumber, Description: "Post-curtain ramped swirl amplitude 0..2 (feeds gpu/filter@1 strength)."},
				{Name: "swirl_phase", Type: nodegraph.TypeNumber, Description: "Post-curtain swirl oscillator phase in radians (feeds gpu/filter@1 phase)."},
				{Name: "swirl_signed", Type: nodegraph.TypeNumber, Description: "Signed instantaneous swirl twist swirl_strength * sin(swirl_phase) in -2..2."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "curtain_ms",
					Type:        nodegraph.ParamNumber,
					Default:     800.0,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(30000.0),
					Description: "Top-down smoothstep curtain reveal duration in milliseconds (800ms in ntrick).",
				},
				{
					Name:        "swirl_amp",
					Type:        nodegraph.ParamNumber,
					Default:     1.8,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(2.0),
					Description: "Peak radial swirl twist in radians (1.8 in ntrick).",
				},
				{
					Name:        "swirl_hz",
					Type:        nodegraph.ParamNumber,
					Default:     0.13528,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(10.0),
					Description: "Swirl oscillation frequency in Hz (0.13528 Hz = 0.85 rad/s in ntrick).",
				},
				{
					Name:        "swirl_ramp_ms",
					Type:        nodegraph.ParamNumber,
					Default:     1200.0,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(30000.0),
					Description: "Post-curtain linear swirl ramp-in window in milliseconds (1200ms in ntrick).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"meta":      true,
			"pts":       true,
			"swirl_amp": false,
		},
		Factory: newTimelineLFONode,
	}
}

// TimelineLFONode is the runtime instance for transform/timeline-lfo@1.
type TimelineLFONode struct {
	curtainMS   float64
	swirlAmp    float64
	swirlHz     float64
	swirlRampMS float64
}

func newTimelineLFONode(init nebula.NodeInit) (nebula.Node, error) {
	curtainMS := init.Params.Float("curtain_ms", 800.0)
	if math.IsNaN(curtainMS) || math.IsInf(curtainMS, 0) || curtainMS < 0 || curtainMS > 30000 {
		return nil, fmt.Errorf("%w: curtain_ms %v outside 0..30000", nodegraph.ErrInvalidParam, curtainMS)
	}
	swirlAmp := init.Params.Float("swirl_amp", 1.8)
	if math.IsNaN(swirlAmp) || math.IsInf(swirlAmp, 0) || swirlAmp < 0 || swirlAmp > 2.0 {
		return nil, fmt.Errorf("%w: swirl_amp %v outside 0..2", nodegraph.ErrInvalidParam, swirlAmp)
	}
	swirlHz := init.Params.Float("swirl_hz", 0.13528)
	if math.IsNaN(swirlHz) || math.IsInf(swirlHz, 0) || swirlHz < 0 || swirlHz > 10.0 {
		return nil, fmt.Errorf("%w: swirl_hz %v outside 0..10", nodegraph.ErrInvalidParam, swirlHz)
	}
	swirlRampMS := init.Params.Float("swirl_ramp_ms", 1200.0)
	if math.IsNaN(swirlRampMS) || math.IsInf(swirlRampMS, 0) || swirlRampMS < 0 || swirlRampMS > 30000 {
		return nil, fmt.Errorf("%w: swirl_ramp_ms %v outside 0..30000", nodegraph.ErrInvalidParam, swirlRampMS)
	}

	return &TimelineLFONode{
		curtainMS:   curtainMS,
		swirlAmp:    swirlAmp,
		swirlHz:     swirlHz,
		swirlRampMS: swirlRampMS,
	}, nil
}

// OnInput implements nebula.InputNode.
func (n *TimelineLFONode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var ptsSec float64
	switch inlet {
	case "meta":
		raw, ok := val.JSON()
		if !ok {
			return fmt.Errorf("%w: transform/timeline-lfo meta inlet expected json", nebula.ErrInvalidValue)
		}
		pts, err := extractPTSFromMetaJSON(raw)
		if err != nil {
			return err
		}
		ptsSec = pts
	case "pts":
		pts, ok := val.Number()
		if !ok || math.IsNaN(pts) || math.IsInf(pts, 0) || pts < 0 {
			return fmt.Errorf("%w: transform/timeline-lfo pts inlet expected number >= 0", nebula.ErrInvalidValue)
		}
		ptsSec = pts
	default:
		return nil
	}

	amp := n.swirlAmp
	if av, ok := state.Get("swirl_amp"); ok {
		if num, ok := av.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			amp = math.Max(0.0, math.Min(2.0, num))
		}
	}

	curtainSec := n.curtainMS / 1000.0
	curtain := 1.0
	if curtainSec > 0 {
		t := math.Max(0.0, math.Min(1.0, ptsSec/curtainSec))
		curtain = t * t * (3.0 - 2.0*t)
	}

	afterCurtain := math.Max(0.0, ptsSec-curtainSec)
	ramp := 1.0
	if n.swirlRampMS > 0 {
		ramp = math.Max(0.0, math.Min(1.0, afterCurtain/(n.swirlRampMS/1000.0)))
	}
	swirlStrength := math.Max(0.0, math.Min(2.0, amp*ramp))
	swirlPhase := math.Mod(afterCurtain*2.0*math.Pi*n.swirlHz, 10000.0)
	swirlSigned := swirlStrength * math.Sin(swirlPhase)

	curtainVal, err := nebula.NumberValue(curtain)
	if err != nil {
		return err
	}
	strengthVal, err := nebula.NumberValue(swirlStrength)
	if err != nil {
		return err
	}
	phaseVal, err := nebula.NumberValue(swirlPhase)
	if err != nil {
		return err
	}
	signedVal, err := nebula.NumberValue(swirlSigned)
	if err != nil {
		return err
	}

	if err := out.Emit(ctx, "curtain", curtainVal); err != nil {
		return err
	}
	if err := out.Emit(ctx, "swirl_strength", strengthVal); err != nil {
		return err
	}
	if err := out.Emit(ctx, "swirl_phase", phaseVal); err != nil {
		return err
	}
	return out.Emit(ctx, "swirl_signed", signedVal)
}

// Close implements nebula.Node.
func (n *TimelineLFONode) Close() error { return nil }
