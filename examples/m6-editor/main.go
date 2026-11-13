// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m6-editor is the Milestone 6 runnable example showcasing the
// MIT-licensed ntnodegraph visual editor (internal/nodegraph/editor) connected
// live to a running Nebula instance via Nebula Studio (studio).
//
// When run in an interactive terminal, it launches the full Split-Pane Studio
// TUI (Vector Kitty/half-block canvas on the left, live rendered NTHTML surface
// + hot-reload diagnostics on the right; press 'v' to toggle GraphemeGrid mode,
// 'a' for the Registry Palette, 'i' for the Inspector, '\' to cycle layouts).
//
// When passed --demo (or when stdin/stdout is non-interactive), it executes a
// deterministic live-editing Studio walkthrough verifying dual-mode rendering,
// atomic edge splicing, Inspector parameter tuning, group manipulation, and
// zero-restart survival of unaffected WASI and source nodes.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/nodegraph/editor"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
)

//go:embed hn-studio.yaml
var defaultStudioYAML []byte

const studioStoriesJSON = `[
  {"id": 44100101, "title": "NimbleTerminal Studio: Pixel-Accurate Node Graphs in the Terminal", "url": "https://nimbleterminal.dev/studio", "by": "neomantra", "score": 468, "descendants": 152},
  {"id": 44100084, "title": "Kitty Graphics Unicode Placeholders Explained for Split-Pane TUIs", "url": "https://sw.kovidgoyal.net/kitty/graphics-protocol/", "by": "tty_craft", "score": 319, "descendants": 87},
  {"id": 44100055, "title": "Max/MSP Live Patching Without Stopping the Clock", "url": "https://cycling74.com/articles/live-patching", "by": "dsp_wizard", "score": 254, "descendants": 63},
  {"id": 44100029, "title": "Sandboxed WASI Transforms in Pure Go with wazero", "url": "https://wazero.io/", "by": "wasm_fan", "score": 211, "descendants": 49},
  {"id": 44099981, "title": "Show HN: Declarative Node Specs That Stay Diff-Clean in Git", "url": "https://nimbleterminal.dev/ntnodegraph", "by": "evan", "score": 195, "descendants": 41},
  {"id": 44099940, "title": "Embedded Analytical Queries with DuckDB", "url": "https://duckdb.org/", "by": "quack", "score": 164, "descendants": 38}
]`

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func hermeticHNTransport() http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() != "hacker-news.firebaseio.com" || req.URL.Path != "/v0/topstories.json" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(bytes.NewReader([]byte("not found"))),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}
		hdr := make(http.Header)
		hdr.Set("Content-Type", "application/json; charset=utf-8")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader([]byte(studioStoriesJSON))),
			Header:     hdr,
			Request:    req,
		}, nil
	})
}

func isCharDevice(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func main() {
	specFlag := flag.String("spec", "", "Optional path to graph YAML/JSON file (defaults to embedded hn-studio.yaml)")
	modeFlag := flag.String("mode", "vector", "Initial canvas mode: vector or grid")
	layoutFlag := flag.String("layout", "split", "Initial studio layout: split, graph, or output")
	demoFlag := flag.Bool("demo", false, "Run deterministic headless live-editing walkthrough and exit")
	flag.Parse()

	mode := editor.RenderVector
	if strings.EqualFold(strings.TrimSpace(*modeFlag), "grid") {
		mode = editor.RenderGrid
	}
	layout := studio.LayoutSplit
	switch strings.ToLower(strings.TrimSpace(*layoutFlag)) {
	case "graph":
		layout = studio.LayoutGraphFull
	case "output":
		layout = studio.LayoutOutputFull
	}

	rawSpec := defaultStudioYAML
	savePath := *specFlag
	if savePath != "" {
		var err error
		rawSpec, err = os.ReadFile(filepath.Clean(savePath))
		if err != nil {
			fmt.Fprintf(os.Stderr, "m6-editor: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	if *demoFlag || !isCharDevice(os.Stdin) || !isCharDevice(os.Stdout) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := runStudioDemo(ctx, rawSpec, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "m6-editor: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if savePath == "" {
		savePath = filepath.Join("examples", "m6-editor", "hn-studio.yaml")
	}

	spec, err := nodegraph.Parse(rawSpec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m6-editor: parse spec: %v\n", err)
		os.Exit(1)
	}

	ctx := context.Background()
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec,
		SpecPath:    savePath,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("net:hacker-news.firebaseio.com"),
			},
			HTTPTransport: hermeticHNTransport(),
		},
		Mode:                mode,
		Layout:              layout,
		ShowInspector:       false,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "m6-editor: start studio: %v\n", err)
		os.Exit(1)
	}

	prog := tea.NewProgram(st, tea.WithContext(ctx))
	_, runErr := prog.Run()
	shutErr := st.Shutdown()
	if runErr != nil {
		fmt.Fprintf(os.Stderr, "m6-editor: %v\n", runErr)
		os.Exit(1)
	}
	if shutErr != nil {
		fmt.Fprintf(os.Stderr, "m6-editor: shutdown: %v\n", shutErr)
		os.Exit(1)
	}
}

