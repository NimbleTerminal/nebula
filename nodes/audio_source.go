// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/seq"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// AudioSourceID is the node type identifier for source/audio@1.
var AudioSourceID = nodegraph.MustParseTypeID("source/audio@1")

const (
	minAudioNodeSampleRate = 22050
	maxAudioNodeSampleRate = 96000
	minAudioBlockFrames    = 256
	maxAudioBlockFrames    = 4096
	maxAudioSF2Bytes       = 64 << 20
	maxAudioMIDIBytes      = 8 << 20
	maxAudioWAVBytes       = 128 << 20
	maxLiveNoteJSONBytes   = 8 << 10
)

// AudioSourceMeta is the JSON telemetry payload emitted on source/audio@1.meta.
type AudioSourceMeta struct {
	Source     string  `json:"source"`
	Backend    string  `json:"backend"`
	Preset     string  `json:"preset,omitempty"`
	SampleRate int     `json:"sample_rate"`
	Frames     int     `json:"frames"`
	PTSSec     float64 `json:"pts_sec"`
	Seq        uint64  `json:"seq"`
	RMS        float64 `json:"rms"`
	Peak       float64 `json:"peak"`
	DBFS       float64 `json:"dbfs"`
	TempoBPM   float64 `json:"tempo_bpm,omitempty"`
	Loop       bool    `json:"loop"`
}

// AudioSourceDescriptor returns the NodeDescriptor for source/audio@1.
func AudioSourceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          AudioSourceID,
			Description: "Synthesizes or streams stereo float32 PCM audio blocks via ntaudio (SoundFont 2 + MIDI lookahead sequencer, RIFF WAVE files, formant voice, or live note events).",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Steps and emits one audio/pcm block immediately (hot)."},
				{Name: "play", Type: nodegraph.TypeBool, Description: "Starts/resumes (true) or pauses (false) autonomous audio generation (hot)."},
				{Name: "note", Type: nodegraph.TypeJSON, Description: "Live MIDI note/chord JSON {\"key\":60,\"vel\":100,\"dur_ms\":350} or {\"notes\":[60,64,67]} (hot)."},
				{Name: "gain", Type: nodegraph.TypeNumber, Description: "Linear amplitude multiplier 0.0..2.0 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "pcm", Type: nebula.TypeAudioPCM, Description: "Immutable stereo float32 PCM audio block (audio/pcm)."},
				{Name: "meta", Type: nodegraph.TypeJSON, Description: "Per-block audio playback telemetry (pts_sec, rms, peak, dbfs, tempo_bpm, seq)."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "source",
					Type:        nodegraph.ParamString,
					Default:     "synth:chords",
					Description: "Audio source: synth:<live|chords|arp|bass|ambient|voice|sine440>, or local .mid/.midi/.wav file path (requires fs:<path>).",
				},
				{
					Name:        "sf2",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional SoundFont 2 (.sf2) file path under fs:<path> for MIDI synthesis (empty uses built-in NebulaSynthBank).",
				},
				{
					Name:        "sample_rate",
					Type:        nodegraph.ParamInt,
					Default:     48000,
					Min:         nodegraph.FloatBound(minAudioNodeSampleRate),
					Max:         nodegraph.FloatBound(maxAudioNodeSampleRate),
					Description: "Synthesis and output sample rate in Hz.",
				},
				{
					Name:        "block_frames",
					Type:        nodegraph.ParamInt,
					Default:     1024,
					Min:         nodegraph.FloatBound(minAudioBlockFrames),
					Max:         nodegraph.FloatBound(maxAudioBlockFrames),
					Description: "PCM sample frames rendered per emitted block.",
				},
				{
					Name:        "fps",
					Type:        nodegraph.ParamNumber,
					Default:     30.0,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(120.0),
					Description: "Autonomous block emission cadence in Hz (0 disables background loop for trigger-stepped operation).",
				},
				{
					Name:        "gain",
					Type:        nodegraph.ParamNumber,
					Default:     1.0,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(2.0),
					Description: "Default linear amplitude gain.",
				},
				{
					Name:        "loop",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Loop MIDI songs and WAV clips seamlessly when reaching end-of-track.",
				},
				{
					Name:        "autoplay",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Start rendering immediately on graph startup.",
				},
				{
					Name:        "max_blocks",
					Type:        nodegraph.ParamInt,
					Default:     0,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(100000),
					Description: "Optional maximum blocks to emit autonomously before stopping (0 = unlimited).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"trigger": true,
			"play":    true,
			"note":    true,
			"gain":    false,
		},
		Factory: newAudioSourceNode,
	}
}

