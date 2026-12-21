// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// AudioDelayID is the node type identifier for transform/audio-delay@1 (MSP [svf~] + [tapin~]/[tapout~]).
var AudioDelayID = nodegraph.MustParseTypeID("transform/audio-delay@1")

const (
	minSVFCutoffHz  = 80.0
	maxSVFCutoffHz  = 18000.0
	maxSVFResonance = 0.92
	minDelayMs      = 10.0
	maxDelayMs      = 1500.0
	maxDelayFeedbk  = 0.92
)

// AudioDelayState is emitted on transform/audio-delay@1.state for Studio tap inspection.
type AudioDelayState struct {
	FilterMode string  `json:"filter_mode"`
	CutoffHz   float64 `json:"cutoff_hz"`
	Resonance  float64 `json:"resonance"`
	DelayMs    float64 `json:"delay_ms"`
	Feedback   float64 `json:"feedback"`
	Mix        float64 `json:"mix"`
	PingPong   bool    `json:"ping_pong"`
	RMS        float64 `json:"rms"`
}

// AudioDelayDescriptor returns the NodeDescriptor for transform/audio-delay@1.
func AudioDelayDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          AudioDelayID,
			Description: "MSP-style stereo resonant state-variable filter ([svf~]) and ping-pong tape dub delay ([tapin~]/[tapout~]) with soft saturation and live modulation inlets.",
			Inlets: []nodegraph.PortDef{
				{Name: "pcm", Type: nebula.TypeAudioPCM, Required: true, Description: "Upstream stereo or mono audio/pcm stream (hot)."},
				{Name: "cutoff_hz", Type: nodegraph.TypeNumber, Description: "Dynamic SVF filter cutoff frequency override 80..18000 Hz (cold)."},
				{Name: "resonance", Type: nodegraph.TypeNumber, Description: "Dynamic SVF filter resonance override 0.0..0.92 (cold)."},
				{Name: "delay_ms", Type: nodegraph.TypeNumber, Description: "Dynamic echo delay time override 10..1500 ms (cold)."},
				{Name: "feedback", Type: nodegraph.TypeNumber, Description: "Dynamic delay feedback override 0.0..0.92 (cold)."},
				{Name: "mix", Type: nodegraph.TypeNumber, Description: "Dynamic wet/dry balance override 0.0..1.0 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "pcm", Type: nebula.TypeAudioPCM, Description: "Filtered and delayed stereo audio/pcm stream."},
				{Name: "state", Type: nodegraph.TypeJSON, Description: "Active DSP filter/delay telemetry JSON."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "filter_mode",
					Type:        nodegraph.ParamString,
					Default:     "lowpass",
					Enum:        []string{"lowpass", "bandpass", "highpass", "bypass"},
					Description: "Trapezoidal state-variable filter response.",
				},
				{
					Name:        "cutoff_hz",
					Type:        nodegraph.ParamNumber,
					Default:     2400.0,
					Min:         nodegraph.FloatBound(minSVFCutoffHz),
					Max:         nodegraph.FloatBound(maxSVFCutoffHz),
					Description: "Default SVF filter cutoff frequency in Hz.",
				},
				{
					Name:        "resonance",
					Type:        nodegraph.ParamNumber,
					Default:     0.38,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(maxSVFResonance),
					Description: "Default SVF filter resonance (0 = gentle, 0.85 = acid peak).",
				},
				{
					Name:        "delay_ms",
					Type:        nodegraph.ParamNumber,
					Default:     368.0,
					Min:         nodegraph.FloatBound(minDelayMs),
					Max:         nodegraph.FloatBound(maxDelayMs),
					Description: "Delay tap time in milliseconds (368 ms = dotted 8th at 122 BPM).",
				},
				{
					Name:        "feedback",
					Type:        nodegraph.ParamNumber,
					Default:     0.48,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(maxDelayFeedbk),
					Description: "Delay regeneration feedback ratio.",
				},
				{
					Name:        "mix",
					Type:        nodegraph.ParamNumber,
					Default:     0.36,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(1.0),
					Description: "Wet/dry echo mix (0 = filtered dry only, 1 = 100% wet delay).",
				},
				{
					Name:        "ping_pong",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Cross-feed left and right delay taps for wide stereo ping-pong echoes.",
				},
				{
					Name:        "drive",
					Type:        nodegraph.ParamNumber,
					Default:     1.15,
					Min:         nodegraph.FloatBound(0.5),
					Max:         nodegraph.FloatBound(3.0),
					Description: "Soft-clip tanh tape saturation drive inside the feedback loop.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"pcm":       true,
			"cutoff_hz": false,
			"resonance": false,
			"delay_ms":  false,
			"feedback":  false,
			"mix":       false,
		},
		Factory: newAudioDelayNode,
	}
}

