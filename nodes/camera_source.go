// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// CameraSourceID is the node type identifier for live camera capture via ntcamera.
var CameraSourceID = nodegraph.MustParseTypeID("source/camera@1")

const (
	minCameraFPS = 0.0
	maxCameraFPS = 60.0
)

// CameraSourceDescriptor returns the NodeDescriptor for source/camera@1.
func CameraSourceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          CameraSourceID,
			Description: "Streams live RGBA8 camera frames from confined Linux V4L2 or macOS AVFoundation helpers (ntcamera), browser getUserMedia streams (ntcamera/browser), or procedural test bars (synth:*).",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Samples and emits the latest available camera frame immediately (hot)."},
				{Name: "play", Type: nodegraph.TypeBool, Description: "Starts/resumes (true) or pauses/releases (false) live camera acquisition (hot)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "frame", Type: frameRGBA8Type, Description: "Captured RGBA8 camera frame (coerces automatically onto GPU texture<rgba8> edges)."},
				{Name: "meta", Type: nodegraph.TypeJSON, Description: "Per-frame camera telemetry (backend, device, format, fps, frame, height, pts_sec, seq, width)."},
				{Name: "status", Type: nodegraph.TypeJSON, Description: "Camera lifecycle status transitions (idle, opening, playing, paused, failed, closed)."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "device",
					Type:        nodegraph.ParamString,
					Default:     "synth:bars",
					Description: "Camera source: synth:<bars|smpte|cyber|tunnel|scope|greenscreen> procedural signal, default, Linux V4L2 videoN, macOS AVFoundation unique ID, or browser MediaDeviceInfo.deviceId (requires camera:<device> or camera:* capability).",
				},
				{
					Name:        "format",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "YUYV", "UYVY", "BGRA"},
					Description: "Native capture pixel format: auto (BGRA on macOS AVFoundation, YUYV on Linux V4L2), YUYV, UYVY, or BGRA (ignored on browser getUserMedia and synth:* sources).",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     640,
					Min:         nodegraph.FloatBound(MinVideoDimension),
					Max:         nodegraph.FloatBound(MaxVideoDimension),
					Description: "Requested capture width in pixels (must be even for native YUYV/UYVY capture).",
				},
				{
					Name:        "height",
					Type:        nodegraph.ParamInt,
					Default:     480,
					Min:         nodegraph.FloatBound(MinVideoDimension),
					Max:         nodegraph.FloatBound(MaxVideoHeightDim),
					Description: "Requested capture height in pixels.",
				},
				{
					Name:        "fps",
					Type:        nodegraph.ParamNumber,
					Default:     30.0,
					Min:         nodegraph.FloatBound(minCameraFPS),
					Max:         nodegraph.FloatBound(maxCameraFPS),
					Description: "Polling and delivery rate in Hz (0 disables autonomous polling for trigger-stepped capture).",
				},
				{
					Name:        "autoplay",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Begin camera acquisition immediately when the graph starts (set false to wait until play=true or trigger arrives).",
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
			"play":    true,
		},
		Factory: newCameraSourceNode,
	}
}

type cameraDriver interface {
	Sample(ctx context.Context, waitFirst bool) (img *image.RGBA, seq uint64, backend string, err error)
	SetPlaying(ctx context.Context, playing bool) error
	Status() (state string, lastErr string)
	Backend() string
	Close() error
}

// CameraSourceNode is the runtime instance for source/camera@1.
type CameraSourceNode struct {
	host        nebula.HostServices
	device      string
	synthPreset string
	isSynth     bool
	format      string
	width       int
	height      int
	fps         float64
	autoplay    bool
	maxFrames   int
	workerPaths nebula.CameraWorkerPaths

	playing  atomic.Bool
	doneCh   chan struct{}
	doneOnce sync.Once

	mu                sync.Mutex
	driver            cameraDriver
	startedAt         time.Time
	emitted           uint64
	lastBackend       string
	lastEmittedStatus string
	finished          bool
	closed            bool
}

func parseSynthCameraDevice(raw string) (string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "synth" {
		return "smpte", true, nil
	}
	if !strings.HasPrefix(trimmed, "synth:") {
		return "", false, nil
	}
	preset := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "synth:")))
	switch preset {
	case "", "default", "bars":
		return "smpte", true, nil
	}
	for _, allowed := range SynthVideoPresets {
		if preset == allowed {
			return preset, true, nil
		}
	}
	return "", true, fmt.Errorf("%w: unsupported synth camera preset %q", nodegraph.ErrInvalidParam, raw)
}