type liveNoteMessage struct {
	keys      []uint8
	vel       uint8
	ch        uint8
	durFrames uint64
	durMs     float64
	prog      int // -1 when omitted, else 0..127
	panCC     int // -1 when omitted, else 0..127
}

type audioGenerator interface {
	NextBlock(left, right []float32) (eof bool, err error)
	PushLiveNotes(msg liveNoteMessage)
	Backend() string
	Preset() string
	TempoBPM() float64
}

// AudioSourceNode is the runtime instance for source/audio@1.
type AudioSourceNode struct {
	host        nebula.HostServices
	source      string
	sf2Path     string
	sampleRate  int
	blockFrames int
	fps         float64
	defaultGain float64
	loop        bool
	maxBlocks   int

	mu             sync.Mutex
	gen            audioGenerator
	playing        bool
	curGain        float64
	renderedFrames uint64
	seq            uint64
	scratchL       []float32
	scratchR       []float32
}

func newAudioSourceNode(init nebula.NodeInit) (nebula.Node, error) {
	src := strings.TrimSpace(init.Params.String("source", "synth:chords"))
	if src == "" {
		return nil, fmt.Errorf("%w: audio source must be non-empty", nodegraph.ErrInvalidParam)
	}
	sf2Path := strings.TrimSpace(init.Params.String("sf2", ""))
	sr := int(init.Params.Int("sample_rate", 48000))
	if sr < minAudioNodeSampleRate || sr > maxAudioNodeSampleRate {
		return nil, fmt.Errorf("%w: sample_rate %d outside %d..%d", nodegraph.ErrInvalidParam, sr, minAudioNodeSampleRate, maxAudioNodeSampleRate)
	}
	bf := int(init.Params.Int("block_frames", 1024))
	if bf < minAudioBlockFrames || bf > maxAudioBlockFrames {
		return nil, fmt.Errorf("%w: block_frames %d outside %d..%d", nodegraph.ErrInvalidParam, bf, minAudioBlockFrames, maxAudioBlockFrames)
	}
	fps := init.Params.Float("fps", 30.0)
	if math.IsNaN(fps) || math.IsInf(fps, 0) || fps < 0 || fps > 120 {
		return nil, fmt.Errorf("%w: fps %v outside 0..120", nodegraph.ErrInvalidParam, fps)
	}
	gain := init.Params.Float("gain", 1.0)
	if math.IsNaN(gain) || math.IsInf(gain, 0) || gain < 0 || gain > 2.0 {
		return nil, fmt.Errorf("%w: gain %v outside 0..2", nodegraph.ErrInvalidParam, gain)
	}
	loop := init.Params.Bool("loop", true)
	autoplay := init.Params.Bool("autoplay", true)
	maxBlocks := int(init.Params.Int("max_blocks", 0))
	if maxBlocks < 0 {
		return nil, fmt.Errorf("%w: max_blocks must be >= 0", nodegraph.ErrInvalidParam)
	}

	gen, err := buildAudioGenerator(init.Host, src, sf2Path, sr, bf, loop)
	if err != nil {
		return nil, err
	}

	return &AudioSourceNode{
		host:        init.Host,
		source:      src,
		sf2Path:     sf2Path,
		sampleRate:  sr,
		blockFrames: bf,
		fps:         fps,
		defaultGain: gain,
		loop:        loop,
		maxBlocks:   maxBlocks,
		gen:         gen,
		playing:     autoplay,
		curGain:     gain,
		scratchL:    make([]float32, bf),
		scratchR:    make([]float32, bf),
	}, nil
}

