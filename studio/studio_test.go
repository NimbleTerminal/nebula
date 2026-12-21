// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package studio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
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

func TestStudioParamDockIntermediateTapAndABCompare(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: studio-tap-inspector
nodes:
  video:
    type: source/video@1
    params:
      source: synth:greenscreen
      width: 96
      height: 54
      fps: 0
    ui: {x: 40, y: 100}
  stage1:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: grade
      strength: 0.8
      threshold: 0.5
    ui: {x: 340, y: 100}
  stage2:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: invert
      strength: 1.0
      threshold: 0.5
    ui: {x: 640, y: 100}
  monitor:
    type: surface/video@1
    capabilities: [gpu]
    params:
      columns: 32
      max_rows: 10
      title: FinalBroadcastOut
    ui: {x: 940, y: 100}
edges:
  - from: video.frame
    to: stage1.texture
  - from: stage1.texture
    to: stage2.texture
  - from: stage2.texture
    to: monitor.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec:         spec,
		Catalog:             nodes.DefaultCatalog(),
		Policy:              nebula.Policy{Grants: []nodegraph.Capability{nodegraph.MustParseCapability("gpu")}},
		Clock:               clk,
		Mode:                editor.RenderGrid,
		Layout:              LayoutSplit,
		Width:               144,
		Height:              38,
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

	pumpFrame := func() {
		t.Helper()
		if err := st.Engine().SendInput(ctx, "video", "trigger", nebula.BangValue()); err != nil {
			t.Fatalf("SendInput(video.trigger): %v", err)
		}
		_ = st.Engine().Barrier(ctx)
		_, _ = clk.Advance(ctx, 16*time.Millisecond)
		_ = st.Engine().Barrier(ctx)
		stepCmd(st.DrainEngineEvents())
	}

	// 1. Render initial frame and verify ntimgui Parameter & Tap Dock renders for stage1.
	st.Editor().SelectNode("stage1")
	pumpFrame()

	view0 := st.View().Content
	if !strings.Contains(view0, "INSPECTOR & TAP DOCK") || !strings.Contains(view0, "Parameters · stage1") {
		t.Fatalf("expected ntimgui Parameter Dock for stage1 in Studio View(), got:\n%s", view0)
	}
	initialEdges := len(st.Editor().Spec().Edges)

	// 2. Verify 'n' / 'p' still cycle canvas selection, while Ctrl+P pins Parameter Dock to stage1!
	st.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	afterNext := st.Editor().Selection().PrimaryNode()
	if afterNext == "stage1" {
		t.Fatalf("expected 'n' to advance selection from stage1, still got %q", afterNext)
	}
	st.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	if got := st.Editor().Selection().PrimaryNode(); got != "stage1" {
		t.Fatalf("expected 'p' on canvas to cycle back to stage1, got %q", got)
	}
	st.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	if st.PinnedParamNode() != "stage1" {
		t.Fatalf("expected PinnedParamNode() == stage1 after Ctrl+P, got %q", st.PinnedParamNode())
	}
	st.Editor().SelectNode("stage2")
	viewPinned := st.View().Content
	if !strings.Contains(viewPinned, "INSPECTOR [PINNED: stage1]") || !strings.Contains(viewPinned, "Parameters · stage1") {
		t.Fatalf("expected dock to stay pinned on stage1 after selecting stage2, got:\n%s", viewPinned)
	}

	// 3. Tap intermediate node stage1 into Studio Viewer AND open on-card live preview on stage1!
	// Note: because Engine caches lastOutlets and SetTap sets ReplayCached: true, tapping stage1
	// immediately replays its cached GPU texture without needing another source trigger!
	stepCmd(st.Editor().SetViewerNode("stage1"))
	stepCmd(st.Editor().SetNodePreviewExpanded("stage1", true))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = st.Engine().Barrier(ctx)
		stepCmd(st.DrainEngineEvents())
		if _, ok := st.LastTappedEvent("stage1"); ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	tapEv, hasTap := st.LastTappedEvent("stage1")
	if !hasTap || tapEv.Frame == nil {
		t.Fatalf("expected cached replay OutletTapEvent with non-nil Frame for stage1, got hasTap=%v ev=%+v", hasTap, tapEv)
	}
	if len(st.Editor().Spec().Edges) != initialEdges {
		t.Fatalf("intermediate tap must never mutate graph edges: got %d, want %d", len(st.Editor().Spec().Edges), initialEdges)
	}
	if st.Engine().GPUStats().PreviewReads == 0 {
		t.Fatalf("expected GPUStats().PreviewReads > 0 for intermediate GPU texture tap")
	}

	// Verify on-card live thumbnail preview was populated on stage1!
	cardPrev, hasCardPrev := st.Editor().NodePreview("stage1")
	if !hasCardPrev || !cardPrev.Active || cardPrev.Image == nil {
		t.Fatalf("expected on-card live thumbnail preview on stage1, got has=%v prev=%+v", hasCardPrev, cardPrev)
	}

	viewTap := st.View().Content
	if !strings.Contains(viewTap, "TAP VIEWER · stage1.texture") {
		t.Fatalf("expected TAP VIEWER header for stage1.texture, got:\n%s", viewTap)
	}

	// 4. Enable A/B Split-Screen Wipe Compare ('m') between intermediate stage1 and final monitor!
	_, cmdAB := st.Update(tea.KeyPressMsg{Code: 'm', Text: "m"})
	stepCmd(cmdAB)
	if !st.ABCompare() {
		t.Fatal("expected ABCompare() == true after pressing 'm'")
	}
	viewAB := st.View().Content
	if !strings.Contains(viewAB, "A/B COMPARE · stage1.texture ⇄ monitor") {
		t.Fatalf("expected A/B COMPARE header, got:\n%s", viewAB)
	}

	// Verify composeABFrame pixel layout directly: stage1 (graded) vs final surface (inverted) + cyan divider!
	abImg := composeABFrame(tapEv.Frame.RGBA(), st.lastSurfaceRGBA)
	if abImg == nil || abImg.Bounds().Empty() {
		t.Fatal("expected non-empty A/B composite frame")
	}
	midX := abImg.Bounds().Dx() / 2
	midY := abImg.Bounds().Dy() / 2
	divPx := abImg.RGBAAt(midX, midY)
	if divPx.R != 56 || divPx.G != 189 || divPx.B != 248 {
		t.Fatalf("expected cyan #38BDF8 divider at splitX=%d, got %+v", midX, divPx)
	}
	leftSample := abImg.RGBAAt(midX/2, midY)
	rightSample := abImg.RGBAAt(midX+midX/2, midY)
	if leftSample == rightSample {
		t.Fatalf("expected A (stage1 graded) and B (stage2 inverted) halves to differ, both were %+v", leftSample)
	}

	// 5. Follow-Selection Tap ('T'): clear explicit tap, enable Follow-Selection, and verify clicking
	// upstream nodes switches the active tap while clicking the surface node returns to Live Surface!
	stepCmd(st.Editor().SetViewerNode(""))
	_, cmdFollow := st.Update(tea.KeyPressMsg{Code: 'T', Text: "T"})
	stepCmd(cmdFollow)
	if !st.FollowSelectionTap() {
		t.Fatal("expected FollowSelectionTap() == true after pressing 'T'")
	}
	st.Editor().SelectNode("video")
	if got := st.ActiveViewerTap(); got != "video" {
		t.Fatalf("expected Follow-Selection on 'video' to set ActiveViewerTap='video', got %q", got)
	}
	st.Editor().SelectNode("monitor") // surface/video@1 has 0 outlets -> shows Live Surface!
	if got := st.ActiveViewerTap(); got != "" {
		t.Fatalf("expected Follow-Selection on surface 'monitor' to return to Live Surface (''), got %q", got)
	}

	// 6. Click the [Reset] button directly inside the ntimgui dock to reset pinned stage1 parameters!
	dx, dy, dw, dh, ok := st.dockScreenBounds()
	if !ok {
		t.Fatal("expected visible ntimgui dock bounds")
	}
	dockLines := strings.Split(st.renderParamsDock(dw, dh), "\n")
	if len(dockLines) < 2 {
		t.Fatalf("expected at least 2 dock lines, got %d", len(dockLines))
	}
	plainRow1 := ansi.Strip(dockLines[1])
	idx := strings.Index(plainRow1, "Reset")
	if idx < 0 {
		t.Fatalf("expected Reset button on dock action row 1, got %q", plainRow1)
	}
	// Use rune offset for terminal column X!
	resetX := dx + len([]rune(plainRow1[:idx])) + 1
	_, clickCmd := st.Update(tea.MouseClickMsg{X: resetX, Y: dy + 1, Button: tea.MouseLeft})
	stepCmd(clickCmd)
	_, relCmd := st.Update(tea.MouseReleaseMsg{X: resetX, Y: dy + 1, Button: tea.MouseLeft})
	stepCmd(relCmd)

	if len(st.Editor().Spec().Nodes["stage1"].Params) != 0 {
		t.Fatalf("expected clicking ntimgui [Reset] to clear overridden optional params on pinned stage1, got %+v",
			st.Editor().Spec().Nodes["stage1"].Params)
	}

	// 7. Toggle hiding and restoring the Parameter Dock ('D').
	_, hideCmd := st.Update(tea.KeyPressMsg{Code: 'D', Text: "D"})
	stepCmd(hideCmd)
	if st.ParamsDockVisible() {
		t.Fatal("expected ParamsDockVisible() == false after pressing 'D'")
	}
	if !strings.Contains(st.View().Content, "HOT-RELOAD & DIAGNOSTICS") {
		t.Fatal("expected fallback compact telemetry block when Parameter Dock is hidden")
	}
}

