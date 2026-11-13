// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m8-gpu-3d is the Milestone 8 runnable example demonstrating
// GPU-resident texture<rgba8> dataflow, WebGPU @compute generation, offscreen
// 3D nt3d rendering with zero-copy GPU albedo mapping, WGSL post-processing,
// and terminal presentation via surface/nt3d@1.
//
// Starting from graph.yaml (clock -> plasma -> diorama -> bloom -> viewport),
// it demonstrates:
//  1. Static validation and fail-closed rejection when Policy omits "gpu".
//  2. Zero-copy GPU execution across compute -> 3D diorama -> bloom with zero
//     uploads and exactly 1 boundary download per presented frame.
//  3. Live hot-reloading the WGSL post-FX node from "bloom" to "sobel" without
//     restarting clock, plasma, diorama, or viewport.
//  4. Live switching surface/nt3d@1 to terminal Braille/ASCII 3D wireframe mode.
//
// You can also open graph.yaml interactively in Nebula Studio:
//
//	./bin/nebula edit --cap gpu examples/m8-gpu-3d/graph.yaml
package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto (WebGPU with CPU fallback), wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m8-gpu-3d: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m8-gpu-3d: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := runM8Walkthrough(ctx, rawSpec, mode, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "m8-gpu-3d: %v\n", err)
		os.Exit(1)
	}
}

func runM8Walkthrough(ctx context.Context, rawSpec []byte, backendMode nebula.GPUBackendMode, stdout, stderr io.Writer) error {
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

	fmt.Fprintln(stdout, "=== Step 1: Spec Validation & Fail-Closed GPU Capability Gate ===")
	fmt.Fprintf(stdout, "Topological order: %v\n", report.TopologicalOrder)

	_, deniedErr := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{}, // zero-value Policy grants nothing
	})
	if !errors.Is(deniedErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied with empty Policy, got %v", deniedErr)
	}
	fmt.Fprintf(stdout, "Zero-grant Policy blocked 'gpu' fail-closed: %v\n\n", errors.Is(deniedErr, nebula.ErrCapabilityDenied))

	var surfOut syncBuffer
	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 18, 0, 0, 0, time.UTC))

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
		if _, err := clk.Advance(runCtx, 16*time.Millisecond); err != nil {
			return err
		}
		return eng.Barrier(runCtx)
	}

	// Step 2: Run 3 frames through compute -> scene3d -> bloom -> surface/nt3d.
	for i := range 3 {
		surfOut.Reset()
		if err := pulseFrame(); err != nil {
			return fmt.Errorf("frame %d: %w", i+1, err)
		}
	}
	if eng.Stats().Errors != 0 {
		return fmt.Errorf("unexpected runtime errors: %d", eng.Stats().Errors)
	}

	gs := eng.GPUStats()
	if gs.Uploads != 0 || gs.Downloads != 3 {
		return fmt.Errorf("expected 0 uploads and 3 surface downloads across 3 frames, got uploads=%d downloads=%d",
			gs.Uploads, gs.Downloads)
	}

	fmt.Fprintln(stdout, "=== Step 2: Zero-Copy GPU Compute -> 3D Diorama -> WGSL Bloom ===")
	fmt.Fprintf(stdout, "Active GPU backend: %s (%s)\n", gs.Backend, gs.AdapterName)
	fmt.Fprintf(stdout, "Passes: compute=%d render=%d | Boundary transfers: uploads=%d downloads=%d | Live VRAM ring: %d textures\n",
		gs.ComputePasses, gs.RenderPasses, gs.Uploads, gs.Downloads, gs.LiveTextures)
	fmt.Fprintln(stdout, previewLines(surfOut.String(), 10))
	fmt.Fprintln(stdout)

	// Step 3: Live hot-reload WGSL filter from "bloom" to "sobel" edge detection!
	fmt.Fprintln(stdout, "=== Step 3: Live Hot-Reload WGSL Filter (bloom -> sobel) ===")
	surfOut.Reset()
	reloadRep, err := eng.ApplyEdits(runCtx,
		nodegraph.SetParam("bloom", "effect", "sobel"),
		nodegraph.SetParam("bloom", "strength", 1.1),
		nodegraph.SetParam("viewport", "title", "Nebula M8 · GPU Compute -> 3D Diorama -> Sobel Edges"),
	)
	if err != nil {
		return fmt.Errorf("ApplyEdits(sobel): %w", err)
	}
	if !slices.Equal(reloadRep.KeptNodes, []string{"clock", "diorama", "plasma"}) {
		return fmt.Errorf("unexpected KeptNodes: %v", reloadRep.KeptNodes)
	}
	if err := pulseFrame(); err != nil {
		return fmt.Errorf("sobel frame: %w", err)
	}
	gsSobel := eng.GPUStats()
	fmt.Fprintf(stdout, "Hot reload kept=%v restarted=%v | Total downloads=%d (still 1/frame)\n",
		reloadRep.KeptNodes, reloadRep.RestartedNodes, gsSobel.Downloads)
	fmt.Fprintln(stdout, previewLines(surfOut.String(), 8))
	fmt.Fprintln(stdout)

	// Step 4: Live switch surface/nt3d@1 to Braille/ASCII 3D wireframe mode!
	fmt.Fprintln(stdout, "=== Step 4: Live Switch surface/nt3d@1 to 3D Terminal Wireframe ===")
	surfOut.Reset()
	if _, err := eng.ApplyEdits(runCtx,
		nodegraph.SetParam("viewport", "renderer", "wireframe"),
		nodegraph.SetParam("viewport", "mesh", "diorama"),
		nodegraph.SetParam("viewport", "max_rows", 12),
		nodegraph.SetParam("viewport", "title", "Nebula M8 · 3D Diorama Wireframe"),
	); err != nil {
		return fmt.Errorf("ApplyEdits(wireframe): %w", err)
	}
	if err := pulseFrame(); err != nil {
		return fmt.Errorf("wireframe frame: %w", err)
	}
	fmt.Fprintln(stdout, strings.TrimRight(surfOut.String(), "\n"))

	cancelRun()
	if err := <-runDone; err != nil {
		return fmt.Errorf("engine shutdown: %w", err)
	}
	return nil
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