func buildAudioGenerator(
	host nebula.HostServices,
	src, sf2Path string,
	sampleRate, blockFrames int,
	loop bool,
) (audioGenerator, error) {
	var rawSF2 []byte
	if sf2Path != "" {
		b, err := readBoundedHostFile(host, sf2Path, maxAudioSF2Bytes)
		if err != nil {
			return nil, err
		}
		rawSF2 = b
	}

	lower := strings.ToLower(strings.TrimSpace(src))
	if strings.HasPrefix(lower, "synth:") {
		variant := strings.TrimPrefix(lower, "synth:")
		switch variant {
		case "sine440", "sine":
			return &oscAudioGenerator{
				sampleRate: sampleRate,
				formant:    false,
				preset:     "440 Hz Reference Sine",
			}, nil
		case "voice", "formant":
			return &oscAudioGenerator{
				sampleRate: sampleRate,
				formant:    true,
				preset:     "Synthetic Vowel Formant",
			}, nil
		case "live":
			midRaw, bpm, presetName := builtinSynthMIDIBytes("live")
			return newSF2MIDIGenerator(rawSF2, midRaw, sampleRate, blockFrames, false, true, bpm, presetName)
		case "", "chords", "arp", "bass", "ambient":
			if variant == "" {
				variant = "chords"
			}
			midRaw, bpm, presetName := builtinSynthMIDIBytes(variant)
			return newSF2MIDIGenerator(rawSF2, midRaw, sampleRate, blockFrames, loop, false, bpm, presetName)
		default:
			return nil, fmt.Errorf("%w: unknown synth audio source %q (expected synth:live, synth:chords, synth:arp, synth:bass, synth:ambient, synth:voice, or synth:sine440)",
				nodegraph.ErrInvalidParam, src)
		}
	}

	ext := strings.ToLower(filepath.Ext(src))
	switch ext {
	case ".mid", ".midi":
		midRaw, err := readBoundedHostFile(host, src, maxAudioMIDIBytes)
		if err != nil {
			return nil, err
		}
		return newSF2MIDIGenerator(rawSF2, midRaw, sampleRate, blockFrames, loop, false, 0, filepath.Base(src))
	case ".wav":
		wavRaw, err := readBoundedHostFile(host, src, maxAudioWAVBytes)
		if err != nil {
			return nil, err
		}
		wavData, err := offline.ReadWAV(bytes.NewReader(wavRaw), maxAudioWAVBytes)
		if err != nil {
			return nil, fmt.Errorf("audio source %q: %w", src, err)
		}
		return newWAVAudioGenerator(wavData, sampleRate, loop, filepath.Base(src)), nil
	default:
		return nil, fmt.Errorf("%w: unsupported audio source %q (expected synth:*, .mid, .midi, or .wav)",
			nodegraph.ErrInvalidParam, src)
	}
}

func readBoundedHostFile(host nebula.HostServices, path string, maxBytes int64) ([]byte, error) {
	f, _, err := host.FS().OpenRead(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte cap", path, maxBytes)
	}
	return data, nil
}