func runStudioDemo(ctx context.Context, rawSpec []byte, out io.Writer) error {
	spec, err := nodegraph.Parse(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("net:hacker-news.firebaseio.com"),
			},
			HTTPTransport: hermeticHNTransport(),
		},
		Clock:               clk,
		Mode:                editor.RenderVector,
		Layout:              studio.LayoutSplit,
		Width:               136,
		Height:              34,
		ShowInspector:       true,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		return fmt.Errorf("studio init: %w", err)
	}
	defer func() { _ = st.Shutdown() }()

	hnBefore, _ := st.Engine().Node("hn")
	typesetBefore, _ := st.Engine().Node("typeset")
	viewBefore, _ := st.Engine().Node("view")

	waitTTY := func(wantPresent string, wantAbsent string) (string, error) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			_ = st.Engine().Barrier(ctx)
			_, _ = clk.Advance(ctx, 16*time.Millisecond)
			_ = st.DrainEngineEvents()
			plain := ansi.Strip(st.LastSurfaceTTY())
			if plain != "" && strings.Contains(plain, wantPresent) && (wantAbsent == "" || !strings.Contains(plain, wantAbsent)) {
				return plain, nil
			}
			time.Sleep(5 * time.Millisecond)
		}
		return "", fmt.Errorf("timed out waiting for %q (absent=%q); last TTY:\n%s", wantPresent, wantAbsent, ansi.Strip(st.LastSurfaceTTY()))
	}

	// Step 1: Initial live render + dual-mode editor rendering snapshot.
	initialPlain, err := waitTTY("NimbleTerminal Studio", "")
	if err != nil {
		return err
	}
	ed := st.Editor()
	scene := ed.Scene()
	vecImg := editor.RenderSceneVector(scene, ed.Camera(), 960, 540, editor.DefaultTheme(), "VECTOR · SYNCED")
	g0 := editor.RenderSceneGrid(scene, ed.Camera(), 76, 22, editor.DefaultTheme(), "GRID")
	gridSnap := ansi.Strip(g0.Render(g0.Bounds()))

	fmt.Fprintf(out, "=== Step 1: Nebula Studio Initialized (Split-Pane Live Session) ===\n")
	fmt.Fprintf(out, "Graph: %s (nodes=%d edges=%d groups=%d)\n",
		ed.Spec().Name, len(ed.Spec().Nodes), len(ed.Spec().Edges), len(ed.Spec().Groups))
	fmt.Fprintf(out, "Vector surface rasterized: %dx%d RGBA pixels\n", vecImg.Bounds().Dx(), vecImg.Bounds().Dy())
	fmt.Fprintf(out, "Initial live stories rendered: %v\n\n", strings.Contains(initialPlain, "Embedded Analytical Queries with DuckDB"))

	// Step 2: Select edge hn.body -> typeset.json and splice transform/filter@1 via the editor!
	ed.SelectEdge(nodegraph.EdgeSpec{
		From: nodegraph.PortRef{Node: "hn", Port: "body"},
		To:   nodegraph.PortRef{Node: "typeset", Port: "json"},
	})
	filterID, _, err := ed.SpliceNodeOnSelectedEdge(nodegraph.MustParseTypeID("transform/filter@1"))
	if err != nil {
		return fmt.Errorf("splice filter: %w", err)
	}
	if _, err := ed.ApplyEdits(
		nodegraph.SetParam(filterID, "field", "title"),
		nodegraph.SetParam(filterID, "keyword", "WASI"),
	); err != nil {
		return fmt.Errorf("configure filter params: %w", err)
	}

	filteredWASI, err := waitTTY("Sandboxed WASI Transforms", "DuckDB")
	if err != nil {
		return err
	}
	rep2 := st.LastReloadReport()
	fmt.Fprintf(out, "=== Step 2: Atomic Edge Splice (%s = transform/filter@1, keyword=\"WASI\") ===\n", filterID)
	fmt.Fprintf(out, "Hot-Reload report: kept=%v added=%v restarted=%v\n", rep2.KeptNodes, rep2.AddedNodes, rep2.RestartedNodes)
	fmt.Fprintf(out, "Live filtered surface:\n%s\n", strings.TrimSpace(filteredWASI))

	// Step 3: Retune keyword in Inspector to "Kitty" and group the pipeline nodes.
	if _, err := ed.ApplyEdits(
		nodegraph.SetParam(filterID, "keyword", "Kitty"),
		nodegraph.PutGroup("pipeline", nodegraph.GroupSpec{
			Label: "Search & Typeset",
			Nodes: []string{filterID, "typeset"},
		}),
	); err != nil {
		return fmt.Errorf("retune filter + group: %w", err)
	}

	filteredKitty, err := waitTTY("Kitty Graphics Unicode Placeholders", "Sandboxed WASI")
	if err != nil {
		return err
	}
	rep3 := st.LastReloadReport()
	fmt.Fprintf(out, "\n=== Step 3: Live Inspector Retune (keyword=\"Kitty\") + Group Box ===\n")
	fmt.Fprintf(out, "Hot-Reload report: kept=%v restarted=%v\n", rep3.KeptNodes, rep3.RestartedNodes)
	fmt.Fprintf(out, "Live filtered surface:\n%s\n", strings.TrimSpace(filteredKitty))

	// Verify hn, typeset (WASI), and view never restarted across all Studio edits!
	hnAfter, _ := st.Engine().Node("hn")
	typesetAfter, _ := st.Engine().Node("typeset")
	viewAfter, _ := st.Engine().Node("view")
	if hnBefore != hnAfter || typesetBefore != typesetAfter || viewBefore != viewAfter {
		return fmt.Errorf("expected hn, typeset (WASI), and view instances to survive live Studio edits without restart")
	}

	// Render a compact GraphemeGrid snapshot of the updated patch.
	_ = ed.SetMode(editor.RenderGrid)
	_, _ = ed.AutoLayout()
	gridCols, gridRows := 84, 18
	gridCam := ed.Camera()
	gridCam.FitBounds(ed.Scene().WorldBounds, int(float64(gridCols)*editor.GridCellWorldW), int(float64(gridRows)*editor.GridCellWorldH))
	g1 := editor.RenderSceneGrid(ed.Scene(), gridCam, gridCols, gridRows, editor.DefaultTheme(), "GRID")
	updatedGrid := ansi.Strip(g1.Render(g1.Bounds()))
	_ = gridSnap

	fmt.Fprintf(out, "\n=== Step 4: GraphemeGrid Mode Snapshot & Zero-Restart Verification ===\n")
	fmt.Fprintf(out, "Unaffected nodes survived without restart: hn=true typeset(WASI)=true view=true\n")
	fmt.Fprintf(out, "Studio TUI View active (split panes): %v\n", strings.Contains(ansi.Strip(st.View().Content), "NEBULA STUDIO"))
	fmt.Fprintf(out, "GraphemeGrid preview:\n")
	for _, line := range strings.Split(updatedGrid, "\n") {
		trimmed := strings.TrimRight(line, " ")
		if trimmed != "" {
			fmt.Fprintf(out, "  %s\n", trimmed)
		}
	}
	return nil
}
