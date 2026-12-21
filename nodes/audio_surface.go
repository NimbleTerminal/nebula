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

	"charm.land/lipgloss/v2"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// AudioSurfaceID is the node type identifier for surface/audio@1.
var AudioSurfaceID = nodegraph.MustParseTypeID("surface/audio@1")

type audioOutputSink interface {
	WriteBlock(sampleRate int, left, right []float32) error
	SetMuted(muted bool)
	Backend() string
	Close() error
}

// AudioSurfaceStatus is emitted on surface/audio@1.status.
type AudioSurfaceStatus struct {
	Device     string  `json:"device"`
	Backend    string  `json:"backend"`
	SampleRate int     `json:"sample_rate"`
	Frames     int     `json:"frames"`
	PTSSec     float64 `json:"pts_sec"`
	Muted      bool    `json:"muted"`
	RMS        float64 `json:"rms"`
	DBFS       float64 `json:"dbfs"`
	PeakL      float64 `json:"peak_l"`
	PeakR      float64 `json:"peak_r"`
}

// AudioSurfaceDescriptor returns the NodeDescriptor for surface/audio@1.
func AudioSurfaceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          AudioSurfaceID,
			Description: "Presents a stereo VU/peak-hold and spectrum monitor HUD in the terminal and optionally streams audio/pcm blocks to live speakers (WebAudio or miniaudio under audio:<device>) or RIFF WAVE bytes.",
			Inlets: []nodegraph.PortDef{
				{Name: "pcm", Type: nebula.TypeAudioPCM, Required: true, Description: "Stereo or mono audio/pcm stream to monitor and optionally play (hot)."},
				{Name: "spectrum", Type: nodegraph.TypeTable, Description: "Optional transform/audio-analyze@1 spectrum table rendered as an equalizer bar strip (cold)."},
				{Name: "info", Type: nodegraph.TypeJSON, Description: "Optional upstream source/media-probe@1.info or source/audio@1.meta JSON displayed in the monitor header (cold)."},
				{Name: "mute", Type: nodegraph.TypeBool, Description: "Dynamic speaker mute override (cold; VU meters remain active)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "rendered", Type: nodegraph.TypeEvent, Description: "Emits after each presented audio monitor frame."},
				{Name: "wav", Type: nodegraph.TypeBytes, Description: "Emits 16-bit stereo RIFF WAVE bytes for the monitored block when emit_wav=true."},
				{Name: "status", Type: nodegraph.TypeJSON, Description: "Audio monitor and output backend telemetry."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "device",
					Type:        nodegraph.ParamString,
					Default:     "none",
					Description: "Audio output target: none (zero-capability headless VU/WAV monitor) or default/out (requires audio:<device> or audio:* capability).",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamInt,
					Default:     64,
					Min:         nodegraph.FloatBound(28),
					Max:         nodegraph.FloatBound(160),
					Description: "Terminal monitor width in character cells.",
				},
				{
					Name:        "title",
					Type:        nodegraph.ParamString,
					Default:     "NEBULA AUDIO MONITOR",
					Description: "Header title displayed in the terminal VU/spectrum monitor.",
				},
				{
					Name:        "emit_wav",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Encode and emit each monitored PCM block as 16-bit stereo RIFF WAVE bytes on wav.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"pcm":      true,
			"spectrum": false,
			"info":     false,
			"mute":     false,
		},
		FrameBound: false,
		Factory:    newAudioSurfaceNode,
	}
}

// AudioSurfaceNode is the runtime instance for surface/audio@1.
type AudioSurfaceNode struct {
	host    nebula.HostServices
	device  string
	columns int
	title   string
	emitWAV bool
	sink    audioOutputSink

	mu        sync.Mutex
	peakHoldL float64
	peakHoldR float64
	lastTTY   string
}

