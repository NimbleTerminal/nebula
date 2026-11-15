// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m15-layout-apps is the Milestone 15 runnable example demonstrating
// declarative multi-surface application composition with surface/layout@1
// (nimbleterminal.dev/ntlayout):
//
//   - CSS Grid + Flexbox layout solved in abstract float32 units with $vars and
//     viewport breakpoints, keeping both ntnodegraph and ntlayout specs strictly
//     declarative (zero loops, conditionals, or scripting).
//   - Simultaneous heterogeneous slot composition: JSON header/footer panels,
//     a columnar Table, an HTML typeset Document, and an RGBA8 ntcharts raster
//     rendered into both a merged-border character-cell TUI (ntlayout/term) and
//     a 640x360 RGBA8 pixel frame (ntlayout/px + nttypeset).
//   - Downstream 3D projection of the composed pixel surface onto gpu/scene3d@1,
//     live responsive <74ch viewport collapse, and surgical Engine.Reload.
//
// Run the deterministic walkthrough:
//
//	go run ./examples/m15-layout-apps
//
// Or launch interactive Split-Pane Nebula Studio:
//
//	./bin/m15-layout-apps -studio
package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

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
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m15-layout-apps: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m15-layout-apps: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	if *launchStudio {
		if err := runInteractiveStudio(context.Background(), rawSpec, *specPath, mode); err != nil {
			fmt.Fprintf(os.Stderr, "m15-layout-apps: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM15Walkthrough(ctx, rawSpec, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m15-layout-apps: %v\n", err)
		os.Exit(1)
	}
}

