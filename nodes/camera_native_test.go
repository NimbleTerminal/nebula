// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/ntcamera"
	"nimbleterminal.dev/ntmediabox"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

type fakeMediaboxCameraWorker struct {
	mu      sync.Mutex
	mode    ntcamera.Mode
	playing bool
	closed  atomic.Bool
	seq     uint64
}

func (w *fakeMediaboxCameraWorker) Load(req ntmediabox.OpenRequest) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.playing = req.Autoplay
	return nil
}

func (w *fakeMediaboxCameraWorker) Play() error {
	w.mu.Lock()
	w.playing = true
	w.mu.Unlock()
	return nil
}

func (w *fakeMediaboxCameraWorker) Pause() error {
	w.mu.Lock()
	w.playing = false
	w.mu.Unlock()
	return nil
}

func (w *fakeMediaboxCameraWorker) Frame(width, height int) ([]byte, int, int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.playing {
		return nil, 0, 0, nil
	}
	w.seq++
	pix := make([]byte, width*height*4)
	for i := 0; i < len(pix); i += 4 {
		pix[i] = byte(40 + (w.seq*17)%200)
		pix[i+1] = 180
		pix[i+2] = 220
		pix[i+3] = 255
	}
	return pix, width, height, nil
}

func (w *fakeMediaboxCameraWorker) Status() (ntmediabox.Status, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.playing {
		return ntmediabox.Status{State: ntmediabox.Playing}, nil
	}
	return ntmediabox.Status{State: ntmediabox.Paused}, nil
}

func (w *fakeMediaboxCameraWorker) Unload() error {
	w.mu.Lock()
	w.playing = false
	w.mu.Unlock()
	return nil
}

func (w *fakeMediaboxCameraWorker) Close() error {
	w.closed.Store(true)
	return w.Unload()
}

func (w *fakeMediaboxCameraWorker) Seek(time.Duration) error { return errors.New("unsupported") }
func (w *fakeMediaboxCameraWorker) SelectTrack(string, string) error {
	return errors.New("unsupported")
}
func (w *fakeMediaboxCameraWorker) SetCaptionOverlay(bool) error { return errors.New("unsupported") }

