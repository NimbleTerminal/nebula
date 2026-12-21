// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"time"

	"nimbleterminal.dev/ntaudio/output/offline"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// Audio port type and safety bounds.
const (
	// BaseAudioPCM is the namespaced ntnodegraph BaseType for immutable float32
	// PCM audio blocks flowing between Nebula audio source, analyzer, and
	// surface nodes.
	BaseAudioPCM nodegraph.BaseType = "audio/pcm"

	MinAudioSampleRate  = 8000
	MaxAudioSampleRate  = 192000
	MaxAudioBlockFrames = 65536
)

// TypeAudioPCM is the unparameterized DataType for "audio/pcm" ports.
var TypeAudioPCM = nodegraph.DataType{Base: BaseAudioPCM}

// AudioBuffer is an immutable 1- or 2-channel 32-bit float PCM sample block.
// All samples are finite and defensively copied at construction time.
type AudioBuffer struct {
	sampleRate int
	channels   int
	frames     int
	ptsSec     float64
	seq        uint64
	left       []float32
	right      []float32
	peakL      float64
	peakR      float64
	rmsL       float64
	rmsR       float64
}

// NewAudioBuffer constructs an immutable stereo (or mono when right is empty)
// AudioBuffer at sampleRate Hz, sanitizing any non-finite samples to 0.
func NewAudioBuffer(sampleRate int, left, right []float32, ptsSec float64, seq uint64) (*AudioBuffer, error) {
	if sampleRate < MinAudioSampleRate || sampleRate > MaxAudioSampleRate {
		return nil, fmt.Errorf("%w: audio sample rate %d outside %d..%d Hz",
			ErrInvalidValue, sampleRate, MinAudioSampleRate, MaxAudioSampleRate)
	}
	n := len(left)
	if n <= 0 || n > MaxAudioBlockFrames {
		return nil, fmt.Errorf("%w: audio block frame count %d outside 1..%d",
			ErrInvalidValue, n, MaxAudioBlockFrames)
	}
	channels := 2
	if len(right) == 0 {
		channels = 1
	} else if len(right) != n {
		return nil, fmt.Errorf("%w: stereo channel length mismatch (%d vs %d)",
			ErrInvalidValue, n, len(right))
	}

	cpL := make([]float32, n)
	cpR := make([]float32, n)
	var peakL, peakR float64
	var sumSqL, sumSqR float64

	for i := range n {
		lv := sanitizeAudioSample(left[i])
		var rv float32
		if channels == 1 {
			rv = lv
		} else {
			rv = sanitizeAudioSample(right[i])
		}
		cpL[i] = lv
		cpR[i] = rv

		al := math.Abs(float64(lv))
		ar := math.Abs(float64(rv))
		if al > peakL {
			peakL = al
		}
		if ar > peakR {
			peakR = ar
		}
		sumSqL += float64(lv) * float64(lv)
		sumSqR += float64(rv) * float64(rv)
	}

	if math.IsNaN(ptsSec) || math.IsInf(ptsSec, 0) || ptsSec < 0 {
		ptsSec = 0
	}

	invN := 1.0 / float64(n)
	return &AudioBuffer{
		sampleRate: sampleRate,
		channels:   channels,
		frames:     n,
		ptsSec:     ptsSec,
		seq:        seq,
		left:       cpL,
		right:      cpR,
		peakL:      peakL,
		peakR:      peakR,
		rmsL:       math.Sqrt(sumSqL * invN),
		rmsR:       math.Sqrt(sumSqR * invN),
	}, nil
}

// NewMonoAudioBuffer constructs a 1-channel AudioBuffer mirrored to L/R.
func NewMonoAudioBuffer(sampleRate int, mono []float32, ptsSec float64, seq uint64) (*AudioBuffer, error) {
	return NewAudioBuffer(sampleRate, mono, nil, ptsSec, seq)
}

func sanitizeAudioSample(s float32) float32 {
	if math.IsNaN(float64(s)) || math.IsInf(float64(s), 0) {
		return 0
	}
	return s
}

// SampleRate returns the PCM sample rate in Hz.
func (a *AudioBuffer) SampleRate() int {
	if a == nil {
		return 0
	}
	return a.sampleRate
}

// Channels returns 1 (mono) or 2 (stereo).
func (a *AudioBuffer) Channels() int {
	if a == nil {
		return 0
	}
	return a.channels
}

// NumFrames returns the number of sample frames in the block.
func (a *AudioBuffer) NumFrames() int {
	if a == nil {
		return 0
	}
	return a.frames
}

// Duration returns the block duration computed from NumFrames and SampleRate.
func (a *AudioBuffer) Duration() time.Duration {
	if a == nil || a.sampleRate <= 0 || a.frames <= 0 {
		return 0
	}
	return time.Duration((int64(a.frames) * int64(time.Second)) / int64(a.sampleRate))
}

// PTSSec returns the presentation timestamp of the block start in seconds.
func (a *AudioBuffer) PTSSec() float64 {
	if a == nil {
		return 0
	}
	return a.ptsSec
}

