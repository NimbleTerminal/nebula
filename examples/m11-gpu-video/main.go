// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m11-gpu-video is the Milestone 11 runnable example demonstrating
// capability-confined video ingestion (source/video@1), zero-readback multi-pass
// WGSL cinema post-processing (gpu/filter@1 with texture pooling), and broadcast
// monitor presentation (surface/video@1 + 3D video texture mapping).
//
// Starting from graph.yaml (clock -> video + backdrop -> keyer -> grade -> bloom -> monitor),
// it demonstrates:
//  1. Static validation and fail-closed rejection when Policy omits "gpu" or "fs:<dir>".
//  2. Zero-readback GPU compositing across WGSL plasma compute + chroma-key +
//     cinema teal/orange color grading + bloom with 1 upload & 1 download per frame,
//     plus zero-churn GPU texture pooling.
//  3. Live hot-reloading the cinema filter box (grade -> chromatic, bloom -> glitch)
//     while keeping the video stream running continuously without frame resets.
//  4. Pure-Go YUV4MPEG2 (.y4m) file decoding under fail-closed fs:<dir> confinement
//     mapped onto a 3D spinning cube via gpu/scene3d@1 and surface/nt3d@1.
//
// You can also run a local video file (.mp4, .mov, .webm, .mkv, .y4m, .gif) through
// the GPU filter chain:
//
//	./bin/m11-gpu-video -video /path/to/clip.mp4 -effect glitch -frames 30
//
// Or launch the patch interactively in live terminal mode or Nebula Studio:
//
//	./bin/nebula run --cap gpu examples/m11-gpu-video/graph.yaml
//	./bin/nebula edit --cap gpu examples/m11-gpu-video/graph.yaml
package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

//go:embed graph.yaml
var defaultGraphYAML []byte

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded graph.yaml)")
	videoSrc := flag.String("video", "", "Optional video file path or synth:* reel to feed through the filter box")
	decoder := flag.String("decoder", "auto", "Video decoder backend: auto, ffmpeg, mpv, or go")
	effect := flag.String("effect", "", "Optional WGSL filter preset override on the final stage (e.g. glitch, crt, chromatic, kaleidoscope)")
	frames := flag.Int("frames", 24, "Frames to render when -video or -effect is specified")
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto (WebGPU with CPU fallback), wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m11-gpu-video: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m11-gpu-video: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if *videoSrc != "" || *effect != "" {
		if err := runCustomVideoSession(ctx, rawSpec, *videoSrc, *decoder, *effect, *frames, mode, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "m11-gpu-video: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := runM11Walkthrough(ctx, rawSpec, mode, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "m11-gpu-video: %v\n", err)
		os.Exit(1)
	}
}

