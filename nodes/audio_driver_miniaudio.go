// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build (darwin || linux || windows) && !ios && cgo && nebula_miniaudio

package nodes

import (
	"math"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/miniaudio"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

type pcmRendererAdapter struct {
	src            *pcm.Source
	renderPeakBits atomic.Uint32
}

func (a *pcmRendererAdapter) Render(start uint64, left, right []float32) {
	a.src.Render(start, left, right)
	var pk float32
	for _, s := range left {
		if s < 0 {
			s = -s
		}
		if s > pk {
			pk = s
		}
	}
	for _, s := range right {
		if s < 0 {
			s = -s
		}
		if s > pk {
			pk = s
		}
	}
	if pk > 0 {
		for {
			oldBits := a.renderPeakBits.Load()
			if pk <= math.Float32frombits(oldBits) {
				break
			}
			if a.renderPeakBits.CompareAndSwap(oldBits, math.Float32bits(pk)) {
				break
			}
		}
	}
}

func (a *pcmRendererAdapter) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

type miniaudioSink struct {
	mu          sync.Mutex
	opts        miniaudio.Options
	out         *miniaudio.Output
	adapter     *pcmRendererAdapter
	pcmSrc      *pcm.Source
	srcRate     int
	gen         uint64
	nextPTSNs   int64
	interleaved []float32
}

func openPlatformAudioSink(_ string) (audioOutputSink, error) {
	return newMiniaudioSinkWithOptions(miniaudio.Options{})
}

func newMiniaudioSinkWithOptions(opts miniaudio.Options) (audioOutputSink, error) {
	src, err := pcm.New(pcm.Config{
		SampleRate:     ntaudio.SampleRate,
		Channels:       2,
		EngineRate:     ntaudio.SampleRate,
		JitterBuffer:   55 * time.Millisecond,
		BufferCapacity: 1500 * time.Millisecond,
	})
	if err != nil {
		return nil, err
	}
	adapter := &pcmRendererAdapter{src: src}
	out := miniaudio.NewWithOptions(opts)
	if err := out.Start(adapter, output.Config{
		SampleRate:   ntaudio.SampleRate,
		PeriodFrames: 256,
	}); err != nil {
		_ = src.Close()
		// Degrade cleanly on headless CI runners without an audio card.
		return &noopFallbackMiniaudioSink{}, nil
	}
	return &miniaudioSink{
		opts:    opts,
		out:     out,
		adapter: adapter,
		pcmSrc:  src,
		srcRate: ntaudio.SampleRate,
		gen:     1,
	}, nil
}

func (s *miniaudioSink) WriteBlock(sampleRate int, left, right []float32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pcmSrc == nil {
		return nil
	}
	n := min(len(left), len(right))
	if n <= 0 || sampleRate <= 0 {
		return nil
	}
	if sampleRate != s.srcRate {
		newSrc, err := pcm.New(pcm.Config{
			SampleRate:     sampleRate,
			Channels:       2,
			EngineRate:     ntaudio.SampleRate,
			JitterBuffer:   55 * time.Millisecond,
			BufferCapacity: 1500 * time.Millisecond,
		})
		if err == nil {
			_ = s.out.Stop()
			_ = s.pcmSrc.Close()
			s.pcmSrc = newSrc
			s.adapter = &pcmRendererAdapter{src: newSrc}
			s.srcRate = sampleRate
			s.gen++
			s.nextPTSNs = 0
			s.out = miniaudio.NewWithOptions(s.opts)
			_ = s.out.Start(s.adapter, output.Config{
				SampleRate:   ntaudio.SampleRate,
				PeriodFrames: 256,
			})
		}
	}
	if cap(s.interleaved) < n*2 {
		s.interleaved = make([]float32, n*2)
	}
	buf := s.interleaved[:n*2]
	for i := range n {
		buf[i*2] = left[i]
		buf[i*2+1] = right[i]
	}
	accepted, err := s.pcmSrc.WriteFloat32(buf, pcm.ChunkMeta{
		Generation: s.gen,
		PTS:        time.Duration(s.nextPTSNs),
	})
	if err != nil {
		return err
	}
	if accepted {
		s.nextPTSNs += (int64(n) * 1_000_000_000) / int64(s.srcRate)
	}
	return nil
}

func (s *miniaudioSink) SetMuted(m bool) {
	s.mu.Lock()
	if s.pcmSrc != nil {
		s.pcmSrc.SetMuted(m)
	}
	s.mu.Unlock()
}

func (s *miniaudioSink) Backend() string { return "ntaudio/miniaudio" }

func (s *miniaudioSink) RenderedPeak() float64 {
	if s.adapter == nil {
		return 0
	}
	return float64(math.Float32frombits(s.adapter.renderPeakBits.Load()))
}

func (s *miniaudioSink) Flushes() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pcmSrc == nil {
		return 0
	}
	return s.pcmSrc.Flushes()
}

func (s *miniaudioSink) PlayedFrames() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.out == nil {
		return 0
	}
	return s.out.Stats().PlayedFrames
}

func (s *miniaudioSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.out != nil {
		_ = s.out.Stop()
		s.out = nil
	}
	if s.pcmSrc != nil {
		_ = s.pcmSrc.Close()
		s.pcmSrc = nil
	}
	return nil
}

type noopFallbackMiniaudioSink struct{}

func (s *noopFallbackMiniaudioSink) WriteBlock(_ int, _, _ []float32) error { return nil }
func (s *noopFallbackMiniaudioSink) SetMuted(_ bool)                        {}
func (s *noopFallbackMiniaudioSink) Backend() string                        { return "miniaudio-unavailable" }
func (s *noopFallbackMiniaudioSink) Close() error                           { return nil }
