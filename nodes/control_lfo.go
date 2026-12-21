// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// ControlLFOID is the node type identifier for transform/lfo@1 (Max [cycle~] + [scale] control modulator).
var ControlLFOID = nodegraph.MustParseTypeID("transform/lfo@1")

// ControlLFODescriptor returns the NodeDescriptor for transform/lfo@1.
func ControlLFODescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          ControlLFOID,
			Description: "Max/MSP-style tempo-locked control-rate LFO & range scaler ([cycle~] + [scale]) driving filter cutoffs, stereo pan, transposition, or shader parameters.",
			Inlets: []nodegraph.PortDef{
				{Name: "tick", Type: nodegraph.TypeEvent, Description: "Advances internal step counter by 1 and samples the waveform (hot)."},
				{Name: "step", Type: nodegraph.TypeNumber, Description: "Evaluates deterministically at step / period_steps (hot)."},
				{Name: "reset", Type: nodegraph.TypeEvent, Description: "Resets internal step counter to 0 (hot)."},
				{Name: "depth", Type: nodegraph.TypeNumber, Description: "Modulation depth multiplier 0.0..2.0 around range midpoint (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "value", Type: nodegraph.TypeNumber, Description: "Scaled modulation value mapped into [min, max]."},
				{Name: "bipolar", Type: nodegraph.TypeNumber, Description: "Raw oscillator waveform in [-1.0, +1.0]."},
				{Name: "unipolar", Type: nodegraph.TypeNumber, Description: "Normalized oscillator waveform in [0.0, +1.0]."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "shape",
					Type:        nodegraph.ParamString,
					Default:     "sine",
					Enum:        []string{"sine", "triangle", "saw_up", "saw_down", "square", "sample_hold"},
					Description: "Oscillator waveform shape.",
				},
				{
					Name:        "period_steps",
					Type:        nodegraph.ParamNumber,
					Default:     32.0,
					Min:         nodegraph.FloatBound(1.0),
					Max:         nodegraph.FloatBound(512.0),
					Description: "Number of incoming ticks/steps per full LFO cycle.",
				},
				{
					Name:        "min",
					Type:        nodegraph.ParamNumber,
					Default:     0.0,
					Min:         nodegraph.FloatBound(-20000.0),
					Max:         nodegraph.FloatBound(20000.0),
					Description: "Output value at oscillator trough (-1).",
				},
				{
					Name:        "max",
					Type:        nodegraph.ParamNumber,
					Default:     1.0,
					Min:         nodegraph.FloatBound(-20000.0),
					Max:         nodegraph.FloatBound(20000.0),
					Description: "Output value at oscillator peak (+1).",
				},
				{
					Name:        "phase_offset",
					Type:        nodegraph.ParamNumber,
					Default:     0.0,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(1.0),
					Description: "Initial normalized phase offset 0.0..1.0.",
				},
				{
					Name:        "quantize_int",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Round scaled output value to integer steps (useful for stepped semitone transposition).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"tick":  true,
			"step":  true,
			"reset": true,
			"depth": false,
		},
		Factory: newControlLFONode,
	}
}

// ControlLFONode is the runtime instance for transform/lfo@1.
type ControlLFONode struct {
	shape       string
	periodSteps float64
	outMin      float64
	outMax      float64
	phaseOffset float64
	quantizeInt bool

	mu      sync.Mutex
	counter int64
}

