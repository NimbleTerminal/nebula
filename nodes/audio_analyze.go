// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"sync"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// AudioAnalyzeID is the node type identifier for transform/audio-analyze@1.
var AudioAnalyzeID = nodegraph.MustParseTypeID("transform/audio-analyze@1")

const (
	minAnalyzerBands = 8
	maxAnalyzerBands = 64
	minFFTSize       = 256
	maxFFTSize       = 2048
)

// AudioUniformsPayload is emitted on transform/audio-analyze@1.uniforms.
// Its "params" array aligns directly with gpu/shader@1's ShaderUniforms:
//   - uni.params[0] = vec4(bass, mid, treble, feedback_mix)
//   - uni.params[1] = vec4(rms, peak, beat_env, centroid_norm)
//   - uni.params[2] = vec4(band0, band1, band2, band3)
//   - uni.params[3] = vec4(band4, band5, band6, band7)
type AudioUniformsPayload struct {
	Params     [16]float64 `json:"params"`
	PTSSec     float64     `json:"pts_sec"`
	RMS        float64     `json:"rms"`
	Peak       float64     `json:"peak"`
	DBFS       float64     `json:"dbfs"`
	Bass       float64     `json:"bass"`
	Mid        float64     `json:"mid"`
	Treble     float64     `json:"treble"`
	CentroidHz float64     `json:"centroid_hz"`
	Beat       bool        `json:"beat"`
}

// AudioAnalyzeDescriptor returns the NodeDescriptor for transform/audio-analyze@1.
func AudioAnalyzeDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          AudioAnalyzeID,
			Description: "Computes real-time Hann-windowed FFT spectrum tables, smoothed bass/mid/treble envelopes, beat/onset events, and gpu/shader@1-compatible JSON uniforms from audio/pcm blocks.",
			Inlets: []nodegraph.PortDef{
				{Name: "pcm", Type: nebula.TypeAudioPCM, Required: true, Description: "Upstream stereo or mono PCM audio block (hot)."},
				{Name: "smoothing", Type: nodegraph.TypeNumber, Description: "Temporal envelope smoothing override 0.0..0.95 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "spectrum", Type: nodegraph.TypeTable, Description: "Log-frequency FFT spectrum table (band, label, freq_hz, magnitude, db) ready for surface/ntcharts@1."},
				{Name: "uniforms", Type: nodegraph.TypeJSON, Description: "Shadertoy-compatible JSON uniforms {\"params\":[bass,mid,treble,feedback_mix,rms,peak,beat,centroid,b0..b7]} ready for gpu/shader@1.uniforms."},
				{Name: "energy", Type: nodegraph.TypeNumber, Description: "Smoothed normalized overall audio energy 0.0..1.0."},
				{Name: "bass", Type: nodegraph.TypeNumber, Description: "Smoothed normalized low-frequency (20..250 Hz) energy 0.0..1.0."},
				{Name: "beat", Type: nodegraph.TypeEvent, Description: "Edge-triggered bang emitted on transient low-frequency beat onsets."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "bands",
					Type:        nodegraph.ParamInt,
					Default:     16,
					Min:         nodegraph.FloatBound(minAnalyzerBands),
					Max:         nodegraph.FloatBound(maxAnalyzerBands),
					Description: "Number of log-spaced frequency bands in the emitted spectrum table.",
				},
				{
					Name:        "fft_size",
					Type:        nodegraph.ParamInt,
					Default:     512,
					Min:         nodegraph.FloatBound(minFFTSize),
					Max:         nodegraph.FloatBound(maxFFTSize),
					Description: "Power-of-two FFT window size in frames (256, 512, 1024, or 2048).",
				},
				{
					Name:        "smoothing",
					Type:        nodegraph.ParamNumber,
					Default:     0.45,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(0.95),
					Description: "Exponential temporal smoothing factor across successive audio blocks.",
				},
				{
					Name:        "beat_threshold",
					Type:        nodegraph.ParamNumber,
					Default:     1.30,
					Min:         nodegraph.FloatBound(1.05),
					Max:         nodegraph.FloatBound(4.0),
					Description: "Low-frequency flux ratio above rolling average required to trigger a beat event.",
				},
				{
					Name:        "beat_cooldown_ms",
					Type:        nodegraph.ParamInt,
					Default:     180,
					Min:         nodegraph.FloatBound(40),
					Max:         nodegraph.FloatBound(2000),
					Description: "Minimum refractory interval in milliseconds between beat bang events.",
				},
				{
					Name:        "feedback_mix",
					Type:        nodegraph.ParamNumber,
					Default:     0.72,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(0.98),
					Description: "Temporal feedback factor placed in params[3] (uni.params[0].w) for downstream gpu/shader@1 passes.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"pcm":       true,
			"smoothing": false,
		},
		Factory: newAudioAnalyzeNode,
	}
}

