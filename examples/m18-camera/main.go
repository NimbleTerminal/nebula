// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m18-camera is the Milestone 18 runnable example demonstrating
// source/camera@1 backed by nimbleterminal.dev/ntcamera:
//
//  1. Fail-closed camera:<device> capability and path-confinement gates.
//  2. Live camera / SMPTE color-bar capture -> Camera Lab WGSL exposure,
//     mirror, and radial swirl lens shader -> 3D diorama stage -> surface/nt3d@1.
//  3. Runtime play=false / play=true acquisition gating & status JSON telemetry.
//  4. Surgical live hot-reload switching camera sources without restarting
//     downstream GPU shader/3D nodes.
//
// Run the deterministic walkthrough:
//
//	go run ./examples/m18-camera
//
// Or launch interactive Split-Pane Nebula Studio (pass -device default on macOS
// or -device video0 on Linux to stream from a physical camera):
//
//	go run ./examples/m18-camera -studio
//	go run ./examples/m18-camera -studio -device default -camera-worker ../ntcamera/bin/ntcamera-worker
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

//go:embed graph.yaml
var defaultGraphYAML []byte

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded graph.yaml)")
	launchStudio := flag.Bool("studio", false, "Launch interactive Split-Pane Nebula Studio")
	checkCamera := flag.Bool("check-camera", false, "Capture 2 live frames from -device (default \"default\") through the full Nebula GPU pipeline and exit")
	device := flag.String("device", "", "Optional camera device override (e.g. default, video0, or synth:bars)")
	format := flag.String("format", "", "Optional camera format override (auto, YUYV, UYVY, BGRA)")
	widthFlag := flag.Int("width", 0, "Optional capture width override in pixels (e.g. 640 or 1280)")
	heightFlag := flag.Int("height", 0, "Optional capture height override in pixels (e.g. 480 or 720)")
	cameraWorker := flag.String("camera-worker", "", "Optional trusted ntcamera-worker executable path")
	cameraStage := flag.String("camera-stage", "", "Optional trusted ntconfine-stage executable path")
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m18-camera: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m18-camera: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	if *checkCamera {
		dev := strings.TrimSpace(*device)
		if dev == "" {
			dev = "default"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := runLiveCameraCheck(
			ctx,
			rawSpec,
			dev,
			strings.TrimSpace(*format),
			*widthFlag,
			*heightFlag,
			strings.TrimSpace(*cameraWorker),
			strings.TrimSpace(*cameraStage),
			mode,
			os.Stdout,
		); err != nil {
			fmt.Fprintf(os.Stderr, "m18-camera: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if *launchStudio {
		if err := runInteractiveStudio(
			context.Background(),
			rawSpec,
			*specPath,
			strings.TrimSpace(*device),
			strings.TrimSpace(*format),
			*widthFlag,
			*heightFlag,
			strings.TrimSpace(*cameraWorker),
			strings.TrimSpace(*cameraStage),
			mode,
		); err != nil {
			fmt.Fprintf(os.Stderr, "m18-camera: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM18Walkthrough(ctx, rawSpec, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m18-camera: %v\n", err)
		os.Exit(1)
	}
}

func runInteractiveStudio(
	ctx context.Context,
	rawSpec []byte,
	specPath, deviceOverride, formatOverride string,
	widthOverride, heightOverride int,
	workerPath, stagePath string,
	gpuBackend nebula.GPUBackendMode,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	if camNode, ok := spec.Nodes["cam"]; ok {
		if deviceOverride != "" {
			camNode.Params["device"] = deviceOverride
		}
		if formatOverride != "" {
			camNode.Params["format"] = formatOverride
		}
		if widthOverride > 0 {
			camNode.Params["width"] = int64(widthOverride)
		}
		if heightOverride > 0 {
			camNode.Params["height"] = int64(heightOverride)
		}
		spec.Nodes["cam"] = camNode
	}

	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec,
		SpecPath:    specPath,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("camera:*"),
			},
			GPUBackend:       gpuBackend,
			CameraWorkerPath: workerPath,
			CameraStagePath:  stagePath,
		},
		Mode:                editor.RenderVector,
		Layout:              studio.LayoutSplit,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		return err
	}
	defer func() { _ = st.Shutdown() }()

	st.Editor().SelectNode("cam")
	_ = st.Editor().SetNodeParamsExpanded("cam", true)
	_ = st.Editor().SetNodeParamsExpanded("lens", true)
	_ = st.Editor().SetNodePreviewExpanded("lens", true)
	st.SetPinnedParamNode("cam")

	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runLiveCameraCheck(
	ctx context.Context,
	rawSpec []byte,
	device, formatOverride string,
	widthOverride, heightOverride int,
	workerPath, stagePath string,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	camNode := spec.Nodes["cam"]
	camNode.Params["device"] = device
	camNode.Params["max_frames"] = int64(2)
	if formatOverride != "" {
		camNode.Params["format"] = formatOverride
	}
	if widthOverride > 0 {
		camNode.Params["width"] = int64(widthOverride)
	}
	if heightOverride > 0 {
		camNode.Params["height"] = int64(heightOverride)
	}
	spec.Nodes["cam"] = camNode

	var (
		mu       sync.Mutex
		renders  int
		lastMeta map[string]any
		diagErr  error
	)
	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("camera:*"),
			},
			GPUBackend:       gpuBackend,
			CameraWorkerPath: workerPath,
			CameraStagePath:  stagePath,
		},
		Output: io.Discard,
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{"cam": "meta"},
		},
		OnTap: func(ev nebula.OutletTapEvent) {
			if ev.NodeID == "cam" && ev.Outlet == "meta" {
				if raw, ok := ev.Value.JSON(); ok {
					mu.Lock()
					_ = json.Unmarshal(raw, &lastMeta)
					mu.Unlock()
				}
			}
		},
		OnRender: func(ev nebula.FrameRenderEvent) {
			if ev.NodeID == "monitor" && ev.Frame != nil {
				mu.Lock()
				renders++
				mu.Unlock()
			}
		},
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				mu.Lock()
				if diagErr == nil {
					diagErr = d.Err
				}
				mu.Unlock()
			}
		},
	})
	if err != nil {
		return err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()
	stopEngine := func() error {
		cancelRun()
		return <-runDone
	}

	for {
		mu.Lock()
		gotRenders := renders
		gotMeta := lastMeta
		dErr := diagErr
		mu.Unlock()
		if dErr != nil {
			_ = stopEngine()
			return dErr
		}
		if gotRenders >= 1 && gotMeta != nil {
			if rErr := stopEngine(); rErr != nil {
				return rErr
			}
			gpuStats := eng.GPUStats()
			fmt.Fprintf(out, "Captured live camera -> Nebula GPU pipeline: backend=%v size=%vx%v frames=%v renders=%d gpu=%s\n",
				gotMeta["backend"], gotMeta["width"], gotMeta["height"], gotMeta["frame"], gotRenders, gpuStats.Backend)
			return nil
		}
		select {
		case <-ctx.Done():
			_ = stopEngine()
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func runM18Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	fmt.Fprintln(out, "=== Nebula Milestone 18: Live Camera Capture (source/camera@1 via ntcamera) ===")
	cat := nodes.DefaultCatalog()

	// Stage 1: Fail-closed camera:<device> capability & path-traversal confinement gates.
	specLiveNoGrant, err := nodegraph.ParseYAML([]byte(`version: 1
name: m18-denied-check
nodes:
  cam:
    type: source/camera@1
    capabilities: [camera:video0]
    params:
      device: video0
      format: YUYV
      height: 120
      width: 160
`))
	if err != nil {
		return err
	}
	_, zeroPolicyErr := nebula.NewEngine(specLiveNoGrant, cat, nebula.EngineOptions{})
	if !errors.Is(zeroPolicyErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied under zero-grant Policy, got %v", zeroPolicyErr)
	}
	_, wrongScopeErr := nebula.NewEngine(specLiveNoGrant, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("camera:video1")},
		},
	})
	if !errors.Is(wrongScopeErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied under mismatched camera:video1 grant, got %v", wrongScopeErr)
	}

	specTraversal, err := nodegraph.ParseYAML([]byte(`version: 1
name: m18-traversal-check
nodes:
  cam:
    type: source/camera@1
    capabilities: [camera:*]
    params:
      device: /dev/video0
      format: YUYV
      height: 120
      width: 160
`))
	if err != nil {
		return err
	}
	_, traversalErr := nebula.NewEngine(specTraversal, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("camera:*")},
		},
	})
	if !errors.Is(traversalErr, nebula.ErrDeviceBlocked) {
		return fmt.Errorf("expected ErrDeviceBlocked on /dev/video0 path, got %v", traversalErr)
	}
	fmt.Fprintln(out, "\n[1/4] Fail-Closed Camera Capability & Device Confinement Gates")
	fmt.Fprintf(out, "  • camera:video0 under zero-grant Policy        -> %v\n", zeroPolicyErr)
	fmt.Fprintf(out, "  • camera:video0 under camera:video1 grant      -> %v\n", wrongScopeErr)
	fmt.Fprintf(out, "  • device=\"/dev/video0\" under camera:* grant    -> %v\n", traversalErr)

	// Stage 2: Stepped Camera Lab WGSL lens + 3D stage pipeline.
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	camSpec := spec.Nodes["cam"]
	camSpec.Params["fps"] = 0.0
	camSpec.Params["autoplay"] = false
	camSpec.Params["width"] = int64(160)
	camSpec.Params["height"] = int64(90)
	spec.Nodes["cam"] = camSpec
	for _, gpuID := range []string{"lens", "stage"} {
		if gn, ok := spec.Nodes[gpuID]; ok {
			gn.Params["width"] = int64(160)
			gn.Params["height"] = int64(90)
			spec.Nodes[gpuID] = gn
		}
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 18, 13, 0, 0, 0, time.UTC))
	var (
		mu         sync.Mutex
		renders    int
		lastStatus map[string]any
		lastMeta   map[string]any
	)
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("camera:*"),
			},
			GPUBackend: gpuBackend,
		},
		Clock:  clk,
		Output: io.Discard,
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
			case "status":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &lastStatus)
				}
			case "meta":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &lastMeta)
				}
			}
		},
		OnRender: func(ev nebula.FrameRenderEvent) {
			if ev.NodeID == "monitor" && ev.Frame != nil {
				mu.Lock()
				renders++
				mu.Unlock()
			}
		},
	})
	if err != nil {
		return err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()
	stopEngine := func() error {
		cancelRun()
		return <-runDone
	}

	for range 200 {
		if err := eng.Barrier(runCtx); err != nil {
			_ = stopEngine()
			return err
		}
		mu.Lock()
		ready := lastStatus != nil
		mu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Start capture via play=true and step 2 frames into the WGSL lens -> 3D stage -> bloom -> monitor chain.
	if err := eng.SendInput(runCtx, "cam", "play", nebula.BoolValue(true)); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}
	if _, err := clk.Advance(runCtx, 33*time.Millisecond); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.SendInput(runCtx, "cam", "trigger", nebula.BangValue()); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}
	if _, err := clk.Advance(runCtx, 33*time.Millisecond); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}

	gpuStats := eng.GPUStats()
	mu.Lock()
	metaSnap := lastMeta
	renderCount := renders
	mu.Unlock()
	if renderCount == 0 {
		_ = stopEngine()
		return errors.New("expected >= 1 monitor render")
	}
	fmt.Fprintln(out, "\n[2/4] Camera Frame -> WGSL Lens Grade & Swirl -> 3D Stage Pipeline")
	fmt.Fprintf(out, "  • camera_backend=%v frame=%v size=%vx%v renders=%d\n",
		metaSnap["backend"], metaSnap["frame"], metaSnap["width"], metaSnap["height"], renderCount)
	fmt.Fprintf(out, "  • gpu_backend=%s uploads=%d render_passes=%d downloads=%d\n",
		gpuStats.Backend, gpuStats.Uploads, gpuStats.RenderPasses, gpuStats.Downloads)

	// Stage 3: Pause & resume acquisition via cam.play inlet.
	if err := eng.SendInput(runCtx, "cam", "play", nebula.BoolValue(false)); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}
	mu.Lock()
	pausedState := lastStatus["state"]
	mu.Unlock()
	fmt.Fprintln(out, "\n[3/4] Runtime Acquisition Gate (play=false / play=true)")
	fmt.Fprintf(out, "  • cam.play=false -> status.state=%q\n", pausedState)

	// Stage 4: Surgical live hot-reload switching camera feed while keeping lens/stage/bloom/monitor alive.
	reloaded := spec.Clone()
	nextCam := reloaded.Nodes["cam"]
	nextCam.Params["device"] = "synth:cyber"
	nextCam.Params["autoplay"] = true
	reloaded.Nodes["cam"] = nextCam
	rep, err := eng.Reload(runCtx, reloaded)
	if err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.SendInput(runCtx, "cam", "trigger", nebula.BangValue()); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}
	if _, err := clk.Advance(runCtx, 33*time.Millisecond); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(runCtx); err != nil {
		_ = stopEngine()
		return err
	}
	mu.Lock()
	reloadedBackend := lastMeta["backend"]
	mu.Unlock()
	if err := stopEngine(); err != nil {
		return err
	}

	fmt.Fprintln(out, "\n[4/4] Surgical Live Camera Source Hot-Reload")
	fmt.Fprintf(out, "  • Reload Report -> kept=%d restarted=%v new_backend=%q\n",
		len(rep.KeptNodes), rep.RestartedNodes, reloadedBackend)
	fmt.Fprintln(out, "\nMilestone 18 camera source, capability gates, WGSL lens pipeline, and hot-reload verified.")
	return nil
}