func TestNativeCameraMediaboxProtocolStreamPausePlayAndReap(t *testing.T) {
	origStart := startNativeCameraClient
	var workerInst *fakeMediaboxCameraWorker
	var seenWorkerCfg ntcamera.WorkerConfig
	var seenMode ntcamera.Mode
	serveDone := make(chan error, 1)

	startNativeCameraClient = func(
		cfg ntcamera.WorkerConfig,
		mode ntcamera.Mode,
		onStatus func(ntmediabox.Status),
		onFrame func(ntmediabox.Frame),
	) (*ntmediabox.Client, error) {
		seenWorkerCfg = cfg
		seenMode = mode
		req, err := mode.OpenRequest(true)
		if err != nil {
			return nil, err
		}
		hostConn, workerConn := net.Pipe()
		workerInst = &fakeMediaboxCameraWorker{mode: mode}
		go func() {
			defer workerConn.Close()
			serveDone <- ntmediabox.Serve(workerConn, func(kind string) (ntmediabox.Decoder, error) {
				if kind != "camera-v1" {
					return nil, errors.New("unexpected protocol kind " + kind)
				}
				return workerInst, nil
			})
		}()

		client := ntmediabox.NewClientWithGen(hostConn, onStatus, onFrame)
		if err := client.Handshake("camera-v1"); err != nil {
			_ = client.Close()
			return nil, err
		}
		if err := client.Resize(mode.Width, mode.Height); err != nil {
			_ = client.Close()
			return nil, err
		}
		if err := client.OpenMedia(req); err != nil {
			_ = client.Close()
			return nil, err
		}
		return client, nil
	}
	defer func() { startNativeCameraClient = origStart }()

	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: native-mediabox-cam
nodes:
  cam:
    type: source/camera@1
    capabilities:
      - camera:default
    params:
      autoplay: true
      device: default
      format: auto
      fps: 30
      height: 24
      max_frames: 0
      width: 32
  out:
    type: surface/image@1
    params:
      columns: 24
      mode: discard
edges:
  - from: cam.frame
    to: out.frame
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	var (
		mu       sync.Mutex
		frames   int
		lastMeta map[string]any
		states   []string
	)
	eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:           []nodegraph.Capability{nodegraph.MustParseCapability("camera:default")},
			CameraWorkerPath: "/trusted/ntcamera-worker",
			CameraStagePath:  "/trusted/ntconfine-stage",
		},
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{"cam": "*"},
		},
		OnTap: func(ev nebula.OutletTapEvent) {
			if ev.NodeID != "cam" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch ev.Outlet {
			case "frame":
				frames++
			case "meta":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &lastMeta)
				}
			case "status":
				if raw, ok := ev.Value.JSON(); ok {
					var s map[string]any
					if json.Unmarshal(raw, &s) == nil {
						if st, _ := s["state"].(string); st != "" {
							states = append(states, st)
						}
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	// Wait until at least 2 frames arrive over the ntmediabox camera-v1 pipe.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := frames
		mu.Unlock()
		if got >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotFrames := frames
	metaSnap := lastMeta
	mu.Unlock()
	if gotFrames < 2 {
		t.Fatalf("expected >= 2 camera frames over ntmediabox pipe, got %d", gotFrames)
	}

	wantBackend := "v4l2:video0"
	wantFormat := "YUYV"
	if runtime.GOOS == "darwin" {
		wantBackend = "avf:default"
		wantFormat = "BGRA"
	}
	if metaSnap["backend"] != wantBackend || seenMode.Format != wantFormat || metaSnap["width"] != float64(32) || metaSnap["height"] != float64(24) {
		t.Fatalf("unexpected native camera meta=%+v mode=%+v (want backend=%q format=%q)", metaSnap, seenMode, wantBackend, wantFormat)
	}
	if seenWorkerCfg.WorkerPath != "/trusted/ntcamera-worker" || seenWorkerCfg.StagePath != "/trusted/ntconfine-stage" {
		t.Fatalf("trusted worker paths not forwarded: %+v", seenWorkerCfg)
	}

	// Exercise Pause -> Play over the live ntmediabox protocol.
	if err := eng.SendInput(ctx, "cam", "play", nebula.BoolValue(false)); err != nil {
		t.Fatalf("SendInput play=false: %v", err)
	}
	_ = eng.Barrier(ctx)
	if err := eng.SendInput(ctx, "cam", "play", nebula.BoolValue(true)); err != nil {
		t.Fatalf("SendInput play=true: %v", err)
	}
	_ = eng.Barrier(ctx)

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run error: %v", err)
	}
	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ntmediabox.Serve EOF")
	}
	if workerInst == nil || !workerInst.closed.Load() {
		t.Fatalf("expected Close() to terminate and reap ntmediabox camera worker")
	}
	mu.Lock()
	seenStates := append([]string(nil), states...)
	mu.Unlock()
	if len(seenStates) == 0 {
		t.Fatalf("expected status emissions during camera lifecycle")
	}
}

func TestNativeCameraInvalidModeAndMissingWorkerDiagnostics(t *testing.T) {
	cat := DefaultCatalog()
	policy := nebula.Policy{
		Grants:           []nodegraph.Capability{nodegraph.MustParseCapability("camera:*")},
		CameraWorkerPath: "/nonexistent/ntcamera-worker",
	}

	// Odd YUYV capture width (321) or leading-zero V4L2 name ("video01") rejected at construction time.
	for _, badYAML := range []string{
		`version: 1
name: odd-width
nodes:
  cam:
    type: source/camera@1
    capabilities: [camera:*]
    params:
      device: video0
      format: YUYV
      width: 321
      height: 240
`,
		`version: 1
name: leading-zero-dev
nodes:
  cam:
    type: source/camera@1
    capabilities: [camera:*]
    params:
      device: video01
      format: YUYV
      width: 320
      height: 240
`,
	} {
		spec, err := nodegraph.ParseYAML([]byte(badYAML))
		if err != nil {
			t.Fatalf("ParseYAML: %v", err)
		}
		if _, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{Policy: policy}); !errors.Is(err, nodegraph.ErrInvalidParam) {
			t.Fatalf("expected ErrInvalidParam, got %v", err)
		}
	}

	// Missing worker or unsupported platform build surfaces a clean diagnostic without panicking or hanging.
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: missing-worker-cam
nodes:
  cam:
    type: source/camera@1
    capabilities: [camera:default]
    params:
      device: default
      format: auto
      width: 320
      height: 240
      max_frames: 1
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	var sawDiag atomic.Bool
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: policy,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.NodeID == "cam" && d.Err != nil {
				sawDiag.Store(true)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = eng.Run(ctx)
	if !sawDiag.Load() {
		t.Fatalf("expected clean camera failure diagnostic when worker is absent/unsupported")
	}
}