// AudioAnalyzeNode is the runtime instance for transform/audio-analyze@1.
type AudioAnalyzeNode struct {
	bands            int
	fftSize          int
	defaultSmoothing float64
	beatThreshold    float64
	beatCooldownSec  float64
	feedbackMix      float64
	hann             []float64

	mu           sync.Mutex
	fftRe        []float64
	fftIm        []float64
	smoothBands  []float64
	smoothShader [8]float64
	smoothRMS    float64
	smoothBass   float64
	smoothMid    float64
	smoothTreble float64
	rollingBass  float64
	beatEnv      float64
	lastBeatPTS  float64
	hasBeatPTS   bool
}

func newAudioAnalyzeNode(init nebula.NodeInit) (nebula.Node, error) {
	bands := int(init.Params.Int("bands", 16))
	if bands < minAnalyzerBands || bands > maxAnalyzerBands {
		return nil, fmt.Errorf("%w: bands %d outside %d..%d", nodegraph.ErrInvalidParam, bands, minAnalyzerBands, maxAnalyzerBands)
	}
	fftSize := int(init.Params.Int("fft_size", 512))
	if fftSize < minFFTSize || fftSize > maxFFTSize || (fftSize&(fftSize-1)) != 0 {
		return nil, fmt.Errorf("%w: fft_size %d must be a power of two in %d..%d", nodegraph.ErrInvalidParam, fftSize, minFFTSize, maxFFTSize)
	}
	smoothing := init.Params.Float("smoothing", 0.45)
	if math.IsNaN(smoothing) || math.IsInf(smoothing, 0) || smoothing < 0 || smoothing > 0.95 {
		return nil, fmt.Errorf("%w: smoothing %v outside 0..0.95", nodegraph.ErrInvalidParam, smoothing)
	}
	beatThresh := init.Params.Float("beat_threshold", 1.30)
	if math.IsNaN(beatThresh) || math.IsInf(beatThresh, 0) || beatThresh < 1.05 || beatThresh > 4.0 {
		return nil, fmt.Errorf("%w: beat_threshold %v outside 1.05..4.0", nodegraph.ErrInvalidParam, beatThresh)
	}
	cooldownMs := init.Params.Int("beat_cooldown_ms", 180)
	if cooldownMs < 40 || cooldownMs > 2000 {
		return nil, fmt.Errorf("%w: beat_cooldown_ms %d outside 40..2000", nodegraph.ErrInvalidParam, cooldownMs)
	}
	fbMix := init.Params.Float("feedback_mix", 0.72)
	if math.IsNaN(fbMix) || math.IsInf(fbMix, 0) || fbMix < 0 || fbMix > 0.98 {
		return nil, fmt.Errorf("%w: feedback_mix %v outside 0..0.98", nodegraph.ErrInvalidParam, fbMix)
	}

	hann := make([]float64, fftSize)
	denom := float64(max(1, fftSize-1))
	for i := range fftSize {
		hann[i] = 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/denom))
	}

	return &AudioAnalyzeNode{
		bands:            bands,
		fftSize:          fftSize,
		defaultSmoothing: smoothing,
		beatThreshold:    beatThresh,
		beatCooldownSec:  float64(cooldownMs) / 1000.0,
		feedbackMix:      fbMix,
		hann:             hann,
		fftRe:            make([]float64, fftSize),
		fftIm:            make([]float64, fftSize),
		smoothBands:      make([]float64, bands),
	}, nil
}