// AudioDelayNode is the runtime instance for transform/audio-delay@1.
type AudioDelayNode struct {
	filterMode  string
	defCutoffHz float64
	defRes      float64
	defDelayMs  float64
	defFeedback float64
	defMix      float64
	pingPong    bool
	drive       float64

	mu       sync.Mutex
	ringRate int
	ringSize int // power-of-two capacity >= maxDelayMs * sampleRate
	ringL    []float32
	ringR    []float32
	writeIdx int

	// Cytomic trapezoidal SVF integrators (L/R) + 1-pole parameter smoothers:
	ic1eqL, ic2eqL float64
	ic1eqR, ic2eqR float64
	smoothCutoff   float64
	smoothDelayF   float64
	outL, outR     []float32
}

func newAudioDelayNode(init nebula.NodeInit) (nebula.Node, error) {
	mode := strings.ToLower(strings.TrimSpace(init.Params.String("filter_mode", "lowpass")))
	switch mode {
	case "lowpass", "bandpass", "highpass", "bypass":
	default:
		return nil, fmt.Errorf("%w: unsupported filter_mode %q", nodegraph.ErrInvalidParam, mode)
	}
	cutoff := init.Params.Float("cutoff_hz", 2400.0)
	if math.IsNaN(cutoff) || math.IsInf(cutoff, 0) || cutoff < minSVFCutoffHz || cutoff > maxSVFCutoffHz {
		return nil, fmt.Errorf("%w: cutoff_hz %v outside %v..%v", nodegraph.ErrInvalidParam, cutoff, minSVFCutoffHz, maxSVFCutoffHz)
	}
	res := init.Params.Float("resonance", 0.38)
	if math.IsNaN(res) || math.IsInf(res, 0) || res < 0 || res > maxSVFResonance {
		return nil, fmt.Errorf("%w: resonance %v outside 0..%v", nodegraph.ErrInvalidParam, res, maxSVFResonance)
	}
	delayMs := init.Params.Float("delay_ms", 368.0)
	if math.IsNaN(delayMs) || math.IsInf(delayMs, 0) || delayMs < minDelayMs || delayMs > maxDelayMs {
		return nil, fmt.Errorf("%w: delay_ms %v outside %v..%v", nodegraph.ErrInvalidParam, delayMs, minDelayMs, maxDelayMs)
	}
	fb := init.Params.Float("feedback", 0.48)
	if math.IsNaN(fb) || math.IsInf(fb, 0) || fb < 0 || fb > maxDelayFeedbk {
		return nil, fmt.Errorf("%w: feedback %v outside 0..%v", nodegraph.ErrInvalidParam, fb, maxDelayFeedbk)
	}
	mix := init.Params.Float("mix", 0.36)
	if math.IsNaN(mix) || math.IsInf(mix, 0) || mix < 0 || mix > 1.0 {
		return nil, fmt.Errorf("%w: mix %v outside 0..1", nodegraph.ErrInvalidParam, mix)
	}
	drive := init.Params.Float("drive", 1.15)
	if math.IsNaN(drive) || math.IsInf(drive, 0) || drive < 0.5 || drive > 3.0 {
		return nil, fmt.Errorf("%w: drive %v outside 0.5..3.0", nodegraph.ErrInvalidParam, drive)
	}

	return &AudioDelayNode{
		filterMode:   mode,
		defCutoffHz:  cutoff,
		defRes:       res,
		defDelayMs:   delayMs,
		defFeedback:  fb,
		defMix:       mix,
		pingPong:     init.Params.Bool("ping_pong", true),
		drive:        drive,
		smoothCutoff: cutoff,
	}, nil
}