func newCameraSourceNode(init nebula.NodeInit) (nebula.Node, error) {
	rawDevice := strings.TrimSpace(init.Params.String("device", "synth:bars"))
	if rawDevice == "" {
		return nil, fmt.Errorf("%w: missing camera device", nodegraph.ErrInvalidParam)
	}
	rawFormat := strings.TrimSpace(init.Params.String("format", "auto"))
	format := strings.ToUpper(rawFormat)
	if rawFormat == "" || strings.EqualFold(rawFormat, "auto") {
		format = "auto"
	} else if format != "YUYV" && format != "UYVY" && format != "BGRA" {
		return nil, fmt.Errorf("%w: unsupported camera format %q (expected auto, YUYV, UYVY, or BGRA)", nodegraph.ErrInvalidParam, rawFormat)
	}

	fps := init.Params.Float("fps", 30.0)
	if math.IsNaN(fps) || math.IsInf(fps, 0) || fps < minCameraFPS || fps > maxCameraFPS {
		return nil, fmt.Errorf("%w: camera fps %v outside %v..%v", nodegraph.ErrInvalidParam, fps, minCameraFPS, maxCameraFPS)
	}
	width := int(init.Params.Int("width", 640))
	height := int(init.Params.Int("height", 480))
	if width < MinVideoDimension || width > MaxVideoDimension || height < MinVideoDimension || height > MaxVideoHeightDim {
		return nil, fmt.Errorf("%w: camera dimensions %dx%d outside %d..%dx%d",
			nodegraph.ErrInvalidParam, width, height, MinVideoDimension, MaxVideoDimension, MaxVideoHeightDim)
	}
	maxFrames := int(init.Params.Int("max_frames", 0))
	if maxFrames < 0 || maxFrames > 100000 {
		return nil, fmt.Errorf("%w: max_frames %d outside 0..100000", nodegraph.ErrInvalidParam, maxFrames)
	}
	autoplay := init.Params.Bool("autoplay", true)

	synthPreset, isSynth, err := parseSynthCameraDevice(rawDevice)
	if err != nil {
		return nil, err
	}

	device := rawDevice
	var workerPaths nebula.CameraWorkerPaths
	if !isSynth {
		// Fail-closed capability & device confinement check at construction time
		// before any camera helper process or browser stream starts.
		var authErr error
		device, workerPaths, authErr = init.Host.Camera().AuthorizeDevice(rawDevice)
		if authErr != nil {
			return nil, authErr
		}
		if err := validatePlatformCameraConfig(device, format, width, height); err != nil {
			return nil, err
		}
	}

	n := &CameraSourceNode{
		host:        init.Host,
		device:      device,
		synthPreset: synthPreset,
		isSynth:     isSynth,
		format:      format,
		width:       width,
		height:      height,
		fps:         fps,
		autoplay:    autoplay,
		maxFrames:   maxFrames,
		workerPaths: workerPaths,
		doneCh:      make(chan struct{}),
	}
	n.playing.Store(autoplay)
	return n, nil
}

func (n *CameraSourceNode) markDone() {
	n.doneOnce.Do(func() {
		close(n.doneCh)
	})
}

func (n *CameraSourceNode) ensureDriverLocked() (cameraDriver, error) {
	if n.closed {
		return nil, nebula.ErrEngineStopped
	}
	if n.driver != nil {
		return n.driver, nil
	}
	n.startedAt = time.Now()
	if n.isSynth {
		drv := newSynthCameraDriver(n.synthPreset, n.width, n.height, n.fps, n.playing.Load())
		n.driver = drv
		n.lastBackend = drv.Backend()
		return drv, nil
	}
	drv, err := newPlatformCameraDriver(platformCameraConfig{
		device:      n.device,
		format:      n.format,
		width:       n.width,
		height:      n.height,
		autoplay:    n.playing.Load(),
		workerPaths: n.workerPaths,
	})
	if err != nil {
		return nil, err
	}
	n.driver = drv
	n.lastBackend = drv.Backend()
	return drv, nil
}

