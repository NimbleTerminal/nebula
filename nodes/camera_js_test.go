// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js && wasm

package nodes

import (
	"context"
	"encoding/json"
	"sync"
	"syscall/js"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func installMockBrowserCameraJS(t *testing.T) js.Value {
	t.Helper()
	mock := js.Global().Call("eval", `(() => {
		const nav = globalThis.navigator ??= {};
		const mock = { stops: 0, lastDeviceExact: "", delay: false, resolve: null };
		const stream = {
			active: true,
			getTracks: () => [{ stop: () => { mock.stops++; } }]
		};
		mock.grant = () => { if (mock.resolve) mock.resolve(stream); };
		const video = {
			currentTime: 1.0,
			videoWidth: 64,
			videoHeight: 48,
			readyState: 2,
			play: () => Promise.resolve()
		};
		mock.video = video;
		const graphics = {
			setTransform() {},
			drawImage() {},
			getImageData(x, y, w, h) {
				const arr = new Uint8ClampedArray(w * h * 4);
				for (let i = 0; i < arr.length; i += 4) {
					arr[i] = 32;
					arr[i + 1] = 200;
					arr[i + 2] = 160;
					arr[i + 3] = 255;
				}
				return { data: arr };
			}
		};
		const canvas = { width: 0, height: 0, getContext: () => graphics };
		globalThis.document = {
			createElement: tag => tag === "video" ? video : canvas
		};
		nav.mediaDevices = {
			getUserMedia: opts => {
				if (opts.audio !== false) {
					return Promise.reject(new Error("expected audio:false"));
				}
				mock.lastDeviceExact = (opts.video && opts.video.deviceId && opts.video.deviceId.exact) || "";
				if (mock.delay) {
					return new Promise(resolve => { mock.resolve = resolve; });
				}
				return Promise.resolve(stream);
			}
		};
		return mock;
	})()`)
	return mock
}

func TestBrowserCameraSourceCapturePauseAndTrackCleanup(t *testing.T) {
	mock := installMockBrowserCameraJS(t)

	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: browser-camera-test
nodes:
  cam:
    type: source/camera@1
    capabilities:
      - camera:usb_front_01
    params:
      autoplay: true
      device: usb_front_01
      fps: 30
      height: 48
      width: 64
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
	)
	eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("camera:usb_front_01")},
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

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := frames
		mu.Unlock()
		if got >= 1 {
			break
		}
		_ = nebula.SleepYield(ctx, 10*time.Millisecond)
	}

	mu.Lock()
	gotFrames := frames
	metaSnap := lastMeta
	mu.Unlock()
	if gotFrames < 1 {
		t.Fatalf("expected browser camera frame emission, got 0")
	}
	if mock.Get("lastDeviceExact").String() != "usb_front_01" {
		t.Fatalf("expected exact deviceId constraint usb_front_01, got %q", mock.Get("lastDeviceExact").String())
	}
	if metaSnap["backend"] != "browser:getUserMedia" || metaSnap["width"] != float64(64) || metaSnap["height"] != float64(48) {
		t.Fatalf("unexpected browser camera meta: %+v", metaSnap)
	}

	// Pausing via play=false must stop MediaStream tracks immediately.
	if err := eng.SendInput(ctx, "cam", "play", nebula.BoolValue(false)); err != nil {
		t.Fatalf("SendInput play=false: %v", err)
	}
	_ = eng.Barrier(ctx)
	if mock.Get("stops").Int() != 1 {
		t.Fatalf("expected play=false to stop active MediaStream tracks (stops=%d)", mock.Get("stops").Int())
	}

	// Delayed permission prompt canceled by Engine shutdown must dispose late stream grant.
	mock.Set("delay", true)
	if err := eng.SendInput(ctx, "cam", "play", nebula.BoolValue(true)); err != nil {
		t.Fatalf("SendInput play=true: %v", err)
	}
	_ = nebula.SleepYield(ctx, 20*time.Millisecond)
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run error: %v", err)
	}
	mock.Call("grant")
	for range 50 {
		if mock.Get("stops").Int() == 2 {
			break
		}
		_ = nebula.SleepYield(context.Background(), 10*time.Millisecond)
	}
	if mock.Get("stops").Int() != 2 {
		t.Fatalf("expected late getUserMedia grant after Close() to stop tracks (stops=%d)", mock.Get("stops").Int())
	}
}
