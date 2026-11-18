// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package nodes

import (
	"context"
	"errors"
	"fmt"
	"image"
	"runtime"
	"sync"
	"time"

	"nimbleterminal.dev/ntcamera"
	"nimbleterminal.dev/ntmediabox"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

const nativeCameraFirstFrameTimeout = 2 * time.Second

// startNativeCameraClient is overridden in unit tests to verify the full
// ntmediabox camera-v1 wire protocol over in-memory net.Pipe() connections on
// non-Linux hosts and CI runners without physical /dev/videoN devices.
var startNativeCameraClient = ntcamera.Start

func resolveNativeCameraMode(device, format string, width, height int) ntcamera.Mode {
	effFmt := format
	effDev := device
	if effFmt == "" || effFmt == "auto" {
		if runtime.GOOS == "darwin" {
			effFmt = "BGRA"
		} else {
			effFmt = "YUYV"
		}
	}
	if effDev == "default" && runtime.GOOS != "darwin" {
		effDev = "video0"
	}
	return ntcamera.Mode{
		Device: effDev,
		Format: effFmt,
		Width:  width,
		Height: height,
	}
}

func defaultPlatformCameraBackend(device string) string {
	if runtime.GOOS == "darwin" {
		return "avf:" + device
	}
	if device == "default" {
		return "v4l2:video0"
	}
	return "v4l2:" + device
}

func validatePlatformCameraConfig(device, format string, width, height int) error {
	mode := resolveNativeCameraMode(device, format, width, height)
	if _, err := mode.OpenRequest(true); err != nil {
		return fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}
	return nil
}

type nativeCameraDriver struct {
	mode      ntcamera.Mode
	workerCfg ntcamera.WorkerConfig
	backend   string
	wakeCh    chan struct{}

	mu       sync.Mutex
	client   *ntmediabox.Client
	wantPlay bool
	closed   bool
	state    string
	lastErr  string
	latest   ntmediabox.Frame
	hasFrame bool
}

func newPlatformCameraDriver(cfg platformCameraConfig) (cameraDriver, error) {
	mode := resolveNativeCameraMode(cfg.device, cfg.format, cfg.width, cfg.height)
	if _, err := mode.OpenRequest(true); err != nil {
		return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}
	initState := "idle"
	if cfg.autoplay {
		initState = "opening"
	}
	backendPrefix := "v4l2:"
	if mode.Format == "BGRA" {
		backendPrefix = "avf:"
	}
	drv := &nativeCameraDriver{
		mode: mode,
		workerCfg: ntcamera.WorkerConfig{
			WorkerPath: cfg.workerPaths.WorkerPath,
			StagePath:  cfg.workerPaths.StagePath,
		},
		backend:  backendPrefix + mode.Device,
		wakeCh:   make(chan struct{}, 1),
		wantPlay: cfg.autoplay,
		state:    initState,
	}
	if cfg.autoplay {
		if err := drv.ensureStarted(); err != nil {
			return nil, err
		}
	}
	return drv, nil
}

func (d *nativeCameraDriver) notifyWake() {
	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
}

func (d *nativeCameraDriver) onStatus(s ntmediabox.Status) {
	d.mu.Lock()
	if d.closed || (d.client != nil && s.Gen < d.client.Gen()) {
		d.mu.Unlock()
		return
	}
	switch s.State {
	case ntmediabox.Idle:
		d.state = "idle"
	case ntmediabox.Paused:
		d.state = "paused"
	case ntmediabox.Playing:
		d.state = "playing"
		d.lastErr = ""
	case ntmediabox.Failed:
		d.state = "failed"
		if s.Err != "" {
			d.lastErr = s.Err
		} else if d.lastErr == "" {
			d.lastErr = "ntcamera: device negotiation failed"
		}
	}
	d.mu.Unlock()
	d.notifyWake()
}

func (d *nativeCameraDriver) onFrame(f ntmediabox.Frame) {
	if f.Image == nil {
		return
	}
	d.mu.Lock()
	if d.closed || (d.client != nil && f.Gen < d.client.Gen()) {
		d.mu.Unlock()
		return
	}
	d.latest = f
	d.hasFrame = true
	if d.state != "paused" {
		d.state = "playing"
	}
	d.mu.Unlock()
	d.notifyWake()
}

func (d *nativeCameraDriver) ensureStarted() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return errors.New("ntcamera: camera closed")
	}
	if d.client != nil {
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()

	client, err := startNativeCameraClient(d.workerCfg, d.mode, d.onStatus, d.onFrame)
	if err != nil {
		d.mu.Lock()
		d.state = "failed"
		d.lastErr = err.Error()
		d.mu.Unlock()
		return err
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = client.Close()
		return errors.New("ntcamera: camera closed")
	}
	d.client = client
	if d.state == "idle" || d.state == "opening" {
		d.state = "playing"
	}
	d.mu.Unlock()
	return nil
}