func runCustomVideoSession(
	ctx context.Context,
	rawSpec []byte,
	videoSrc string,
	decoder string,
	effect string,
	frames int,
	backendMode nebula.GPUBackendMode,
	stdout, stderr io.Writer,
) error {
	if frames < 1 {
		frames = 1
	}
	spec, err := nodegraph.Parse(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}

	grants := []nodegraph.Capability{nodegraph.MustParseCapability("gpu")}
	if videoSrc != "" {
		vidNode, ok := spec.Nodes["video"]
		if !ok {
			return fmt.Errorf("spec does not contain a 'video' node")
		}
		if vidNode.Params == nil {
			vidNode.Params = make(map[string]any)
		}
		srcValue := videoSrc
		if !strings.HasPrefix(videoSrc, "synth:") && !strings.HasPrefix(videoSrc, "http://") && !strings.HasPrefix(videoSrc, "https://") {
			absPath, absErr := filepath.Abs(videoSrc)
			if absErr != nil {
				return fmt.Errorf("resolve video path: %w", absErr)
			}
			srcValue = filepath.ToSlash(absPath)
			fsCap, capErr := nodegraph.ParseCapability("fs:" + srcValue)
			if capErr != nil {
				return fmt.Errorf("build fs capability: %w", capErr)
			}
			vidNode.Capabilities = append(vidNode.Capabilities, fsCap)
			grants = append(grants, fsCap)

			// Switch keyer to blend when feeding an arbitrary user clip unless chroma_key was explicitly kept.
			if keyerNode, hasKeyer := spec.Nodes["keyer"]; hasKeyer && keyerNode.Params != nil {
				if keyerNode.Params["effect"] == "chroma_key" {
					keyerNode.Params["effect"] = "blend"
					keyerNode.Params["strength"] = 0.2
				}
			}
		}
		vidNode.Params["source"] = srcValue
		vidNode.Params["decoder"] = decoder
		spec.Nodes["video"] = vidNode
	}

	if effect != "" {
		if bloomNode, ok := spec.Nodes["bloom"]; ok {
			if bloomNode.Params == nil {
				bloomNode.Params = make(map[string]any)
			}
			bloomNode.Params["effect"] = effect
			spec.Nodes["bloom"] = bloomNode
		}
	}

	if clockNode, ok := spec.Nodes["clock"]; ok {
		if clockNode.Params == nil {
			clockNode.Params = make(map[string]any)
		}
		clockNode.Params["immediate"] = false
		clockNode.Params["interval"] = "24h"
		spec.Nodes["clock"] = clockNode
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 18, 0, 0, 0, time.UTC))
	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     grants,
			GPUBackend: backendMode,
		},
		Clock:  clk,
		Output: stdout,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				fmt.Fprintf(stderr, "[%s] %s: %s: %v\n", d.Level, d.NodeID, d.Message, d.Err)
			}
		},
	})
	if err != nil {
		return err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()

	for i := range frames {
		if err := eng.Inject(runCtx, "clock", "tick", nebula.BangValue()); err != nil {
			return fmt.Errorf("frame %d inject: %w", i+1, err)
		}
		if err := eng.Barrier(runCtx); err != nil {
			return fmt.Errorf("frame %d barrier: %w", i+1, err)
		}
		if _, err := clk.Advance(runCtx, 42*time.Millisecond); err != nil {
			return fmt.Errorf("frame %d clock: %w", i+1, err)
		}
		if err := eng.Barrier(runCtx); err != nil {
			return fmt.Errorf("frame %d render barrier: %w", i+1, err)
		}
	}

	gs := eng.GPUStats()
	fmt.Fprintf(stderr, "m11-gpu-video: rendered %d frames on %s (%s) | compute=%d render=%d uploads=%d downloads=%d reused_textures=%d\n",
		frames, gs.Backend, gs.AdapterName, gs.ComputePasses, gs.RenderPasses, gs.Uploads, gs.Downloads, gs.ReusedTextures)

	cancelRun()
	return <-runDone
}

