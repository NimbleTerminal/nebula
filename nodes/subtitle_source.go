// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"

	"nimbleterminal.dev/ntvideo"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// SubtitleSourceID is the node type identifier for the SRT / WebVTT subtitle source.
var SubtitleSourceID = nodegraph.MustParseTypeID("source/subtitles@1")

const maxInlineSubtitleBytes = 4 << 20

const synthDemoSRT = `1
00:00:00,200 --> 00:00:01,500
[♪♪♪ Stage Opening ♪♪♪]

2
00:00:01,600 --> 00:00:03,400
♪ Never gonna give you up ♪

3
00:00:03,500 --> 00:00:05,300
♪ Never gonna let you down ♪

4
00:00:05,400 --> 00:00:07,600
♪ Never gonna run around
and desert you ♪

5
00:00:07,700 --> 00:00:09,600
♪ Never gonna make you cry ♪
`

const synthChorusSRT = `1
00:00:00,150 --> 00:00:01,250
[♪♪♪]

2
00:00:01,350 --> 00:00:03,150
♪ We're no strangers to love ♪

3
00:00:03,250 --> 00:00:05,200
♪ You know the rules
and so do I ♪

4
00:00:05,300 --> 00:00:07,250
♪ Never gonna give you up ♪

5
00:00:07,350 --> 00:00:09,300
♪ Never gonna let you down ♪

6
00:00:09,400 --> 00:00:11,600
♪ Never gonna run around
and desert you ♪
`

// SubtitleSourceDescriptor returns the NodeDescriptor for source/subtitles@1.
func SubtitleSourceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          SubtitleSourceID,
			Description: "Loads and parses bounded UTF-8 SRT or WebVTT subtitle tracks (synth:*, inline data, or fs:<path> sidecars) via ntvideo into a columnar cue table.",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Re-reads and emits the subtitle cue table immediately (hot)."},
				{Name: "data", Type: nodegraph.TypeString, Description: "Optional runtime inline SRT or WebVTT document override <= 4 MiB (hot)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "cues", Type: nodegraph.TypeTable, Description: "Immutable cue table with columns id, index, start_sec, end_sec, duration_sec, and text."},
				{Name: "meta", Type: nodegraph.TypeJSON, Description: "Cue sheet summary JSON (cue_count, duration_sec, format, source)."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "path",
					Type:        nodegraph.ParamString,
					Default:     "synth:chorus",
					Description: "Subtitle source: synth:<demo|chorus> or capability-scoped local .srt/.vtt path (fs:<path>).",
				},
				{
					Name:        "data",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional inline UTF-8 SRT or WebVTT content (overrides synth:* when non-empty; requires empty path when reading inline only).",
				},
				{
					Name:        "format",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "srt", "webvtt"},
					Description: "Subtitle parser format: auto (detect WebVTT vs SRT), srt, or webvtt.",
				},
				{
					Name:        "sandbox",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Parse untrusted subtitle streams inside an OS-confined ntvideo ServeWorker helper via ntmediabox (fails closed when unavailable).",
				},
				{
					Name:        "worker_path",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional trusted ntvideo-worker executable path when sandbox=true (empty resolves beside host executable).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"trigger": true,
			"data":    true,
		},
		Factory: newSubtitleSourceNode,
	}
}

// SubtitleSourceNode is the runtime instance for source/subtitles@1.
type SubtitleSourceNode struct {
	host       nebula.HostServices
	path       string
	inlineData string
	isSynth    bool
	format     ntvideo.CueFormat
	sandbox    bool
	workerPath string

	mu            sync.Mutex
	runtimeInline string
	hasRuntime    bool
	inputGen      uint64
	emitCount     uint64
	lastTable     *nebula.Table
}

func parseCueFormatParam(raw string) (ntvideo.CueFormat, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return ntvideo.CueAuto, nil
	case "srt":
		return ntvideo.CueSRT, nil
	case "webvtt":
		return ntvideo.CueWebVTT, nil
	default:
		return "", fmt.Errorf("%w: unsupported subtitle format %q", nodegraph.ErrInvalidParam, raw)
	}
}