func readClampedInlet(state nebula.InletState, name string, fallback, lo, hi float64) float64 {
	if v, ok := state.Get(name); ok {
		if f, ok := v.Number(); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return min(max(f, lo), hi)
		}
	}
	return fallback
}

// OnInput implements nebula.InputNode.
func (n *AudioDelayNode) OnInput(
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
		return fmt.Errorf("%w: audio-delay expects audio/pcm value", nebula.ErrInvalidValue)
	}

	targetCutoff := readClampedInlet(state, "cutoff_hz", n.defCutoffHz, minSVFCutoffHz, maxSVFCutoffHz)
	res := readClampedInlet(state, "resonance", n.defRes, 0.0, maxSVFResonance)
	delayMs := readClampedInlet(state, "delay_ms", n.defDelayMs, minDelayMs, maxDelayMs)
	fb := readClampedInlet(state, "feedback", n.defFeedback, 0.0, maxDelayFeedbk)
	mix := readClampedInlet(state, "mix", n.defMix, 0.0, 1.0)

	sr := aud.SampleRate()
	inL, inR := aud.Stereo()
	frames := min(len(inL), len(inR))
	nyquistCap := min(maxSVFCutoffHz, 0.44*float64(sr))
	targetCutoff = min(targetCutoff, nyquistCap)
	targetDelayF := (delayMs * 0.001) * float64(sr)

	n.mu.Lock()
	n.ensureDelayRingLocked(sr, frames)
	if n.smoothDelayF <= 0 {
		n.smoothDelayF = targetDelayF
	}

	mask := n.ringSize - 1
	k := 2.0 - 1.90*res // damping factor in [0.252, 2.0]
	driveNorm := 1.0 / math.Tanh(n.drive)
	dryGain := 1.0 - 0.35*mix
	wetGain := mix

	for i := range frames {
		// Smooth cutoff & delay tap per sample to eliminate zipper noise during live slider/LFO sweeps.
		n.smoothCutoff += 0.004 * (targetCutoff - n.smoothCutoff)
		n.smoothDelayF += 0.0015 * (targetDelayF - n.smoothDelayF)

		xL := float64(inL[i])
		xR := float64(inR[i])

		if n.filterMode != "bypass" {
			fc := min(max(n.smoothCutoff, minSVFCutoffHz), nyquistCap)
			g := math.Tan(math.Pi * fc / float64(sr))
			a1 := 1.0 / (1.0 + g*(g+k))
			a2 := g * a1
			a3 := g * a2

			// Left channel trapezoidal SVF:
			v3L := xL - n.ic2eqL
			v1L := a1*n.ic1eqL + a2*v3L
			v2L := n.ic2eqL + a2*n.ic1eqL + a3*v3L
			n.ic1eqL = 2.0*v1L - n.ic1eqL
			n.ic2eqL = 2.0*v2L - n.ic2eqL

			// Right channel trapezoidal SVF:
			v3R := xR - n.ic2eqR
			v1R := a1*n.ic1eqR + a2*v3R
			v2R := n.ic2eqR + a2*n.ic1eqR + a3*v3R
			n.ic1eqR = 2.0*v1R - n.ic1eqR
			n.ic2eqR = 2.0*v2R - n.ic2eqR

			switch n.filterMode {
			case "lowpass":
				xL, xR = v2L, v2R
			case "bandpass":
				xL, xR = v1L, v1R
			case "highpass":
				xL = xL - k*v1L - v2L
				xR = xR - k*v1R - v2R
			}
		}

		// Fractional linear-interpolated read from circular delay line:
		delayF := min(max(n.smoothDelayF, 1.0), float64(n.ringSize-4))
		dInt := int(delayF)
		frac := delayF - float64(dInt)
		idx0 := (n.writeIdx - dInt) & mask
		idx1 := (idx0 - 1) & mask
		tapL := float64(n.ringL[idx0])*(1.0-frac) + float64(n.ringL[idx1])*frac
		tapR := float64(n.ringR[idx0])*(1.0-frac) + float64(n.ringR[idx1])*frac

		var feedL, feedR float64
		if n.pingPong {
			// Stereo ping-pong: pan input slightly left + cross-couple R->L and L->R echoes.
			feedL = 0.75*xL + tapR*fb
			feedR = 0.35*xR + tapL*fb
		} else {
			feedL = xL + tapL*fb
			feedR = xR + tapR*fb
		}

		// Soft tape saturation inside the delay feedback loop prevents runaway or clipping.
		satL := math.Tanh(feedL*n.drive) * driveNorm
		satR := math.Tanh(feedR*n.drive) * driveNorm
		if math.IsNaN(satL) || math.IsInf(satL, 0) {
			satL = 0
		}
		if math.IsNaN(satR) || math.IsInf(satR, 0) {
			satR = 0
		}
		n.ringL[n.writeIdx] = float32(satL)
		n.ringR[n.writeIdx] = float32(satR)
		n.writeIdx = (n.writeIdx + 1) & mask

		n.outL[i] = float32(min(max(xL*dryGain+tapL*wetGain, -1.0), 1.0))
		n.outR[i] = float32(min(max(xR*dryGain+tapR*wetGain, -1.0), 1.0))
	}

	outBuf, err := nebula.NewAudioBuffer(sr, n.outL[:frames], n.outR[:frames], aud.PTSSec(), aud.Seq())
	curCutoff := math.Round(n.smoothCutoff*10) / 10
	n.mu.Unlock()
	if err != nil {
		return err
	}

	pcmVal, err := nebula.AudioValue(outBuf)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "pcm", pcmVal); err != nil {
		return err
	}

	st := AudioDelayState{
		FilterMode: n.filterMode,
		CutoffHz:   curCutoff,
		Resonance:  math.Round(res*1000) / 1000,
		DelayMs:    math.Round(delayMs*100) / 100,
		Feedback:   math.Round(fb*1000) / 1000,
		Mix:        math.Round(mix*1000) / 1000,
		PingPong:   n.pingPong,
		RMS:        math.Round(outBuf.CombinedRMS()*10000) / 10000,
	}
	rawState, err := json.Marshal(st)
	if err != nil {
		return err
	}
	stateVal, err := nebula.JSONValue(rawState)
	if err != nil {
		return err
	}
	return out.Emit(ctx, "state", stateVal)
}

func (n *AudioDelayNode) ensureDelayRingLocked(sampleRate, frames int) {
	if n.ringRate != sampleRate || n.ringSize == 0 {
		need := int(math.Ceil((maxDelayMs*0.001)*float64(sampleRate))) + 64
		capPow2 := 2048
		for capPow2 < need {
			capPow2 <<= 1
		}
		n.ringRate = sampleRate
		n.ringSize = capPow2
		n.ringL = make([]float32, capPow2)
		n.ringR = make([]float32, capPow2)
		n.writeIdx = 0
		n.ic1eqL, n.ic2eqL = 0, 0
		n.ic1eqR, n.ic2eqR = 0, 0
	}
	if cap(n.outL) < frames {
		n.outL = make([]float32, frames)
		n.outR = make([]float32, frames)
	} else {
		n.outL = n.outL[:frames]
		n.outR = n.outR[:frames]
	}
}

// Close implements nebula.Node.
func (n *AudioDelayNode) Close() error { return nil }
