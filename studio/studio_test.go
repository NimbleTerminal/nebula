// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package studio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/nodegraph/editor"
	"nimbleterminal.dev/nebula/nodes"
)

const studioFixtureJSON = `[
  {"id": 101, "title": "NimbleTerminal Vector Node Graph Studio", "url": "https://nimbleterminal.dev/studio", "by": "evan", "score": 320, "descendants": 84},
  {"id": 102, "title": "Sandboxed WASI Plugins with wazero", "url": "https://wazero.io/", "by": "wasm_dev", "score": 195, "descendants": 41},
  {"id": 103, "title": "Declarative Dataflow Without Spec Control Flow", "url": "https://cycling74.com/max", "by": "msp", "score": 150, "descendants": 29}
]`

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStudioLiveEditorRewiresRunningNebulaEngine(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "studio-live.yaml")

	initialYAML := []byte(`version: 1
name: studio-live
nodes:
  hn:
    type: source/http@1
    capabilities: [net:hacker-news.firebaseio.com]
    params:
      poll: 60s
      url: https://hacker-news.firebaseio.com/v0/topstories.json
    ui: {x: 40, y: 100}
  typeset:
    type: transform/hn-typesetter@1
    params:
      limit: 10
    ui: {x: 340, y: 100}
  view:
    type: surface/nthtml@1
    ui: {x: 640, y: 100}
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
`)
	if err := os.WriteFile(specPath, initialYAML, 0o600); err != nil {
		t.Fatal(err)
	}
	spec, err := nodegraph.ParseYAML(initialYAML)
	if err != nil {
		t.Fatal(err)
	}

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdr := make(http.Header)
		hdr.Set("Content-Type", "application/json")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader([]byte(studioFixtureJSON))),
			Header:     hdr,
			Request:    req,
		}, nil
	})

	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec:         spec,
		SpecPath:            specPath,
		Catalog:             nodes.DefaultCatalog(),
		Policy:              nebula.Policy{Grants: []nodegraph.Capability{nodegraph.MustParseCapability("net:hacker-news.firebaseio.com")}, HTTPTransport: transport},
		Clock:               clk,
		Mode:                editor.RenderGrid,
		Layout:              LayoutSplit,
		Width:               136,
		Height:              36,
		ShowInspector:       true,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() {
		if err := st.Shutdown(); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	origHN, _ := st.Engine().Node("hn")
	origTypeset, _ := st.Engine().Node("typeset")
	origView, _ := st.Engine().Node("view")

	awaitSurface := func(wantSubstr string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			_ = st.Engine().Barrier(ctx)
			_, _ = clk.Advance(ctx, 16*time.Millisecond)
			_ = st.Engine().Barrier(ctx)
			_ = st.DrainEngineEvents()
			if strings.Contains(st.LastSurfaceTTY(), wantSubstr) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for live surface containing %q; lastTTY:\n%s", wantSubstr, st.LastSurfaceTTY())
	}

	// 1. Initial 3-story live surface render appears in Studio's right pane.
	awaitSurface("Hacker News — Top Stories (3)")
	splitView := st.View().Content
	if !strings.Contains(splitView, "NEBULA STUDIO") || !strings.Contains(splitView, "LIVE SURFACE") {
		t.Fatalf("expected split studio chrome in View(), got:\n%s", splitView)
	}

	// 2. Pure visual layout edit in editor (move "view" + group [hn, typeset]) -> 0 restarts!
	st.Editor().SelectNode("hn")
	_, _ = st.Editor().ApplyEdits(nodegraph.MoveNode("view", 700, 140))
	repMove := st.LastReloadReport()
	if repMove == nil || repMove.RuntimeChanged || len(repMove.RestartedNodes) != 0 {
		t.Fatalf("moving a node in Studio must produce RuntimeChanged=false, got %+v", repMove)
	}

	// 3. Splice transform/filter@1 into hn.body -> typeset.json via the visual editor!
	st.Editor().SelectEdge(nodegraph.EdgeSpec{
		From: nodegraph.PortRef{Node: "hn", Port: "body"},
		To:   nodegraph.PortRef{Node: "typeset", Port: "json"},
	})
	filterID, _, err := st.Editor().SpliceNodeOnSelectedEdge(nodes.FilterTransformID)
	if err != nil {
		t.Fatalf("SpliceNodeOnSelectedEdge: %v", err)
	}
	repSplice := st.LastReloadReport()
	if repSplice == nil || !slices.Equal(repSplice.KeptNodes, []string{"hn", "typeset", "view"}) || !slices.Equal(repSplice.AddedNodes, []string{filterID}) {
		t.Fatalf("unexpected splice ReloadReport: %+v", repSplice)
	}

	// 4. Edit filter.keyword = "wazero" through the editor -> AutoTriggerOnReload updates live surface to 1 story!
	if _, err := st.Editor().ApplyEdits(nodegraph.SetParam(filterID, "keyword", "wazero")); err != nil {
		t.Fatalf("SetParam(keyword=wazero): %v", err)
	}
	awaitSurface("Hacker News — Top Stories (1)")
	if !strings.Contains(st.LastSurfaceTTY(), "wazero") {
		t.Fatalf("expected filtered story to contain wazero, got:\n%s", st.LastSurfaceTTY())
	}

	// Verify unaffected nodes were NEVER restarted!
	curHN, _ := st.Engine().Node("hn")
	curTypeset, _ := st.Engine().Node("typeset")
	curView, _ := st.Engine().Node("view")
	if curHN != origHN || curTypeset != origTypeset || curView != origView {
		t.Fatal("expected hn, typeset, and view instances to survive live editor patching")
	}

	// 5. Unauthorized capability addition in editor is rejected by live Engine Policy and rolled back!
	_, capErr := st.Editor().ApplyEdits(nodegraph.AddNode("rogue", nodegraph.NodeSpec{
		Type:         nodes.HTTPSourceID,
		Capabilities: []nodegraph.Capability{nodegraph.MustParseCapability("net:evil.example.com")},
		Params:       map[string]any{"url": "https://evil.example.com/x"},
	}))
	if !errors.Is(capErr, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied on rogue node add, got %v", capErr)
	}
	if _, exists := st.Editor().Spec().Nodes["rogue"]; exists {
		t.Fatal("rogue node was not rolled back after capability rejection")
	}

	// 6. Studio mouse interactions: CellMotion mode (no passive motion spam), top-bar buttons, draggable split divider, and right-pane wheel scroll!
	v := st.View()
	if v.MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("expected View().MouseMode == tea.MouseModeCellMotion, got %v", v.MouseMode)
	}

	findTopBtn := func(id string) int {
		_ = st.View()
		for _, b := range st.topButtons {
			if b.id == id {
				return b.startCol + 1
			}
		}
		t.Fatalf("studio top button %q not found in %+v", id, st.topButtons)
		return 0
	}

	// Click "Graph", "Output", and "Split" pills in the top bar!
	st.Update(tea.MouseClickMsg{X: findTopBtn("graph"), Y: 0, Button: tea.MouseLeft})
	if st.layout != LayoutGraphFull {
		t.Fatalf("expected LayoutGraphFull after clicking Graph pill, got %v", st.layout)
	}
	st.Update(tea.MouseClickMsg{X: findTopBtn("output"), Y: 0, Button: tea.MouseLeft})
	if st.layout != LayoutOutputFull {
		t.Fatalf("expected LayoutOutputFull after clicking Output pill, got %v", st.layout)
	}
	st.Update(tea.MouseClickMsg{X: findTopBtn("split"), Y: 0, Button: tea.MouseLeft})
	if st.layout != LayoutSplit {
		t.Fatalf("expected LayoutSplit after clicking Split pill, got %v", st.layout)
	}

	// Drag vertical split-pane divider left by 10 columns, then double-click divider to reset!
	origLeftW, _ := st.paneWidths()
	st.Update(tea.MouseClickMsg{X: origLeftW, Y: 10, Button: tea.MouseLeft})
	st.Update(tea.MouseMotionMsg{X: origLeftW - 10, Y: 10, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: origLeftW - 10, Y: 10, Button: tea.MouseLeft})
	resizedLeftW, _ := st.paneWidths()
	if resizedLeftW >= origLeftW {
		t.Fatalf("expected dragging divider left to shrink left pane (%d -> %d)", origLeftW, resizedLeftW)
	}
	// Double-click the new divider position to reset split ratio!
	st.lastDividerClick = time.Time{}
	st.Update(tea.MouseClickMsg{X: resizedLeftW, Y: 10, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: resizedLeftW, Y: 10, Button: tea.MouseLeft})
	st.Update(tea.MouseClickMsg{X: resizedLeftW, Y: 10, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: resizedLeftW, Y: 10, Button: tea.MouseLeft})
	resetLeftW, _ := st.paneWidths()
	if resetLeftW != origLeftW {
		t.Fatalf("expected double-clicking divider to reset leftW (%d, want %d)", resetLeftW, origLeftW)
	}

	// Hover-aware mouse wheel scroll over right-hand Live Surface Output pane!
	st.Update(tea.MouseWheelMsg{X: origLeftW + 8, Y: 12, Button: tea.MouseWheelDown})
	if st.scrollY != 3 {
		t.Fatalf("expected MouseWheelDown over right pane to set scrollY=3, got %d", st.scrollY)
	}
	st.Update(tea.MouseWheelMsg{X: origLeftW + 8, Y: 12, Button: tea.MouseWheelUp})
	if st.scrollY != 0 {
		t.Fatalf("expected MouseWheelUp over right pane to return scrollY=0, got %d", st.scrollY)
	}

	// Click "Save" pill in the top bar to save canonical YAML to disk!
	st.Update(tea.MouseClickMsg{X: findTopBtn("save"), Y: 0, Button: tea.MouseLeft})
	savedBytes, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	reloadedSpec, err := nodegraph.ParseYAML(savedBytes)
	if err != nil {
		t.Fatalf("ParseYAML(saved): %v", err)
	}
	if _, ok := reloadedSpec.Nodes[filterID]; !ok {
		t.Fatalf("saved spec missing spliced %q node", filterID)
	}
}