func resolveSynthSubtitles(spec string) (string, bool, error) {
	if !strings.HasPrefix(spec, "synth:") {
		return "", false, nil
	}
	preset := strings.TrimPrefix(spec, "synth:")
	switch preset {
	case "demo":
		return synthDemoSRT, true, nil
	case "chorus", "rick":
		return synthChorusSRT, true, nil
	default:
		return "", false, fmt.Errorf("%w: unknown synth subtitle preset %q (expected synth:demo or synth:chorus)", nodegraph.ErrInvalidParam, spec)
	}
}

func newSubtitleSourceNode(init nebula.NodeInit) (nebula.Node, error) {
	path := strings.TrimSpace(init.Params.String("path", "synth:chorus"))
	inline := init.Params.String("data", "")
	if len(inline) > maxInlineSubtitleBytes {
		return nil, fmt.Errorf("%w: inline subtitle data exceeds %d bytes", nodegraph.ErrInvalidParam, maxInlineSubtitleBytes)
	}
	format, err := parseCueFormatParam(init.Params.String("format", "auto"))
	if err != nil {
		return nil, err
	}

	synthBody, isSynth, err := resolveSynthSubtitles(path)
	if err != nil {
		return nil, err
	}
	if inline != "" {
		if path != "" && !isSynth {
			return nil, fmt.Errorf("%w: source/subtitles cannot set both a local file path and inline data", nodegraph.ErrInvalidParam)
		}
		isSynth = true
	} else if isSynth {
		inline = synthBody
	} else if path == "" {
		return nil, fmt.Errorf("%w: missing subtitle path or inline data", nodegraph.ErrInvalidParam)
	} else {
		// Fail-closed filesystem authorization at node construction time.
		if _, fsErr := init.Host.FS().AuthorizeRead(path); fsErr != nil {
			return nil, fsErr
		}
	}

	return &SubtitleSourceNode{
		host:       init.Host,
		path:       path,
		inlineData: inline,
		isSynth:    isSynth,
		format:     format,
		sandbox:    init.Params.Bool("sandbox", false),
		workerPath: strings.TrimSpace(init.Params.String("worker_path", "")),
	}, nil
}

func (n *SubtitleSourceNode) parseReader(ctx context.Context, r io.Reader) (*ntvideo.CueTimeline, ntvideo.CueFormat, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxInlineSubtitleBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(raw) > maxInlineSubtitleBytes {
		return nil, "", fmt.Errorf("%w: subtitle input exceeds %d bytes", nebula.ErrInvalidValue, maxInlineSubtitleBytes)
	}
	detected := ntvideo.DetectCueFormat(raw)
	effFmt := n.format
	if effFmt == ntvideo.CueAuto {
		effFmt = detected
	}
	if n.sandbox {
		tl, cErr := ntvideo.ParseCueTimelineConfined(ctx, strings.NewReader(string(raw)), n.format, ntvideo.WorkerConfig{
			WorkerPath: n.workerPath,
		})
		if cErr != nil {
			return nil, "", cErr
		}
		return tl, effFmt, nil
	}
	tl, pErr := ntvideo.ParseCueTimeline(strings.NewReader(string(raw)), n.format)
	if pErr != nil {
		return nil, "", pErr
	}
	return tl, effFmt, nil
}

func buildCueSheetTable(cues []ntvideo.CaptionCue) (*nebula.Table, float64, error) {
	count := len(cues)
	ids := make([]string, count)
	indices := make([]float64, count)
	starts := make([]float64, count)
	ends := make([]float64, count)
	durations := make([]float64, count)
	texts := make([]string, count)

	maxEnd := 0.0
	for i, c := range cues {
		s := math.Round(c.Start.Seconds()*1000.0) / 1000.0
		e := math.Round(c.End.Seconds()*1000.0) / 1000.0
		d := math.Max(0, math.Round((c.End-c.Start).Seconds()*1000.0)/1000.0)
		ids[i] = c.ID
		indices[i] = float64(i)
		starts[i] = s
		ends[i] = e
		durations[i] = d
		texts[i] = c.Text
		if e > maxEnd {
			maxEnd = e
		}
	}

	tbl, err := nebula.NewTable("cues", "", []nebula.Column{
		{Name: "id", Kind: nebula.ColumnString, Strings: ids},
		{Name: "index", Kind: nebula.ColumnNumber, Numbers: indices},
		{Name: "start_sec", Kind: nebula.ColumnNumber, Numbers: starts},
		{Name: "end_sec", Kind: nebula.ColumnNumber, Numbers: ends},
		{Name: "duration_sec", Kind: nebula.ColumnNumber, Numbers: durations},
		{Name: "text", Kind: nebula.ColumnString, Strings: texts},
	})
	if err != nil {
		return nil, 0, err
	}
	return tbl, maxEnd, nil
}

