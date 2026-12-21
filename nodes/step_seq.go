// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// StepSeqID is the node type identifier for transform/step-seq@1 (Max [live.step] + Euclidean sequencer).
var StepSeqID = nodegraph.MustParseTypeID("transform/step-seq@1")

var scaleIntervals = map[string][]int{
	"minor_pentatonic": {0, 3, 5, 7, 10},
	"dorian":           {0, 2, 3, 5, 7, 9, 10},
	"natural_minor":    {0, 2, 3, 5, 7, 8, 10},
	"major":            {0, 2, 4, 5, 7, 9, 11},
	"phrygian":         {0, 1, 3, 5, 7, 8, 10},
	"lydian":           {0, 2, 4, 6, 7, 9, 11},
	"mixolydian":       {0, 2, 4, 5, 7, 9, 10},
	"chromatic":        {0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
}

var noteNames = [12]string{"C", "C#", "D", "Eb", "E", "F", "F#", "G", "Ab", "A", "Bb", "B"}

// StepSeqNotePayload is the deterministic JSON wire payload emitted on transform/step-seq@1.note.
type StepSeqNotePayload struct {
	Notes []int   `json:"notes"`
	Vel   int     `json:"vel"`
	Chan  int     `json:"chan"`
	Prog  int     `json:"prog"`
	Pan   float64 `json:"pan"`
	DurMs float64 `json:"dur_ms"`
	Step  int     `json:"step"`
}

// StepSeqDescriptor returns the NodeDescriptor for transform/step-seq@1.
func StepSeqDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          StepSeqID,
			Description: "Max/MSP-style [live.step] Euclidean polyrhythm & scale-quantized MIDI step sequencer emitting source/audio@1 note JSON, pitch contour, hit bangs, and a live LED step matrix.",
			Inlets: []nodegraph.PortDef{
				{Name: "tick", Type: nodegraph.TypeEvent, Description: "Advances internal step counter by 1 and evaluates the step (hot)."},
				{Name: "step", Type: nodegraph.TypeNumber, Description: "Evaluates at explicit transport step index for phase-locked multi-track sequencing (hot)."},
				{Name: "reset", Type: nodegraph.TypeEvent, Description: "Resets internal step counter to 0 (hot)."},
				{Name: "transpose", Type: nodegraph.TypeNumber, Description: "Dynamic semitone transposition override -24..24 (cold)."},
				{Name: "hits", Type: nodegraph.TypeNumber, Description: "Dynamic Euclidean active pulse count override 0..32 (cold)."},
				{Name: "pan", Type: nodegraph.TypeNumber, Description: "Dynamic stereo pan override -1.0..1.0 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "note", Type: nodegraph.TypeJSON, Description: "MIDI note/chord JSON ready to fan directly into source/audio@1.note."},
				{Name: "pitch", Type: nodegraph.TypeNumber, Description: "Root MIDI note number 0..127 emitted on active steps."},
				{Name: "hit", Type: nodegraph.TypeEvent, Description: "Bang emitted whenever an active step fires."},
				{Name: "grid", Type: nodegraph.TypeString, Description: "Compact 2-line [live.step] LED step strip for on-card preview drawers."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "mode",
					Type:        nodegraph.ParamString,
					Default:     "euclidean",
					Enum:        []string{"euclidean", "arp_up", "arp_down", "arp_pendulum", "pattern", "fifth_pulse"},
					Description: "Rhythmic and melodic contour generator mode.",
				},
				{
					Name:        "scale",
					Type:        nodegraph.ParamString,
					Default:     "dorian",
					Enum:        []string{"minor_pentatonic", "dorian", "natural_minor", "major", "phrygian", "lydian", "mixolydian", "chromatic"},
					Description: "Musical scale quantization table.",
				},
				{
					Name:        "chord",
					Type:        nodegraph.ParamString,
					Default:     "single",
					Enum:        []string{"single", "fifth", "triad", "seventh"},
					Description: "Diatonic chord voicing stacked above each active scale degree.",
				},
				{
					Name:        "root",
					Type:        nodegraph.ParamInt,
					Default:     60,
					Min:         nodegraph.FloatBound(24),
					Max:         nodegraph.FloatBound(96),
					Description: "Root MIDI note (38 = D2 bass, 50 = D3 chords, 62 = D4 lead).",
				},
				{
					Name:        "steps",
					Type:        nodegraph.ParamInt,
					Default:     16,
					Min:         nodegraph.FloatBound(2),
					Max:         nodegraph.FloatBound(32),
					Description: "Pattern cycle length in steps.",
				},
				{
					Name:        "hits",
					Type:        nodegraph.ParamInt,
					Default:     5,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(32),
					Description: "Number of active Bjorklund/Euclidean pulses E(hits, steps).",
				},
				{
					Name:        "rotate",
					Type:        nodegraph.ParamInt,
					Default:     0,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(31),
					Description: "Step rotation offset applied to the Euclidean ring.",
				},
				{
					Name:        "octaves",
					Type:        nodegraph.ParamInt,
					Default:     2,
					Min:         nodegraph.FloatBound(1),
					Max:         nodegraph.FloatBound(4),
					Description: "Octave span traversed across active notes.",
				},
				{
					Name:        "channel",
					Type:        nodegraph.ParamInt,
					Default:     0,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(15),
					Description: "MIDI channel (in synth:live: 0=Electric Grand, 1=Pulse Arp, 2=Sub Pad, 3=Bell Pluck).",
				},
				{
					Name:        "program",
					Type:        nodegraph.ParamInt,
					Default:     0,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(127),
					Description: "SoundFont 2 program number on Bank 0.",
				},
				{
					Name:        "velocity",
					Type:        nodegraph.ParamInt,
					Default:     100,
					Min:         nodegraph.FloatBound(1),
					Max:         nodegraph.FloatBound(127),
					Description: "Base MIDI note-on velocity.",
				},
				{
					Name:        "accent",
					Type:        nodegraph.ParamInt,
					Default:     16,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(40),
					Description: "Extra velocity accent added on downbeat steps (step % 4 == 0).",
				},
				{
					Name:        "dur_ms",
					Type:        nodegraph.ParamNumber,
					Default:     220.0,
					Min:         nodegraph.FloatBound(25.0),
					Max:         nodegraph.FloatBound(4000.0),
					Description: "Note gate duration in milliseconds.",
				},
				{
					Name:        "pan",
					Type:        nodegraph.ParamNumber,
					Default:     0.0,
					Min:         nodegraph.FloatBound(-1.0),
					Max:         nodegraph.FloatBound(1.0),
					Description: "Default stereo pan (-1.0 left .. 0.0 center .. +1.0 right).",
				},
				{
					Name:        "pattern",
					Type:        nodegraph.ParamString,
					Default:     "0,-,2,4,-,3,5,-",
					Description: "Comma-separated scale degrees (or '-' / '.' for rests) used when mode=\"pattern\".",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"tick":      true,
			"step":      true,
			"reset":     true,
			"transpose": false,
			"hits":      false,
			"pan":       false,
		},
		Factory: newStepSeqNode,
	}
}

type patternEntry struct {
	rest   bool
	degree int
}

// StepSeqNode is the runtime instance for transform/step-seq@1.
type StepSeqNode struct {
	mode        string
	scaleName   string
	intervals   []int
	chord       string
	root        int
	steps       int
	defaultHits int
	rotate      int
	octaves     int
	channel     int
	program     int
	velocity    int
	accent      int
	durMs       float64
	defaultPan  float64
	pattern     []patternEntry

	mu      sync.Mutex
	counter int64
}

func newStepSeqNode(init nebula.NodeInit) (nebula.Node, error) {
	mode := strings.ToLower(strings.TrimSpace(init.Params.String("mode", "euclidean")))
	switch mode {
	case "euclidean", "arp_up", "arp_down", "arp_pendulum", "pattern", "fifth_pulse":
	default:
		return nil, fmt.Errorf("%w: unsupported step-seq mode %q", nodegraph.ErrInvalidParam, mode)
	}
	scaleName := strings.ToLower(strings.TrimSpace(init.Params.String("scale", "dorian")))
	intervals, ok := scaleIntervals[scaleName]
	if !ok {
		return nil, fmt.Errorf("%w: unsupported scale %q", nodegraph.ErrInvalidParam, scaleName)
	}
	chord := strings.ToLower(strings.TrimSpace(init.Params.String("chord", "single")))
	switch chord {
	case "single", "fifth", "triad", "seventh":
	default:
		return nil, fmt.Errorf("%w: unsupported chord mode %q", nodegraph.ErrInvalidParam, chord)
	}
	root := int(init.Params.Int("root", 60))
	if root < 24 || root > 96 {
		return nil, fmt.Errorf("%w: root %d outside 24..96", nodegraph.ErrInvalidParam, root)
	}
	steps := int(init.Params.Int("steps", 16))
	if steps < 2 || steps > 32 {
		return nil, fmt.Errorf("%w: steps %d outside 2..32", nodegraph.ErrInvalidParam, steps)
	}
	hits := int(init.Params.Int("hits", 5))
	if hits < 0 || hits > 32 {
		return nil, fmt.Errorf("%w: hits %d outside 0..32", nodegraph.ErrInvalidParam, hits)
	}
	rotate := int(init.Params.Int("rotate", 0))
	if rotate < 0 || rotate > 31 {
		return nil, fmt.Errorf("%w: rotate %d outside 0..31", nodegraph.ErrInvalidParam, rotate)
	}
	octaves := int(init.Params.Int("octaves", 2))
	if octaves < 1 || octaves > 4 {
		return nil, fmt.Errorf("%w: octaves %d outside 1..4", nodegraph.ErrInvalidParam, octaves)
	}
	channel := int(init.Params.Int("channel", 0))
	if channel < 0 || channel > 15 {
		return nil, fmt.Errorf("%w: channel %d outside 0..15", nodegraph.ErrInvalidParam, channel)
	}
	program := int(init.Params.Int("program", 0))
	if program < 0 || program > 127 {
		return nil, fmt.Errorf("%w: program %d outside 0..127", nodegraph.ErrInvalidParam, program)
	}
	vel := int(init.Params.Int("velocity", 100))
	if vel < 1 || vel > 127 {
		return nil, fmt.Errorf("%w: velocity %d outside 1..127", nodegraph.ErrInvalidParam, vel)
	}
	accent := int(init.Params.Int("accent", 16))
	if accent < 0 || accent > 40 {
		return nil, fmt.Errorf("%w: accent %d outside 0..40", nodegraph.ErrInvalidParam, accent)
	}
	durMs := init.Params.Float("dur_ms", 220.0)
	if math.IsNaN(durMs) || math.IsInf(durMs, 0) || durMs < 25.0 || durMs > 4000.0 {
		return nil, fmt.Errorf("%w: dur_ms %v outside 25..4000", nodegraph.ErrInvalidParam, durMs)
	}
	pan := init.Params.Float("pan", 0.0)
	if math.IsNaN(pan) || math.IsInf(pan, 0) || pan < -1.0 || pan > 1.0 {
		return nil, fmt.Errorf("%w: pan %v outside -1..1", nodegraph.ErrInvalidParam, pan)
	}
	patRaw := init.Params.String("pattern", "0,-,2,4,-,3,5,-")
	if len(patRaw) > 512 {
		return nil, fmt.Errorf("%w: pattern exceeds 512 bytes", nodegraph.ErrInvalidParam)
	}
	pat := parseStepPattern(patRaw)

	return &StepSeqNode{
		mode:        mode,
		scaleName:   scaleName,
		intervals:   intervals,
		chord:       chord,
		root:        root,
		steps:       steps,
		defaultHits: hits,
		rotate:      rotate,
		octaves:     octaves,
		channel:     channel,
		program:     program,
		velocity:    vel,
		accent:      accent,
		durMs:       durMs,
		defaultPan:  pan,
		pattern:     pat,
	}, nil
}

func parseStepPattern(raw string) []patternEntry {
	parts := strings.Split(raw, ",")
	out := make([]patternEntry, 0, min(len(parts), 64))
	for _, p := range parts {
		if len(out) >= 64 {
			break
		}
		tok := strings.TrimSpace(p)
		if tok == "" || tok == "-" || tok == "." || strings.EqualFold(tok, "r") || strings.EqualFold(tok, "x") {
			out = append(out, patternEntry{rest: true})
			continue
		}
		deg, err := strconv.Atoi(tok)
		if err != nil {
			out = append(out, patternEntry{rest: true})
			continue
		}
		out = append(out, patternEntry{degree: min(max(deg, -24), 48)})
	}
	if len(out) == 0 {
		out = append(out, patternEntry{degree: 0})
	}
	return out
}

// OnInput implements nebula.InputNode.
func (n *StepSeqNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	var rawStep int64
	switch inlet {
	case "reset":
		n.mu.Lock()
		n.counter = 0
		n.mu.Unlock()
		return nil
	case "tick":
		n.mu.Lock()
		rawStep = n.counter
		n.counter++
		n.mu.Unlock()
	case "step":
		num, ok := val.Number()
		if !ok || math.IsNaN(num) || math.IsInf(num, 0) {
			return nil
		}
		rawStep = int64(math.Floor(num))
	default:
		return nil
	}

	transpose := 0
	if tv, ok := state.Get("transpose"); ok {
		if f, ok := tv.Number(); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
			transpose = min(max(int(math.Round(f)), -24), 24)
		}
	}
	hits := min(max(n.defaultHits, 0), n.steps)
	if hv, ok := state.Get("hits"); ok {
		if f, ok := hv.Number(); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
			hits = min(max(int(math.Round(f)), 0), n.steps)
		}
	}
	pan := n.defaultPan
	if pv, ok := state.Get("pan"); ok {
		if f, ok := pv.Number(); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
			pan = min(max(f, -1.0), 1.0)
		}
	}

	stepInBar := int(((rawStep % int64(n.steps)) + int64(n.steps)) % int64(n.steps))
	activeMask, activeIdx, activeTotal := n.buildStepMask(stepInBar, hits)
	isHit := activeMask[stepInBar]

	var notes []int
	rootPitch := 0
	if isHit {
		degree := n.degreeForStep(rawStep, stepInBar, activeIdx, max(1, activeTotal))
		notes = n.quantizeChord(degree, transpose)
		if len(notes) > 0 {
			rootPitch = notes[0]
		}
	}

	grid := n.renderStepGrid(stepInBar, hits, activeMask, isHit, rootPitch)
	gridVal, err := nebula.StringValue(grid)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "grid", gridVal); err != nil {
		return err
	}

	if !isHit || len(notes) == 0 {
		return nil
	}

	vel := n.velocity
	if stepInBar%4 == 0 {
		vel = min(127, vel+n.accent)
	} else if stepInBar%2 == 1 {
		vel = max(1, vel-6)
	}

	payload := StepSeqNotePayload{
		Notes: notes,
		Vel:   vel,
		Chan:  n.channel,
		Prog:  n.program,
		Pan:   math.Round(pan*1000) / 1000,
		DurMs: math.Round(n.durMs*100) / 100,
		Step:  stepInBar,
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	noteVal, err := nebula.JSONValue(rawJSON)
	if err != nil {
		return err
	}
	pitchVal, err := nebula.NumberValue(float64(rootPitch))
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "pitch", pitchVal); err != nil {
		return err
	}
	if err := out.Emit(ctx, "note", noteVal); err != nil {
		return err
	}
	return out.Emit(ctx, "hit", nebula.BangValue())
}

