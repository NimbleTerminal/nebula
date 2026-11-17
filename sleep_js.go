// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js && wasm

package nebula

import (
	"context"
	"syscall/js"
	"time"
)

// SleepYield pauses the calling goroutine for at least d or until ctx is done.
//
// Under single-threaded GOOS=js GOARCH=wasm, Go's internal time.NewTimer is
// polled inside checkTimeouts() before returning to JavaScript. When multiple
// periodic loops run concurrently and CPU work per frame exceeds a timer's
// interval, one Go timer is always expired whenever another goroutine parks,
// trapping exports.resume() in a synchronous loop that starves the host event
// loop. Scheduling periodic waits through JavaScript's setTimeout parks the
// goroutine on a channel instead of Go's timer heap, guaranteeing Go yields to
// browser/Node I/O and timers between ticks.
func SleepYield(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	global := js.Global()
	setTimeout := global.Get("setTimeout")
	clearTimeout := global.Get("clearTimeout")
	if setTimeout.Type() != js.TypeFunction {
		timer := time.NewTimer(max(time.Millisecond, d))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return ctx.Err()
		}
	}

	ch := make(chan struct{}, 1)
	cb := js.FuncOf(func(js.Value, []js.Value) any {
		select {
		case ch <- struct{}{}:
		default:
		}
		return nil
	})
	defer cb.Release()

	ms := max(1, int(d/time.Millisecond))
	id := setTimeout.Invoke(cb, ms)
	select {
	case <-ctx.Done():
		if clearTimeout.Type() == js.TypeFunction {
			clearTimeout.Invoke(id)
		}
		return ctx.Err()
	case <-ch:
		return ctx.Err()
	}
}