func TestStudioNoFreezeRegressions(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`
version: 1
name: studio_freeze_regressions
nodes:
  hn:
    type: source/http@1
    capabilities: ["net:example.com"]
    params:
      url: "https://example.com/feed.json"
      poll: "30s"
    ui: {x: 80, y: 80}
  vid:
    type: source/video@1
    params:
      source: "synth:smpte"
      width: 64
      height: 36
    ui: {x: 80, y: 240}
  fx:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: grade
      strength: 0.65
    ui: {x: 360, y: 240}
  out_log:
    type: surface/log@1
    ui: {x: 360, y: 80}
edges:
  - from: hn.body
    to: out_log.in
  - from: vid.frame
    to: fx.texture
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 13, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec: spec,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("net:example.com"),
				nodegraph.MustParseCapability("gpu"),
			},
			HTTPTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader([]byte(`[{"id":1}]`))),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
		Clock:               clk,
		Mode:                editor.RenderGrid,
		Layout:              LayoutSplit,
		Width:               112,
		Height:              32,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	// Render once so topButtons and dock widgets have valid screen coordinates.
	_ = st.View()

	// 1. Focus TextInput in ntimgui dock ("poll" on node "hn"), then click top-bar "Graph" pill:
	// keyboard MUST NOT stay permanently captured by hidden dock!
	st.Editor().SelectNode("hn")
	_ = st.View()
	dx, dy, dw, dh, ok := st.dockScreenBounds()
	if !ok {
		t.Fatal("expected visible dock bounds")
	}
	dockPlain := strings.Split(ansi.Strip(st.renderParamsDock(dw, dh)), "\n")
	pollRow := -1
	for r, line := range dockPlain {
		if strings.Contains(line, "poll") {
			pollRow = r
			break
		}
	}
	if pollRow < 0 {
		t.Fatalf("expected 'poll' TextInput row in dock, got:\n%s", strings.Join(dockPlain, "\n"))
	}
	st.Update(tea.MouseClickMsg{X: dx + 4, Y: dy + pollRow, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: dx + 4, Y: dy + pollRow, Button: tea.MouseLeft})
	if !st.WantCaptureKeyboard() {
		t.Fatal("expected clicking 'poll' TextInput to capture keyboard while dock is focused")
	}

	// Click top-bar "Graph" pill (row 0) while TextInput is active.
	var graphBtn *topBarButton
	for i := range st.topButtons {
		if st.topButtons[i].id == "graph" {
			graphBtn = &st.topButtons[i]
			break
		}
	}
	if graphBtn == nil {
		t.Fatal("expected 'graph' pill in topButtons")
	}
	st.Update(tea.MouseClickMsg{X: graphBtn.startCol + 1, Y: 0, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: graphBtn.startCol + 1, Y: 0, Button: tea.MouseLeft})
	if st.WantCaptureKeyboard() {
		t.Fatal("regression: dock WantCaptureKeyboard() stayed true after switching to Graph Full layout!")
	}

	// Return to Split layout via keyboard ('F') — proves keyboard shortcuts are responsive!
	st.Update(tea.KeyPressMsg{Code: 'F', Text: "F"}) // OUTPUT FULL
	st.Update(tea.KeyPressMsg{Code: 'F', Text: "F"}) // SPLIT
	if st.layout != LayoutSplit {
		t.Fatalf("expected 'F' shortcut to cycle back to LayoutSplit, got %v", st.layout)
	}

	// Focus TextInput again and verify 'Esc' immediately exits keyboard capture!
	_ = st.View()
	dx, dy, _, _, _ = st.dockScreenBounds()
	st.Update(tea.MouseClickMsg{X: dx + 4, Y: dy + pollRow, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: dx + 4, Y: dy + pollRow, Button: tea.MouseLeft})
	if !st.WantCaptureKeyboard() {
		t.Fatal("expected 'poll' TextInput to capture keyboard")
	}
	st.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if st.WantCaptureKeyboard() {
		t.Fatal("expected Esc to exit dock TextInput keyboard capture immediately")
	}

	// 2. View() purity: holding MouseDown on SliderFloat ("strength" on node "fx") and calling View()
	// repeatedly must NEVER trigger Engine.Reload storms!
	st.Editor().SelectNode("fx")
	_ = st.View()
	dx, dy, dw, dh, ok = st.dockScreenBounds()
	if !ok {
		t.Fatal("expected visible dock bounds for fx")
	}
	dockPlain = strings.Split(ansi.Strip(st.renderParamsDock(dw, dh)), "\n")
	strengthRow := -1
	for r, line := range dockPlain {
		if strings.Contains(line, "strength") {
			strengthRow = r
			break
		}
	}
	if strengthRow < 0 {
		t.Fatalf("expected 'strength' SliderFloat row in dock, got:\n%s", strings.Join(dockPlain, "\n"))
	}
	// Press and hold mouse on SliderFloat without releasing yet.
	st.Update(tea.MouseClickMsg{X: dx + dw/2, Y: dy + strengthRow, Button: tea.MouseLeft})
	reloadsAfterPress := st.Engine().Stats().Reloads
	for range 20 {
		st.dockDirty = true
		_ = st.View()
	}
	if got := st.Engine().Stats().Reloads; got != reloadsAfterPress {
		t.Fatalf("regression: View() mutated engine state / triggered reloads while slider held: got %d reloads, want %d",
			got, reloadsAfterPress)
	}
	// Release mouse outside dock (over left canvas) -> dock MouseDown & Active must still clear!
	st.Update(tea.MouseReleaseMsg{X: 5, Y: 5, Button: tea.MouseLeft})
	if st.dockUI.Input.MouseDown || st.dockUI.Active != 0 {
		t.Fatalf("regression: cross-pane MouseRelease left dock stuck: MouseDown=%v Active=%d",
			st.dockUI.Input.MouseDown, st.dockUI.Active)
	}

	// 3. Cross-pane canvas drag released over dock must clear editor.IsDragging()!
	// Right-drag pan on canvas starting at (10, 6), moving into dock, and releasing inside dock.
	st.Update(tea.MouseClickMsg{X: 10, Y: 6, Button: tea.MouseRight})
	st.Update(tea.MouseMotionMsg{X: dx + 4, Y: dy + 2, Button: tea.MouseRight})
	if !st.Editor().IsDragging() {
		t.Fatal("expected canvas pan drag to be active before release")
	}
	st.Update(tea.MouseReleaseMsg{X: dx + 4, Y: dy + 2, Button: tea.MouseRight})
	if st.Editor().IsDragging() {
		t.Fatal("regression: canvas drag stayed stuck when released over right-pane dock!")
	}

	// 4. Exact-row viewport invariant across narrow & wide terminal sizes (no soft-wrap overflow).
	st.abCompare = true
	_ = st.Editor().SetViewerNode("fx")
	sizes := [][2]int{
		{44, 14},
		{76, 20},
		{80, 24},
		{96, 28},
		{118, 34},
		{160, 45},
	}
	for _, layout := range []LayoutMode{LayoutSplit, LayoutGraphFull, LayoutOutputFull} {
		st.layout = layout
		for _, sz := range sizes {
			w, h := sz[0], sz[1]
			st.Update(tea.WindowSizeMsg{Width: w, Height: h})
			lines := strings.Split(st.View().Content, "\n")
			if len(lines) != h {
				t.Fatalf("layout=%v size=%dx%d produced %d lines (want exact %d — causes terminal scroll corruption!)",
					layout, w, h, len(lines), h)
			}
			for rowIdx, line := range lines {
				if sw := ansi.StringWidth(line); sw > w {
					t.Fatalf("layout=%v size=%dx%d row %d exceeded width: got %d cols > %d",
						layout, w, h, rowIdx, sw, w)
				}
			}
		}
	}

	// 5. Pressing 'q' cleanly emits tea.QuitMsg!
	_, quitCmd := st.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
	if quitCmd == nil {
		t.Fatal("expected 'q' to return non-nil quit command")
	}
}

func TestStudioLiveSurfaceOverlayAndDynamicMode(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: studio-m13-overlay
nodes:
  video:
    type: source/video@1
    params:
      fps: 0
      height: 48
      source: synth:cyber
      width: 80
  srt:
    type: source/subtitles@1
    params:
      path: synth:chorus
  cue_sync:
    type: transform/cue-sync@1
  lyrics_fx:
    type: transform/tuiffects@1
    params:
      box_height: 8
      box_width: 48
  mode_flip:
    type: transform/toggle@1
    params:
      emit_initial: true
      values:
        - kitty
        - glyph
  stage_out:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      columns: 44
      fit: cover
      hud: false
      max_rows: 16
      mode: kitty
edges:
  - from: srt.cues
    to: cue_sync.cues
  - from: video.meta
    to: cue_sync.meta
  - from: cue_sync.cue
    to: lyrics_fx.cue
  - from: lyrics_fx.overlay
    to: stage_out.overlay
  - from: cue_sync.cue_enter
    to: mode_flip.trigger
  - from: mode_flip.value
    to: stage_out.mode
  - from: video.frame
    to: stage_out.texture
  - from: video.meta
    to: stage_out.meta
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 17, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec: spec,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{{Kind: "gpu"}},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Clock:  clk,
		Layout: LayoutSplit,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	st.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	if err := st.Engine().SendInput(ctx, "srt", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("srt trigger: %v", err)
	}

	// Seek into Cue #4 ("♪ Never gonna give you up ♪" at 6.0s) and render a frame.
	seekVal, _ := nebula.NumberValue(6.0)
	if err := st.Engine().SendInput(ctx, "video", "seek", seekVal); err != nil {
		t.Fatalf("seek: %v", err)
	}
	if err := st.Engine().SendInput(ctx, "video", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	_ = st.Engine().Barrier(ctx)
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	_ = st.Engine().Barrier(ctx)

	if cmd := st.DrainEngineEvents(); cmd != nil {
		_ = cmd
	}
	if got := st.LastSurfaceMode(); got != "glyph" {
		t.Fatalf("expected cue #4 enter to flip LastSurfaceMode to \"glyph\", got %q", got)
	}
	ov := st.LastSurfaceOverlay()
	if ov == nil || !ov.Active || len(ov.Cells) == 0 {
		t.Fatalf("expected active LastSurfaceOverlay on Studio model, got %+v", ov)
	}
	view := st.View().Content
	if lines := strings.Split(view, "\n"); len(lines) != 30 {
		t.Fatalf("expected exact 30 rows in Studio View(), got %d", len(lines))
	}
}

func pumpStudioCmds(st *Model, cmd tea.Cmd, maxRounds int) {
	queue := []tea.Cmd{cmd}
	for round := 0; round < maxRounds && len(queue) > 0; round++ {
		cur := queue
		queue = nil
		for _, c := range cur {
			if c == nil {
				continue
			}
			msg := c()
			if msg == nil {
				continue
			}
			if batch, ok := msg.(tea.BatchMsg); ok {
				queue = append(queue, batch...)
				continue
			}
			// Skip blocking engine wait pump ticks in synchronous UI command drain.
			if _, isPump := msg.(pumpTickMsg); isPump {
				continue
			}
			_, next := st.Update(msg)
			if next != nil {
				queue = append(queue, next)
			}
		}
	}
}

func TestStudioResizeZoomAndLayoutSwitchMouseHitPoints(t *testing.T) {
	specPath := filepath.Join(t.TempDir(), "studio-resize-zoom.yaml")
	rawYAML := []byte(`version: 1
name: studio-resize-zoom
nodes:
  video:
    type: source/video@1
    params:
      fps: 0
      height: 48
      source: synth:cyber
      width: 80
    ui: {x: 40, y: 60}
  srt:
    type: source/subtitles@1
    params:
      path: synth:chorus
    ui: {x: 40, y: 260}
  cue_sync:
    type: transform/cue-sync@1
    ui: {x: 340, y: 180}
  lyrics_fx:
    type: transform/tuiffects@1
    params:
      box_height: 8
      box_width: 48
    ui: {x: 640, y: 180}
  stage_out:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      columns: 44
      fit: cover
      hud: false
      max_rows: 16
      mode: glyph
    ui: {x: 960, y: 120}
edges:
  - from: srt.cues
    to: cue_sync.cues
  - from: video.meta
    to: cue_sync.meta
  - from: cue_sync.cue
    to: lyrics_fx.cue
  - from: video.frame
    to: stage_out.texture
  - from: video.meta
    to: stage_out.meta
`)
	if err := os.WriteFile(specPath, rawYAML, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	spec, err := nodegraph.ParseYAML(rawYAML)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 18, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec: spec,
		SpecPath:    specPath,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{{Kind: "gpu"}},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		Clock:  clk,
		Mode:   editor.RenderVector,
		Layout: LayoutSplit,
		Width:  132,
		Height: 38,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	_, c := st.Update(tea.WindowSizeMsg{Width: 132, Height: 38})
	pumpStudioCmds(st, c, 24)
	_ = st.Editor().Picture().SetCellSize(18, 40) // Retina terminal font metrics

	// 1. Trigger an in-flight Vector canvas update, immediately switch to LayoutOutputFull,
	// drain async ntpicture jobs, then switch back to LayoutSplit (exact same leftW x bodyH!):
	// editor.Picture() MUST NOT deadlock Busy==true and MUST restore Visible()==true!
	zoomCmd := st.Editor().ZoomBy(0.85)
	_, outLayoutCmd := st.Update(tea.KeyPressMsg{Code: '\\', Text: "\\"}) // Split -> GraphFull
	pumpStudioCmds(st, outLayoutCmd, 12)
	_, outLayoutCmd = st.Update(tea.KeyPressMsg{Code: '\\', Text: "\\"}) // GraphFull -> OutputFull (while zoomCmd in flight!)
	pumpStudioCmds(st, tea.Batch(zoomCmd, outLayoutCmd), 32)
	if st.Editor().Picture().Status().Busy {
		t.Fatal("regression: editor Picture stayed Busy==true while in LayoutOutputFull (async job dropped!)")
	}
	_, backSplitCmd := st.Update(tea.KeyPressMsg{Code: '\\', Text: "\\"}) // OutputFull -> Split
	pumpStudioCmds(st, backSplitCmd, 24)
	if !st.Editor().Picture().Visible() {
		t.Fatal("regression: editor Picture stayed Visible()==false after returning from LayoutOutputFull to LayoutSplit")
	}

	// 2. Resize torture sequence (normal -> Retina large -> 320x72 ultrawide >297 Kitty limit -> compact -> split divider drag)
	// combined with MouseWheel zoom-out and zoom-in!
	for _, sz := range [][2]int{{168, 46}, {320, 72}, {88, 24}, {144, 40}} {
		_, rc := st.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		pumpStudioCmds(st, rc, 24)
		lines := strings.Split(st.View().Content, "\n")
		if len(lines) != sz[1] {
			t.Fatalf("resize %dx%d produced %d lines, want %d", sz[0], sz[1], len(lines), sz[1])
		}
	}

	// Drag split divider 6 columns to the left, then zoom out & back in with MouseWheel over the canvas.
	leftW, _ := st.paneWidths()
	st.Update(tea.MouseClickMsg{X: leftW, Y: 10, Button: tea.MouseLeft})
	_, divCmd := st.Update(tea.MouseMotionMsg{X: leftW - 6, Y: 10, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: leftW - 6, Y: 10, Button: tea.MouseLeft})
	pumpStudioCmds(st, divCmd, 20)

	for range 6 {
		_, wc := st.Update(tea.MouseWheelMsg{X: 28, Y: 16, Button: tea.MouseWheelDown})
		pumpStudioCmds(st, wc, 8)
	}
	for range 3 {
		_, wc := st.Update(tea.MouseWheelMsg{X: 28, Y: 16, Button: tea.MouseWheelUp})
		pumpStudioCmds(st, wc, 8)
	}

	// Helper converting world coordinates into Studio terminal screen coordinates (col, row).
	worldToStudioCell := func(wx, wy float64) (int, int) {
		edLeftW, _ := st.paneWidths()
		bodyH := st.bodyHeight()
		edBodyRows := max(1, bodyH-2)
		cw, ch := st.Editor().Picture().CellPixelSize()
		pxW := max(64, edLeftW*cw)
		pxH := max(64, edBodyRows*ch)
		if maxEdge := max(pxW, pxH); maxEdge > editor.MaxVectorEdgePx {
			scale := float64(editor.MaxVectorEdgePx) / float64(maxEdge)
			pxW = max(64, int(math.Round(float64(pxW)*scale)))
			pxH = max(64, int(math.Round(float64(pxH)*scale)))
		}
		sp := st.Editor().Camera().WorldToScreen(wx, wy)
		col := int(math.Floor(sp.X / (float64(pxW) / float64(edLeftW))))
		row := int(math.Floor(sp.Y/(float64(pxH)/float64(edBodyRows)))) + 2 // +1 Studio top bar, +1 Editor header bar
		return col, row
	}

	// 3. Click and drag "lyrics_fx" node header after all resizes + divider drag + wheel zooms:
	// must select "lyrics_fx", move its UI position, and NOT unplug cue_sync.cue -> lyrics_fx.cue!
	lBox := st.Editor().Scene().Nodes[st.Editor().Scene().NodeByID["lyrics_fx"]]
	nx, ny := worldToStudioCell(lBox.Bounds.X+lBox.Bounds.W*0.42, lBox.Bounds.Y+14)
	st.Update(tea.MouseClickMsg{X: nx, Y: ny, Button: tea.MouseLeft})
	st.Update(tea.MouseMotionMsg{X: nx + 3, Y: ny + 2, Button: tea.MouseLeft})
	_, relCmd := st.Update(tea.MouseReleaseMsg{X: nx + 3, Y: ny + 2, Button: tea.MouseLeft})
	pumpStudioCmds(st, relCmd, 16)

	if gotSel := st.Editor().Selection().PrimaryNode(); gotSel != "lyrics_fx" {
		t.Fatalf("expected clicking lyrics_fx after resize+zoom to select 'lyrics_fx', got %q", gotSel)
	}
	if !st.dirtyDisk {
		t.Fatal("expected dragging lyrics_fx node to mark Studio dirtyDisk=true")
	}

	// 4. Drag a wire from lyrics_fx.overlay outlet -> stage_out.overlay inlet at zoomed-out camera!
	lBox = st.Editor().Scene().Nodes[st.Editor().Scene().NodeByID["lyrics_fx"]]
	sBox := st.Editor().Scene().Nodes[st.Editor().Scene().NodeByID["stage_out"]]
	var fromOut, toIn editor.PortAnchor
	for _, out := range lBox.Outlets {
		if out.Name == "overlay" {
			fromOut = out
		}
	}
	for _, in := range sBox.Inlets {
		if in.Name == "overlay" {
			toIn = in
		}
	}
	ox, oy := worldToStudioCell(fromOut.Center.X, fromOut.Center.Y)
	ix, iy := worldToStudioCell(toIn.Center.X, toIn.Center.Y)
	st.Update(tea.MouseClickMsg{X: ox, Y: oy, Button: tea.MouseLeft})
	st.Update(tea.MouseMotionMsg{X: ix, Y: iy, Button: tea.MouseLeft})
	_, wireCmd := st.Update(tea.MouseReleaseMsg{X: ix, Y: iy, Button: tea.MouseLeft})
	pumpStudioCmds(st, wireCmd, 16)

	wantOverlayEdge := nodegraph.EdgeSpec{
		From: nodegraph.PortRef{Node: "lyrics_fx", Port: "overlay"},
		To:   nodegraph.PortRef{Node: "stage_out", Port: "overlay"},
	}
	if !slices.Contains(st.Editor().Spec().Edges, wantOverlayEdge) {
		t.Fatalf("expected mouse wire drag after resize+zoom to connect %v; edges=%v", wantOverlayEdge, st.Editor().Spec().Edges)
	}

	// 5. Click top-bar "Save*" pill right after wide-rune "⚡Bang" — verifies exact display-width hit bounds!
	_ = st.View()
	var saveBtn *topBarButton
	for i := range st.topButtons {
		if st.topButtons[i].id == "save" {
			saveBtn = &st.topButtons[i]
			break
		}
	}
	if saveBtn == nil {
		t.Fatal("expected 'save' button in Studio topButtons")
	}
	// Click the very first column of "Save*" (which previously missed due to ⚡ rune width 2 vs 1!).
	st.Update(tea.MouseClickMsg{X: saveBtn.startCol, Y: 0, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: saveBtn.startCol, Y: 0, Button: tea.MouseLeft})
	if st.dirtyDisk {
		t.Fatal("regression: clicking startCol of Save* pill after ⚡Bang failed to save spec (wide-rune column drift!)")
	}
}

func TestStudioSubgraphPromoteDrillInHotReloadAndSave(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "studio-subgraph.yaml")
	libDir := filepath.Join(dir, "lib")

	initialYAML := []byte(`version: 1
name: studio-subgraph-live
nodes:
  hn:
    type: source/http@1
    capabilities: [net:hacker-news.firebaseio.com]
    params:
      poll: 60s
      url: https://hacker-news.firebaseio.com/v0/topstories.json
    ui: {x: 40, y: 100}
  filter:
    type: transform/filter@1
    params:
      keyword: ""
    ui: {x: 320, y: 100}
  typeset:
    type: transform/hn-typesetter@1
    params:
      limit: 10
    ui: {x: 600, y: 100}
  view:
    type: surface/nthtml@1
    ui: {x: 880, y: 100}
edges:
  - from: hn.body
    to: filter.in
  - from: filter.out
    to: typeset.json
  - from: typeset.document
    to: view.document
groups:
  editorial:
    label: Editorial Stage
    nodes: [filter, typeset]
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

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 18, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec:         spec,
		SpecPath:            specPath,
		PersistLibraryDir:   libDir,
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
	defer func() { _ = st.Shutdown() }()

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

	awaitSurface("Hacker News — Top Stories (3)")
	origHN, _ := st.Engine().Node("hn")
	origView, _ := st.Engine().Node("view")

	// 1. Select group 'editorial' and press 'G' to promote it into reusable graph/editorial@1!
	st.Editor().SelectGroup("editorial")
	st.Update(tea.KeyPressMsg{Code: 'G', Text: "G"})

	if _, ok := st.Editor().RootSpec().Nodes["editorial"]; !ok {
		t.Fatalf("expected promoted 'editorial' subgraph instance in root spec, got %v", st.Editor().RootSpec().SortedNodeIDs())
	}
	curHN, _ := st.Engine().Node("hn")
	curView, _ := st.Engine().Node("view")
	if curHN != origHN || curView != origView {
		t.Fatal("promoting group to subgraph should preserve unaffected outer hn and view instances")
	}

	// 2. Press Enter on selected 'editorial' subgraph node to drill in!
	st.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if st.Editor().Depth() != 1 || st.Editor().Spec().Name != "editorial-stage" {
		t.Fatalf("expected Depth() == 1 inside 'editorial-stage', got depth=%d name=%q", st.Editor().Depth(), st.Editor().Spec().Name)
	}

	// 3. Edit internal filter.keyword = "wazero" while drilled into graph/editorial@1:
	// live root Engine hot-reloads immediately and updates right-pane Live Surface!
	if _, err := st.Editor().ApplyEdits(nodegraph.SetParam("filter", "keyword", "wazero")); err != nil {
		t.Fatalf("SetParam inside drilled-in component: %v", err)
	}
	awaitSurface("Hacker News — Top Stories (1)")
	if !strings.Contains(st.LastSurfaceTTY(), "wazero") {
		t.Fatalf("expected filtered story containing wazero after inner component edit, got:\n%s", st.LastSurfaceTTY())
	}

	// 4. Capability escalation inside a drilled-in component is rejected fail-closed
	// because outer node "editorial" did not declare net:evil.example.com!
	_, capErr := st.Editor().ApplyEdits(nodegraph.AddNode("rogue", nodegraph.NodeSpec{
		Type:         nodes.HTTPSourceID,
		Capabilities: []nodegraph.Capability{nodegraph.MustParseCapability("net:evil.example.com")},
		Params:       map[string]any{"url": "https://evil.example.com/x"},
	}))
	if !errors.Is(capErr, nodegraph.ErrUndeclaredCapability) {
		t.Fatalf("expected ErrUndeclaredCapability on rogue inner node escalation, got %v", capErr)
	}
	if _, exists := st.Editor().Spec().Nodes["rogue"]; exists {
		t.Fatal("rogue inner node was not rolled back after capability denial")
	}

	// 5. Saving while drilled in writes the ROOT graph to specPath (never overwriting with inner component YAML)
	// and persists editorial.yaml to PersistLibraryDir!
	if err := st.SaveSpec(); err != nil {
		t.Fatalf("SaveSpec while drilled in: %v", err)
	}
	savedRootRaw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	savedRoot, err := nodegraph.ParseYAML(savedRootRaw)
	if err != nil {
		t.Fatalf("ParseYAML(savedRoot): %v", err)
	}
	if savedRoot.Name != "studio-subgraph-live" {
		t.Fatalf("SaveSpec while drilled in overwrote root spec name: got %q", savedRoot.Name)
	}
	if _, err := os.Stat(filepath.Join(libDir, "editorial-stage.yaml")); err != nil {
		t.Fatalf("expected persisted component file editorial-stage.yaml in %s: %v", libDir, err)
	}

	// 6. Navigate back up via Backspace and verify LibraryDirs loads editorial.yaml cleanly into a fresh Studio!
	st.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if st.Editor().Depth() != 0 {
		t.Fatalf("expected Depth() == 0 after Backspace, got %d", st.Editor().Depth())
	}

	st2, err := New(ctx, Config{
		InitialSpec: savedRoot,
		LibraryDirs: []string{libDir},
		Policy:      nebula.Policy{Grants: []nodegraph.Capability{nodegraph.MustParseCapability("net:hacker-news.firebaseio.com")}, HTTPTransport: transport},
		Clock:       clk,
		Mode:        editor.RenderGrid,
	})
	if err != nil {
		t.Fatalf("studio.New with LibraryDirs: %v", err)
	}
	_ = st2.Shutdown()
}

