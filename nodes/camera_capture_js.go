// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js && wasm

package nodes

import (
	"context"
	"errors"
	"image"
	"io"
	"sync"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/ntcamera/browser"
)

const browserCameraFirstFrameTimeout = 2 * time.Second

func defaultPlatformCameraBackend(_ string) string {
	return "browser:getUserMedia"
}

func validatePlatformCameraConfig(_ string, _ string, _, _ int) error {
	return nil
}

type browserCameraDriver struct {
	opts    browser.Options
	backend string

	mu         sync.Mutex
	cam        *browser.Camera
	openCancel context.CancelFunc
	opening    bool
	wantPlay   bool
	closed     bool
	state      string
	lastErr    string
	seq        uint64
	openGen    uint64
}

func newPlatformCameraDriver(cfg platformCameraConfig) (cameraDriver, error) {
	devID := cfg.device
	if devID == "default" {
		devID = ""
	}
	initState := "idle"
	if cfg.autoplay {
		initState = "opening"
	}
	drv := &browserCameraDriver{
		opts: browser.Options{
			DeviceID: devID,
			Width:    cfg.width,
			Height:   cfg.height,
		},
		backend:  "browser:getUserMedia",
		wantPlay: cfg.autoplay,
		state:    initState,
	}
	if cfg.autoplay {
		drv.mu.Lock()
		drv.startOpenLocked()
		drv.mu.Unlock()
	}
	return drv, nil
}

func (d *browserCameraDriver) startOpenLocked() {
	if d.closed || d.opening || d.cam != nil || !d.wantPlay {
		return
	}
	d.opening = true
	d.state = "opening"
	d.lastErr = ""
	d.openGen++
	gen := d.openGen

	openCtx, cancel := context.WithCancel(context.Background())
	d.openCancel = cancel

	opts := d.opts
	go func() {
		cam, err := browser.Open(openCtx, opts)
		d.mu.Lock()
		if d.closed || !d.wantPlay || gen != d.openGen {
			d.mu.Unlock()
			if cam != nil {
				_ = cam.Close()
			}
			return
		}
		d.opening = false
		d.openCancel = nil
		if err != nil {
			d.state = "failed"
			d.lastErr = err.Error()
			d.mu.Unlock()
			return
		}
		d.cam = cam
		d.state = "playing"
		d.lastErr = ""
		d.mu.Unlock()
	}()
}

func (d *browserCameraDriver) Backend() string {
	return d.backend
}

func (d *browserCameraDriver) Status() (string, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state, d.lastErr
}

func (d *browserCameraDriver) SetPlaying(_ context.Context, playing bool) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.wantPlay = playing
	if !playing {
		d.openGen++
		d.opening = false
		cancel := d.openCancel
		d.openCancel = nil
		cam := d.cam
		d.cam = nil
		d.state = "paused"
		d.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if cam != nil {
			return cam.Close()
		}
		return nil
	}

	d.lastErr = ""
	d.startOpenLocked()
	d.mu.Unlock()
	return nil
}

func (d *browserCameraDriver) Sample(ctx context.Context, waitFirst bool) (*image.RGBA, uint64, string, error) {
	deadline := time.Now().Add(browserCameraFirstFrameTimeout)
	for {
		d.mu.Lock()
		if d.closed || !d.wantPlay {
			d.mu.Unlock()
			return nil, 0, d.backend, nil
		}
		if d.state == "failed" {
			msg := d.lastErr
			if msg == "" {
				msg = "ntcamera: browser camera request failed"
			}
			d.mu.Unlock()
			return nil, 0, d.backend, errors.New(msg)
		}
		if d.cam == nil && !d.opening {
			d.startOpenLocked()
		}
		cam := d.cam
		d.mu.Unlock()

		if cam != nil {
			img, err := cam.Frame()
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = errors.New("ntcamera: browser camera stream ended")
				}
				d.mu.Lock()
				if d.cam == cam {
					d.cam = nil
					d.state = "failed"
					d.lastErr = err.Error()
				}
				d.mu.Unlock()
				_ = cam.Close()
				return nil, 0, d.backend, err
			}
			if img != nil {
				d.mu.Lock()
				d.seq++
				seq := d.seq
				d.mu.Unlock()
				return img, seq, d.backend, nil
			}
		}

		if !waitFirst || time.Now().After(deadline) {
			return nil, 0, d.backend, nil
		}
		if err := nebula.SleepYield(ctx, 10*time.Millisecond); err != nil {
			return nil, 0, d.backend, err
		}
	}
}

func (d *browserCameraDriver) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.wantPlay = false
	d.openGen++
	d.opening = false
	d.state = "closed"
	cancel := d.openCancel
	d.openCancel = nil
	cam := d.cam
	d.cam = nil
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cam != nil {
		return cam.Close()
	}
	return nil
}