func (n *SubtitleSourceNode) loadAndEmit(ctx context.Context, out nebula.Emitter, fromStartup bool) error {
	n.mu.Lock()
	if fromStartup && n.inputGen > 0 {
		n.mu.Unlock()
		return nil
	}
	startGen := n.inputGen
	hasRuntime := n.hasRuntime
	runtimeInline := n.runtimeInline
	n.mu.Unlock()

	var (
		tl        *ntvideo.CueTimeline
		effFmt    ntvideo.CueFormat
		sourceTag string
		err       error
	)

	switch {
	case hasRuntime:
		sourceTag = "inline:input"
		tl, effFmt, err = n.parseReader(ctx, strings.NewReader(runtimeInline))
	case n.isSynth:
		sourceTag = n.path
		if sourceTag == "" {
			sourceTag = "inline:param"
		}
		tl, effFmt, err = n.parseReader(ctx, strings.NewReader(n.inlineData))
	default:
		f, resolved, openErr := n.host.FS().OpenRead(n.path)
		if openErr != nil {
			return openErr
		}
		sourceTag = resolved
		tl, effFmt, err = n.parseReader(ctx, f)
		_ = f.Close()
	}
	if err != nil {
		return err
	}

	cues := tl.Cues()
	tbl, maxEnd, err := buildCueSheetTable(cues)
	if err != nil {
		return err
	}

	metaRaw, err := json.Marshal(map[string]any{
		"cue_count":    int64(len(cues)),
		"duration_sec": maxEnd,
		"format":       string(effFmt),
		"sandbox":      n.sandbox,
		"source":       sourceTag,
	})
	if err != nil {
		return err
	}

	tblVal, err := nebula.TableValue(tbl)
	if err != nil {
		return err
	}
	metaVal, err := nebula.JSONValue(metaRaw)
	if err != nil {
		return err
	}

	n.mu.Lock()
	if startGen < n.inputGen {
		n.mu.Unlock()
		return nil
	}
	n.emitCount++
	n.lastTable = tbl
	n.mu.Unlock()

	if err := out.Emit(ctx, "meta", metaVal); err != nil {
		return err
	}
	return out.Emit(ctx, "cues", tblVal)
}

// Run implements nebula.SourceNode. It emits the initial cue table once on
// startup so downstream cold/hot cue latches populate immediately, while
// remaining active as an InputNode for runtime trigger/data reloads.
func (n *SubtitleSourceNode) Run(ctx context.Context, out nebula.Emitter) error {
	if err := n.loadAndEmit(ctx, out, true); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	return nil
}

// OnInput implements nebula.InputNode.
func (n *SubtitleSourceNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	_ nebula.InletState,
	out nebula.Emitter,
) error {
	switch inlet {
	case "data":
		s, ok := val.StringVal()
		if !ok {
			return fmt.Errorf("%w: source/subtitles data inlet expected string", nebula.ErrInvalidValue)
		}
		if len(s) > maxInlineSubtitleBytes {
			return fmt.Errorf("%w: inline subtitle data exceeds %d bytes", nebula.ErrInvalidValue, maxInlineSubtitleBytes)
		}
		n.mu.Lock()
		n.runtimeInline = s
		n.hasRuntime = true
		n.inputGen++
		n.mu.Unlock()
		return n.loadAndEmit(ctx, out, false)
	case "trigger":
		n.mu.Lock()
		n.inputGen++
		n.mu.Unlock()
		return n.loadAndEmit(ctx, out, false)
	}
	return nil
}

// Close implements nebula.Node.
func (n *SubtitleSourceNode) Close() error { return nil }

// LastTable returns the most recently emitted cue sheet *nebula.Table.
func (n *SubtitleSourceNode) LastTable() *nebula.Table {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lastTable
}
