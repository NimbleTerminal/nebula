// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// VideoSourceID is the node type identifier for the multi-backend video frame source.
var VideoSourceID = nodegraph.MustParseTypeID("source/video@1")

var frameRGBA8Type = nodegraph.MustParseDataType("frame<rgba8>")

// VideoSourceDescriptor returns the NodeDescriptor for source/video@1.
func VideoSourceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          VideoSourceID,
			Description: "Streams decoded RGBA8 video frames from procedural reels (synth:*), confined local media files (fs:<path>), or HTTP(S) streams (net:<host>).",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Steps and emits the next video frame immediately (hot)."},
				{Name: "seek", Type: nodegraph.TypeNumber, Description: "Seeks playback to timestamp in seconds >= 0 (hot)."},
				{Name: "play", Type: nodegraph.TypeBool, Description: "Enables (true) or pauses (false) autonomous frame playback (hot)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "frame", Type: frameRGBA8Type, Description: "Decoded RGBA8 video frame (coerces automatically onto GPU texture<rgba8> edges)."},
				{Name: "meta", Type: nodegraph.TypeJSON, Description: "Per-frame stream telemetry (frame index, pts_sec, width, height, fps, backend)."},
				{Name: "eof", Type: nodegraph.TypeEvent, Description: "Emits when a non-looping stream reaches end-of-file or max_frames."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "source",
					Type:        nodegraph.ParamString,
					Default:     "synth:cyber",
					Description: "Media source: synth:<cyber|smpte|tunnel|scope|greenscreen>, local file path (.mp4/.mov/.webm/.mkv/.y4m/.gif), or http(s):// URL.",
				},
				{
					Name:        "decoder",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "ffmpeg", "mpv", "go"},
					Description: "Decoder backend selection: auto, confined ffmpeg, pure-Go goffi libmpv, or pure-Go (.y4m/.gif/synth).",
				},
				{
					Name:        "fps",
					Type:        nodegraph.ParamNumber,
					Default:     24.0,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(120.0),
					Description: "Playback frame rate in Hz (0 disables autonomous ticking for deterministic trigger-stepped playback).",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     320,
					Min:         nodegraph.FloatBound(MinVideoDimension),
					Max:         nodegraph.FloatBound(MaxVideoDimension),
					Description: "Output frame width in pixels.",
				},
				{
					Name:        "height",
					Type:        nodegraph.ParamInt,
					Default:     180,
					Min:         nodegraph.FloatBound(MinVideoDimension),
					Max:         nodegraph.FloatBound(MaxVideoHeightDim),
					Description: "Output frame height in pixels.",
				},
				{
					Name:        "loop",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Loop back to frame 0 upon reaching end-of-stream.",
				},
				{
					Name:        "max_frames",
					Type:        nodegraph.ParamInt,
					Default:     0,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(100000),
					Description: "Optional maximum number of frames to emit before stopping (0 = unlimited).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"trigger": true,
			"seek":    true,
			"play":    true,
		},
		Factory: newVideoSourceNode,
	}
}

// VideoSourceNode is the concrete runtime instance for source/video@1.
type VideoSourceNode struct {
	host        nebula.HostServices
	source      string
	synthPreset string
	isSynth     bool
	decoder     string
	fps         float64
	width       int
	height      int
	loop        bool
	maxFrames   int

	paused   atomic.Bool
	doneCh   chan struct{}
	doneOnce sync.Once

	streamMu    sync.Mutex
	stream      videoFrameStream
	emitted     uint64
	lastBackend string
	finished    bool
	closed      bool
}

