// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"runtime"
	"time"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// TimerSourceID is the node type identifier for the periodic bang/tick generator.
var TimerSourceID = nodegraph.MustParseTypeID("source/timer@1")

// TimerSourceDescriptor returns the NodeDescriptor for source/timer@1.
func TimerSourceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          TimerSourceID,
			Description: "Emits periodic trigger events and a monotonic tick counter.",
			Outlets: []nodegraph.PortDef{
				{Name: "tick", Type: nodegraph.TypeEvent, Description: "Periodic bang trigger."},
				{Name: "count", Type: nodegraph.TypeNumber, Description: "1-based monotonic tick count."},
			},
			Params: []nodegraph.ParamDef{
				{Name: "interval", Type: nodegraph.ParamDuration, Default: "1s", Description: "Interval between ticks (must be > 0s)."},
				{Name: "immediate", Type: nodegraph.ParamBool, Default: true, Description: "Emit tick 1 immediately on start."},
				{Name: "max_ticks", Type: nodegraph.ParamInt, Default: 0, Min: nodegraph.FloatBound(0), Description: "Optional tick cap (0 = unlimited)."},
			},
			Backends: []string{nebula.BackendName},
		},
		Factory: newTimerSourceNode,
	}
}

type timerSourceNode struct {
	interval  time.Duration
	immediate bool
	maxTicks  int64
}

func newTimerSourceNode(init nebula.NodeInit) (nebula.Node, error) {
	interval, err := init.Params.Duration("interval", time.Second)
	if err != nil || interval <= 0 {
		return nil, fmt.Errorf("%w: timer interval must be > 0", nodegraph.ErrInvalidParam)
	}
	return &timerSourceNode{
		interval:  interval,
		immediate: init.Params.Bool("immediate", true),
		maxTicks:  init.Params.Int("max_ticks", 0),
	}, nil
}

func (n *timerSourceNode) Run(ctx context.Context, out nebula.Emitter) error {
	var count int64
	emitTick := func() error {
		count++
		numVal, err := nebula.NumberValue(float64(count))
		if err != nil {
			return err
		}
		if err := out.Emit(ctx, "count", numVal); err != nil {
			return err
		}
		return out.Emit(ctx, "tick", nebula.BangValue())
	}

	if n.immediate {
		if err := emitTick(); err != nil {
			return err
		}
		if n.maxTicks > 0 && count >= n.maxTicks {
			return nil
		}
	}

	minYield := min(n.interval, time.Millisecond)
	if runtime.GOOS == "js" {
		minYield = min(n.interval, 16*time.Millisecond)
	}
	nextTick := time.Now().Add(n.interval)
	wait := n.interval

	for {
		if err := nebula.SleepYield(ctx, wait); err != nil {
			return nil
		}
		if err := emitTick(); err != nil {
			return err
		}
		if n.maxTicks > 0 && count >= n.maxTicks {
			return nil
		}
		nextTick = nextTick.Add(n.interval)
		wait = time.Until(nextTick)
		if wait < minYield {
			wait = minYield
			nextTick = time.Now().Add(wait)
		}
	}
}

func (n *timerSourceNode) Close() error { return nil }
