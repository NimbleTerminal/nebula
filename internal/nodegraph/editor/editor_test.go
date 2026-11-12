// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package editor

import (
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func newTestRegistry() (*nodegraph.Registry, nodegraph.BackendProfile) {
	reg := nodegraph.NewRegistry()
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("source/http@1"),
		Description: "Polls an HTTP endpoint.",
		Inlets:      []nodegraph.PortDef{{Name: "trigger", Type: nodegraph.TypeEvent}},
		Outlets:     []nodegraph.PortDef{{Name: "body", Type: nodegraph.TypeBytes}},
		Params: []nodegraph.ParamDef{
			{Name: "url", Type: nodegraph.ParamString, Required: true, Default: "https://example.com/feed.json"},
			{Name: "poll", Type: nodegraph.ParamDuration, Default: "30s"},
		},
		Capabilities: []nodegraph.CapabilityRule{
			{Kind: "net", RequireScope: true, HostFromURLParam: "url"},
		},
		Backends: []string{"nebula"},
	})
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("transform/filter@1"),
		Description: "Filters JSON arrays by substring.",
		Inlets: []nodegraph.PortDef{
			{Name: "in", Type: nodegraph.TypeJSON, Required: true},
			{Name: "keyword", Type: nodegraph.TypeString},
		},
		Outlets: []nodegraph.PortDef{
			{Name: "out", Type: nodegraph.TypeJSON},
			{Name: "count", Type: nodegraph.TypeNumber},
		},
		Params: []nodegraph.ParamDef{
			{Name: "keyword", Type: nodegraph.ParamString, Default: ""},
			{Name: "case_sensitive", Type: nodegraph.ParamBool, Default: false},
			{Name: "mode", Type: nodegraph.ParamString, Default: "include", Enum: []string{"include", "exclude"}},
		},
		Backends: []string{"nebula"},
	})
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("transform/typeset@1"),
		Description: "Typesets JSON stories into a document.",
		Inlets:      []nodegraph.PortDef{{Name: "json", Type: nodegraph.TypeJSON, Required: true}},
		Outlets:     []nodegraph.PortDef{{Name: "document", Type: nodegraph.TypeDocument}},
		Params: []nodegraph.ParamDef{
			{Name: "limit", Type: nodegraph.ParamInt, Default: int64(20), Min: nodegraph.FloatBound(1), Max: nodegraph.FloatBound(100)},
		},
		Backends: []string{"nebula"},
	})
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("surface/view@1"),
		Description: "Displays a typeset document.",
		Inlets: []nodegraph.PortDef{
			{Name: "document", Type: nodegraph.TypeDocument, Required: true},
			{Name: "columns", Type: nodegraph.TypeNumber},
		},
		Backends: []string{"nebula"},
	})

	profile := nodegraph.BackendProfile{
		Name:                   "nebula",
		EdgeKinds:              []string{"signal", "frame", "event"},
		DefaultEdgeKind:        "signal",
		AllowCycles:            true,
		CycleBreakingEdgeKinds: []string{"frame"},
		Namespaces:             []string{"source", "transform", "surface"},
		Capabilities:           []string{"net"},
	}
	return reg, profile
}

func newSampleSpec(t *testing.T) *nodegraph.Spec {
	t.Helper()
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: editor-test
groups:
  pipeline:
    label: Core Pipeline
    nodes: [src, typeset]
nodes:
  src:
    type: source/http@1
    capabilities: [net:example.com]
    params:
      url: https://example.com/feed.json
    ui: {x: 40, y: 100}
  typeset:
    type: transform/typeset@1
    params:
      limit: 15
    ui: {x: 340, y: 100}
  view:
    type: surface/view@1
    ui: {x: 640, y: 100}
edges:
  - from: src.body
    to: typeset.json
  - from: typeset.document
    to: view.document
    kind: frame
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	return spec
}