func runM11Walkthrough(ctx context.Context, rawSpec []byte, backendMode nebula.GPUBackendMode, stdout, stderr io.Writer) error {
	spec, err := nodegraph.Parse(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}

	cat := nodes.DefaultCatalog()
	report, err := nodegraph.Validate(spec, cat.Registry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	})
	if err != nil {
		return fmt.Errorf("validate spec: %w", err)
	}

	fmt.Fprintln(stdout, "=== Step 1: Spec Validation & Fail-Closed GPU + Filesystem Capability Gates ===")
	fmt.Fprintf(stdout, "Topological order: %v\n", report.TopologicalOrder)

	_, deniedGPUErr := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{},
	})
	if !errors.Is(deniedGPUErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied with empty Policy, got %v", deniedGPUErr)
	}
	fmt.Fprintf(stdout, "Zero-grant Policy blocked 'gpu' fail-closed: %v\n", errors.Is(deniedGPUErr, nebula.ErrCapabilityDenied))

	ungrantedSpec := spec.Clone()
	vidCopy := ungrantedSpec.Nodes["video"]
	vidCopy.Capabilities = []nodegraph.Capability{nodegraph.MustParseCapability("fs:/var/empty")}
	vidCopy.Params["source"] = "/var/empty/secret.mp4"
	ungrantedSpec.Nodes["video"] = vidCopy
	_, deniedFSErr := nebula.NewEngine(ungrantedSpec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
		},
	})
	if !errors.Is(deniedFSErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied for ungranted fs capability, got %v", deniedFSErr)
	}
	fmt.Fprintf(stdout, "Ungranted 'fs:/var/empty' video source blocked fail-closed: %v\n\n", errors.Is(deniedFSErr, nebula.ErrCapabilityDenied))

	var surfOut syncBuffer
	if clockNode, ok := spec.Nodes["clock"]; ok {
		if clockNode.Params == nil {
			clockNode.Params = make(map[string]any)
		}
		clockNode.Params["immediate"] = false
		clockNode.Params["interval"] = "24h"
		spec.Nodes["clock"] = clockNode
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 18, 0, 0, 0, time.UTC))

	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: backendMode,
		},
		Clock:  clk,
		Output: &surfOut,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				fmt.Fprintf(stderr, "[%s] %s: %s: %v\n", d.Level, d.NodeID, d.Message, d.Err)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("NewEngine: %w", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() {
		runDone <- eng.Run(runCtx)
	}()

	pulseFrame := func() error {
		if err := eng.Inject(runCtx, "clock", "tick", nebula.BangValue()); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
		if _, err := clk.Advance(runCtx, 42*time.Millisecond); err != nil {
			return err
		}
		return eng.Barrier(runCtx)
	}

	// Step 2: Run 6 frames through video + backdrop -> chroma_key -> grade -> bloom -> surface/video.
	// With 5 GPU textures produced per frame (1 upload + 1 compute + 3 filter passes = 30 total)
	// and a 24-slot ring, frames 5-6 recycle evicted GPU textures with zero allocation churn!
	for i := range 6 {
		surfOut.Reset()
		if err := pulseFrame(); err != nil {
			return fmt.Errorf("frame %d: %w", i+1, err)
		}
	}
	if eng.Stats().Errors != 0 {
		return fmt.Errorf("unexpected runtime errors: %d", eng.Stats().Errors)
	}

	gs := eng.GPUStats()
	if gs.Uploads != 6 || gs.Downloads != 6 || gs.ComputePasses != 6 || gs.RenderPasses != 18 {
		return fmt.Errorf("unexpected GPU pass/transfer counts across 6 frames: %+v", gs)
	}
	if gs.ReusedTextures == 0 {
		return fmt.Errorf("expected GPURuntime texture pooling to reuse textures across 6 multi-pass frames, got reused=0")
	}

	fmt.Fprintln(stdout, "=== Step 2: Broadcast Video -> WGSL Chroma Key -> Cinema Grade -> Bloom ===")
	fmt.Fprintf(stdout, "Active GPU backend: %s (%s)\n", gs.Backend, gs.AdapterName)
	fmt.Fprintf(stdout, "Passes: compute=%d render=%d | Boundary transfers: uploads=%d downloads=%d | Reused pooled textures: %d\n",
		gs.ComputePasses, gs.RenderPasses, gs.Uploads, gs.Downloads, gs.ReusedTextures)
	fmt.Fprintln(stdout, previewLines(surfOut.String(), 10))
	fmt.Fprintln(stdout)

	// Step 3: Live hot-reload the WGSL filter box (grade -> chromatic, bloom -> glitch)
	// while keeping clock, video, backdrop, keyer, and monitor running without interruption!
	fmt.Fprintln(stdout, "=== Step 3: Live Hot-Reload Cinema Filter Box (chromatic + glitch) ===")
	surfOut.Reset()
	reloadRep, err := eng.ApplyEdits(runCtx,
		nodegraph.SetParam("grade", "effect", "chromatic"),
		nodegraph.SetParam("grade", "strength", 0.9),
		nodegraph.SetParam("bloom", "effect", "glitch"),
		nodegraph.SetParam("bloom", "strength", 0.8),
		nodegraph.SetParam("monitor", "title", "Nebula M11 · Hot-Reloaded Chromatic + Glitch"),
	)
	if err != nil {
		return fmt.Errorf("ApplyEdits(chromatic+glitch): %w", err)
	}
	if !slices.Equal(reloadRep.KeptNodes, []string{"backdrop", "clock", "keyer", "video"}) {
		return fmt.Errorf("unexpected KeptNodes: %v", reloadRep.KeptNodes)
	}
	if err := pulseFrame(); err != nil {
		return fmt.Errorf("glitch frame: %w", err)
	}
	gsGlitch := eng.GPUStats()
	fmt.Fprintf(stdout, "Hot reload kept=%v restarted=%v | Uploads=%d Downloads=%d Reused=%d\n",
		reloadRep.KeptNodes, reloadRep.RestartedNodes, gsGlitch.Uploads, gsGlitch.Downloads, gsGlitch.ReusedTextures)
	if !strings.Contains(surfOut.String(), "TC 00:00:00:06") {
		return fmt.Errorf("expected hot-kept source/video@1 to continue seamlessly at TC 00:00:00:06 (frame 7), got:\n%s", surfOut.String())
	}
	fmt.Fprintln(stdout, previewLines(surfOut.String(), 8))
	fmt.Fprintln(stdout)

	cancelRun()
	if err := <-runDone; err != nil {
		return fmt.Errorf("engine shutdown: %w", err)
	}

	// Step 4: Pure-Go YUV4MPEG2 (.y4m) file decode under fail-closed fs:<dir> capability
	// through WGSL kaleidoscope onto a 3D spinning cube (gpu/scene3d@1 -> surface/nt3d@1).
	fmt.Fprintln(stdout, "=== Step 4: Confined Y4M Video File -> WGSL Kaleidoscope -> 3D Cube Surface ===")
	if err := runY4MCubeDemo(ctx, backendMode, stdout, stderr); err != nil {
		return fmt.Errorf("y4m 3d demo: %w", err)
	}
	return nil
}