func (n *StepSeqNode) buildStepMask(curStep, hits int) (mask []bool, curHitOrd, totalHits int) {
	mask = make([]bool, n.steps)
	for s := range n.steps {
		var on bool
		if n.mode == "pattern" {
			on = !n.pattern[s%len(n.pattern)].rest
		} else {
			rotS := ((s - n.rotate) % n.steps)
			if rotS < 0 {
				rotS += n.steps
			}
			on = hits > 0 && ((rotS*hits)%n.steps) < hits
		}
		mask[s] = on
		if on {
			if s == curStep {
				curHitOrd = totalHits
			}
			totalHits++
		}
	}
	return mask, curHitOrd, totalHits
}

func (n *StepSeqNode) degreeForStep(rawStep int64, stepInBar, hitOrd, totalHits int) int {
	scaleLen := len(n.intervals)
	spanDegrees := max(1, scaleLen*n.octaves)
	cycleNum := int((rawStep / int64(n.steps)) & 0x7fff)

	switch n.mode {
	case "pattern":
		return n.pattern[stepInBar%len(n.pattern)].degree
	case "arp_up":
		return (hitOrd + cycleNum) % spanDegrees
	case "arp_down":
		idx := (hitOrd + cycleNum) % spanDegrees
		return (spanDegrees - 1) - idx
	case "arp_pendulum":
		if spanDegrees == 1 {
			return 0
		}
		period := 2*spanDegrees - 2
		pos := (hitOrd + cycleNum*totalHits) % period
		if pos < 0 {
			pos += period
		}
		if pos >= spanDegrees {
			return period - pos
		}
		return pos
	case "fifth_pulse":
		// Alternates root, fifth (degree 4), octave (scaleLen), and fourth (degree 3) for tight basslines.
		bassDegrees := [4]int{0, 4, scaleLen, 3}
		return bassDegrees[(hitOrd+cycleNum)%len(bassDegrees)] % spanDegrees
	default: // "euclidean" melodic contour
		// Deterministic musical walk anchored on root/fifth/third across the scale & octave span.
		phrase := [8]int{0, 2, 4, 3, 6, 4, 5, 1}
		base := phrase[hitOrd%len(phrase)]
		barShift := (cycleNum % 4)
		if barShift == 3 {
			barShift = -1
		}
		deg := (base + barShift) % spanDegrees
		if deg < 0 {
			deg += spanDegrees
		}
		return deg
	}
}

