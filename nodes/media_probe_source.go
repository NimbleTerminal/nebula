// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"math"
	"strings"
	"sync"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// MediaProbeSourceID is the node type identifier for source/media-probe@1.
var MediaProbeSourceID = nodegraph.MustParseTypeID("source/media-probe@1")

const (
	minWaveformCols = 16
	maxWaveformCols = 4096
	minCoverEdge    = 64
	maxCoverEdge    = 2048
)

// MediaProbeTags mirrors ntvideo.Tags in deterministic JSON order.
type MediaProbeTags struct {
	Title  string `json:"title,omitempty"`
	Artist string `json:"artist,omitempty"`
	Album  string `json:"album,omitempty"`
	Track  string `json:"track,omitempty"`
	Date   string `json:"date,omitempty"`
	Genre  string `json:"genre,omitempty"`
}

// MediaProbeInfo is the JSON metadata payload emitted on source/media-probe@1.info.
type MediaProbeInfo struct {
	Source          string         `json:"source"`
	Backend         string         `json:"backend"`
	DurationSec     float64        `json:"duration_sec"`
	HasAudio        bool           `json:"has_audio"`
	HasVideo        bool           `json:"has_video"`
	HasCover        bool           `json:"has_cover"`
	Width           int            `json:"width,omitempty"`
	Height          int            `json:"height,omitempty"`
	VideoCodec      string         `json:"video_codec,omitempty"`
	AudioCodec      string         `json:"audio_codec,omitempty"`
	SampleRate      int            `json:"sample_rate,omitempty"`
	Channels        int            `json:"channels,omitempty"`
	BitRate         int64          `json:"bit_rate,omitempty"`
	Tags            MediaProbeTags `json:"tags"`
	SubtitleStreams int            `json:"subtitle_streams"`
}

type probedMediaResult struct {
	info     MediaProbeInfo
	cover    *image.RGBA
	waveform []float32
}

// MediaProbeSourceDescriptor returns the NodeDescriptor for source/media-probe@1.
func MediaProbeSourceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          MediaProbeSourceID,
			Description: "Probes audio and video containers via ntvideo (Probe tags/stream details, Cover attached album art, and Waveform loudness slices) or pure-Go WAV / synth:* fixtures.",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Re-probes the media source and emits info, cover, and waveform (hot)."},
				{Name: "source", Type: nodegraph.TypeString, Description: "Dynamic media file path (requires fs:<path>) or synth:<album|podcast|ambient> override (hot)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "info", Type: nodegraph.TypeJSON, Description: "Sanitized media stream details and descriptive tags (title, artist, album, track, date, genre)."},
				{Name: "cover", Type: frameRGBA8Type, Description: "Attached album artwork decoded via ntvideo.Cover (or procedural vinyl cover when cover_fallback=true)."},
				{Name: "waveform", Type: nodegraph.TypeTable, Description: "Normalized 0..1 audio loudness envelope table (slice, time_sec, level, db) via ntvideo.Waveform."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "source",
					Type:        nodegraph.ParamString,
					Default:     "synth:album",
					Description: "Media file path (under fs:<path>) or procedural track (synth:album, synth:podcast, synth:ambient).",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamInt,
					Default:     64,
					Min:         nodegraph.FloatBound(minWaveformCols),
					Max:         nodegraph.FloatBound(maxWaveformCols),
					Description: "Number of equal waveform loudness slices (16..4096).",
				},
				{
					Name:        "max_cover_size",
					Type:        nodegraph.ParamInt,
					Default:     320,
					Min:         nodegraph.FloatBound(minCoverEdge),
					Max:         nodegraph.FloatBound(maxCoverEdge),
					Description: "Maximum width and height in pixels for decoded or procedural cover art.",
				},
				{
					Name:        "cover_fallback",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Emit a procedural vinyl sleeve cover when a media file has no attached cover picture.",
				},
				{
					Name:        "sandbox",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Confine ffprobe/ffmpeg inside an OS-enforced ntmediabox HeadlessSandbox (fails closed when unavailable).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"trigger": true,
			"source":  true,
		},
		Factory: newMediaProbeSourceNode,
	}
}

