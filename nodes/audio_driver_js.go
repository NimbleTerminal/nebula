// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js && wasm

package nodes

import (
	"encoding/binary"
	"math"
	"sync"
	"syscall/js"
)

var gestureEvents = []string{"pointerdown", "mousedown", "touchstart", "keydown", "click"}

type webAudioSink struct {
	mu          sync.Mutex
	ctx         js.Value
	doc         js.Value
	hasAudioCtx bool
	muted       bool
	nextPlaySec float64
	byteScratch []byte
	jsU8        js.Value
	jsF32       js.Value
	jsCapFrames int
	unlockFn    js.Func
	hasUnlockFn bool
	noopCatchFn js.Func
	hasNoopFn   bool
}

func openPlatformAudioSink(_ string) (audioOutputSink, error) {
	g := js.Global()
	ctor := g.Get("AudioContext")
	if ctor.IsUndefined() || ctor.IsNull() {
		ctor = g.Get("webkitAudioContext")
	}
	if ctor.IsUndefined() || ctor.IsNull() {
		return &webAudioSink{hasAudioCtx: false}, nil
	}
	var audioCtx js.Value
	ok := func() (created bool) {
		defer func() {
			if recover() != nil {
				created = false
			}
		}()
		audioCtx = ctor.New(map[string]any{"sampleRate": 48000})
		return !audioCtx.IsUndefined() && !audioCtx.IsNull()
	}()
	if !ok {
		ok = func() (created bool) {
			defer func() {
				if recover() != nil {
					created = false
				}
			}()
			audioCtx = ctor.New()
			return !audioCtx.IsUndefined() && !audioCtx.IsNull()
		}()
	}
	if !ok {
		return &webAudioSink{hasAudioCtx: false}, nil
	}

	s := &webAudioSink{
		ctx:         audioCtx,
		hasAudioCtx: true,
		noopCatchFn: js.FuncOf(func(_ js.Value, _ []js.Value) any { return nil }),
		hasNoopFn:   true,
	}
	s.tryResumeLocked()

	// Browsers enforce autoplay policies requiring AudioContext.resume() to run
	// synchronously inside a trusted DOM user-activation handler (click/key/tap).
	doc := g.Get("document")
	if !doc.IsUndefined() && !doc.IsNull() && doc.Get("addEventListener").Type() == js.TypeFunction {
		s.doc = doc
		s.unlockFn = js.FuncOf(func(_ js.Value, _ []js.Value) any {
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.hasAudioCtx {
				return nil
			}
			st := s.contextStateLocked()
			if st == "running" {
				s.detachGestureListenersLocked()
				return nil
			}
			s.tryResumeLocked()
			return nil
		})
		s.hasUnlockFn = true
		opts := map[string]any{"capture": true, "passive": true}
		for _, evName := range gestureEvents {
			doc.Call("addEventListener", evName, s.unlockFn, opts)
		}
	}

	return s, nil
}

func (s *webAudioSink) contextStateLocked() string {
	if !s.hasAudioCtx {
		return ""
	}
	st := s.ctx.Get("state")
	if st.Type() != js.TypeString {
		return ""
	}
	return st.String()
}

func (s *webAudioSink) tryResumeLocked() {
	if !s.hasAudioCtx {
		return
	}
	if s.contextStateLocked() == "suspended" {
		p := s.ctx.Call("resume")
		if s.hasNoopFn && (p.Type() == js.TypeObject || p.Type() == js.TypeFunction) && p.Get("catch").Type() == js.TypeFunction {
			p.Call("catch", s.noopCatchFn)
		}
	}
}

func (s *webAudioSink) detachGestureListenersLocked() {
	if !s.hasUnlockFn {
		return
	}
	if !s.doc.IsUndefined() && !s.doc.IsNull() && s.doc.Get("removeEventListener").Type() == js.TypeFunction {
		opts := map[string]any{"capture": true}
		for _, evName := range gestureEvents {
			s.doc.Call("removeEventListener", evName, s.unlockFn, opts)
		}
	}
	s.unlockFn.Release()
	s.hasUnlockFn = false
}

func (s *webAudioSink) WriteBlock(sampleRate int, left, right []float32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasAudioCtx || s.muted {
		return nil
	}
	n := min(len(left), len(right))
	if n <= 0 || sampleRate <= 0 {
		return nil
	}

	st := s.contextStateLocked()
	if st != "running" {
		s.tryResumeLocked()
		s.nextPlaySec = 0
		return nil
	}
	if s.hasUnlockFn {
		s.detachGestureListenersLocked()
	}

	if cap(s.byteScratch) < n*4 {
		s.byteScratch = make([]byte, n*4)
	}
	raw := s.byteScratch[:n*4]
	if s.jsCapFrames != n {
		s.jsU8 = js.Global().Get("Uint8Array").New(n * 4)
		s.jsF32 = js.Global().Get("Float32Array").New(s.jsU8.Get("buffer"), 0, n)
		s.jsCapFrames = n
	}

	audioBuf := s.ctx.Call("createBuffer", 2, n, sampleRate)

	for i := range n {
		binary.LittleEndian.PutUint32(raw[i*4:i*4+4], math.Float32bits(left[i]))
	}
	js.CopyBytesToJS(s.jsU8, raw)
	audioBuf.Call("getChannelData", 0).Call("set", s.jsF32)

	for i := range n {
		binary.LittleEndian.PutUint32(raw[i*4:i*4+4], math.Float32bits(right[i]))
	}
	js.CopyBytesToJS(s.jsU8, raw)
	audioBuf.Call("getChannelData", 1).Call("set", s.jsF32)

	nowSec := s.ctx.Get("currentTime").Float()
	if s.nextPlaySec < nowSec+0.005 {
		s.nextPlaySec = nowSec + 0.045
	} else if s.nextPlaySec > nowSec+0.60 {
		s.nextPlaySec = nowSec + 0.080
	}

	srcNode := s.ctx.Call("createBufferSource")
	srcNode.Set("buffer", audioBuf)
	srcNode.Call("connect", s.ctx.Get("destination"))
	srcNode.Call("start", s.nextPlaySec)
	s.nextPlaySec += float64(n) / float64(sampleRate)
	return nil
}

func (s *webAudioSink) SetMuted(m bool) {
	s.mu.Lock()
	s.muted = m
	if m {
		s.nextPlaySec = 0
	}
	s.mu.Unlock()
}

func (s *webAudioSink) Backend() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasAudioCtx {
		return "js-headless"
	}
	if s.contextStateLocked() != "running" {
		return "webaudio (click/key to unmute)"
	}
	return "webaudio"
}

func (s *webAudioSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detachGestureListenersLocked()
	if s.hasAudioCtx {
		p := s.ctx.Call("close")
		if s.hasNoopFn && (p.Type() == js.TypeObject || p.Type() == js.TypeFunction) && p.Get("catch").Type() == js.TypeFunction {
			p.Call("catch", s.noopCatchFn)
		}
		s.hasAudioCtx = false
	}
	if s.hasNoopFn {
		s.noopCatchFn.Release()
		s.hasNoopFn = false
	}
	return nil
}