func TestEditorSceneHitTestAndDualModeRender(t *testing.T) {
	reg, profile := newTestRegistry()
	spec := newSampleSpec(t)

	ed := New(spec, reg, Options{
		BackendProfile: profile,
		Mode:           RenderVector,
		Width:          110,
		Height:         32,
		ShowInspector:  true,
	})
	defer func() {
		if cmd := ed.Close(); cmd != nil {
			_ = cmd()
		}
	}()

	sc := ed.Scene()
	if len(sc.Nodes) != 3 || len(sc.Wires) != 2 || len(sc.Groups) != 1 {
		t.Fatalf("unexpected scene counts: nodes=%d wires=%d groups=%d", len(sc.Nodes), len(sc.Wires), len(sc.Groups))
	}

	// 1. Port socket hit-test priority.
	srcIdx := sc.NodeByID["src"]
	srcOut := sc.Nodes[srcIdx].Outlets[0]
	hit := sc.HitTest(srcOut.Center.X, srcOut.Center.Y)
	if hit.Kind != HitPort || hit.NodeID != "src" || hit.Port.Name != "body" || !hit.Port.IsOutlet {
		t.Fatalf("expected HitPort on src.body, got %+v", hit)
	}

	// 2. Node card body hit-test.
	srcBounds := sc.Nodes[srcIdx].Bounds
	hit = sc.HitTest(srcBounds.X+50, srcBounds.Y+12)
	if hit.Kind != HitNode || hit.NodeID != "src" || !hit.InHeader {
		t.Fatalf("expected HitNode header on src, got %+v", hit)
	}

	// 3. Bezier wire midpoint hit-test.
	w0 := sc.Wires[0]
	mid := evalCubicBezier(w0.FromPos, w0.Ctrl1, w0.Ctrl2, w0.ToPos, 0.5)
	hit = sc.HitTest(mid.X, mid.Y)
	if hit.Kind != HitWire || hit.Edge != w0.Edge {
		t.Fatalf("expected HitWire on %v, got %+v", w0.Edge, hit)
	}

	// 4. Group header hit-test.
	gb := sc.Groups[0]
	hit = sc.HitTest(gb.Bounds.X+16, gb.Bounds.Y+10)
	if hit.Kind != HitGroup || hit.GroupID != "pipeline" {
		t.Fatalf("expected HitGroup on pipeline, got %+v", hit)
	}

	// 5. Vector rasterization produces non-uniform pixels across background, cards, and wires.
	img := RenderSceneVector(sc, ed.Camera(), 800, 480, DefaultTheme(), "VECTOR TEST")
	if img.Bounds().Dx() != 800 || img.Bounds().Dy() != 480 {
		t.Fatalf("unexpected vector image bounds: %v", img.Bounds())
	}
	bg := img.RGBAAt(0, 0)
	nonBG := 0
	for y := 0; y < 480; y += 4 {
		for x := 0; x < 800; x += 4 {
			if img.RGBAAt(x, y) != bg {
				nonBG++
			}
		}
	}
	if nonBG < 50 {
		t.Fatalf("expected rich vector geometry pixels, found only %d non-background samples", nonBG)
	}

	// 6. Grid mode View renders node titles and chrome cleanly.
	_ = ed.SetMode(RenderGrid)
	gridView := ed.View()
	for _, want := range []string{"editor-test", "src", "typeset", "view", "INSPECTOR"} {
		if !strings.Contains(gridView, want) {
			t.Fatalf("grid View missing %q:\n%s", want, gridView)
		}
	}
}

