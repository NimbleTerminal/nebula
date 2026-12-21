// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"sync"
	"time"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// MetroSourceID is the node type identifier for source/metro@1 (Max [metro] + [transport]).
var MetroSourceID = nodegraph.MustParseTypeID("source/metro@1")

const (
	minMetroBPM      = 20.0
	maxMetroBPM      = 300.0
	minMetroSubdiv   = 1
	maxMetroSubdiv   = 16
	minMetroBarSteps = 1
	maxMetroBarSteps = 64
	maxMetroSwing    = 0.45
)

// MetroSourceDescriptor returns the NodeDescriptor for source/metro@1.
func MetroSourceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          MetroSourceID,
			Description: "Max/MSP-style [metro] master BPM & swing transport clock emitting subdivision step numbers, normalized bar phase, downbeat bangs, and step ticks.",
			Inlets: []nodegraph.PortDef{
				{Name: "play", Type: nodegraph.TypeBool, Description: "Starts/resumes (true) or pauses (false) autonomous BPM transport (hot)."},
				{Name: "reset", Type: nodegraph.TypeEvent, Description: "Resets step counter back to step 0 (hot)."},
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Advances and emits one step immediately for manual or headless stepping (hot)."},
				{Name: "bpm", Type: nodegraph.TypeNumber, Description: "Dynamic tempo override in beats per minute 20..300 (hot state update)."},
				{Name: "swing", Type: nodegraph.TypeNumber, Description: "Dynamic 16th-note shuffle swing override 0.0..0.45 (hot state update)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "step", Type: nodegraph.TypeNumber, Description: "0-based monotonic subdivision step index."},
				{Name: "phase", Type: nodegraph.TypeNumber, Description: "Normalized bar phase 0.0..1.0 ((step % bar_steps) / bar_steps)."},
				{Name: "bar", Type: nodegraph.TypeEvent, Description: "Bang emitted on every bar downbeat (step % bar_steps == 0)."},
				{Name: "tick", Type: nodegraph.TypeEvent, Description: "Bang emitted on every subdivision step."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "bpm",
					Type:        nodegraph.ParamNumber,
					Default:     122.0,
					Min:         nodegraph.FloatBound(minMetroBPM),
					Max:         nodegraph.FloatBound(maxMetroBPM),
					Description: "Master tempo in quarter-note beats per minute.",
				},
				{
					Name:        "subdiv",
					Type:        nodegraph.ParamInt,
					Default:     4,
					Min:         nodegraph.FloatBound(minMetroSubdiv),
					Max:         nodegraph.FloatBound(maxMetroSubdiv),
					Description: "Subdivision steps per quarter-note beat (4 = 16th notes).",
				},
				{
					Name:        "bar_steps",
					Type:        nodegraph.ParamInt,
					Default:     16,
					Min:         nodegraph.FloatBound(minMetroBarSteps),
					Max:         nodegraph.FloatBound(maxMetroBarSteps),
					Description: "Steps per bar for downbeat bar bang and phase 0..1.",
				},
				{
					Name:        "swing",
					Type:        nodegraph.ParamNumber,
					Default:     0.08,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(maxMetroSwing),
					Description: "MPC-style offbeat delay fraction (0 = straight, 0.16 = triplet feel).",
				},
				{
					Name:        "autoplay",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Start ticking automatically when the graph starts.",
				},
				{
					Name:        "max_steps",
					Type:        nodegraph.ParamInt,
					Default:     0,
					Min:         nodegraph.FloatBound(0),
					Description: "Optional maximum autonomous step count (0 = continuous).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"play":    true,
			"reset":   true,
			"trigger": true,
			"bpm":     true,
			"swing":   true,
		},
		Factory: newMetroSourceNode,
	}
}

// MetroSourceNode is the runtime instance for source/metro@1.
type MetroSourceNode struct {
	subdiv   int
	barSteps int
	maxSteps int64

	mu       sync.Mutex
	bpm      float64
	swing    float64
	playing  bool
	nextStep int64
}