// MediaProbeSourceNode is the runtime instance for source/media-probe@1.
type MediaProbeSourceNode struct {
	host          nebula.HostServices
	defaultSource string
	columns       int
	maxCoverSize  int
	coverFallback bool
	sandbox       bool

	mu       sync.Mutex
	curSrc   string
	inputGen uint64
}

func newMediaProbeSourceNode(init nebula.NodeInit) (nebula.Node, error) {
	src := strings.TrimSpace(init.Params.String("source", "synth:album"))
	if src == "" {
		return nil, fmt.Errorf("%w: media-probe source must be non-empty", nodegraph.ErrInvalidParam)
	}
	cols := int(init.Params.Int("columns", 64))
	if cols < minWaveformCols || cols > maxWaveformCols {
		return nil, fmt.Errorf("%w: columns %d outside %d..%d", nodegraph.ErrInvalidParam, cols, minWaveformCols, maxWaveformCols)
	}
	coverEdge := int(init.Params.Int("max_cover_size", 320))
	if coverEdge < minCoverEdge || coverEdge > maxCoverEdge {
		return nil, fmt.Errorf("%w: max_cover_size %d outside %d..%d", nodegraph.ErrInvalidParam, coverEdge, minCoverEdge, maxCoverEdge)
	}

	// Enforce fail-closed fs:<path> capability at construction time when source is a local file.
	if !isSynthMediaProbeSource(src) {
		if _, err := init.Host.FS().AuthorizeRead(src); err != nil {
			return nil, err
		}
	}

	return &MediaProbeSourceNode{
		host:          init.Host,
		defaultSource: src,
		columns:       cols,
		maxCoverSize:  coverEdge,
		coverFallback: init.Params.Bool("cover_fallback", true),
		sandbox:       init.Params.Bool("sandbox", false),
		curSrc:        src,
	}, nil
}

func isSynthMediaProbeSource(src string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(src)), "synth:")
}

// Run implements nebula.SourceNode by emitting the initial probe result once on
// graph startup unless a runtime OnInput override arrived first.
func (n *MediaProbeSourceNode) Run(ctx context.Context, out nebula.Emitter) error {
	n.mu.Lock()
	startGen := n.inputGen
	src := n.curSrc
	n.mu.Unlock()

	res, err := n.probeSource(ctx, src)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		n.host.Logf("media-probe initial probe failed for %q: %v", src, err)
		<-ctx.Done()
		return nil
	}

	n.mu.Lock()
	superseded := n.inputGen != startGen
	n.mu.Unlock()
	if !superseded {
		if err := n.emitResult(ctx, out, res); err != nil && ctx.Err() == nil {
			return err
		}
	}

	<-ctx.Done()
	return nil
}

// OnInput implements nebula.InputNode.
func (n *MediaProbeSourceNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	n.mu.Lock()
	n.inputGen++
	if inlet == "source" {
		if s, ok := val.StringVal(); ok && strings.TrimSpace(s) != "" {
			n.curSrc = strings.TrimSpace(s)
		}
	} else if sv, ok := state.Get("source"); ok {
		if s, ok := sv.StringVal(); ok && strings.TrimSpace(s) != "" {
			n.curSrc = strings.TrimSpace(s)
		}
	}
	src := n.curSrc
	n.mu.Unlock()

	res, err := n.probeSource(ctx, src)
	if err != nil {
		return err
	}
	return n.emitResult(ctx, out, res)
}

func (n *MediaProbeSourceNode) probeSource(ctx context.Context, src string) (probedMediaResult, error) {
	if isSynthMediaProbeSource(src) {
		return n.probeSynth(src), nil
	}
	return n.probeLocalFile(ctx, src)
}