// Run implements nebula.SourceNode.
//
// When fps <= 0, autonomous emission is disabled for deterministic manual
// trigger stepping. When fps > 0, Run paces block generation against a
// monotonic wall-clock 1.0x sample-rate timeline (sampleRate frames/second)
// with a 3-block startup prefill so downstream miniaudio and WebAudio jitter
// buffers prime cleanly without underrunning under OS/browser timer jitter.
func (n *AudioSourceNode) Run(ctx context.Context, out nebula.Emitter) error {
	if n.fps <= 0 {
		<-ctx.Done()
		return nil
	}
	blockDur := time.Duration((int64(n.blockFrames) * int64(time.Second)) / int64(n.sampleRate))
	if blockDur < 2*time.Millisecond {
		blockDur = 2 * time.Millisecond
	}
	const prefillBlocks = 3
	leadFrames := uint64(n.blockFrames * prefillBlocks)
	maxCatchupFrames := uint64(n.blockFrames * 8)

	var (
		emitted        int
		wasPlaying     bool
		anchorTime     time.Time
		producedFrames uint64
	)
	for {
		if ctx.Err() != nil {
			return nil
		}
		n.mu.Lock()
		playing := n.playing
		n.mu.Unlock()

		if !playing {
			wasPlaying = false
			if err := nebula.SleepYield(ctx, min(blockDur, 20*time.Millisecond)); err != nil {
				return nil
			}
			continue
		}

		now := time.Now()
		if !wasPlaying {
			wasPlaying = true
			anchorTime = now
			producedFrames = 0
		}

		elapsedSec := now.Sub(anchorTime).Seconds()
		if elapsedSec < 0 {
			elapsedSec = 0
		}
		targetFrames := uint64(elapsedSec*float64(n.sampleRate)) + leadFrames
		if targetFrames > producedFrames+maxCatchupFrames {
			// Re-anchor after a long host/tab stall so we never burst dozens of stale blocks.
			anchorTime = now
			producedFrames = 0
			targetFrames = leadFrames
		}

		stepsThisWake := 0
		for producedFrames+uint64(n.blockFrames) <= targetFrames && stepsThisWake < prefillBlocks {
			eof, err := n.stepAndEmit(ctx, nebula.InletState{}, out)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			stepsThisWake++
			producedFrames += uint64(n.blockFrames)
			emitted++
			if (n.maxBlocks > 0 && emitted >= n.maxBlocks) || eof {
				<-ctx.Done()
				return nil
			}
		}

		nowAfter := time.Now()
		nowTarget := uint64(max(0.0, nowAfter.Sub(anchorTime).Seconds())*float64(n.sampleRate)) + leadFrames
		nextDueFrames := producedFrames + uint64(n.blockFrames)
		sleepDur := 2 * time.Millisecond
		if nextDueFrames > nowTarget {
			remFrames := nextDueFrames - nowTarget
			sleepDur = time.Duration((int64(remFrames) * int64(time.Second)) / int64(n.sampleRate))
			sleepDur = min(max(sleepDur, 2*time.Millisecond), blockDur)
		}
		if err := nebula.SleepYield(ctx, sleepDur); err != nil {
			return nil
		}
	}
}

// OnInput implements nebula.InputNode.
func (n *AudioSourceNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	switch inlet {
	case "play":
		b, ok := val.Bool()
		if !ok {
			return nil
		}
		n.mu.Lock()
		n.playing = b
		n.mu.Unlock()
		return nil

	case "note":
		raw, ok := val.Bytes()
		if !ok || len(raw) == 0 {
			return nil
		}
		msg, err := parseLiveNoteMessage(raw)
		if err != nil {
			return err
		}
		durFrames := uint64((msg.durMs * float64(n.sampleRate)) / 1000.0)
		if durFrames < 64 {
			durFrames = uint64(n.sampleRate / 4)
		}
		msg.durFrames = durFrames
		n.mu.Lock()
		n.gen.PushLiveNotes(msg)
		n.mu.Unlock()
		return nil

	case "trigger":
		_, err := n.stepAndEmit(ctx, state, out)
		return err
	}
	return nil
}