func newMetroSourceNode(init nebula.NodeInit) (nebula.Node, error) {
	bpm := init.Params.Float("bpm", 122.0)
	if math.IsNaN(bpm) || math.IsInf(bpm, 0) || bpm < minMetroBPM || bpm > maxMetroBPM {
		return nil, fmt.Errorf("%w: bpm %v outside %v..%v", nodegraph.ErrInvalidParam, bpm, minMetroBPM, maxMetroBPM)
	}
	subdiv := int(init.Params.Int("subdiv", 4))
	if subdiv < minMetroSubdiv || subdiv > maxMetroSubdiv {
		return nil, fmt.Errorf("%w: subdiv %d outside %d..%d", nodegraph.ErrInvalidParam, subdiv, minMetroSubdiv, maxMetroSubdiv)
	}
	barSteps := int(init.Params.Int("bar_steps", 16))
	if barSteps < minMetroBarSteps || barSteps > maxMetroBarSteps {
		return nil, fmt.Errorf("%w: bar_steps %d outside %d..%d", nodegraph.ErrInvalidParam, barSteps, minMetroBarSteps, maxMetroBarSteps)
	}
	swing := init.Params.Float("swing", 0.08)
	if math.IsNaN(swing) || math.IsInf(swing, 0) || swing < 0 || swing > maxMetroSwing {
		return nil, fmt.Errorf("%w: swing %v outside 0..%v", nodegraph.ErrInvalidParam, swing, maxMetroSwing)
	}
	maxSteps := init.Params.Int("max_steps", 0)
	if maxSteps < 0 {
		return nil, fmt.Errorf("%w: max_steps must be >= 0", nodegraph.ErrInvalidParam)
	}

	return &MetroSourceNode{
		subdiv:   subdiv,
		barSteps: barSteps,
		maxSteps: maxSteps,
		bpm:      bpm,
		swing:    swing,
		playing:  init.Params.Bool("autoplay", true),
	}, nil
}

// Run implements nebula.SourceNode.
func (n *MetroSourceNode) Run(ctx context.Context, out nebula.Emitter) error {
	minYield := 2 * time.Millisecond
	if runtime.GOOS == "js" {
		minYield = 12 * time.Millisecond
	}

	var emitted int64
	nextDue := time.Now()
	wasPlaying := false

	for {
		if ctx.Err() != nil {
			return nil
		}

		n.mu.Lock()
		playing := n.playing
		bpm := n.bpm
		swing := n.swing
		stepIdx := n.nextStep
		n.mu.Unlock()

		if !playing {
			wasPlaying = false
			if err := nebula.SleepYield(ctx, 20*time.Millisecond); err != nil {
				return nil
			}
			continue
		}

		if !wasPlaying {
			wasPlaying = true
			nextDue = time.Now()
		}

		stepNum, err := n.emitNextStep(ctx, out)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		emitted++
		if n.maxSteps > 0 && emitted >= n.maxSteps {
			<-ctx.Done()
			return nil
		}

		baseStepSec := 60.0 / (bpm * float64(n.subdiv))
		// Delay odd steps by +swing*baseStep and shorten the following interval by -swing*baseStep
		// so every 2-step pair sums to exact 2*baseStepSec.
		stepDurSec := baseStepSec * (1.0 + swing)
		if stepNum%2 == 1 {
			stepDurSec = baseStepSec * (1.0 - swing)
		}
		_ = stepIdx
		stepDur := time.Duration(stepDurSec * float64(time.Second))
		nextDue = nextDue.Add(stepDur)
		wait := time.Until(nextDue)
		if wait < minYield {
			wait = minYield
			if time.Since(nextDue) > 250*time.Millisecond {
				nextDue = time.Now()
			}
		}
		if err := nebula.SleepYield(ctx, wait); err != nil {
			return nil
		}
	}
}

// OnInput implements nebula.InputNode.
func (n *MetroSourceNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	_ nebula.InletState,
	out nebula.Emitter,
) error {
	switch inlet {
	case "play":
		if b, ok := val.Bool(); ok {
			n.mu.Lock()
			n.playing = b
			n.mu.Unlock()
		}
		return nil

	case "bpm":
		if v, ok := val.Number(); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			n.mu.Lock()
			n.bpm = min(max(v, minMetroBPM), maxMetroBPM)
			n.mu.Unlock()
		}
		return nil

	case "swing":
		if v, ok := val.Number(); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			n.mu.Lock()
			n.swing = min(max(v, 0.0), maxMetroSwing)
			n.mu.Unlock()
		}
		return nil

	case "reset":
		n.mu.Lock()
		n.nextStep = 0
		n.mu.Unlock()
		return nil

	case "trigger":
		_, err := n.emitNextStep(ctx, out)
		return err
	}
	return nil
}

func (n *MetroSourceNode) emitNextStep(ctx context.Context, out nebula.Emitter) (int64, error) {
	n.mu.Lock()
	step := n.nextStep
	n.nextStep++
	n.mu.Unlock()

	stepVal, err := nebula.NumberValue(float64(step))
	if err != nil {
		return step, err
	}
	phase := float64(step%int64(n.barSteps)) / float64(n.barSteps)
	phaseVal, err := nebula.NumberValue(math.Round(phase*10000) / 10000)
	if err != nil {
		return step, err
	}

	if err := out.Emit(ctx, "step", stepVal); err != nil {
		return step, err
	}
	if err := out.Emit(ctx, "phase", phaseVal); err != nil {
		return step, err
	}
	if step%int64(n.barSteps) == 0 {
		if err := out.Emit(ctx, "bar", nebula.BangValue()); err != nil {
			return step, err
		}
	}
	return step, out.Emit(ctx, "tick", nebula.BangValue())
}

// Close implements nebula.Node.
func (n *MetroSourceNode) Close() error { return nil }