func (n *MediaProbeSourceNode) probeSynth(src string) probedMediaResult {
	variant := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(src, "synth:")))
	if variant == "" {
		variant = "album"
	}
	pattern := "chords"
	tags := MediaProbeTags{
		Title:  "Midnight Dataflow",
		Artist: "Nebula Synth Ensemble",
		Album:  "Declarative Patchworks Vol. 19",
		Track:  "01/04",
		Date:   "2026",
		Genre:  "Electronic",
	}
	switch variant {
	case "podcast":
		pattern = "arp"
		tags = MediaProbeTags{
			Title:  "Zero-Alloc Audio Graphs in Go",
			Artist: "Nimble Terminal Radio",
			Album:  "Systems & Sound",
			Track:  "19",
			Date:   "2026",
			Genre:  "Podcast",
		}
	case "ambient":
		pattern = "ambient"
		tags = MediaProbeTags{
			Title:  "Subgraph Horizon",
			Artist: "Neomantra Sound Lab",
			Album:  "Glass Harmonics",
			Track:  "03/04",
			Date:   "2026",
			Genre:  "Ambient",
		}
	}

	levels, durSec := renderSynthWaveformEnvelope(pattern, n.columns)
	cover := renderProceduralAlbumCover(n.maxCoverSize, variant, levels)
	return probedMediaResult{
		info: MediaProbeInfo{
			Source:      src,
			Backend:     "synth+ntaudio",
			DurationSec: math.Round(durSec*1000) / 1000,
			HasAudio:    true,
			HasVideo:    false,
			HasCover:    true,
			AudioCodec:  "sf2/pcm_f32le",
			SampleRate:  48000,
			Channels:    2,
			BitRate:     320000,
			Tags:        tags,
		},
		cover:    cover,
		waveform: levels,
	}
}

func (n *MediaProbeSourceNode) emitResult(ctx context.Context, out nebula.Emitter, res probedMediaResult) error {
	rawJSON, err := json.Marshal(res.info)
	if err != nil {
		return err
	}
	infoVal, err := nebula.JSONValue(rawJSON)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "info", infoVal); err != nil {
		return err
	}

	if res.cover != nil {
		frm, err := nebula.NewRGBAFrame(res.cover)
		if err != nil {
			return err
		}
		frmVal, err := nebula.FrameValue(frm)
		if err != nil {
			return err
		}
		if err := out.Emit(ctx, "cover", frmVal); err != nil {
			return err
		}
	}

	if len(res.waveform) > 0 {
		tbl, err := buildWaveformTable(res.waveform, res.info.DurationSec)
		if err != nil {
			return err
		}
		tblVal, err := nebula.TableValue(tbl)
		if err != nil {
			return err
		}
		if err := out.Emit(ctx, "waveform", tblVal); err != nil {
			return err
		}
	}
	return nil
}

func buildWaveformTable(levels []float32, durationSec float64) (*nebula.Table, error) {
	rows := len(levels)
	slicesCol := make([]float64, rows)
	timesCol := make([]float64, rows)
	levelsCol := make([]float64, rows)
	dbCol := make([]float64, rows)

	if durationSec < 0 || math.IsNaN(durationSec) || math.IsInf(durationSec, 0) {
		durationSec = 0
	}
	for i, lv := range levels {
		v := float64(lv)
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			v = 0
		}
		if v > 1 {
			v = 1
		}
		slicesCol[i] = float64(i)
		if rows > 0 && durationSec > 0 {
			timesCol[i] = math.Round(((float64(i)+0.5)/float64(rows))*durationSec*1000) / 1000
		}
		levelsCol[i] = math.Round(v*10000) / 10000
		db := -96.0
		if v > 1.5848931924611134e-5 {
			db = max(-96.0, math.Round(20.0*math.Log10(v)*100)/100)
		}
		dbCol[i] = db
	}

	return nebula.NewTable("waveform", "", []nebula.Column{
		{Name: "slice", Kind: nebula.ColumnNumber, Numbers: slicesCol},
		{Name: "time_sec", Kind: nebula.ColumnNumber, Numbers: timesCol},
		{Name: "level", Kind: nebula.ColumnNumber, Numbers: levelsCol},
		{Name: "db", Kind: nebula.ColumnNumber, Numbers: dbCol},
	})
}

func imageToRGBA(src image.Image) *image.RGBA {
	if src == nil {
		return nil
	}
	if rgba, ok := src.(*image.RGBA); ok && rgba.Rect.Min.X == 0 && rgba.Rect.Min.Y == 0 {
		return rgba
	}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

// Close implements nebula.Node.
func (n *MediaProbeSourceNode) Close() error { return nil }