func collectRawStringsFromCmd(cmd tea.Cmd) []string {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	switch v := msg.(type) {
	case tea.RawMsg:
		return []string{fmt.Sprint(v.Msg)}
	case tea.BatchMsg:
		var out []string
		for _, sub := range v {
			out = append(out, collectRawStringsFromCmd(sub)...)
		}
		return out
	default:
		return nil
	}
}

func TestStudioRexMouseModeRecoveryAndQuitSettle(t *testing.T) {
	spec, err := nodegraph.NewSpec("rex-mouse-recovery")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec: spec,
		Mode:        editor.RenderVector,
		Layout:      LayoutSplit,
		Width:       120,
		Height:      36,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	// 1. Initial View requests CellMotion mouse tracking + Focus reporting.
	v0 := st.View()
	if v0.MouseMode != tea.MouseModeCellMotion || !v0.ReportFocus {
		t.Fatalf("expected initial View MouseMode=CellMotion ReportFocus=true, got MouseMode=%v ReportFocus=%v", v0.MouseMode, v0.ReportFocus)
	}

	// 2. Init normalizes stale DEC mouse modes (?9l?1000l?1003l) before enabling ?1002h?1006h?1004h.
	st.pump.ping()
	initRaws := collectRawStringsFromCmd(st.Init())
	if !slices.Contains(initRaws, normalizeMouseAndFocusCSI) {
		t.Fatalf("expected Init() to emit normalizeMouseAndFocusCSI %q, got %q", normalizeMouseAndFocusCSI, initRaws)
	}

	// 3. WindowSizeMsg, FocusMsg, ResumeMsg, and 1s pumpTickMsg keepalive all re-assert syncMouseAndFocusCSI
	// even though View().MouseMode has not changed (recovering Rex blocks after split/rehydration/remount).
	_, resizeCmd := st.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if raws := collectRawStringsFromCmd(resizeCmd); !slices.Contains(raws, syncMouseAndFocusCSI) {
		t.Fatalf("expected WindowSizeMsg to re-assert syncMouseAndFocusCSI, got %q", raws)
	}

	_, focusCmd := st.Update(tea.FocusMsg{})
	if raws := collectRawStringsFromCmd(focusCmd); !slices.Contains(raws, syncMouseAndFocusCSI) {
		t.Fatalf("expected FocusMsg to re-assert syncMouseAndFocusCSI, got %q", raws)
	}

	_, resumeCmd := st.Update(tea.ResumeMsg{})
	if raws := collectRawStringsFromCmd(resumeCmd); !slices.Contains(raws, syncMouseAndFocusCSI) {
		t.Fatalf("expected ResumeMsg to re-assert syncMouseAndFocusCSI, got %q", raws)
	}

	st.lastMouseSync = time.Now().Add(-2 * mouseKeepaliveEvery)
	st.pump.ping()
	_, tickCmd := st.Update(pumpTickMsg{})
	if raws := collectRawStringsFromCmd(tickCmd); !slices.Contains(raws, syncMouseAndFocusCSI) {
		t.Fatalf("expected pumpTickMsg keepalive to re-assert syncMouseAndFocusCSI, got %q", raws)
	}

	// 4. Quitting drops MouseMode + ReportFocus immediately, ignores trailing input during settle, and waits mouseSettle.
	_, quitCmd := st.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
	if quitCmd == nil {
		t.Fatal("expected non-nil quit command")
	}
	vExit := st.View()
	if vExit.MouseMode != tea.MouseModeNone || vExit.ReportFocus {
		t.Fatalf("expected exiting View MouseMode=None ReportFocus=false, got MouseMode=%v ReportFocus=%v", vExit.MouseMode, vExit.ReportFocus)
	}
	if _, afterQuitCmd := st.Update(tea.MouseClickMsg{X: 5, Y: 0, Button: tea.MouseLeft}); afterQuitCmd != nil {
		t.Fatal("expected mouse events during quit settle to be ignored")
	}
	if _, secondQuit := st.Update(tea.KeyPressMsg{Code: 'q', Text: "q"}); secondQuit != nil {
		t.Fatal("expected duplicate 'q' while exiting to be ignored")
	}
	start := time.Now()
	if settleMouse() != nil || time.Since(start) < mouseSettle {
		t.Fatal("settleMouse did not wait mouseSettle")
	}
}