// Seq returns the monotonic block sequence number assigned by the source.
func (a *AudioBuffer) Seq() uint64 {
	if a == nil {
		return 0
	}
	return a.seq
}

// Stereo returns defensive copies of the left and right channel float32 slices.
func (a *AudioBuffer) Stereo() (left, right []float32) {
	if a == nil || a.frames == 0 {
		return nil, nil
	}
	cpL := make([]float32, len(a.left))
	cpR := make([]float32, len(a.right))
	copy(cpL, a.left)
	copy(cpR, a.right)
	return cpL, cpR
}

// Mono returns a defensive mono downmix slice ((L+R)*0.5).
func (a *AudioBuffer) Mono() []float32 {
	if a == nil || a.frames == 0 {
		return nil
	}
	out := make([]float32, a.frames)
	if a.channels == 1 {
		copy(out, a.left)
		return out
	}
	for i := range a.frames {
		out[i] = 0.5 * (a.left[i] + a.right[i])
	}
	return out
}

// Peak returns the per-channel peak absolute sample amplitudes.
func (a *AudioBuffer) Peak() (left, right float64) {
	if a == nil {
		return 0, 0
	}
	return a.peakL, a.peakR
}

// RMS returns the per-channel root-mean-square amplitudes.
func (a *AudioBuffer) RMS() (left, right float64) {
	if a == nil {
		return 0, 0
	}
	return a.rmsL, a.rmsR
}

// CombinedRMS returns the stereo root-mean-square amplitude.
func (a *AudioBuffer) CombinedRMS() float64 {
	if a == nil {
		return 0
	}
	return math.Sqrt(0.5 * (a.rmsL*a.rmsL + a.rmsR*a.rmsR))
}

// CombinedPeak returns max(peakL, peakR).
func (a *AudioBuffer) CombinedPeak() float64 {
	if a == nil {
		return 0
	}
	return max(a.peakL, a.peakR)
}

// DBFS returns CombinedRMS in decibels relative to full scale, floored at -96 dBFS.
func (a *AudioBuffer) DBFS() float64 {
	rms := a.CombinedRMS()
	if rms <= 1.5848931924611134e-5 { // 10^(-96/20)
		return -96.0
	}
	db := 20.0 * math.Log10(rms)
	if db < -96.0 {
		return -96.0
	}
	return db
}

// WAVBytes encodes the audio block as a 16-bit stereo RIFF WAVE payload.
func (a *AudioBuffer) WAVBytes() ([]byte, error) {
	if a == nil || a.frames == 0 {
		return nil, fmt.Errorf("%w: empty audio buffer", ErrInvalidValue)
	}
	var buf bytes.Buffer
	if err := offline.WriteWAV(&buf, a.sampleRate, a.left, a.right, offline.WAVPCM16); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func formatAudioPreviewLines(a *AudioBuffer, maxCols, maxRows int) []string {
	if a == nil {
		return []string{"audio/pcm(nil)"}
	}
	hdr := fmt.Sprintf("%d Hz · %dch · %df · t=%.2fs · %.1f dBFS",
		a.sampleRate, a.channels, a.frames, a.ptsSec, a.DBFS())
	lines := []string{truncatePreviewRunes(hdr, maxCols)}
	if maxRows <= 1 {
		return lines
	}

	barW := min(12, max(4, (maxCols-14)/2))
	meter := fmt.Sprintf("L %s · R %s",
		renderAudioMeterBar(a.rmsL, barW),
		renderAudioMeterBar(a.rmsR, barW))
	lines = append(lines, truncatePreviewRunes(meter, maxCols))
	if maxRows <= 2 || a.frames == 0 {
		return lines
	}

	waveCols := min(max(8, maxCols-2), 36)
	lines = append(lines, truncatePreviewRunes(renderAudioSparkline(a.left, a.right, waveCols), maxCols))
	return lines
}

func renderAudioMeterBar(level float64, width int) string {
	if width <= 0 {
		return ""
	}
	clamped := min(max(level*2.2, 0), 1.0)
	filled := int(math.Round(clamped * float64(width)))
	var b strings.Builder
	for i := range width {
		if i < filled {
			b.WriteRune('█')
		} else {
			b.WriteRune('░')
		}
	}
	return b.String()
}

var sparkBlocks = [8]rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}

func renderAudioSparkline(left, right []float32, cols int) string {
	n := min(len(left), len(right))
	if n == 0 || cols <= 0 {
		return ""
	}
	peaks := make([]float64, cols)
	var maxP float64
	for c := range cols {
		lo := (c * n) / cols
		hi := max(((c+1)*n)/cols, lo+1)
		var p float64
		for i := lo; i < hi && i < n; i++ {
			v := 0.5 * (math.Abs(float64(left[i])) + math.Abs(float64(right[i])))
			if v > p {
				p = v
			}
		}
		peaks[c] = p
		if p > maxP {
			maxP = p
		}
	}
	norm := max(maxP, 0.05)
	var b strings.Builder
	for _, p := range peaks {
		idx := int(math.Round(min(p/norm, 1.0) * 7.0))
		b.WriteRune(sparkBlocks[min(max(idx, 0), 7)])
	}
	return b.String()
}