func runInteractiveStudio(
	ctx context.Context,
	rawSpec []byte,
	specPath string,
	gpuBackend nebula.GPUBackendMode,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec,
		SpecPath:    specPath,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("net:ops.nebula.local"),
			},
			AllowPrivateNet: true,
			GPUBackend:      gpuBackend,
			HTTPTransport:   buildFixtureTransport(),
		},
		Mode:                editor.RenderVector,
		Layout:              studio.LayoutSplit,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		return err
	}
	defer func() { _ = st.Shutdown() }()

	st.Editor().SelectNode("app")
	st.TriggerSources()
	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runM15Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}
	cat := nodes.DefaultCatalog()
	valReport, err := nodegraph.Validate(spec, cat.SharedRegistry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	})
	if err != nil {
		return fmt.Errorf("validate spec: %w", err)
	}

	fmt.Fprintln(out, "[1/4] Fail-Closed Capability Gate & Static Graph Validation")
	fmt.Fprintf(out, "  Validated %d nodes in topological order: %v\n", len(spec.Nodes), valReport.TopologicalOrder)
	if _, deniedErr := nebula.NewEngine(spec, cat, nebula.EngineOptions{Policy: nebula.Policy{}}); !errors.Is(deniedErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied under empty Policy, got %v", deniedErr)
	}
	fmt.Fprintln(out, "  Zero-grant Policy rejected ungranted capabilities fail-closed: true")

	var (
		mu      sync.Mutex
		renders = make(map[string]nebula.FrameRenderEvent)
		sinkBuf bytes.Buffer
	)
	clk := nebula.NewManualClock(time.Date(2026, 11, 15, 14, 0, 0, 0, time.UTC))

	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("gpu"),
				nodegraph.MustParseCapability("net:ops.nebula.local"),
			},
			AllowPrivateNet: true,
			GPUBackend:      gpuBackend,
			HTTPTransport:   buildFixtureTransport(),
		},
		Clock:  clk,
		Output: &sinkBuf,
		OnRender: func(ev nebula.FrameRenderEvent) {
			mu.Lock()
			renders[ev.NodeID] = ev
			mu.Unlock()
		},
	})
	if err != nil {
		return fmt.Errorf("NewEngine: %w", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()
	stopEngine := func() error {
		cancelRun()
		return <-runDone
	}
	defer func() { _ = stopEngine() }()

	// Wait for autonomous initial HTTP waves + drive deterministic frame ticks
	// so rps_chart.frame -> app (TTY + 640x360 RGBA8) -> wall_3d -> wall_view all present.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := clk.Advance(runCtx, 20*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
		mu.Lock()
		_, hasApp := renders["app"]
		wallEv, hasWall := renders["wall_view"]
		mu.Unlock()
		if hasApp && hasWall && wallEv.Frame != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	rawApp, ok := eng.Node("app")
	if !ok {
		return errors.New("missing app node")
	}
	appSurf := rawApp.(*nodes.LayoutSurface)
	if appSurf.RenderCount() == 0 {
		return errors.New("surface/layout@1 did not render")
	}
	pxFrame := appSurf.LastFrame()
	if pxFrame == nil || pxFrame.Width() != 640 || pxFrame.Height() != 360 {
		return fmt.Errorf("unexpected composed pixel frame: %+v", pxFrame)
	}

	mu.Lock()
	wallEv, hasWall := renders["wall_view"]
	mu.Unlock()
	if !hasWall || wallEv.Frame == nil {
		return errors.New("expected 3D wall_view to render composed app.frame texture")
	}

	fmt.Fprintln(out, "\n[2/4] Multi-Surface Composition (Terminal Cells + Pixel Frame + 3D Wall)")
	solvedWide := appSurf.LastTermSolved()
	fmt.Fprintf(out, "  Terminal surface solved: %dx%d cells (%d visible boxes)\n",
		solvedWide.Cols, solvedWide.Rows, len(solvedWide.Order))
	fmt.Fprintf(out, "  Pixel surface composed:  %dx%d rgba8 -> projected onto 3D cube (%dx%d)\n",
		pxFrame.Width(), pxFrame.Height(), wallEv.Frame.Width(), wallEv.Frame.Height())

	previewLines := strings.Split(ansi.Strip(appSurf.LastTTY()), "\n")
	for i := range min(8, len(previewLines)) {
		fmt.Fprintf(out, "    %s\n", previewLines[i])
	}

	// Step 3: Responsive <74ch collapse + runtime $sidebar override via cold inlets.
	fmt.Fprintln(out, "\n[3/4] Responsive Viewport Breakpoint (<74ch) & Runtime $vars Override")
	prevCount := appSurf.RenderCount()
	varsJSON, _ := nebula.JSONValue([]byte(`{"$sidebar":"30ch"}`))
	colsNarrow, _ := nebula.NumberValue(68)
	if err := eng.SendInput(runCtx, "app", "vars", varsJSON); err != nil {
		return err
	}
	if err := eng.SendInput(runCtx, "app", "columns", colsNarrow); err != nil {
		return err
	}
	if err := eng.SendInput(runCtx, "status_http", "trigger", nebula.BangValue()); err != nil {
		return err
	}
	narrowDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(narrowDeadline) {
		if _, err := clk.Advance(runCtx, 20*time.Millisecond); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
		if appSurf.RenderCount() > prevCount && appSurf.LastTermSolved().Cols == 68 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	solvedNarrow := appSurf.LastTermSolved()
	fmt.Fprintf(out, "  Narrow viewport solved: %dx%d cells (breakpoint stacked columns cleanly)\n",
		solvedNarrow.Cols, solvedNarrow.Rows)

	// Step 4: Surgical live hot-reload switching border_style to heavy without restarting upstream nodes.
	fmt.Fprintln(out, "\n[4/4] Surgical Live Hot-Reload of Layout Chrome")
	reloadRep, err := eng.ApplyEdits(runCtx, nodegraph.SetParam("app", "border_style", "heavy"))
	if err != nil {
		return fmt.Errorf("ApplyEdits: %w", err)
	}
	fmt.Fprintf(out, "  Hot-reload report: kept=%v restarted=%v\n", reloadRep.KeptNodes, reloadRep.RestartedNodes)
	fmt.Fprintln(out, "\nMilestone 15 verification complete.")
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func buildFixtureTransport() http.RoundTripper {
	const (
		clusterCSV = "service,rps,p99_ms\ningestor,1840,4.2\nsolver,1290,1.6\nrenderer,60,8.1\n"
		briefsJSON = `[
  {"id": 501, "title": "ntlayout CSS Grid & Flexbox Engine Live in Nebula", "url": "https://nimbleterminal.dev/ntlayout", "by": "ops", "score": 256, "descendants": 32},
  {"id": 502, "title": "Zero-Scripting Declarative Multi-Surface Composition", "url": "https://nimbleterminal.dev/nebula", "by": "arch", "score": 198, "descendants": 19}
]`
		panelsJSON = `{"header":"NEBULA OPS DECK · CLUSTER US-EAST-1 · ALL SERVICES NOMINAL","footer":"[ntlayout v1] Grid + Flexbox · Merged Borders · Term + Px + 3D"}`
	)

	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdr := make(http.Header)
		var body string
		switch req.URL.Path {
		case "/v1/cluster.csv":
			hdr.Set("Content-Type", "text/csv")
			body = clusterCSV
		case "/v1/briefings.json":
			hdr.Set("Content-Type", "application/json")
			body = briefsJSON
		case "/v1/panels.json":
			hdr.Set("Content-Type", "application/json")
			body = panelsJSON
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     hdr,
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     hdr,
			Request:    req,
		}, nil
	})
}