func TestStudioGPUAndNT3DWireframeHotReload(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: studio-gpu-3d
nodes:
  gen:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: plasma
      width: 64
      height: 48
    ui: {x: 40, y: 100}
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      mesh: quad
      mode: glyph
      columns: 24
      title: StudioRasterCaption
    ui: {x: 360, y: 100}
edges:
  - from: gen.texture
    to: view.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec:         spec,
		Catalog:             nodes.DefaultCatalog(),
		Policy:              nebula.Policy{Grants: []nodegraph.Capability{nodegraph.MustParseCapability("gpu")}},
		Clock:               clk,
		Mode:                editor.RenderGrid,
		Layout:              LayoutSplit,
		Width:               128,
		Height:              32,
		ShowInspector:       false,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	stepCmd := func(cmd tea.Cmd) {
		var walk func(tea.Cmd, int)
		walk = func(c tea.Cmd, depth int) {
			if c == nil || depth > 6 {
				return
			}
			msg := c()
			if msg == nil {
				return
			}
			if _, isPump := msg.(pumpTickMsg); isPump {
				return
			}
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					walk(sub, depth+1)
				}
				return
			}
			_, next := st.Update(msg)
			walk(next, depth+1)
		}
		walk(cmd, 0)
	}
	stepCmd(st.Init())

	if err := st.Engine().SendInput(ctx, "gen", "trigger", nebula.EventValue("pulse")); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	_ = st.Engine().Barrier(ctx)
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	_ = st.Engine().Barrier(ctx)
	stepCmd(st.DrainEngineEvents())

	if !st.hasRasterFrame {
		t.Fatal("expected Studio hasRasterFrame=true after GPU surface/nt3d raster render")
	}
	if !strings.Contains(st.LastSurfaceTTY(), "StudioRasterCaption") {
		t.Fatalf("expected LastSurfaceTTY() to remain populated for callers, got %q", st.LastSurfaceTTY())
	}
	// Right-pane View() must render surfacePic without duplicating StudioRasterCaption from lastTTY!
	if strings.Contains(st.View().Content, "StudioRasterCaption") {
		t.Fatal("expected raster surfacePic to suppress duplicate lastTTY text in Studio right pane")
	}

	// Now live-patch surface/nt3d@1 to 3D wireframe mode -> Studio resets hasRasterFrame and shows wireframe TTY!
	if _, err := st.Editor().ApplyEdits(
		nodegraph.SetParam("view", "renderer", "wireframe"),
		nodegraph.SetParam("view", "mesh", "torus"),
		nodegraph.SetParam("view", "title", "StudioWireframe3D"),
	); err != nil {
		t.Fatalf("ApplyEdits(wireframe): %v", err)
	}
	if err := st.Engine().SendInput(ctx, "view", "trigger", nebula.EventValue("orbit")); err != nil {
		t.Fatalf("SendInput(wireframe): %v", err)
	}
	_ = st.Engine().Barrier(ctx)
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	_ = st.Engine().Barrier(ctx)
	stepCmd(st.DrainEngineEvents())

	if st.hasRasterFrame {
		t.Fatal("expected Studio hasRasterFrame=false after switching surface/nt3d to wireframe")
	}
	if !strings.Contains(st.View().Content, "StudioWireframe3D") {
		t.Fatalf("expected wireframe caption in Studio View(), got:\n%s", st.View().Content)
	}
}