func TestEditorMouseDragNodeGroupAndWireConnect(t *testing.T) {
	reg, profile := newTestRegistry()
	spec := newSampleSpec(t)

	var commits []nodegraph.SpecDiff
	ed := New(spec, reg, Options{
		BackendProfile: profile,
		Mode:           RenderGrid,
		Width:          120,
		Height:         36,
		ShowInspector:  false,
		Commit: func(_ *nodegraph.Spec, diff nodegraph.SpecDiff) error {
			commits = append(commits, diff)
			return nil
		},
	})
	defer func() {
		if cmd := ed.Close(); cmd != nil {
			_ = cmd()
		}
	}()

	// Helper to convert a world coordinate to terminal cell (X, Y) in Grid mode.
	worldToCell := func(wx, wy float64) (int, int) {
		c, r := ed.Camera().WorldToGrid(wx, wy)
		return c, r + 1 // +1 for header row
	}

	// 1. Drag node "view" by (+40, +40) world units -> RuntimeChanged MUST be false!
	viewIdx := ed.Scene().NodeByID["view"]
	vb := ed.Scene().Nodes[viewIdx].Bounds
	startX, startY := worldToCell(vb.X+40, vb.Y+10)
	endX, endY := startX+4, startY+2

	ed.Update(tea.MouseClickMsg{X: startX, Y: startY, Button: tea.MouseLeft})
	ed.Update(tea.MouseMotionMsg{X: endX, Y: endY, Button: tea.MouseLeft})
	ed.Update(tea.MouseReleaseMsg{X: endX, Y: endY, Button: tea.MouseLeft})

	if len(commits) != 1 {
		t.Fatalf("expected 1 commit after node drag, got %d", len(commits))
	}
	if commits[0].HasRuntimeChanges() {
		t.Fatalf("dragging a node must have HasRuntimeChanges()==false, got %+v", commits[0])
	}

	// 2. Drag group header "pipeline" -> moves both "src" and "typeset" together!
	srcBefore := ed.Spec().Nodes["src"].UI.X
	typBefore := ed.Spec().Nodes["typeset"].UI.X
	gb := ed.Scene().Groups[0].Bounds
	gx, gy := worldToCell(gb.X+12, gb.Y+6)
	ed.Update(tea.MouseClickMsg{X: gx, Y: gy, Button: tea.MouseLeft})
	ed.Update(tea.MouseMotionMsg{X: gx + 5, Y: gy + 1, Button: tea.MouseLeft})
	ed.Update(tea.MouseReleaseMsg{X: gx + 5, Y: gy + 1, Button: tea.MouseLeft})

	if ed.Spec().Nodes["src"].UI.X <= srcBefore || ed.Spec().Nodes["typeset"].UI.X <= typBefore {
		t.Fatalf("expected group drag to move both src and typeset: src=%.1f->%.1f typeset=%.1f->%.1f",
			srcBefore, ed.Spec().Nodes["src"].UI.X, typBefore, ed.Spec().Nodes["typeset"].UI.X)
	}

	// 3. Add a filter node, then drag a wire from filter.count (number) -> view.columns (number)!
	filterID, _, err := ed.AddNodeFromType(nodegraph.MustParseTypeID("transform/filter@1"))
	if err != nil {
		t.Fatalf("AddNodeFromType: %v", err)
	}
	if ed.LiveSynced() {
		t.Fatal("expected editor to be in DRAFT mode until filter.in required inlet is connected")
	}

	// Connect src.body -> filter.in first so filter is valid, then drag filter.count -> view.columns via mouse!
	if _, err := ed.ApplyEdits(nodegraph.Connect(
		nodegraph.PortRef{Node: "src", Port: "body"},
		nodegraph.PortRef{Node: filterID, Port: "in"},
		"",
	)); err != nil {
		t.Fatalf("Connect src.body -> filter.in: %v", err)
	}
	if !ed.LiveSynced() {
		t.Fatalf("expected LiveSynced()==true once required inlet connected, validationErr=%v", ed.ValidationError())
	}

	fIdx := ed.Scene().NodeByID[filterID]
	var countPort PortAnchor
	for _, out := range ed.Scene().Nodes[fIdx].Outlets {
		if out.Name == "count" {
			countPort = out
		}
	}
	vIdx := ed.Scene().NodeByID["view"]
	var colsPort PortAnchor
	for _, in := range ed.Scene().Nodes[vIdx].Inlets {
		if in.Name == "columns" {
			colsPort = in
		}
	}

	p0x, p0y := worldToCell(countPort.Center.X, countPort.Center.Y)
	p1x, p1y := worldToCell(colsPort.Center.X, colsPort.Center.Y)
	ed.Update(tea.MouseClickMsg{X: p0x, Y: p0y, Button: tea.MouseLeft})
	ed.Update(tea.MouseMotionMsg{X: p1x, Y: p1y, Button: tea.MouseLeft})
	ed.Update(tea.MouseReleaseMsg{X: p1x, Y: p1y, Button: tea.MouseLeft})

	wantEdge := nodegraph.EdgeSpec{
		From: nodegraph.PortRef{Node: filterID, Port: "count"},
		To:   nodegraph.PortRef{Node: "view", Port: "columns"},
	}
	if !slices.Contains(ed.Spec().Edges, wantEdge) {
		t.Fatalf("expected mouse wire drag to connect %v; edges=%v", wantEdge, ed.Spec().Edges)
	}

	// 4. Incompatible wire (typeset.document -> view.columns) is rejected fail-closed!
	if _, err := ed.ApplyEdits(nodegraph.Connect(
		nodegraph.PortRef{Node: "typeset", Port: "document"},
		nodegraph.PortRef{Node: "view", Port: "columns"},
		"",
	)); !errors.Is(err, nodegraph.ErrTypeMismatch) {
		t.Fatalf("expected ErrTypeMismatch, got %v", err)
	}
}

