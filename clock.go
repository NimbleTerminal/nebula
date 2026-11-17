// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"sync"
	"time"
)

// DefaultFPS is Nebula's default global frame clock rate in Hertz.
const DefaultFPS = 60.0

// FrameTick carries timing metadata for a single frame boundary.
type FrameTick struct {
	Seq   uint64
	At    time.Time
	Delta time.Duration
}

// Clock drives frame-synchronous edge delivery and surface rendering.
type Clock interface {
	// Start begins emitting ticks on the returned channel until ctx is canceled.
	Start(ctx context.Context) <-chan FrameTick
}

// TickerClock is a wall-clock frame driver running at a fixed target FPS.
type TickerClock struct {
	interval time.Duration
}

// NewTickerClock constructs a wall-clock Clock running at fps Hertz.
// If fps <= 0, DefaultFPS (60 Hz) is used. Returns an error if fps is NaN/Inf
// or exceeds 10,000 Hz.
func NewTickerClock(fps float64) (*TickerClock, error) {
	if fps == 0 {
		fps = DefaultFPS
	}
	if math.IsNaN(fps) || math.IsInf(fps, 0) || fps < 0 || fps > 10000 {
		return nil, fmt.Errorf("nebula: invalid frame rate %v Hz", fps)
	}
	interval := time.Duration(float64(time.Second) / fps)
	if interval <= 0 {
		interval = time.Millisecond
	}
	return &TickerClock{interval: interval}, nil
}

// Interval returns the frame interval duration.
func (c *TickerClock) Interval() time.Duration {
	if c == nil || c.interval <= 0 {
		return time.Second / 60
	}
	return c.interval
}

// Start implements Clock.
func (c *TickerClock) Start(ctx context.Context) <-chan FrameTick {
	interval := c.Interval()
	minYield := time.Millisecond
	if runtime.GOOS == "js" {
		// In single-threaded GOOS=js GOARCH=wasm, Go's exports.resume() only yields
		// back to the JavaScript event loop when all timers are strictly in the
		// future. Guaranteeing a >= 16ms post-tick sleep prevents CPU-heavy frames
		// from starving browser requestAnimationFrame / Node I/O timers.
		minYield = min(interval, 16*time.Millisecond)
	}
	ch := make(chan FrameTick, 1)
	go func() {
		defer close(ch)
		last := time.Now()
		nextTick := last.Add(interval)
		wait := interval
		var seq uint64
		for {
			if err := SleepYield(ctx, wait); err != nil {
				return
			}
			now := time.Now()
			seq++
			tick := FrameTick{
				Seq:   seq,
				At:    now,
				Delta: now.Sub(last),
			}
			last = now
			// Coalesce if the consumer is momentarily busy so the wall-clock
			// goroutine never blocks indefinitely.
			select {
			case ch <- tick:
			default:
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- tick:
				case <-ctx.Done():
					return
				}
			}
			nextTick = nextTick.Add(interval)
			wait = time.Until(nextTick)
			if wait < minYield {
				wait = minYield
				nextTick = now.Add(wait)
			}
		}
	}()
	return ch
}

// ManualClock is a deterministic, caller-driven Clock for tests and stepped
// offline simulations.
type ManualClock struct {
	mu  sync.Mutex
	now time.Time
	seq uint64
	ch  chan FrameTick
}

// NewManualClock creates a deterministic ManualClock anchored at start (or a
// fixed epoch if start.IsZero()).
//
// Advance blocks until the Engine coordinator receives the emitted FrameTick;
// following Advance with Engine.Barrier guarantees the frame has been
// completely processed.
func NewManualClock(start time.Time) *ManualClock {
	if start.IsZero() {
		start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return &ManualClock{
		now: start,
		ch:  make(chan FrameTick),
	}
}

// Start implements Clock.
func (c *ManualClock) Start(_ context.Context) <-chan FrameTick {
	return c.ch
}

// Advance steps the clock forward by delta and emits one FrameTick.
func (c *ManualClock) Advance(ctx context.Context, delta time.Duration) (FrameTick, error) {
	if delta < 0 {
		delta = 0
	}
	c.mu.Lock()
	c.seq++
	c.now = c.now.Add(delta)
	tick := FrameTick{
		Seq:   c.seq,
		At:    c.now,
		Delta: delta,
	}
	c.mu.Unlock()

	select {
	case c.ch <- tick:
		return tick, nil
	case <-ctx.Done():
		return FrameTick{}, ctx.Err()
	}
}