func newAudioSurfaceNode(init nebula.NodeInit) (nebula.Node, error) {
	rawDev := strings.TrimSpace(init.Params.String("device", "none"))
	if rawDev == "" {
		rawDev = "none"
	}
	cols := int(init.Params.Int("columns", 64))
	if cols < 28 || cols > 160 {
		return nil, fmt.Errorf("%w: columns %d outside 28..160", nodegraph.ErrInvalidParam, cols)
	}

	var sink audioOutputSink
	if !strings.EqualFold(rawDev, "none") {
		authDev, err := init.Host.Audio().AuthorizeDevice(rawDev)
		if err != nil {
			return nil, err
		}
		rawDev = authDev
		sink, err = openPlatformAudioSink(authDev)
		if err != nil {
			return nil, err
		}
	}

	return &AudioSurfaceNode{
		host:    init.Host,
		device:  rawDev,
		columns: cols,
		title:   init.Params.String("title", "NEBULA AUDIO MONITOR"),
		emitWAV: init.Params.Bool("emit_wav", false),
		sink:    sink,
	}, nil
}

// OnInput implements nebula.InputNode, streaming every incoming audio/pcm block
// 1:1 without 60 Hz frame coalescing drops or duplicates while publishing the
// terminal stereo VU/EQ monitor HUD.
func (n *AudioSurfaceNode) OnInput(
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
		return nil
	}

	muted := false
	if mv, ok := state.Get("mute"); ok {
		if b, ok := mv.Bool(); ok {
			muted = b
		}
	}

	backend := "monitor-only"
	if n.sink != nil {
		n.sink.SetMuted(muted)
		backend = n.sink.Backend()
		if !muted {
			l, r := aud.Stereo()
			if err := n.sink.WriteBlock(aud.SampleRate(), l, r); err != nil {
				n.host.Logf("surface/audio write warning: %v", err)
			}
		}
	}

	var specTbl *nebula.Table
	if sv, ok := state.Get("spectrum"); ok {
		specTbl, _ = sv.Table()
	}
	var infoBytes []byte
	if iv, ok := state.Get("info"); ok {
		infoBytes, _ = iv.JSON()
	}

	pkL, pkR := aud.Peak()
	n.mu.Lock()
	n.peakHoldL = max(pkL, n.peakHoldL*0.92)
	n.peakHoldR = max(pkR, n.peakHoldR*0.92)
	holdL, holdR := n.peakHoldL, n.peakHoldR
	tty := n.renderMonitorTTY(aud, specTbl, infoBytes, backend, muted, holdL, holdR)
	n.lastTTY = tty
	n.mu.Unlock()

	if w := n.host.Output(); w != nil {
		_, _ = fmt.Fprintln(w, tty)
	}
	n.host.NotifyRender(nebula.FrameRenderEvent{
		TTY:        tty,
		RenderMode: "tty",
	})

	if n.emitWAV {
		wavBytes, err := aud.WAVBytes()
		if err != nil {
			return err
		}
		if err := out.Emit(ctx, "wav", nebula.BytesValue(wavBytes)); err != nil {
			return err
		}
	}

	st := AudioSurfaceStatus{
		Device:     n.device,
		Backend:    backend,
		SampleRate: aud.SampleRate(),
		Frames:     aud.NumFrames(),
		PTSSec:     math.Round(aud.PTSSec()*10000) / 10000,
		Muted:      muted,
		RMS:        math.Round(aud.CombinedRMS()*10000) / 10000,
		DBFS:       math.Round(aud.DBFS()*100) / 100,
		PeakL:      math.Round(pkL*10000) / 10000,
		PeakR:      math.Round(pkR*10000) / 10000,
	}
	rawStatus, err := json.Marshal(st)
	if err != nil {
		return err
	}
	statusVal, err := nebula.JSONValue(rawStatus)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "status", statusVal); err != nil {
		return err
	}
	return out.Emit(ctx, "rendered", nebula.BangValue())
}

// LastTTY returns the most recently rendered terminal monitor string.
func (n *AudioSurfaceNode) LastTTY() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lastTTY
}

// Close implements nebula.Node.
func (n *AudioSurfaceNode) Close() error {
	if n.sink != nil {
		return n.sink.Close()
	}
	return nil
}