func (n *StepSeqNode) quantizeChord(baseDegree, transposeSemitones int) []int {
	var offsets []int
	switch n.chord {
	case "fifth":
		offsets = []int{0, 4}
	case "triad":
		offsets = []int{0, 2, 4}
	case "seventh":
		offsets = []int{0, 2, 4, 6}
	default:
		offsets = []int{0}
	}
	notes := make([]int, 0, len(offsets))
	for _, off := range offsets {
		midiKey := n.degreeToMIDI(baseDegree+off) + transposeSemitones
		midiKey = min(max(midiKey, 12), 108)
		notes = append(notes, midiKey)
	}
	return notes
}

func (n *StepSeqNode) degreeToMIDI(deg int) int {
	nDeg := len(n.intervals)
	oct := deg / nDeg
	rem := deg % nDeg
	if rem < 0 {
		rem += nDeg
		oct--
	}
	return n.root + oct*12 + n.intervals[rem]
}

func (n *StepSeqNode) renderStepGrid(curStep, hits int, mask []bool, isHit bool, rootPitch int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "CH%d %s E(%d,%d) %02d/%02d\n[", n.channel, n.scaleName, hits, n.steps, curStep+1, n.steps)
	for s := range n.steps {
		if s > 0 {
			sb.WriteByte(' ')
		}
		switch {
		case s == curStep && mask[s]:
			sb.WriteString("◉")
		case s == curStep:
			sb.WriteString("○")
		case mask[s]:
			sb.WriteString("●")
		default:
			sb.WriteString("·")
		}
	}
	sb.WriteByte(']')
	if isHit && rootPitch > 0 {
		fmt.Fprintf(&sb, " %s (%d)", midiNoteName(rootPitch), rootPitch)
	} else {
		sb.WriteString(" rest")
	}
	return sb.String()
}

func midiNoteName(key int) string {
	if key < 0 || key > 127 {
		return "?"
	}
	return fmt.Sprintf("%s%d", noteNames[key%12], (key/12)-1)
}

// Close implements nebula.Node.
func (n *StepSeqNode) Close() error { return nil }