func (d *nativeCameraDriver) Backend() string {
	return d.backend
}

func (d *nativeCameraDriver) Status() (string, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state, d.lastErr
}

func (d *nativeCameraDriver) SetPlaying(_ context.Context, playing bool) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.wantPlay = playing
	client := d.client
	d.mu.Unlock()

	if !playing {
		if client == nil {
			d.mu.Lock()
			d.state = "paused"
			d.mu.Unlock()
			return nil
		}
		if err := client.Pause(); err != nil {
			d.mu.Lock()
			d.state = "failed"
			d.lastErr = err.Error()
			d.mu.Unlock()
			return err
		}
		d.mu.Lock()
		d.hasFrame = false
		d.state = "paused"
		d.mu.Unlock()
		d.notifyWake()
		return nil
	}

	if client == nil {
		return d.ensureStarted()
	}
	if err := client.Play(); err != nil {
		d.mu.Lock()
		d.state = "failed"
		d.lastErr = err.Error()
		d.mu.Unlock()
		return err
	}
	d.mu.Lock()
	d.state = "playing"
	d.lastErr = ""
	d.mu.Unlock()
	return nil
}

func (d *nativeCameraDriver) Sample(ctx context.Context, waitFirst bool) (*image.RGBA, uint64, string, error) {
	d.mu.Lock()
	if d.closed || !d.wantPlay {
		d.mu.Unlock()
		return nil, 0, d.backend, nil
	}
	d.mu.Unlock()

	if err := d.ensureStarted(); err != nil {
		return nil, 0, d.backend, err
	}

	var timer *time.Timer
	var timeoutCh <-chan time.Time
	if waitFirst {
		timer = time.NewTimer(nativeCameraFirstFrameTimeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	for {
		d.mu.Lock()
		if d.closed || !d.wantPlay {
			d.mu.Unlock()
			return nil, 0, d.backend, nil
		}
		if d.state == "failed" {
			msg := d.lastErr
			if msg == "" {
				msg = "ntcamera: capture failed"
			}
			d.mu.Unlock()
			return nil, 0, d.backend, errors.New(msg)
		}
		if d.hasFrame {
			f := d.latest
			d.hasFrame = false
			d.mu.Unlock()
			return f.Image, f.Seq, d.backend, nil
		}
		client := d.client
		d.mu.Unlock()

		if client != nil {
			select {
			case <-client.Dead():
				cErr := client.Err()
				if cErr == nil {
					cErr = errors.New("ntcamera: confined worker exited unexpectedly")
				}
				d.mu.Lock()
				d.state = "failed"
				d.lastErr = cErr.Error()
				d.mu.Unlock()
				return nil, 0, d.backend, cErr
			default:
			}
		}

		if !waitFirst {
			return nil, 0, d.backend, nil
		}

		var deadCh <-chan struct{}
		if client != nil {
			deadCh = client.Dead()
		}
		select {
		case <-ctx.Done():
			return nil, 0, d.backend, ctx.Err()
		case <-deadCh:
		case <-d.wakeCh:
		case <-timeoutCh:
			return nil, 0, d.backend, nil
		}
	}
}

func (d *nativeCameraDriver) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.state = "closed"
	client := d.client
	d.client = nil
	d.mu.Unlock()
	d.notifyWake()
	if client != nil {
		return client.Close()
	}
	return nil
}