func (n *AudioSurfaceNode) renderMonitorTTY(
	aud *nebula.AudioBuffer,
	specTbl *nebula.Table,
	infoBytes []byte,
	backend string,
	muted bool,
	holdL, holdR float64,
) string {
	hdrStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#22d3ee"))
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#94a3b8"))
	barStyleL := lipgloss.NewStyle().Foreground(lipgloss.Color("#34d399"))
	barStyleR := lipgloss.NewStyle().Foreground(lipgloss.Color("#38bdf8"))
	eqStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#a78bfa"))

	title := strings.TrimSpace(n.title)
	if title == "" {
		title = "NEBULA AUDIO MONITOR"
	}
	muteTag := ""
	if muted {
		muteTag = " [MUTED]"
	}

	var b strings.Builder
	b.WriteString(hdrStyle.Render(title))
	b.WriteString(dimStyle.Render(fmt.Sprintf(" · %s · %dHz %dch · t=%.2fs · %.1f dBFS%s",
		backend, aud.SampleRate(), aud.Channels(), aud.PTSSec(), aud.DBFS(), muteTag)))
	b.WriteByte('\n')

	if trackLine := summarizeTrackHeader(infoBytes); trackLine != "" {
		b.WriteString(dimStyle.Render("♪ " + trackLine))
		b.WriteByte('\n')
	}

	meterW := max(16, min(n.columns-18, 48))
	rmsL, rmsR := aud.RMS()
	b.WriteString("L ")
	b.WriteString(barStyleL.Render(renderPeakHoldBar(rmsL, holdL, meterW)))
	b.WriteString(dimStyle.Render(fmt.Sprintf(" %5.1f dB", linearAmpToDB(rmsL))))
	b.WriteByte('\n')

	b.WriteString("R ")
	b.WriteString(barStyleR.Render(renderPeakHoldBar(rmsR, holdR, meterW)))
	b.WriteString(dimStyle.Render(fmt.Sprintf(" %5.1f dB", linearAmpToDB(rmsR))))

	if eqLine := renderSpectrumStrip(specTbl, min(n.columns-4, 48)); eqLine != "" {
		b.WriteByte('\n')
		b.WriteString("EQ ")
		b.WriteString(eqStyle.Render(eqLine))
	}
	return b.String()
}

func linearAmpToDB(amp float64) float64 {
	if amp <= 1.5848931924611134e-5 {
		return -96.0
	}
	return max(-96.0, 20.0*math.Log10(amp))
}

func renderPeakHoldBar(rms, hold float64, width int) string {
	filled := int(math.Round(min(max(rms*2.2, 0), 1.0) * float64(width)))
	holdPos := int(math.Round(min(max(hold*1.6, 0), 1.0)*float64(width))) - 1
	var b strings.Builder
	for i := range width {
		switch {
		case i < filled:
			b.WriteRune('█')
		case i == holdPos && holdPos >= filled:
			b.WriteRune('▏')
		default:
			b.WriteRune('░')
		}
	}
	return b.String()
}

func renderSpectrumStrip(tbl *nebula.Table, maxWidth int) string {
	if tbl == nil || tbl.NumRows() == 0 || maxWidth <= 0 {
		return ""
	}
	magCol, ok := tbl.ColumnByName("magnitude")
	if !ok || magCol.Kind != nebula.ColumnNumber || len(magCol.Numbers) == 0 {
		return ""
	}
	vals := magCol.Numbers
	cols := min(len(vals), maxWidth)
	var b strings.Builder
	for c := range cols {
		idx := (c * len(vals)) / cols
		v := min(max(vals[idx], 0), 1.0)
		glyphIdx := int(math.Round(v * 7.0))
		b.WriteRune(sparkBlocksNode[min(max(glyphIdx, 0), 7)])
	}
	return b.String()
}

var sparkBlocksNode = [8]rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}

func summarizeTrackHeader(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var obj struct {
		Preset   string         `json:"preset"`
		TempoBPM float64        `json:"tempo_bpm"`
		Tags     MediaProbeTags `json:"tags"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	var parts []string
	if obj.Tags.Title != "" {
		parts = append(parts, obj.Tags.Title)
	} else if obj.Preset != "" {
		parts = append(parts, obj.Preset)
	}
	if obj.Tags.Artist != "" {
		parts = append(parts, obj.Tags.Artist)
	}
	if obj.Tags.Album != "" {
		parts = append(parts, obj.Tags.Album)
	}
	if obj.TempoBPM > 0 {
		parts = append(parts, fmt.Sprintf("%.0f BPM", obj.TempoBPM))
	}
	return strings.Join(parts, " — ")
}
