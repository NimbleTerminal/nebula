// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m10-charts is the Milestone 10 runnable example demonstrating
// first-class columnar table dataflow (transform/table@1, transform/aggregate@1),
// multi-family terminal and RGBA8 raster charting via surface/ntcharts@1
// (OHLCV candlesticks, horizontal bars, live streamline), and live 3D texture
// projection onto gpu/scene3d@1.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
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
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m10-charts: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m10-charts: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := runM10Walkthrough(ctx, rawSpec, mode, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "m10-charts: %v\n", err)
		os.Exit(1)
	}
}

func runM10Walkthrough(ctx context.Context, rawSpec []byte, backendMode nebula.GPUBackendMode, stdout, stderr io.Writer) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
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

	fmt.Fprintln(stdout, "=== Step 1: Tabular & Chart Graph Validation + Capability Gate ===")
	fmt.Fprintf(stdout, "Topological order: %v\n", report.TopologicalOrder)

	if _, deniedErr := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{},
	}); !errors.Is(deniedErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied under empty Policy, got %v", deniedErr)
	}
	fmt.Fprintln(stdout, "Zero-grant Policy blocked capabilities fail-closed: true")

	var (
		mu      sync.Mutex
		renders = make(map[string]nebula.FrameRenderEvent)
		sinkBuf bytes.Buffer
	)
	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 16, 0, 0, 0, time.UTC))

	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("net:market.nebula.local"),
				nodegraph.MustParseCapability("net:hn.nebula.local"),
			},
			AllowPrivateNet: true,
			GPUBackend:      backendMode,
			HTTPTransport:   buildFixtureTransport(),
		},
		Clock:  clk,
		Output: &sinkBuf,
		OnRender: func(ev nebula.FrameRenderEvent) {
			mu.Lock()
			renders[ev.NodeID] = ev
			mu.Unlock()
		},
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
	go func() { runDone <- eng.Run(runCtx) }()

	if err := eng.Barrier(runCtx); err != nil {
		return err
	}

	// Stream deterministic telemetry samples across frame ticks into live_stream
	// so the streamline waveform displays a full rolling history.
	for i := range 36 {
		sample, _ := nebula.NumberValue(50 + 35*math.Sin(float64(i)*0.35))
		if err := eng.Inject(runCtx, "pulse", "count", sample); err != nil {
			return err
		}
		if _, err := clk.Advance(runCtx, 20*time.Millisecond); err != nil {
			return err
		}
	}

	// Wait for autonomous initial HTTP waves + drive deterministic frame ticks
	// so streamline, OHLC, bar chart, and 3D candlestick cube all present.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := clk.Advance(runCtx, 110*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
		mu.Lock()
		_, okOHLC := renders["ohlc_terminal"]
		_, okBars := renders["author_bars"]
		_, okStream := renders["live_stream"]
		cubeEv, okCube := renders["cube_view"]
		mu.Unlock()
		if okOHLC && okBars && okStream && okCube && cubeEv.Frame != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	ohlcEv := renders["ohlc_terminal"]
	rasEv := renders["ohlc_raster"]
	barsEv := renders["author_bars"]
	streamEv := renders["live_stream"]
	cubeEv := renders["cube_view"]
	mu.Unlock()

	if ohlcEv.TTY == "" || barsEv.TTY == "" || streamEv.TTY == "" || rasEv.Frame == nil || cubeEv.Frame == nil {
		return fmt.Errorf(
			"incomplete surface renders: ohlc=%t bars=%t stream=%t raster=%t cube=%t",
			ohlcEv.TTY != "", barsEv.TTY != "", streamEv.TTY != "", rasEv.Frame != nil, cubeEv.Frame != nil,
		)
	}

	fmt.Fprintln(stdout, "\n=== Step 2: CSV -> Table -> OHLCV Candlesticks & Volume (TTY) ===")
	fmt.Fprintln(stdout, ohlcEv.TTY)

	fmt.Fprintln(stdout, "\n=== Step 3: JSON -> Table -> Aggregate (Sum Score by Author) -> Horizontal Bar Chart ===")
	fmt.Fprintln(stdout, barsEv.TTY)

	fmt.Fprintln(stdout, "\n=== Step 4: Scalar Timer Stream -> Live Streamline Chart ===")
	fmt.Fprintln(stdout, streamEv.TTY)

	fmt.Fprintln(stdout, "\n=== Step 5: Raster OHLC Frame -> 3D Market Cube (gpu/scene3d@1 -> surface/nt3d@1) ===")
	fmt.Fprintf(stdout, "Raster chart frame: %dx%d (%s) -> 3D cube frame: %dx%d\n",
		rasEv.Frame.Width(), rasEv.Frame.Height(), rasEv.Frame.Format(),
		cubeEv.Frame.Width(), cubeEv.Frame.Height())

	// Step 6: Live hot-reload author_bars orientation to vertical and re-trigger stories_http.
	mu.Lock()
	delete(renders, "author_bars")
	mu.Unlock()

	reloadRep, err := eng.ApplyEdits(runCtx,
		nodegraph.SetParam("author_bars", "orientation", "vertical"),
		nodegraph.SetParam("author_bars", "title", "Top Authors (Vertical Reload)"),
	)
	if err != nil {
		return fmt.Errorf("ApplyEdits: %w", err)
	}
	if err := eng.SendInput(runCtx, "stories_http", "trigger", nebula.BangValue()); err != nil {
		return fmt.Errorf("SendInput(stories_http.trigger): %w", err)
	}

	reloadDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(reloadDeadline) {
		if _, err := clk.Advance(runCtx, 50*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
		mu.Lock()
		ev, ok := renders["author_bars"]
		mu.Unlock()
		if ok && strings.Contains(ev.TTY, "Vertical Reload") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	reloadedBars := renders["author_bars"]
	mu.Unlock()
	if !strings.Contains(reloadedBars.TTY, "Vertical Reload") {
		return fmt.Errorf("expected hot-reloaded title in author_bars, got:\n%s", reloadedBars.TTY)
	}

	fmt.Fprintln(stdout, "\n=== Step 6: Live Hot-Reload (author_bars horizontal -> vertical) ===")
	fmt.Fprintf(stdout, "Restarted nodes: %v (preserved %d live nodes)\n", reloadRep.RestartedNodes, len(reloadRep.KeptNodes))

	cancelRun()
	if runErr := <-runDone; runErr != nil && !errors.Is(runErr, context.Canceled) {
		return runErr
	}
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func buildFixtureTransport() http.RoundTripper {
	const ohlcCSV = `time,open,high,low,close,volume
2026-11-01T00:00:00Z,104.2,109.8,103.0,108.5,14200
2026-11-02T00:00:00Z,108.5,112.4,106.1,107.0,16800
2026-11-03T00:00:00Z,107.0,115.6,106.8,114.9,23100
2026-11-04T00:00:00Z,114.9,119.2,113.4,118.1,26400
2026-11-05T00:00:00Z,118.1,118.9,112.0,113.6,19500
2026-11-06T00:00:00Z,113.6,122.5,113.2,121.8,29800
2026-11-07T00:00:00Z,121.8,127.0,120.4,126.2,34100
2026-11-08T00:00:00Z,126.2,128.4,122.1,123.7,21900
2026-11-09T00:00:00Z,123.7,131.8,123.5,130.9,37600
2026-11-10T00:00:00Z,130.9,136.5,129.8,135.4,41200
`
	storiesPayload, _ := json.Marshal(map[string]any{
		"stories": []map[string]any{
			{"by": "neomantra", "score": 540, "descendants": 162},
			{"by": "evan", "score": 390, "descendants": 114},
			{"by": "neomantra", "score": 280, "descendants": 88},
			{"by": "gpu_alchemist", "score": 410, "descendants": 95},
			{"by": "patchcord", "score": 265, "descendants": 71},
			{"by": "vt_hacker", "score": 315, "descendants": 84},
			{"by": "evan", "score": 225, "descendants": 63},
		},
	})

	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdr := make(http.Header)
		switch req.URL.Hostname() {
		case "market.nebula.local":
			hdr.Set("Content-Type", "text/csv; charset=utf-8")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader(ohlcCSV)),
				Request:    req,
			}, nil
		case "hn.nebula.local":
			hdr.Set("Content-Type", "application/json; charset=utf-8")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(storiesPayload)),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Request:    req,
			}, nil
		}
	})
}