func TestStudioNTLayoutShellResponsiveBreakpointsAndSplitter(t *testing.T) {
	spec, err := nodegraph.NewSpec("ntlayout-shell-test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := New(ctx, Config{
		InitialSpec: spec,
		Mode:        editor.RenderGrid,
		Layout:      LayoutSplit,
		Width:       120,
		Height:      32,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	// 1. Wide split viewport (120x32): editor + 1ch splitter + viewer sum to exact 120 columns.
	solvedWide := st.ShellLayout()
	edRect, edOK := solvedWide.ContentRect(st.shell.editorID)
	spRect, spOK := solvedWide.OuterRect(st.shell.splitterID)
	vwRect, vwOK := solvedWide.OuterRect(st.shell.viewerID)
	if !edOK || !spOK || !vwOK {
		t.Fatalf("expected editor, splitter, and viewer visible at 120x32: ed=%v sp=%v vw=%v", edOK, spOK, vwOK)
	}
	if edRect.Width+spRect.Width+vwRect.Width != 120 {
		t.Fatalf("expected cumulative 120 columns, got %d+%d+%d", edRect.Width, spRect.Width, vwRect.Width)
	}
	dx0, _, dw0, _, dockVis0 := st.dockScreenBounds()
	if !dockVis0 || dx0 != vwRect.X || dw0 != vwRect.Width {
		t.Fatalf("expected dockScreenBounds aligned with solved viewer rect (%+v), got x=%d w=%d vis=%v", vwRect, dx0, dw0, dockVis0)
	}

	// 2. Dragging splitter left by 8 cols updates $right-pane and shifts dock X/Width atomically.
	st.Update(tea.MouseClickMsg{X: spRect.X, Y: 10, Button: tea.MouseLeft})
	st.Update(tea.MouseMotionMsg{X: spRect.X - 8, Y: 10, Button: tea.MouseLeft})
	st.Update(tea.MouseReleaseMsg{X: spRect.X - 8, Y: 10, Button: tea.MouseLeft})

	solvedDragged := st.ShellLayout()
	edDrag, _ := solvedDragged.ContentRect(st.shell.editorID)
	spDrag, _ := solvedDragged.OuterRect(st.shell.splitterID)
	vwDrag, _ := solvedDragged.OuterRect(st.shell.viewerID)
	if vwDrag.Width != vwRect.Width+8 || edDrag.Width != edRect.Width-8 || spDrag.X != edDrag.Width {
		t.Fatalf("unexpected dragged geometry: ed=%+v sp=%+v vw=%+v", edDrag, spDrag, vwDrag)
	}
	dx1, _, dw1, _, dockVis1 := st.dockScreenBounds()
	if !dockVis1 || dx1 != vwDrag.X || dw1 != vwDrag.Width {
		t.Fatalf("expected dock bounds to follow dragged viewer (%+v), got x=%d w=%d", vwDrag, dx1, dw1)
	}

	// 3. Narrow (< 76ch) viewport in LayoutSplit collapses splitter and viewer via ntlayout breakpoint.
	st.Update(tea.WindowSizeMsg{Width: 68, Height: 22})
	solvedNarrow := st.ShellLayout()
	edNarrow, edNarrowOK := solvedNarrow.ContentRect(st.shell.editorID)
	_, spNarrowOK := solvedNarrow.OuterRect(st.shell.splitterID)
	_, vwNarrowOK := solvedNarrow.OuterRect(st.shell.viewerID)
	if !edNarrowOK || edNarrow.Width != 68 || spNarrowOK || vwNarrowOK {
		t.Fatalf("expected <76ch LayoutSplit to collapse right pane: ed=(%+v,%v) sp=%v vw=%v", edNarrow, edNarrowOK, spNarrowOK, vwNarrowOK)
	}
	if _, _, _, _, dockVis := st.dockScreenBounds(); dockVis {
		t.Fatal("expected dockScreenBounds visible=false when right pane is collapsed at <76ch")
	}
	if gotLines := len(strings.Split(st.View().Content, "\n")); gotLines != 22 {
		t.Fatalf("expected 22 lines at 68x22, got %d", gotLines)
	}

	// 4. Switching to LayoutOutputFull at 68x22 keeps viewer visible at full 68-col width!
	st.Update(tea.KeyPressMsg{Code: 'F', Text: "F"}) // GraphFull
	st.Update(tea.KeyPressMsg{Code: 'F', Text: "F"}) // OutputFull
	if st.layout != LayoutOutputFull {
		t.Fatalf("expected LayoutOutputFull, got %v", st.layout)
	}
	solvedOutNarrow := st.ShellLayout()
	_, edOutOK := solvedOutNarrow.ContentRect(st.shell.editorID)
	vwOut, vwOutOK := solvedOutNarrow.OuterRect(st.shell.viewerID)
	if edOutOK || !vwOutOK || vwOut.Width != 68 {
		t.Fatalf("expected LayoutOutputFull at 68x22 to span 68 cols: ed=%v vw=(%+v,%v)", edOutOK, vwOut, vwOutOK)
	}
	if gotLines := len(strings.Split(st.View().Content, "\n")); gotLines != 22 {
		t.Fatalf("expected 22 lines in LayoutOutputFull at 68x22, got %d", gotLines)
	}

	// 5. Minimal 4-row height invariant (rows == 4 -> 1 topbar + 3 body rows = 4 lines).
	st.Update(tea.WindowSizeMsg{Width: 96, Height: 4})
	if gotLines := len(strings.Split(st.View().Content, "\n")); gotLines != 4 {
		t.Fatalf("expected 4 lines at minimal 96x4 viewport, got %d", gotLines)
	}
}

func TestStudioMultiSurfaceRasterAndMultipleTTYSurfacesNoFlicker(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: multi-tty-no-flicker
nodes:
  probe:
    type: source/media-probe@1
    params:
      columns: 16
      max_cover_size: 96
      source: synth:album
    ui: {x: 40, y: 40}
  synth:
    type: source/audio@1
    params:
      autoplay: false
      block_frames: 512
      fps: 0
      sample_rate: 44100
      source: synth:chords
    ui: {x: 40, y: 200}
  analyze:
    type: transform/audio-analyze@1
    params:
      bands: 8
      fft_size: 512
    ui: {x: 300, y: 200}
  stage_view:
    type: surface/image@1
    params:
      columns: 36
      max_rows: 10
      mode: glyph
      title: COVER STAGE
    ui: {x: 600, y: 40}
  vu:
    type: surface/audio@1
    params:
      columns: 48
      device: none
      title: NEBULA VU PANEL
    ui: {x: 600, y: 200}
  eq_chart:
    type: surface/ntcharts@1
    params:
      chart: bar
      columns: 48
      mode: tty
      palette: nebula
      rows: 8
      title: FFT SPECTRUM PANEL
      x: label
      y: magnitude
    ui: {x: 900, y: 200}
edges:
  - from: probe.cover
    to: stage_view.frame
  - from: probe.info
    to: vu.info
  - from: synth.pcm
    to: analyze.pcm
  - from: synth.pcm
    to: vu.pcm
  - from: analyze.spectrum
    to: eq_chart.data
  - from: analyze.spectrum
    to: vu.spectrum
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clk := nebula.NewManualClock(time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC))

	st, err := New(ctx, Config{
		InitialSpec:    spec,
		Catalog:        nodes.DefaultCatalog(),
		Clock:          clk,
		Mode:           editor.RenderGrid,
		Layout:         LayoutSplit,
		Width:          140,
		Height:         40,
		HideParamsDock: true,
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

	// Wait for initial probe.cover -> stage_view render.
	for range 50 {
		_ = st.Engine().Barrier(ctx)
		_, _ = clk.Advance(ctx, 16*time.Millisecond)
		_ = st.Engine().Barrier(ctx)
		stepCmd(st.DrainEngineEvents())
		if st.hasRasterFrame {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Step synth -> both vu and eq_chart emit TTY frames.
	if err := st.Engine().SendInput(ctx, "synth", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("SendInput synth trigger: %v", err)
	}
	_ = st.Engine().Barrier(ctx)
	_, _ = clk.Advance(ctx, 16*time.Millisecond)
	_ = st.Engine().Barrier(ctx)
	stepCmd(st.DrainEngineEvents())

	checkStableView := func(label string) {
		t.Helper()
		view := st.View().Content
		for _, want := range []string{
			"LIVE SURFACE · stage_view + vu + eq_chart",
			"NEBULA VU PANEL",
			"FFT SPECTRUM PANEL",
		} {
			if !strings.Contains(view, want) {
				t.Fatalf("%s: expected Studio View() to contain %q without flickering; got:\n%s", label, want, view)
			}
		}
		// Verify deterministic (UI.Y, UI.X, ID) order: vu (x=600,y=200) appears above eq_chart (x=900,y=200).
		if strings.Index(st.LastSurfaceTTY(), "NEBULA VU PANEL") > strings.Index(st.LastSurfaceTTY(), "FFT SPECTRUM PANEL") {
			t.Fatalf("%s: expected vu before eq_chart in composed TTY:\n%s", label, st.LastSurfaceTTY())
		}
	}
	checkStableView("initial multi-surface render")

	// Simulate staggered single-surface pump arrivals (first only eq_chart, then only vu):
	// neither staggered arrival may overwrite the sibling TTY surface or flicker the header!
	st.pump.pushRender(nebula.FrameRenderEvent{
		NodeID: "eq_chart",
		TTY:    "FFT SPECTRUM PANEL\n  bar0 ████████",
	})
	stepCmd(st.DrainEngineEvents())
	checkStableView("after isolated eq_chart frame")

	st.pump.pushRender(nebula.FrameRenderEvent{
		NodeID: "vu",
		TTY:    "NEBULA VU PANEL · updated\nL ██████░░ -12.0 dB",
	})
	stepCmd(st.DrainEngineEvents())
	checkStableView("after isolated vu frame")
}