func newControlLFONode(init nebula.NodeInit) (nebula.Node, error) {
	shape := strings.ToLower(strings.TrimSpace(init.Params.String("shape", "sine")))
	switch shape {
	case "sine", "triangle", "saw_up", "saw_down", "square", "sample_hold":
	default:
		return nil, fmt.Errorf("%w: unsupported lfo shape %q", nodegraph.ErrInvalidParam, shape)
	}
	period := init.Params.Float("period_steps", 32.0)
	if math.IsNaN(period) || math.IsInf(period, 0) || period < 1.0 || period > 512.0 {
		return nil, fmt.Errorf("%w: period_steps %v outside 1..512", nodegraph.ErrInvalidParam, period)
	}
	outMin := init.Params.Float("min", 0.0)
	if math.IsNaN(outMin) || math.IsInf(outMin, 0) || outMin < -20000 || outMin > 20000 {
		return nil, fmt.Errorf("%w: min %v outside -20000..20000", nodegraph.ErrInvalidParam, outMin)
	}
	outMax := init.Params.Float("max", 1.0)
	if math.IsNaN(outMax) || math.IsInf(outMax, 0) || outMax < -20000 || outMax > 20000 {
		return nil, fmt.Errorf("%w: max %v outside -20000..20000", nodegraph.ErrInvalidParam, outMax)
	}
	phOff := init.Params.Float("phase_offset", 0.0)
	if math.IsNaN(phOff) || math.IsInf(phOff, 0) || phOff < 0 || phOff > 1.0 {
		return nil, fmt.Errorf("%w: phase_offset %v outside 0..1", nodegraph.ErrInvalidParam, phOff)
	}

	return &ControlLFONode{
		shape:       shape,
		periodSteps: period,
		outMin:      outMin,
		outMax:      outMax,
		phaseOffset: phOff,
		quantizeInt: init.Params.Bool("quantize_int", false),
	}, nil
}

// OnInput implements nebula.InputNode.
func (n *ControlLFONode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	var stepPos float64
	switch inlet {
	case "reset":
		n.mu.Lock()
		n.counter = 0
		n.mu.Unlock()
		return nil
	case "tick":
		n.mu.Lock()
		stepPos = float64(n.counter)
		n.counter++
		n.mu.Unlock()
	case "step":
		v, ok := val.Number()
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		stepPos = v
	default:
		return nil
	}

	depth := 1.0
	if dv, ok := state.Get("depth"); ok {
		if d, ok := dv.Number(); ok && !math.IsNaN(d) && !math.IsInf(d, 0) {
			depth = min(max(d, 0.0), 2.0)
		}
	}

	rawCycles := stepPos/n.periodSteps + n.phaseOffset
	cycleIdx := int64(math.Floor(rawCycles))
	ph := rawCycles - math.Floor(rawCycles) // [0, 1)

	var bip float64
	switch n.shape {
	case "triangle":
		if ph < 0.5 {
			bip = -1.0 + 4.0*ph
		} else {
			bip = 3.0 - 4.0*ph
		}
	case "saw_up":
		bip = 2.0*ph - 1.0
	case "saw_down":
		bip = 1.0 - 2.0*ph
	case "square":
		if ph < 0.5 {
			bip = 1.0
		} else {
			bip = -1.0
		}
	case "sample_hold":
		// Deterministic splitmix64 step value so sample_hold is 100% reproducible.
		x := uint64(cycleIdx)*0x9e3779b97f4a7c15 + 0xbf58476d1ce4e5b9
		x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
		x = (x ^ (x >> 27)) * 0x94d049bb133111eb
		x ^= x >> 31
		bip = (float64(x&0xffff)/32767.5 - 1.0)
	default: // "sine"
		bip = math.Sin(2.0 * math.Pi * ph)
	}

	bip = min(max(bip*depth, -1.0), 1.0)
	uni := 0.5 * (bip + 1.0)
	scaled := n.outMin + uni*(n.outMax-n.outMin)
	if n.quantizeInt {
		scaled = math.Round(scaled)
	} else {
		scaled = math.Round(scaled*10000) / 10000
	}

	bipVal, err := nebula.NumberValue(math.Round(bip*10000) / 10000)
	if err != nil {
		return err
	}
	uniVal, err := nebula.NumberValue(math.Round(uni*10000) / 10000)
	if err != nil {
		return err
	}
	scaledVal, err := nebula.NumberValue(scaled)
	if err != nil {
		return err
	}

	if err := out.Emit(ctx, "bipolar", bipVal); err != nil {
		return err
	}
	if err := out.Emit(ctx, "unipolar", uniVal); err != nil {
		return err
	}
	return out.Emit(ctx, "value", scaledVal)
}

// Close implements nebula.Node.
func (n *ControlLFONode) Close() error { return nil }