func (n *AudioSourceNode) stepAndEmit(
	ctx context.Context,
	state nebula.InletState,
	out nebula.Emitter,
) (bool, error) {
	gain := n.defaultGain
	if gv, ok := state.Get("gain"); ok {
		if g, ok := gv.Number(); ok && !math.IsNaN(g) && !math.IsInf(g, 0) {
			gain = min(max(g, 0.0), 2.0)
		}
	}

	n.mu.Lock()
	n.curGain = gain
	clear(n.scratchL)
	clear(n.scratchR)
	eof, err := n.gen.NextBlock(n.scratchL, n.scratchR)
	if err != nil {
		n.mu.Unlock()
		return false, err
	}
	if gain != 1.0 {
		gf := float32(gain)
		for i := range n.scratchL {
			n.scratchL[i] *= gf
			n.scratchR[i] *= gf
		}
	}
	ptsSec := float64(n.renderedFrames) / float64(n.sampleRate)
	n.renderedFrames += uint64(n.blockFrames)
	n.seq++
	seqNum := n.seq
	backend := n.gen.Backend()
	preset := n.gen.Preset()
	bpm := n.gen.TempoBPM()
	buf, err := nebula.NewAudioBuffer(n.sampleRate, n.scratchL, n.scratchR, ptsSec, seqNum)
	n.mu.Unlock()
	if err != nil {
		return false, err
	}

	pcmVal, err := nebula.AudioValue(buf)
	if err != nil {
		return false, err
	}
	if err := out.Emit(ctx, "pcm", pcmVal); err != nil {
		return false, err
	}

	meta := AudioSourceMeta{
		Source:     n.source,
		Backend:    backend,
		Preset:     preset,
		SampleRate: n.sampleRate,
		Frames:     n.blockFrames,
		PTSSec:     math.Round(ptsSec*10000) / 10000,
		Seq:        seqNum,
		RMS:        math.Round(buf.CombinedRMS()*10000) / 10000,
		Peak:       math.Round(buf.CombinedPeak()*10000) / 10000,
		DBFS:       math.Round(buf.DBFS()*100) / 100,
		TempoBPM:   bpm,
		Loop:       n.loop,
	}
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return false, err
	}
	metaVal, err := nebula.JSONValue(rawMeta)
	if err != nil {
		return false, err
	}
	if err := out.Emit(ctx, "meta", metaVal); err != nil {
		return false, err
	}
	return eof, nil
}

// Close implements nebula.Node.
func (n *AudioSourceNode) Close() error { return nil }

func parseLiveNoteJSON(raw []byte) (keys []uint8, vel uint8, ch uint8, durMs float64, err error) {
	msg, err := parseLiveNoteMessage(raw)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	return msg.keys, msg.vel, msg.ch, msg.durMs, nil
}

func parseLiveNoteMessage(raw []byte) (liveNoteMessage, error) {
	if len(raw) > maxLiveNoteJSONBytes {
		return liveNoteMessage{}, fmt.Errorf("%w: note JSON exceeds %d B", nebula.ErrInvalidValue, maxLiveNoteJSONBytes)
	}
	var payload struct {
		Key   *int     `json:"key"`
		Notes []int    `json:"notes"`
		Vel   *int     `json:"vel"`
		Chan  int      `json:"chan"`
		Prog  *int     `json:"prog"`
		Pan   *float64 `json:"pan"`
		DurMs float64  `json:"dur_ms"`
	}
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	if err := dec.Decode(&payload); err != nil {
		return liveNoteMessage{}, fmt.Errorf("%w: invalid note JSON: %v", nebula.ErrInvalidValue, err)
	}
	var keys []uint8
	if payload.Key != nil {
		if *payload.Key >= 0 && *payload.Key <= 127 {
			keys = append(keys, uint8(*payload.Key))
		}
	}
	for _, k := range payload.Notes {
		if len(keys) >= 16 {
			break
		}
		if k >= 0 && k <= 127 {
			keys = append(keys, uint8(k))
		}
	}
	if len(keys) == 0 {
		return liveNoteMessage{}, fmt.Errorf("%w: note JSON requires key (0..127) or notes array", nebula.ErrInvalidValue)
	}
	v := 100
	if payload.Vel != nil {
		v = min(max(*payload.Vel, 1), 127)
	}
	c := min(max(payload.Chan, 0), 15)
	d := payload.DurMs
	if math.IsNaN(d) || math.IsInf(d, 0) || d <= 0 {
		d = 320.0
	}
	d = min(d, 10000.0)
	prog := -1
	if payload.Prog != nil && *payload.Prog >= 0 && *payload.Prog <= 127 {
		prog = *payload.Prog
	}
	panCC := -1
	if payload.Pan != nil && !math.IsNaN(*payload.Pan) && !math.IsInf(*payload.Pan, 0) {
		clampedPan := min(max(*payload.Pan, -1.0), 1.0)
		panCC = min(max(int(math.Round((clampedPan+1.0)*63.5)), 0), 127)
	}
	return liveNoteMessage{
		keys:  keys,
		vel:   uint8(v),
		ch:    uint8(c),
		durMs: d,
		prog:  prog,
		panCC: panCC,
	}, nil
}