func (n *CameraSourceNode) prepareStatusEmissionLocked(forceState, forceErr string) (nebula.Value, bool, error) {
	state := forceState
	errStr := forceErr
	backend := n.lastBackend
	if state == "" {
		if n.driver != nil {
			state, errStr = n.driver.Status()
			backend = n.driver.Backend()
		} else if n.playing.Load() {
			state = "opening"
		} else {
			state = "idle"
		}
	}
	if backend == "" {
		if n.isSynth {
			backend = "synth:" + n.synthPreset
		} else {
			backend = defaultPlatformCameraBackend(n.device)
		}
	}

	raw, err := json.Marshal(map[string]any{
		"backend": backend,
		"device":  n.device,
		"error":   errStr,
		"state":   state,
	})
	if err != nil {
		return nebula.Value{}, false, err
	}
	sig := string(raw)
	if sig == n.lastEmittedStatus {
		return nebula.Value{}, false, nil
	}
	val, err := nebula.JSONValue(raw)
	if err != nil {
		return nebula.Value{}, false, err
	}
	n.lastEmittedStatus = sig
	return val, true, nil
}

func (n *CameraSourceNode) stepAndEmit(ctx context.Context, out nebula.Emitter, manualTrigger bool) error {
	var (
		statusVal nebula.Value
		hasStatus bool
		metaVal   nebula.Value
		frmVal    nebula.Value
		hasFrame  bool
		stepErr   error
	)

	n.mu.Lock()
	if n.closed || n.finished {
		n.mu.Unlock()
		return nil
	}
	if !manualTrigger && !n.playing.Load() {
		statusVal, hasStatus, _ = n.prepareStatusEmissionLocked("paused", "")
		n.mu.Unlock()
		if hasStatus {
			return out.Emit(ctx, "status", statusVal)
		}
		return nil
	}
	if manualTrigger && !n.playing.Load() {
		n.playing.Store(true)
	}
	drv, dErr := n.ensureDriverLocked()
	if dErr != nil {
		statusVal, hasStatus, _ = n.prepareStatusEmissionLocked("failed", dErr.Error())
		n.mu.Unlock()
		if hasStatus {
			_ = out.Emit(ctx, "status", statusVal)
		}
		return dErr
	}
	waitFirst := manualTrigger || n.emitted == 0
	startedAt := n.startedAt
	n.mu.Unlock()

	if manualTrigger {
		_ = drv.SetPlaying(ctx, true)
	}
	img, seq, backend, sErr := drv.Sample(ctx, waitFirst)

	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	if sErr != nil {
		stepErr = sErr
		statusVal, hasStatus, _ = n.prepareStatusEmissionLocked("failed", sErr.Error())
		n.mu.Unlock()
		if hasStatus {
			_ = out.Emit(ctx, "status", statusVal)
		}
		return stepErr
	}

	statusVal, hasStatus, _ = n.prepareStatusEmissionLocked("", "")
	if img != nil {
		cpuFrame, fErr := nebula.NewRGBAFrame(img)
		if fErr != nil {
			n.mu.Unlock()
			return fErr
		}
		n.emitted++
		frameNum := n.emitted
		n.lastBackend = backend

		effFPS := n.fps
		if effFPS <= 0 {
			effFPS = 30.0
		}
		var ptsSec float64
		if n.isSynth {
			ptsSec = float64(frameNum-1) / effFPS
		} else {
			ptsSec = math.Max(0, time.Since(startedAt).Seconds())
		}
		if seq == 0 {
			seq = frameNum
		}

		metaRaw, mErr := json.Marshal(map[string]any{
			"backend": backend,
			"device":  n.device,
			"format":  n.format,
			"fps":     math.Round(effFPS*100.0) / 100.0,
			"frame":   int64(frameNum),
			"height":  int64(cpuFrame.Height()),
			"pts_sec": math.Round(ptsSec*1000.0) / 1000.0,
			"seq":     int64(seq),
			"width":   int64(cpuFrame.Width()),
		})
		if mErr != nil {
			n.mu.Unlock()
			return mErr
		}
		metaVal, mErr = nebula.JSONValue(metaRaw)
		if mErr != nil {
			n.mu.Unlock()
			return mErr
		}
		frmVal, mErr = nebula.FrameValue(cpuFrame)
		if mErr != nil {
			n.mu.Unlock()
			return mErr
		}
		hasFrame = true
		if n.maxFrames > 0 && n.emitted >= uint64(n.maxFrames) {
			n.finished = true
			n.markDone()
		}
	}
	n.mu.Unlock()

	if hasStatus {
		if err := out.Emit(ctx, "status", statusVal); err != nil {
			return err
		}
	}
	if !hasFrame {
		return nil
	}
	if err := out.Emit(ctx, "meta", metaVal); err != nil {
		return err
	}
	return out.Emit(ctx, "frame", frmVal)
}

