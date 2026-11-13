// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula_test

import (
	"context"
	"image"
	"image/color"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

func TestEngineOutletTapGPUTextureAndReplay(t *testing.T) {
	specYAML := `version: 1
name: gpu-tap-test
nodes:
  gen:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: plasma
      width: 160
      height: 90
  filt:
    type: gpu/filter@1
    capabilities: [gpu]
    params:
      effect: vignette
      strength: 0.6
  surf:
    type: surface/image@1
    params:
      mode: discard
edges:
  - from: gen.texture
    to: filt.texture
  - from: filt.texture
    to: surf.frame
    kind: frame
`
	spec, err := nodegraph.ParseYAML([]byte(specYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Unix(0, 0))
	var (
		mu     sync.Mutex
		events []nebula.OutletTapEvent
	)

	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Clock: clk,
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{{Kind: "gpu"}},
			GPUBackend: nebula.GPUBackendSoftware,
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	// Frame 1 with NO tap active: PreviewReads must remain 0 and Downloads == 1 (for filt->surf coercion).
	if err := eng.SendInput(ctx, "gen", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatalf("Advance 1: %v", err)
	}
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatalf("Advance 2: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier 1: %v", err)
	}

	gs1 := eng.GPUStats()
	if gs1.PreviewReads != 0 {
		t.Fatalf("unprobed PreviewReads = %d, want 0", gs1.PreviewReads)
	}
	baseDownloads := gs1.Downloads

	// Attach tap while Engine is idle with ReplayCached: true!
	// "gen" gets downscaled to fit 64x64 (160x90 -> 64x36); "filt" is in FullResNodes (stays 160x90).
	eng.SetTap(nebula.TapConfig{
		WatchedNodes: map[string]string{
			"gen":  "texture",
			"filt": "*",
		},
		FullResNodes:     map[string]bool{"filt": true},
		MaxPreviewWidth:  64,
		MaxPreviewHeight: 64,
		ReplayCached:     true,
	}, func(ev nebula.OutletTapEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after SetTap: %v", err)
	}

	mu.Lock()
	gotReplay := append([]nebula.OutletTapEvent(nil), events...)
	mu.Unlock()

	if len(gotReplay) != 2 {
		t.Fatalf("replay tap events = %d, want 2: %+v", len(gotReplay), gotReplay)
	}
	if gotReplay[0].NodeID != "gen" || gotReplay[1].NodeID != "filt" {
		t.Fatalf("unexpected topological replay order: %s then %s", gotReplay[0].NodeID, gotReplay[1].NodeID)
	}
	if gotReplay[0].Frame == nil || gotReplay[0].Frame.Width() != 64 || gotReplay[0].Frame.Height() != 36 {
		t.Fatalf("gen downscaled preview = %v, want 64x36", gotReplay[0].Frame)
	}
	if gotReplay[1].Frame == nil || gotReplay[1].Frame.Width() != 160 || gotReplay[1].Frame.Height() != 90 {
		t.Fatalf("filt full-res preview = %v, want 160x90", gotReplay[1].Frame)
	}

	gs2 := eng.GPUStats()
	if gs2.Downloads != baseDownloads {
		t.Fatalf("GPUStats.Downloads changed during preview tap: got %d, want %d", gs2.Downloads, baseDownloads)
	}
	if gs2.PreviewReads != 2 {
		t.Fatalf("GPUStats.PreviewReads = %d, want 2", gs2.PreviewReads)
	}

	// ClearTap disables subsequent tap callbacks.
	eng.ClearTap()
	if err := eng.SendInput(ctx, "gen", "trigger", nebula.BangValue()); err != nil {
		t.Fatalf("SendInput 2: %v", err)
	}
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatalf("Advance 3: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after ClearTap: %v", err)
	}
	mu.Lock()
	afterClear := len(events)
	mu.Unlock()
	if afterClear != 2 {
		t.Fatalf("events after ClearTap = %d, want 2", afterClear)
	}

	eng.Stop()
	if err := <-done; err != nil {
		t.Fatalf("Engine.Run: %v", err)
	}
}

func TestFormatValuePreviewTypes(t *testing.T) {
	ctx := context.Background()

	// 1. Number
	nv, _ := nebula.NumberValue(42.5)
	tty, lines, sum, num, hasNum := nebula.FormatValuePreview(ctx, nv, 60, 12)
	if !hasNum || num != 42.5 || !strings.Contains(tty, "42.5") || sum != "42.5" || len(lines) != 1 {
		t.Fatalf("Number preview mismatch: tty=%q sum=%q num=%v hasNum=%v", tty, sum, num, hasNum)
	}

	// 2. Table
	tbl, err := nebula.NewTable("metrics", "", []nebula.Column{
		{Name: "service", Kind: nebula.ColumnString, Strings: []string{"api", "gpu", "db"}},
		{Name: "p95_ms", Kind: nebula.ColumnNumber, Numbers: []float64{4.2, 1.8, 9.5}},
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	tv, _ := nebula.TableValue(tbl)
	tty, lines, sum, _, _ = nebula.FormatValuePreview(ctx, tv, 64, 10)
	if !strings.Contains(sum, "metrics") || !strings.Contains(tty, "service") || !strings.Contains(tty, "p95_ms") || len(lines) < 5 {
		t.Fatalf("Table preview mismatch: sum=%q\ntty:\n%s", sum, tty)
	}

	// 3. JSON
	jv, _ := nebula.JSONValue([]byte(`{"effect":"chroma_key","strength":0.92}`))
	tty, _, sum, _, _ = nebula.FormatValuePreview(ctx, jv, 64, 10)
	if !strings.Contains(sum, "2 keys") || !strings.Contains(tty, "\"chroma_key\"") {
		t.Fatalf("JSON preview mismatch: sum=%q tty=%q", sum, tty)
	}

	// 4. Document
	doc, err := nebula.NewDocument("Preview Title", []byte(`<h1>Nebula Tap</h1><p>Intermediate preview works.</p>`))
	if err != nil {
		t.Fatalf("NewDocument: %v", err)
	}
	dv, _ := nebula.DocumentValue(doc)
	tty, _, sum, _, _ = nebula.FormatValuePreview(ctx, dv, 60, 12)
	if !strings.Contains(sum, "Preview Title") || !strings.Contains(tty, "Nebula Tap") {
		t.Fatalf("Document preview mismatch: sum=%q tty=%q", sum, tty)
	}

	// 5. Frame + DownscaleFrame
	rgba := image.NewRGBA(image.Rect(0, 0, 200, 100))
	rgba.SetRGBA(10, 10, color.RGBA{R: 255, G: 80, B: 40, A: 255})
	frm, err := nebula.NewRGBAFrame(rgba)
	if err != nil {
		t.Fatalf("NewRGBAFrame: %v", err)
	}
	scaled := nebula.DownscaleFrame(frm, 50, 50)
	if scaled.Width() != 50 || scaled.Height() != 25 {
		t.Fatalf("DownscaleFrame dims = %dx%d, want 50x25", scaled.Width(), scaled.Height())
	}
}