// sf2MIDIGenerator drives ntaudio/inst/sf2.Synth + ntaudio/output/offline.SongRenderer.
type sf2MIDIGenerator struct {
	sr         *offline.SongRenderer
	out        *offline.Output
	liveRing   interface{ TryPush(ntaudio.Event) bool }
	sampleRate int
	loop       bool
	liveOnly   bool
	songFrames uint64
	tempoBPM   float64
	presetName string
}

func newSF2MIDIGenerator(
	rawSF2, rawMID []byte,
	sampleRate, blockFrames int,
	loop, liveOnly bool,
	tempoBPM float64,
	presetName string,
) (*sf2MIDIGenerator, error) {
	if len(rawSF2) == 0 {
		rawSF2 = builtinSynthSoundFontBytes()
	}
	font, err := sf2.ParseSoundFont(rawSF2)
	if err != nil {
		return nil, fmt.Errorf("parse SoundFont: %w", err)
	}
	syCfg := sf2.DefaultSynthConfig()
	syCfg.SampleRate = sampleRate
	syCfg.MaxPolyphony = sf2.CompactMaxPolyphony
	synth, err := sf2.NewSynth(font, syCfg)
	if err != nil {
		return nil, fmt.Errorf("init SoundFont synth: %w", err)
	}

	song, err := midi.Parse(rawMID)
	if err != nil {
		return nil, fmt.Errorf("parse MIDI: %w", err)
	}
	sr := offline.NewSongRenderer(song, synth, seq.Config{SampleRate: sampleRate})
	dur := song.Duration()
	if !liveOnly && loop && dur > 0 {
		sr.Sequencer().SetLoop(0, dur, true)
	}
	sr.Sequencer().Play()

	out := offline.New()
	if err := out.Start(sr, output.Config{
		SampleRate:   sampleRate,
		PeriodFrames: blockFrames,
	}); err != nil {
		return nil, err
	}

	var songFrames uint64
	if !liveOnly {
		songFrames = ntaudio.DurationToFrames(dur+500*time.Millisecond, sampleRate)
	}
	return &sf2MIDIGenerator{
		sr:         sr,
		out:        out,
		liveRing:   sr.AddProducer(1024),
		sampleRate: sampleRate,
		loop:       loop,
		liveOnly:   liveOnly,
		songFrames: songFrames,
		tempoBPM:   tempoBPM,
		presetName: presetName,
	}, nil
}

func (g *sf2MIDIGenerator) NextBlock(left, right []float32) (bool, error) {
	if err := g.out.Step(left, right); err != nil {
		return false, err
	}
	if !g.liveOnly && !g.loop && g.songFrames > 0 && g.out.Clock().PlayedFrames() >= g.songFrames {
		return true, nil
	}
	return false, nil
}

func (g *sf2MIDIGenerator) PushLiveNotes(msg liveNoteMessage) {
	if g.liveRing == nil {
		return
	}
	nowFrame := g.out.Clock().PlayedFrames()
	offFrame := nowFrame + msg.durFrames
	if msg.prog >= 0 && msg.prog <= 127 {
		g.liveRing.TryPush(ntaudio.ProgramEvent(nowFrame, 0, msg.ch, uint8(msg.prog)))
	}
	if msg.panCC >= 0 && msg.panCC <= 127 {
		g.liveRing.TryPush(ntaudio.CCEvent(nowFrame, 0, msg.ch, 10, uint8(msg.panCC)))
	}
	for _, k := range msg.keys {
		g.liveRing.TryPush(ntaudio.NoteOnEvent(nowFrame, 0, msg.ch, k, msg.vel))
		g.liveRing.TryPush(ntaudio.NoteOffEvent(offFrame, 0, msg.ch, k, 0))
	}
}

func (g *sf2MIDIGenerator) Backend() string   { return "ntaudio/sf2+seq" }
func (g *sf2MIDIGenerator) Preset() string    { return g.presetName }
func (g *sf2MIDIGenerator) TempoBPM() float64 { return g.tempoBPM }

// oscAudioGenerator synthesizes deterministic 440 Hz reference sine or
// vowel-formant voice blocks in pure Go.
type oscAudioGenerator struct {
	sampleRate int
	formant    bool
	preset     string
	framePos   uint64
}

