// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"nimbleterminal.dev/ntlayout"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestLayoutSurfaceMultiStreamTermAndPxComposition(t *testing.T) {
	specYAML := []byte(`version: 1
name: layout-multi-stream
nodes:
  app:
    type: surface/layout@1
    params:
      backend: both
      mode: glyph
      border_style: rounded
      merge_borders: true
      columns: 96
      rows: 24
      width: 480
      height: 280
      title: Nebula Composed App
      slot_map: "slot_a=header,slot_b=main,slot_c=sidebar,slot_d=footer"
      layout: |
        ntlayout: "1"
        id: multi-stream-app
        vars:
          $sidebar: "32ch"
        root:
          id: root
          display: grid
          width: "100%"
          height: "100%"
          rows: "3row 1fr 3row"
          children:
            - id: hdr
              slot: header
              border: "1"
            - id: mid
              display: grid
              columns: "1fr $sidebar"
              breakpoints:
                - when:
                    max-width: "70ch"
                  columns: "1fr"
                  rows: "1fr 6row"
              children:
                - id: main-box
                  slot: main
                  border: "1"
                  overflow:
                    x: clip
                    y: clip
                - id: side-box
                  display: flex
                  flex-direction: column
                  children:
                    - id: preview-box
                      slot: sidebar
                      flex-grow: 1
                      border: "1"
                    - id: ticker-box
                      slot: ticker
                      height: "3row"
                      border: "1"
            - id: ftr
              slot: footer
              border: "1"
  sink_log:
    type: surface/log@1
edges:
  - from: app.rendered
    to: sink_log.in
`)

	parsedSpec, err := nodegraph.ParseYAML(specYAML)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC))
	var outBuf bytes.Buffer
	eng, err := nebula.NewEngine(parsedSpec, DefaultCatalog(), nebula.EngineOptions{
		Clock:  clk,
		Output: &outBuf,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()
	defer func() {
		cancel()
		<-runDone
	}()

	// Construct typed payloads for slot_a (ANSI string), slot_b (Table), slot_c (RGBA8 Frame),
	// slot_d (HTML Document), and panels (JSON object for "ticker").
	hdrVal := nebula.MustStringValue("\x1b[1;36mNEBULA OPS TERMINAL\x1b[0m · LIVE CLUSTER")

	tbl, err := nebula.NewTable("metrics", "", []nebula.Column{
		{Name: "service", Kind: nebula.ColumnString, Strings: []string{"ingestor", "solver", "renderer"}},
		{Name: "rps", Kind: nebula.ColumnNumber, Numbers: []float64{1420.5, 980.0, 60.0}},
		{Name: "healthy", Kind: nebula.ColumnBool, Bools: []bool{true, true, true}},
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	tblVal, err := nebula.TableValue(tbl)
	if err != nil {
		t.Fatalf("TableValue: %v", err)
	}

	rgba := image.NewRGBA(image.Rect(0, 0, 32, 16))
	for y := range 16 {
		for x := range 32 {
			rgba.SetRGBA(x, y, color.RGBA{R: uint8(x * 7), G: 180, B: uint8(y * 14), A: 255})
		}
	}
	frm, err := nebula.NewRGBAFrame(rgba)
	if err != nil {
		t.Fatalf("NewRGBAFrame: %v", err)
	}
	frmVal, err := nebula.FrameValue(frm)
	if err != nil {
		t.Fatalf("FrameValue: %v", err)
	}

	doc, err := nebula.NewDocument("Footer", []byte(`<p>Status: <b>ALL GREEN</b> · Region us-east</p>`))
	if err != nil {
		t.Fatalf("NewDocument: %v", err)
	}
	docVal, err := nebula.DocumentValue(doc)
	if err != nil {
		t.Fatalf("DocumentValue: %v", err)
	}

	panelsVal, err := nebula.JSONValue([]byte(`{"ticker":"BTC 98420 · ETH 3410"}`))
	if err != nil {
		t.Fatalf("JSONValue: %v", err)
	}

	for inlet, val := range map[string]nebula.Value{
		"slot_a": hdrVal,
		"slot_b": tblVal,
		"slot_c": frmVal,
		"slot_d": docVal,
		"panels": panelsVal,
	} {
		if err := eng.SendInput(ctx, "app", inlet, val); err != nil {
			t.Fatalf("SendInput(%s): %v", inlet, err)
		}
	}
	_ = eng.Barrier(ctx)
	_, _ = clk.Advance(ctx, 20*time.Millisecond)
	_ = eng.Barrier(ctx)

	rawNode, ok := eng.Node("app")
	if !ok {
		t.Fatal("missing app node")
	}
	surf := rawNode.(*LayoutSurface)
	if surf.RenderCount() != 1 {
		t.Fatalf("RenderCount = %d, want 1", surf.RenderCount())
	}

	tty1 := surf.LastTTY()
	plain1 := ansi.Strip(tty1)
	for _, want := range []string{
		"Nebula Composed App",
		"NEBULA OPS TERMINAL",
		"ingestor",
		"1420.5",
		"BTC 98420",
		"ALL GREEN",
		"╭",
		"┼",
	} {
		if !strings.Contains(plain1, want) {
			t.Fatalf("expected composed terminal output to contain %q, got:\n%s", want, plain1)
		}
	}

	composedFrame := surf.LastFrame()
	if composedFrame == nil || composedFrame.Width() != 480 || composedFrame.Height() != 280 {
		t.Fatalf("expected 480x280 LastFrame, got %+v", composedFrame)
	}

	// Verify byte-for-byte determinism when re-rendering identical state!
	if err := eng.SendInput(ctx, "app", "slot_a", hdrVal); err != nil {
		t.Fatalf("SendInput(repeat): %v", err)
	}
	_ = eng.Barrier(ctx)
	_, _ = clk.Advance(ctx, 20*time.Millisecond)
	_ = eng.Barrier(ctx)
	if surf.LastTTY() != tty1 {
		t.Fatal("expected byte-for-byte deterministic TTY output across identical frames")
	}
	if !bytes.Equal(surf.LastFrame().RGBA().Pix, composedFrame.RGBA().Pix) {
		t.Fatal("expected byte-for-byte deterministic RGBA frame across identical frames")
	}

	// Test cold runtime $vars override + narrow <70ch responsive breakpoint collapse!
	varsVal, _ := nebula.JSONValue([]byte(`{"$sidebar":"24ch"}`))
	colsVal, _ := nebula.NumberValue(64)
	if err := eng.SendInput(ctx, "app", "vars", varsVal); err != nil {
		t.Fatal(err)
	}
	if err := eng.SendInput(ctx, "app", "columns", colsVal); err != nil {
		t.Fatal(err)
	}
	if err := eng.SendInput(ctx, "app", "slot_a", hdrVal); err != nil {
		t.Fatal(err)
	}
	_ = eng.Barrier(ctx)
	_, _ = clk.Advance(ctx, 20*time.Millisecond)
	_ = eng.Barrier(ctx)

	solvedNarrow := surf.LastTermSolved()
	if solvedNarrow.Cols != 64 {
		t.Fatalf("expected solved Cols=64 after cold columns override, got %d", solvedNarrow.Cols)
	}
	mainID := surf.termSlots["main"][0]
	mainBox, ok := solvedNarrow.Box(mainID)
	if !ok || mainBox.Outer.Width != 64 {
		t.Fatalf("expected <70ch breakpoint to stack main-box to full 64 cols, got %+v (ok=%v)", mainBox.Outer, ok)
	}
}

func TestLayoutSurfaceFailClosedValidation(t *testing.T) {
	// 1. Physical spatial meter unit ("1.5m") must fail closed on surface/layout@1 init.
	_, err := newLayoutSurfaceNode(nebula.NodeInit{
		ID:   "bad-unit",
		Type: LayoutSurfaceID,
		Params: nebula.NewParams(map[string]any{
			"layout": `{"ntlayout":"1","root":{"width":"1.5m","slot":"slot_a"}}`,
		}),
	})
	if !errors.Is(err, nodegraph.ErrInvalidParam) {
		t.Fatalf("expected ErrInvalidParam on 1.5m unit, got %v", err)
	}
	var unitErr *ntlayout.UnitError
	if !errors.As(err, &unitErr) && !strings.Contains(err.Error(), "m") {
		t.Fatalf("expected unit error mentioning 'm', got %v", err)
	}

	// 2. Invalid slot_map key must fail closed.
	_, err = newLayoutSurfaceNode(nebula.NodeInit{
		ID:   "bad-slot-map",
		Type: LayoutSurfaceID,
		Params: nebula.NewParams(map[string]any{
			"slot_map": "slot_z=header",
		}),
	})
	if !errors.Is(err, nodegraph.ErrInvalidParam) {
		t.Fatalf("expected ErrInvalidParam on invalid slot_map key, got %v", err)
	}

	// 3. YAML anchors/aliases in layout spec must fail closed.
	_, err = newLayoutSurfaceNode(nebula.NodeInit{
		ID:   "bad-yaml-anchor",
		Type: LayoutSurfaceID,
		Params: nebula.NewParams(map[string]any{
			"layout": "ntlayout: \"1\"\nroot: &a\n  slot: slot_a\n",
		}),
	})
	if !errors.Is(err, nodegraph.ErrInvalidParam) {
		t.Fatalf("expected ErrInvalidParam on YAML anchor, got %v", err)
	}

	// 4. Runtime recursive $vars JSON on cold "vars" inlet must fail closed with ErrInvalidValue.
	rawNode, err := newLayoutSurfaceNode(nebula.NodeInit{
		ID:     "good",
		Type:   LayoutSurfaceID,
		Params: nebula.NewParams(map[string]any{"mode": "discard"}),
	})
	if err != nil {
		t.Fatalf("newLayoutSurfaceNode: %v", err)
	}
	surf := rawNode.(*LayoutSurface)
	badVars, _ := nebula.JSONValue([]byte(`{"$sidebar":"$other"}`))
	state := nebula.NewInletState(map[string]nebula.Value{
		"slot_a": nebula.MustStringValue("hi"),
		"vars":   badVars,
	})
	err = surf.OnFrame(context.Background(), nebula.FrameTick{Seq: 1}, state, &fuzzCollectEmitter{})
	if !errors.Is(err, nebula.ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue on recursive runtime $var, got %v", err)
	}
}