func runY4MCubeDemo(ctx context.Context, backendMode nebula.GPUBackendMode, stdout, stderr io.Writer) error {
	tmpDir, err := os.MkdirTemp("", "nebula-m11-y4m-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	realDir, err := filepath.EvalSymlinks(tmpDir)
	if err != nil {
		realDir = tmpDir
	}
	clipPath := filepath.Join(realDir, "reel.y4m")
	reelFrames := make([]*image.RGBA, 3)
	for i := range reelFrames {
		reelFrames[i] = nodes.RenderSynthVideoFrame("smpte", 96, 64, i, float64(i)/24.0)
	}
	y4mBytes, err := nodes.EncodeY4M(reelFrames, 24, 1)
	if err != nil {
		return err
	}
	if err := os.WriteFile(clipPath, y4mBytes, 0o600); err != nil {
		return err
	}

	dirSlash := filepath.ToSlash(realDir)
	clipSlash := filepath.ToSlash(clipPath)
	cubeYAML := fmt.Sprintf(`version: 1
name: m11-y4m-cube
nodes:
  cube:
    type: gpu/scene3d@1
    capabilities: [gpu]
    params:
      distance: 3.1
      height: 120
      mesh: cube
      pitch: 24
      spin: 18
      width: 192
      yaw: 38
  kaleido:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: kaleidoscope
      strength: 0.9
      threshold: 0.5
  reel:
    type: source/video@1
    capabilities: ["fs:%s/*"]
    params:
      decoder: go
      fps: 0
      height: 120
      loop: true
      source: %q
      width: 192
  viewport:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      columns: 52
      max_rows: 10
      mesh: quad
      mode: glyph
      renderer: auto
      title: Nebula M11 · Y4M Reel -> Kaleidoscope -> 3D Video Cube
edges:
  - from: cube.texture
    to: viewport.texture
  - from: kaleido.texture
    to: cube.albedo
  - from: reel.frame
    to: kaleido.texture
`, dirSlash, clipSlash)

	cubeSpec, err := nodegraph.ParseYAML([]byte(cubeYAML))
	if err != nil {
		return err
	}

	var cubeOut syncBuffer
	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 18, 5, 0, 0, time.UTC))
	eng, err := nebula.NewEngine(cubeSpec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("fs:" + dirSlash + "/*"),
			},
			GPUBackend: backendMode,
		},
		Clock:  clk,
		Output: &cubeOut,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				fmt.Fprintf(stderr, "[%s] %s: %s: %v\n", d.Level, d.NodeID, d.Message, d.Err)
			}
		},
	})
	if err != nil {
		return err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()

	for range 2 {
		cubeOut.Reset()
		if err := eng.SendInput(runCtx, "reel", "trigger", nebula.BangValue()); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
		if _, err := clk.Advance(runCtx, 42*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
	}

	fmt.Fprintln(stdout, previewLines(cubeOut.String(), 8))
	cancelRun()
	return <-runDone
}

func previewLines(s string, maxLines int) string {
	trimmed := strings.TrimRight(s, "\n")
	lines := strings.Split(trimmed, "\n")
	if len(lines) <= maxLines {
		return trimmed
	}
	return strings.Join(lines[:maxLines], "\n") + "\x1b[0m"
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}