func (g *oscAudioGenerator) NextBlock(left, right []float32) (bool, error) {
	invSR := 1.0 / float64(g.sampleRate)
	for i := range left {
		t := float64(g.framePos) * invSR
		g.framePos++
		var s float64
		if !g.formant {
			s = 0.28 * math.Sin(2.0*math.Pi*440.0*t)
			left[i] = float32(s)
			right[i] = float32(s)
			continue
		}
		// Expressive syllable-enveloped formant harmonic voice with gentle stereo chorus.
		syll := math.Pow(max(0, math.Sin(math.Pi*t*1.6)), 0.45)
		f0 := 146.83 * (1.0 + 0.012*math.Sin(2.0*math.Pi*5.2*t)) // D3 + vibrato
		f1 := 0.50 * math.Sin(2.0*math.Pi*f0*t)
		f2 := 0.28 * math.Sin(2.0*math.Pi*(f0*3.0)*t)
		f3 := 0.16 * math.Sin(2.0*math.Pi*(f0*5.0)*(t+0.0004*math.Sin(2.0*math.Pi*0.8*t)))
		s = 0.42 * syll * (f1 + f2 + f3)
		pan := 0.12 * math.Sin(2.0*math.Pi*0.5*t)
		left[i] = float32(s * (1.0 - pan))
		right[i] = float32(s * (1.0 + pan))
	}
	return false, nil
}

func (g *oscAudioGenerator) PushLiveNotes(_ liveNoteMessage) {}
func (g *oscAudioGenerator) Backend() string                 { return "ntaudio/synthetic" }
func (g *oscAudioGenerator) Preset() string                  { return g.preset }
func (g *oscAudioGenerator) TempoBPM() float64               { return 0 }

// wavAudioGenerator plays and linearly resamples decoded WAV buffers.
type wavAudioGenerator struct {
	wav        *offline.WAVData
	targetRate int
	loop       bool
	preset     string
	cursor     float64
	step       float64
}

func newWAVAudioGenerator(wav *offline.WAVData, targetRate int, loop bool, preset string) *wavAudioGenerator {
	step := 1.0
	if wav != nil && wav.SampleRate > 0 && targetRate > 0 {
		step = float64(wav.SampleRate) / float64(targetRate)
	}
	return &wavAudioGenerator{
		wav:        wav,
		targetRate: targetRate,
		loop:       loop,
		preset:     preset,
		step:       step,
	}
}

func (g *wavAudioGenerator) NextBlock(left, right []float32) (bool, error) {
	if g.wav == nil || len(g.wav.Left) == 0 {
		clear(left)
		clear(right)
		return true, nil
	}
	srcLen := len(g.wav.Left)
	hasRight := len(g.wav.Right) == srcLen
	eof := false

	for i := range left {
		idx0 := int(g.cursor)
		if idx0 >= srcLen {
			if !g.loop {
				left[i] = 0
				right[i] = 0
				eof = true
				continue
			}
			g.cursor = math.Mod(g.cursor, float64(srcLen))
			idx0 = int(g.cursor)
		}
		frac := float32(g.cursor - float64(idx0))
		idx1 := idx0 + 1
		if idx1 >= srcLen {
			if g.loop {
				idx1 = 0
			} else {
				idx1 = srcLen - 1
			}
		}
		l0, l1 := g.wav.Left[idx0], g.wav.Left[idx1]
		left[i] = l0 + (l1-l0)*frac
		if hasRight {
			r0, r1 := g.wav.Right[idx0], g.wav.Right[idx1]
			right[i] = r0 + (r1-r0)*frac
		} else {
			right[i] = left[i]
		}
		g.cursor += g.step
	}
	return eof && errors.Is(nil, nil), nil
}

func (g *wavAudioGenerator) PushLiveNotes(_ liveNoteMessage) {}
func (g *wavAudioGenerator) Backend() string                 { return "ntaudio/wav" }
func (g *wavAudioGenerator) Preset() string                  { return g.preset }
func (g *wavAudioGenerator) TempoBPM() float64               { return 0 }