func TestEditorSpliceInspectorUndoRedoAndHostRollback(t *testing.T) {
	reg, profile := newTestRegistry()
	spec := newSampleSpec(t)

	denyEvilCap := false
	ed := New(spec, reg, Options{
		BackendProfile: profile,
		Mode:           RenderGrid,
		Width:          120,
		Height:         32,
		ShowInspector:  true,
		Commit: func(next *nodegraph.Spec, _ nodegraph.SpecDiff) error {
			if denyEvilCap {
				for _, n := range next.Nodes {
					for _, c := range n.Capabilities {
						if c.Scope == "evil.example.com" {
							return errors.New("capability denied: net:evil.example.com")
						}
					}
				}
			}
			return nil
		},
	})
	defer func() {
		if cmd := ed.Close(); cmd != nil {
			_ = cmd()
		}
	}()

	// 1. Select edge src.body -> typeset.json and splice transform/filter@1 in one atomic edit!
	ed.SelectEdge(nodegraph.EdgeSpec{
		From: nodegraph.PortRef{Node: "src", Port: "body"},
		To:   nodegraph.PortRef{Node: "typeset", Port: "json"},
	})
	filterID, _, err := ed.SpliceNodeOnSelectedEdge(nodegraph.MustParseTypeID("transform/filter@1"))
	if err != nil {
		t.Fatalf("SpliceNodeOnSelectedEdge: %v", err)
	}
	if !ed.LiveSynced() {
		t.Fatalf("atomic splice should stay LiveSynced, got err=%v", ed.ValidationError())
	}

	// 2. Edit filter params via Inspector keyboard flow: toggle case_sensitive (bool) & cycle mode (enum).
	ed.SelectNode(filterID)
	ed.Update(tea.KeyPressMsg{Code: 'i', Text: "i"}) // focus inspector
	// Items: [0]=Label, [1]=Collapsed, [2]=Capabilities, [3]=keyword, [4]=case_sensitive, [5]=mode
	for range 4 {
		ed.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	ed.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // toggle case_sensitive -> true
	if got := ed.Spec().Nodes[filterID].Params["case_sensitive"]; got != true {
		t.Fatalf("case_sensitive = %v, want true", got)
	}
	ed.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	ed.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // cycle mode include -> exclude
	if got := ed.Spec().Nodes[filterID].Params["mode"]; got != "exclude" {
		t.Fatalf("mode = %v, want exclude", got)
	}

	// Edit keyword via inline text field ("wazero").
	ed.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	ed.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	ed.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // start editing keyword
	ed.Update(tea.KeyPressMsg{Code: 'w', Text: "wazero"})
	ed.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // commit keyword
	if got := ed.Spec().Nodes[filterID].Params["keyword"]; got != "wazero" {
		t.Fatalf("keyword = %v, want wazero", got)
	}

	// 3. Host CommitFunc rejection rolls back atomically!
	denyEvilCap = true
	beforeRollbackYAML, _ := nodegraph.MarshalYAML(ed.Spec())
	_, err = ed.ApplyEdits(
		nodegraph.SetParam("src", "url", "https://evil.example.com/feed.json"),
		nodegraph.SetCapabilities("src", nodegraph.MustParseCapability("net:evil.example.com")),
	)
	if err == nil {
		t.Fatal("expected host capability denial to reject edit")
	}
	afterRollbackYAML, _ := nodegraph.MarshalYAML(ed.Spec())
	if string(beforeRollbackYAML) != string(afterRollbackYAML) {
		t.Fatal("host-rejected edit mutated editor spec")
	}
	denyEvilCap = false

	// 4. Undo & Redo walk back and forth cleanly.
	if _, err := ed.Undo(); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if got := ed.Spec().Nodes[filterID].Params["keyword"]; got == "wazero" {
		t.Fatalf("expected Undo to revert keyword=wazero, got %v", got)
	}
	if _, err := ed.Redo(); err != nil {
		t.Fatalf("Redo: %v", err)
	}
	if got := ed.Spec().Nodes[filterID].Params["keyword"]; got != "wazero" {
		t.Fatalf("expected Redo to restore keyword=wazero, got %v", got)
	}
}

func FuzzEditorInteractions(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	f.Add([]byte{5, 12, 3, 8, 1, 14, 9, 2, 6, 11, 4, 7, 13, 0})

	reg, profile := newTestRegistry()

	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 48 {
			ops = ops[:48]
		}
		base, err := nodegraph.ParseYAML([]byte("version: 1\nname: fuzz\nnodes:\n  src:\n    type: source/http@1\n    capabilities: [net:example.com]\n    params:\n      url: https://example.com/a\n  typeset:\n    type: transform/typeset@1\n  view:\n    type: surface/view@1\nedges:\n  - from: src.body\n    to: typeset.json\n  - from: typeset.document\n    to: view.document\n"))
		if err != nil {
			t.Fatal(err)
		}

		ed := New(base, reg, Options{
			BackendProfile: profile,
			Mode:           RenderGrid,
			Width:          96,
			Height:         28,
			ShowInspector:  true,
		})
		defer func() {
			if cmd := ed.Close(); cmd != nil {
				_ = cmd()
			}
		}()

		keys := []string{"a", "c", "i", "v", "G", "z", "L", "0", "+", "-", "n", "e", "x", "u", "U", "?"}

		for idx, b := range ops {
			switch b % 5 {
			case 0:
				k := keys[int(b>>3)%len(keys)]
				ed.Update(tea.KeyPressMsg{Code: rune(k[0]), Text: k})
			case 1:
				ed.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			case 2:
				ed.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
			case 3:
				x := int(b) % 96
				y := (idx * 7) % 28
				ed.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
				ed.Update(tea.MouseMotionMsg{X: (x + 6) % 96, Y: (y + 3) % 28, Button: tea.MouseLeft})
				ed.Update(tea.MouseReleaseMsg{X: (x + 6) % 96, Y: (y + 3) % 28, Button: tea.MouseLeft})
			case 4:
				_ = ed.View()
			}

			// Invariant 1: Current spec must always serialize canonically without error.
			cur := ed.Spec()
			if _, err := nodegraph.MarshalYAML(cur); err != nil {
				t.Fatalf("step %d produced unserializable spec: %v", idx, err)
			}
			// Invariant 2: Whenever LiveSynced is true, Validate must pass with 0 issues.
			if ed.LiveSynced() {
				if _, err := nodegraph.Validate(cur, reg, nodegraph.ValidateOptions{Backend: &profile}); err != nil {
					t.Fatalf("step %d LiveSynced==true but Validate failed: %v", idx, err)
				}
			}
		}
	})
}