func newVideoSourceNode(init nebula.NodeInit) (nebula.Node, error) {
	source := strings.TrimSpace(init.Params.String("source", "synth:cyber"))
	if source == "" {
		return nil, fmt.Errorf("%w: missing video source", nodegraph.ErrInvalidParam)
	}
	decoder := init.Params.String("decoder", "auto")
	switch decoder {
	case "auto", "ffmpeg", "mpv", "go":
	default:
		return nil, fmt.Errorf("%w: unsupported video decoder %q", nodegraph.ErrInvalidParam, decoder)
	}

	fps := init.Params.Float("fps", 24.0)
	if math.IsNaN(fps) || math.IsInf(fps, 0) || fps < 0 || fps > 120 {
		return nil, fmt.Errorf("%w: fps %v outside 0..120", nodegraph.ErrInvalidParam, fps)
	}
	width := int(init.Params.Int("width", 320))
	height := int(init.Params.Int("height", 180))
	if width < MinVideoDimension || width > MaxVideoDimension || height < MinVideoDimension || height > MaxVideoHeightDim {
		return nil, fmt.Errorf("%w: video dimensions %dx%d outside %d..%dx%d",
			nodegraph.ErrInvalidParam, width, height, MinVideoDimension, MaxVideoDimension, MaxVideoHeightDim)
	}
	maxFrames := int(init.Params.Int("max_frames", 0))
	if maxFrames < 0 || maxFrames > 100000 {
		return nil, fmt.Errorf("%w: max_frames %d outside 0..100000", nodegraph.ErrInvalidParam, maxFrames)
	}

	synthPreset, isSynth, err := parseSynthVideoSource(source)
	if err != nil {
		return nil, err
	}
	if isSynth && (decoder == "ffmpeg" || decoder == "mpv") {
		return nil, fmt.Errorf("%w: synth:* source cannot force %s decoder", nodegraph.ErrInvalidParam, decoder)
	}

	// Fail-closed capability verification at node construction time before any
	// goroutine or media helper starts.
	if !isSynth {
		if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
			u, uErr := url.Parse(source)
			if uErr != nil || u.Hostname() == "" {
				return nil, fmt.Errorf("%w: invalid video URL %q", nodegraph.ErrInvalidParam, source)
			}
			reqCap := nodegraph.Capability{Kind: "net", Scope: strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))}
			declared := false
			for _, c := range init.Capabilities {
				if c.Valid() && c.Covers(reqCap) {
					declared = true
					break
				}
			}
			if !declared {
				return nil, fmt.Errorf("%w: %q not declared on node", nebula.ErrCapabilityDenied, reqCap)
			}
		} else {
			if _, fsErr := init.Host.FS().AuthorizeRead(source); fsErr != nil {
				return nil, fsErr
			}
		}
	}

	return &VideoSourceNode{
		host:        init.Host,
		source:      source,
		synthPreset: synthPreset,
		isSynth:     isSynth,
		decoder:     decoder,
		fps:         fps,
		width:       width,
		height:      height,
		loop:        init.Params.Bool("loop", true),
		maxFrames:   maxFrames,
		doneCh:      make(chan struct{}),
	}, nil
}

func (n *VideoSourceNode) markDone() {
	n.doneOnce.Do(func() {
		close(n.doneCh)
	})
}

func (n *VideoSourceNode) ensureStreamLocked(ctx context.Context) error {
	if n.closed {
		return nebula.ErrEngineStopped
	}
	if n.stream != nil {
		return nil
	}
	if n.isSynth {
		n.stream = newSynthVideoStream(n.synthPreset, n.width, n.height, n.fps)
		n.lastBackend = n.stream.Backend()
		return nil
	}
	st, err := openPlatformVideoDecoder(ctx, platformVideoConfig{
		host:    n.host,
		source:  n.source,
		decoder: n.decoder,
		width:   n.width,
		height:  n.height,
		fps:     n.fps,
	})
	if err != nil {
		return err
	}
	n.stream = st
	n.lastBackend = st.Backend()
	return nil
}

func (n *VideoSourceNode) stepAndEmit(ctx context.Context, out nebula.Emitter, manualStep bool) error {
	n.streamMu.Lock()
	defer n.streamMu.Unlock()

	if n.closed || n.finished {
		return nil
	}
	if !manualStep && n.paused.Load() {
		return nil
	}
	if n.maxFrames > 0 && n.emitted >= uint64(n.maxFrames) {
		n.finished = true
		n.markDone()
		return out.Emit(ctx, "eof", nebula.BangValue())
	}

	if err := n.ensureStreamLocked(ctx); err != nil {
		return err
	}

	frm, err := n.stream.Next(ctx)
	if errors.Is(err, errVideoStreamEOF) {
		if n.loop {
			if rErr := n.stream.Rewind(ctx); rErr != nil {
				return rErr
			}
			frm, err = n.stream.Next(ctx)
		} else {
			n.finished = true
			n.markDone()
			return out.Emit(ctx, "eof", nebula.BangValue())
		}
	}
	if err != nil {
		return err
	}

	cpuFrame, err := nebula.NewRGBAFrame(frm.Image)
	if err != nil {
		return err
	}
	n.emitted++
	frameNum := n.emitted
	n.lastBackend = frm.Backend

	metaRaw, err := json.Marshal(map[string]any{
		"backend": frm.Backend,
		"fps":     math.Round(frm.StreamFPS*100.0) / 100.0,
		"frame":   int64(frameNum),
		"height":  int64(cpuFrame.Height()),
		"pts_sec": math.Round(frm.PTSSec*1000.0) / 1000.0,
		"source":  n.source,
		"width":   int64(cpuFrame.Width()),
	})
	if err != nil {
		return err
	}
	metaVal, err := nebula.JSONValue(metaRaw)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "meta", metaVal); err != nil {
		return err
	}
	frmVal, err := nebula.FrameValue(cpuFrame)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "frame", frmVal); err != nil {
		return err
	}

	if n.maxFrames > 0 && n.emitted >= uint64(n.maxFrames) {
		n.finished = true
		n.markDone()
		return out.Emit(ctx, "eof", nebula.BangValue())
	}
	return nil
}