// OnInput implements nebula.InputNode.
func (n *AudioAnalyzeNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if inlet != "pcm" {
		return nil
	}
	aud, ok := val.Audio()
	if !ok || aud == nil {
		return fmt.Errorf("%w: audio-analyze expects audio/pcm value", nebula.ErrInvalidValue)
	}

	smoothing := n.defaultSmoothing
	if sv, ok := state.Get("smoothing"); ok {
		if sm, ok := sv.Number(); ok && !math.IsNaN(sm) && !math.IsInf(sm, 0) {
			smoothing = min(max(sm, 0.0), 0.95)
		}
	}

	mono := aud.Mono()
	sr := aud.SampleRate()
	ptsSec := aud.PTSSec()

	n.mu.Lock()
	clear(n.fftRe)
	clear(n.fftIm)
	// Window the latest fftSize samples from mono.
	srcStart := 0
	if len(mono) > n.fftSize {
		srcStart = len(mono) - n.fftSize
	}
	copyCount := min(len(mono)-srcStart, n.fftSize)
	for i := range copyCount {
		n.fftRe[i] = float64(mono[srcStart+i]) * n.hann[i]
	}
	radix2FFTInPlace(n.fftRe, n.fftIm)

	half := n.fftSize / 2
	binHz := float64(sr) / float64(n.fftSize)
	normScale := 4.0 / float64(n.fftSize)

	mags := make([]float64, half)
	var weightedFreq, totalMag float64
	var rawBass, rawMid, rawTreble float64
	var cntBass, cntMid, cntTreble int

	for k := 1; k < half; k++ {
		mag := math.Hypot(n.fftRe[k], n.fftIm[k]) * normScale
		mags[k] = mag
		freq := float64(k) * binHz
		weightedFreq += freq * mag
		totalMag += mag

		switch {
		case freq <= 250.0:
			rawBass += mag
			cntBass++
		case freq <= 2400.0:
			rawMid += mag
			cntMid++
		case freq <= 14000.0:
			rawTreble += mag
			cntTreble++
		}
	}

	if cntBass > 0 {
		rawBass = min(1.0, (rawBass/float64(cntBass))*5.5)
	}
	if cntMid > 0 {
		rawMid = min(1.0, (rawMid/float64(cntMid))*9.0)
	}
	if cntTreble > 0 {
		rawTreble = min(1.0, (rawTreble/float64(cntTreble))*16.0)
	}

	centroidHz := 0.0
	if totalMag > 1e-9 {
		centroidHz = weightedFreq / totalMag
	}
	nyquist := max(1000.0, float64(sr)*0.5)
	centroidNorm := min(max(centroidHz/(nyquist*0.45), 0.0), 1.0)

	alpha := 1.0 - smoothing
	rawRMS := min(1.0, aud.CombinedRMS()*2.4)
	n.smoothRMS = smoothing*n.smoothRMS + alpha*rawRMS
	n.smoothBass = smoothing*n.smoothBass + alpha*rawBass
	n.smoothMid = smoothing*n.smoothMid + alpha*rawMid
	n.smoothTreble = smoothing*n.smoothTreble + alpha*rawTreble

	// Beat / transient onset detection on low-frequency energy.
	prevAvg := n.rollingBass
	n.rollingBass = 0.86*n.rollingBass + 0.14*rawBass
	beatFired := false
	cooldownOK := !n.hasBeatPTS || ptsSec < n.lastBeatPTS || (ptsSec-n.lastBeatPTS) >= n.beatCooldownSec
	if rawBass > 0.08 && rawBass > max(0.05, prevAvg*n.beatThreshold) && cooldownOK {
		beatFired = true
		n.lastBeatPTS = ptsSec
		n.hasBeatPTS = true
		n.beatEnv = 1.0
	} else {
		n.beatEnv *= 0.78
	}

	// Log-spaced spectrum bands [30 Hz .. min(16000 Hz, nyquist*0.95)].
	minF := 30.0
	maxF := min(16000.0, nyquist*0.95)
	if maxF <= minF*1.5 {
		maxF = nyquist * 0.95
	}
	logRatio := math.Log(maxF / minF)

	bandIdxCol := make([]float64, n.bands)
	bandLabels := make([]string, n.bands)
	bandFreqs := make([]float64, n.bands)
	bandMags := make([]float64, n.bands)
	bandDBs := make([]float64, n.bands)

	for b := range n.bands {
		f0 := minF * math.Exp(logRatio*float64(b)/float64(n.bands))
		f1 := minF * math.Exp(logRatio*float64(b+1)/float64(n.bands))
		fc := math.Sqrt(f0 * f1)
		k0 := max(1, int(math.Floor(f0/binHz)))
		k1 := min(half-1, max(k0, int(math.Ceil(f1/binHz))))

		var peakBin float64
		for k := k0; k <= k1; k++ {
			if mags[k] > peakBin {
				peakBin = mags[k]
			}
		}
		// Frequency-tilt compensation so mid/high harmonics read clearly alongside bass.
		tilt := 1.8 + 0.8*math.Log10(max(1.0, fc/80.0))
		scaled := min(1.0, peakBin*tilt)
		n.smoothBands[b] = smoothing*n.smoothBands[b] + alpha*scaled

		valMag := math.Round(n.smoothBands[b]*10000) / 10000
		bandIdxCol[b] = float64(b)
		bandLabels[b] = formatFreqLabel(fc)
		bandFreqs[b] = math.Round(fc*10) / 10
		bandMags[b] = valMag
		db := -96.0
		if valMag > 1.5848931924611134e-5 {
			db = max(-96.0, math.Round(20.0*math.Log10(valMag)*100)/100)
		}
		bandDBs[b] = db
	}

	// Condense into 8 canonical shader bands for uni.params[2..3].
	for sb := range 8 {
		lo := (sb * n.bands) / 8
		hi := max(((sb+1)*n.bands)/8, lo+1)
		var sum float64
		cnt := 0
		for i := lo; i < hi && i < n.bands; i++ {
			sum += n.smoothBands[i]
			cnt++
		}
		if cnt > 0 {
			n.smoothShader[sb] = math.Round((sum/float64(cnt))*10000) / 10000
		}
	}

	sRMS := math.Round(n.smoothRMS*10000) / 10000
	sBass := math.Round(n.smoothBass*10000) / 10000
	sMid := math.Round(n.smoothMid*10000) / 10000
	sTreble := math.Round(n.smoothTreble*10000) / 10000
	sBeatEnv := math.Round(n.beatEnv*10000) / 10000
	sCentNorm := math.Round(centroidNorm*10000) / 10000
	shaderBands := n.smoothShader
	n.mu.Unlock()

	tbl, err := nebula.NewTable("spectrum", "", []nebula.Column{
		{Name: "band", Kind: nebula.ColumnNumber, Numbers: bandIdxCol},
		{Name: "label", Kind: nebula.ColumnString, Strings: bandLabels},
		{Name: "freq_hz", Kind: nebula.ColumnNumber, Numbers: bandFreqs},
		{Name: "magnitude", Kind: nebula.ColumnNumber, Numbers: bandMags},
		{Name: "db", Kind: nebula.ColumnNumber, Numbers: bandDBs},
	})
	if err != nil {
		return err
	}
	tblVal, err := nebula.TableValue(tbl)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "spectrum", tblVal); err != nil {
		return err
	}

	var uniParams [16]float64
	uniParams[0] = sBass
	uniParams[1] = sMid
	uniParams[2] = sTreble
	uniParams[3] = n.feedbackMix
	uniParams[4] = sRMS
	uniParams[5] = math.Round(min(1.0, aud.CombinedPeak())*10000) / 10000
	uniParams[6] = sBeatEnv
	uniParams[7] = sCentNorm
	for i := range 8 {
		uniParams[8+i] = shaderBands[i]
	}

	uniPayload := AudioUniformsPayload{
		Params:     uniParams,
		PTSSec:     math.Round(ptsSec*10000) / 10000,
		RMS:        sRMS,
		Peak:       uniParams[5],
		DBFS:       math.Round(aud.DBFS()*100) / 100,
		Bass:       sBass,
		Mid:        sMid,
		Treble:     sTreble,
		CentroidHz: math.Round(centroidHz*10) / 10,
		Beat:       beatFired,
	}
	rawUni, err := json.Marshal(uniPayload)
	if err != nil {
		return err
	}
	uniVal, err := nebula.JSONValue(rawUni)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "uniforms", uniVal); err != nil {
		return err
	}

	energyVal, err := nebula.NumberValue(sRMS)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "energy", energyVal); err != nil {
		return err
	}

	bassVal, err := nebula.NumberValue(sBass)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "bass", bassVal); err != nil {
		return err
	}

	if beatFired {
		if err := out.Emit(ctx, "beat", nebula.BangValue()); err != nil {
			return err
		}
	}
	return nil
}