// OnInput implements nebula.InputNode.
func (n *CameraSourceNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	_ nebula.InletState,
	out nebula.Emitter,
) error {
	switch inlet {
	case "play":
		b, ok := val.Bool()
		if !ok {
			return nil
		}
		n.playing.Store(b)
		n.mu.Lock()
		drv := n.driver
		if b && drv == nil && !n.closed && !n.finished {
			var err error
			drv, err = n.ensureDriverLocked()
			if err != nil {
				statusVal, hasStatus, _ := n.prepareStatusEmissionLocked("failed", err.Error())
				n.mu.Unlock()
				if hasStatus {
					_ = out.Emit(ctx, "status", statusVal)
				}
				return err
			}
		}
		n.mu.Unlock()

		if drv != nil {
			if err := drv.SetPlaying(ctx, b); err != nil {
				n.mu.Lock()
				statusVal, hasStatus, _ := n.prepareStatusEmissionLocked("failed", err.Error())
				n.mu.Unlock()
				if hasStatus {
					_ = out.Emit(ctx, "status", statusVal)
				}
				return err
			}
		}

		n.mu.Lock()
		statusVal, hasStatus, _ := n.prepareStatusEmissionLocked("", "")
		n.mu.Unlock()
		if hasStatus {
			if err := out.Emit(ctx, "status", statusVal); err != nil {
				return err
			}
		}
		if b && n.fps <= 0 {
			return n.stepAndEmit(ctx, out, true)
		}
		return nil

	case "trigger":
		return n.stepAndEmit(ctx, out, true)
	}
	return nil
}

// Run implements nebula.SourceNode.
func (n *CameraSourceNode) Run(ctx context.Context, out nebula.Emitter) error {
	n.mu.Lock()
	initStatus, hasInitStatus, _ := n.prepareStatusEmissionLocked("", "")
	n.mu.Unlock()
	if hasInitStatus {
		if err := out.Emit(ctx, "status", initStatus); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}

	if n.fps <= 0 {
		select {
		case <-ctx.Done():
			return nil
		case <-n.doneCh:
			return nil
		}
	}

	if n.playing.Load() {
		if err := n.stepAndEmit(ctx, out, false); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case <-n.doneCh:
			return nil
		default:
		}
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
			if ctx.Err() != nil || errors.Is(err, nebula.ErrEngineStopped) {
				return nil
			}
			n.host.Logf("camera %s error: %v", n.device, err)
			return err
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
func (n *CameraSourceNode) Close() error {
	n.markDone()
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	n.closed = true
	drv := n.driver
	n.driver = nil
	n.mu.Unlock()
	if drv != nil {
		return drv.Close()
	}
	return nil
}

// EmittedFrames returns the total number of frames emitted by this camera node.
func (n *CameraSourceNode) EmittedFrames() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.emitted
}

// ActiveBackend returns the active backend identifier (e.g. "synth:smpte", "v4l2:video0", "browser:getUserMedia").
func (n *CameraSourceNode) ActiveBackend() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lastBackend
}

type platformCameraConfig struct {
	device      string
	format      string
	width       int
	height      int
	autoplay    bool
	workerPaths nebula.CameraWorkerPaths
}

type synthCameraDriver struct {
	mu      sync.Mutex
	stream  *synthVideoStream
	playing bool
}

func newSynthCameraDriver(preset string, width, height int, fps float64, playing bool) *synthCameraDriver {
	effFPS := fps
	if effFPS <= 0 {
		effFPS = 30.0
	}
	return &synthCameraDriver{
		stream:  newSynthVideoStream(preset, width, height, effFPS),
		playing: playing,
	}
}

func (d *synthCameraDriver) Backend() string {
	return d.stream.Backend()
}

func (d *synthCameraDriver) Status() (string, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.playing {
		return "playing", ""
	}
	return "paused", ""
}

func (d *synthCameraDriver) SetPlaying(_ context.Context, playing bool) error {
	d.mu.Lock()
	d.playing = playing
	d.mu.Unlock()
	return nil
}

func (d *synthCameraDriver) Sample(ctx context.Context, _ bool) (*image.RGBA, uint64, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.playing {
		return nil, 0, d.stream.Backend(), nil
	}
	frm, err := d.stream.Next(ctx)
	if err != nil {
		return nil, 0, d.stream.Backend(), err
	}
	return frm.Image, uint64(frm.Index + 1), frm.Backend, nil
}

func (d *synthCameraDriver) Close() error {
	return d.stream.Close()
}