// OnInput implements nebula.InputNode.
func (n *VideoSourceNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	_ nebula.InletState,
	out nebula.Emitter,
) error {
	switch inlet {
	case "play":
		if b, ok := val.Bool(); ok {
			n.paused.Store(!b)
		}
		return nil

	case "seek":
		sec, ok := val.Number()
		if !ok || math.IsNaN(sec) || math.IsInf(sec, 0) {
			return nil
		}
		n.streamMu.Lock()
		defer n.streamMu.Unlock()
		if n.closed {
			return nil
		}
		if err := n.ensureStreamLocked(ctx); err != nil {
			return err
		}
		n.finished = false
		return n.stream.Seek(ctx, math.Max(0, sec))

	case "trigger":
		return n.stepAndEmit(ctx, out, true)
	}
	return nil
}

// Run implements nebula.SourceNode.
func (n *VideoSourceNode) Run(ctx context.Context, out nebula.Emitter) error {
	if n.fps <= 0 {
		// Trigger-stepped mode: remain live until canceled or finished via max_frames/EOF.
		select {
		case <-ctx.Done():
			return nil
		case <-n.doneCh:
			return nil
		}
	}

	// Autonomous playback mode: emit frame 0 immediately so one-shot renders and
	// initial Studio previews populate without waiting a full frame interval.
	if err := n.stepAndEmit(ctx, out, false); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	interval := time.Duration(float64(time.Second) / n.fps)
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	minYield := min(interval, time.Millisecond)
	if runtime.GOOS == "js" {
		minYield = min(interval, 16*time.Millisecond)
	}
	loopCtx, cancelLoop := context.WithCancel(ctx)
	defer cancelLoop()
	go func() {
		select {
		case <-n.doneCh:
			cancelLoop()
		case <-loopCtx.Done():
		}
	}()

	nextTick := time.Now().Add(interval)
	wait := interval

	for {
		if err := nebula.SleepYield(loopCtx, wait); err != nil {
			return nil
		}
		if err := n.stepAndEmit(ctx, out, false); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			n.host.Logf("video frame error: %v", err)
		}
		select {
		case <-n.doneCh:
			return nil
		default:
		}
		nextTick = nextTick.Add(interval)
		wait = time.Until(nextTick)
		if wait < minYield {
			wait = minYield
			nextTick = time.Now().Add(wait)
		}
	}
}

// Close implements nebula.Node.
func (n *VideoSourceNode) Close() error {
	n.markDone()
	n.streamMu.Lock()
	defer n.streamMu.Unlock()
	if n.closed {
		return nil
	}
	n.closed = true
	if n.stream != nil {
		err := n.stream.Close()
		n.stream = nil
		return err
	}
	return nil
}

// EmittedFrames returns the total number of frames emitted by this video source.
func (n *VideoSourceNode) EmittedFrames() uint64 {
	n.streamMu.Lock()
	defer n.streamMu.Unlock()
	return n.emitted
}

// ActiveBackend returns the decoder identifier of the active stream (e.g. "synth:cyber", "go:y4m", "ffmpeg+mediabox", "mpv", "html5:video").
func (n *VideoSourceNode) ActiveBackend() string {
	n.streamMu.Lock()
	defer n.streamMu.Unlock()
	return n.lastBackend
}