// Close implements nebula.Node.
func (n *AudioAnalyzeNode) Close() error { return nil }

func formatFreqLabel(hz float64) string {
	if hz >= 1000.0 {
		return fmt.Sprintf("%.1fk", hz/1000.0)
	}
	return fmt.Sprintf("%.0f", hz)
}

// radix2FFTInPlace computes an in-place iterative Cooley-Tukey radix-2 FFT.
// len(re) == len(im) must be a power of two >= 2.
func radix2FFTInPlace(re, im []float64) {
	n := len(re)
	if n < 2 {
		return
	}
	shift := 64 - bits.Len(uint(n-1))
	for i := 1; i < n; i++ {
		j := int(bits.Reverse64(uint64(i)) >> shift)
		if i < j {
			re[i], re[j] = re[j], re[i]
			im[i], im[j] = im[j], im[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		half := size >> 1
		ang := -2.0 * math.Pi / float64(size)
		wStepRe := math.Cos(ang)
		wStepIm := math.Sin(ang)
		for base := 0; base < n; base += size {
			wRe, wIm := 1.0, 0.0
			for k := range half {
				even := base + k
				odd := even + half
				tRe := wRe*re[odd] - wIm*im[odd]
				tIm := wRe*im[odd] + wIm*re[odd]
				re[odd] = re[even] - tRe
				im[odd] = im[even] - tIm
				re[even] += tRe
				im[even] += tIm
				wRe, wIm = wRe*wStepRe-wIm*wStepIm, wRe*wStepIm+wIm*wStepRe
			}
		}
	}
}
