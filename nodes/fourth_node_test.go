// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func TestFourthNodeSpecOnlySpliceAndDualSurface(t *testing.T) {
	for _, previewEdgeKind := range []string{"signal", "frame"} {
		t.Run("edge_"+previewEdgeKind, func(t *testing.T) {
			servedCh := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { servedCh <- struct{}{} }()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"page": 0,
					"hits": [
						{"objectID": "101", "title": "NimbleTerminal: Composable Vector Surfaces in Go", "url": "https://nimbleterminal.dev/nebula", "author": "evan", "points": 412, "num_comments": 138},
						{"objectID": "102", "title": "Cooking Sourdough at High Altitude", "url": "https://bread.example.com", "author": "baker", "points": 88, "num_comments": 24},
						{"objectID": "103", "title": "Sandboxed WASI Modules in Pure Go", "url": "https://wazero.io", "author": "wasm_fan", "points": 215, "num_comments": 61}
					]
				}`))
			}))
			defer srv.Close()

			specYAML := fmt.Sprintf(`version: 1
name: m3-fourth-node-%s
nodes:
  hn:
    type: source/http@1
    capabilities: [net:127.0.0.1]
    params:
      url: %q
      poll: 0s
  filter:
    type: transform/filter@1
    params:
      keyword: "go"
      field: "title"
  matched_log:
    type: surface/log@1
    params:
      prefix: matched
  typeset:
    type: transform/hn-typesetter@1
    params:
      limit: 10
      title: "Filtered Go Stories"
  view:
    type: surface/nthtml@1
    params:
      mode: tty
      columns: 80
  raster:
    type: surface/nthtml@1
    params:
      mode: raster
      width: 420
  preview:
    type: surface/image@1
    params:
      mode: halfblock
      columns: 44
      max_rows: 20
      title: "Raster Preview"
edges:
  - from: hn.body
    to: filter.in
  - from: filter.count
    to: matched_log.in
  - from: filter.out
    to: typeset.json
  - from: typeset.document
    to: view.document
  - from: typeset.document
    to: raster.document
  - from: raster.frame
    to: preview.frame
    kind: %s
`, previewEdgeKind, srv.URL+"/api/v1/search", previewEdgeKind)

			spec, err := nodegraph.ParseYAML([]byte(specYAML))
			if err != nil {
				t.Fatalf("ParseYAML: %v", err)
			}

			clk := nebula.NewManualClock(time.Unix(0, 0))
			var outBuf bytes.Buffer
			eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
				Clock: clk,
				Policy: nebula.Policy{
					Grants:          []nodegraph.Capability{nodegraph.MustParseCapability("net:127.0.0.1")},
					AllowPrivateNet: true,
				},
				Output:               &outBuf,
				StopAfterFirstRender: true,
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}

			ttyNode, ok := eng.Node("view")
			if !ok {
				t.Fatal("missing view node")
			}
			rasterNode, ok := eng.Node("raster")
			if !ok {
				t.Fatal("missing raster node")
			}
			previewNode, ok := eng.Node("preview")
			if !ok {
				t.Fatal("missing preview node")
			}
			ttyView := ttyNode.(*NTHTMLSurface)
			rasterView := rasterNode.(*NTHTMLSurface)
			previewSurf := previewNode.(*ImageSurface)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			done := make(chan error, 1)
			go func() {
				done <- eng.Run(ctx)
			}()

			// Wait deterministically for the entire HTTP -> filter -> typeset wave (7 emissions)
			// to settle and mark FrameBound nodes dirty before advancing a single frame tick.
			<-servedCh
			for eng.Stats().Emitted < 7 {
				if err := eng.Barrier(ctx); err != nil {
					t.Fatalf("Barrier before tick 1: %v", err)
				}
			}
			if err := eng.Barrier(ctx); err != nil {
				t.Fatalf("Barrier settle before tick 1: %v", err)
			}

			if ttyView.RenderCount() != 0 || rasterView.RenderCount() != 0 || previewSurf.RenderCount() != 0 {
				t.Fatalf(
					"FrameBound nodes rendered before first clock tick: view=%d raster=%d preview=%d",
					ttyView.RenderCount(),
					rasterView.RenderCount(),
					previewSurf.RenderCount(),
				)
			}

			// Tick 1:
			if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
				t.Fatalf("clk.Advance tick 1: %v", err)
			}

			if previewEdgeKind == "signal" {
				// On a signal edge, topological frame ordering evaluates raster then preview in tick 1,
				// satisfying StopAfterFirstRender immediately.
				if err := <-done; err != nil {
					t.Fatalf("Engine.Run (signal): %v", err)
				}
				if gotFrames := eng.Stats().Frames; gotFrames != 1 {
					t.Fatalf("signal-chained FrameBound nodes settled in %d frames, want 1", gotFrames)
				}
			} else {
				// On a frame edge, tick 1 renders view and raster and latches raster.frame in frameMailbox;
				// preview MUST NOT have rendered yet.
				if err := eng.Barrier(ctx); err != nil {
					t.Fatalf("Barrier after tick 1 (frame): %v", err)
				}
				if gotFrames := eng.Stats().Frames; gotFrames != 1 {
					t.Fatalf("Frames after tick 1 = %d, want 1", gotFrames)
				}
				if ttyView.RenderCount() != 1 || rasterView.RenderCount() != 1 {
					t.Fatalf("expected view=1 raster=1 after tick 1, got view=%d raster=%d", ttyView.RenderCount(), rasterView.RenderCount())
				}
				if previewSurf.RenderCount() != 0 {
					t.Fatalf("preview rendered on tick 1 across kind: frame edge (RenderCount=%d), want 0", previewSurf.RenderCount())
				}

				// Tick 2 flushes frameMailbox into preview, renders preview, and triggers auto-stop.
				if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
					t.Fatalf("clk.Advance tick 2: %v", err)
				}
				if err := <-done; err != nil {
					t.Fatalf("Engine.Run (frame): %v", err)
				}
				if gotFrames := eng.Stats().Frames; gotFrames != 2 {
					t.Fatalf("frame-chained FrameBound nodes settled in %d frames, want 2", gotFrames)
				}
			}

			if ttyView.RenderCount() != 1 || rasterView.RenderCount() != 1 || previewSurf.RenderCount() != 1 {
				t.Fatalf(
					"unexpected final RenderCounts: view=%d raster=%d preview=%d",
					ttyView.RenderCount(),
					rasterView.RenderCount(),
					previewSurf.RenderCount(),
				)
			}

			out := outBuf.String()
			if !strings.Contains(out, "matched: number(2)") {
				t.Errorf("expected matched: number(2) log output, got:\n%s", out)
			}
			if !strings.Contains(out, "Composable Vector Surfaces in Go") || !strings.Contains(out, "Sandboxed WASI Modules in Pure Go") {
				t.Errorf("expected both Go stories in TTY output, got:\n%s", out)
			}
			if strings.Contains(out, "Sourdough") {
				t.Errorf("non-matching story leaked past transform/filter@1:\n%s", out)
			}
			ansi := previewSurf.LastANSI()
			if !strings.Contains(ansi, "Raster Preview") || !strings.Contains(ansi, "\x1b[48;2;") || !strings.Contains(ansi, "▄") {
				t.Errorf("expected truecolor half-block ANSI output from surface/image@1, got:\n%q", ansi)
			}
		})
	}
}

func TestFilterTransformColdKeywordByteVerbatimAndModes(t *testing.T) {
	// Include >2^53 integer ID, internal spacing, unescaped '<', \u escape, and unsorted nested keys.
	elem1 := `{"id": 9007199254740993, "title": "Go <3", "meta": {"z": 1, "tags": ["\u0067o", "wasm"], "a": 2}}`
	elem2 := `{"id": 2, "title": "Rust GPU", "meta": {"tags": ["rust", "gpu"]}}`
	elem3 := `{"id": 3, "title": "go tui", "meta": {"tags": ["go", "tui"]}}`
	payloadBytes := []byte(fmt.Sprintf(
		"{\n  \"z_meta\": { \"keep_spaces\":  true },\n  \"a_meta\": \"ok\",\n  \"items\": [\n    %s,\n    %s,\n    %s\n  ]\n}",
		elem1, elem2, elem3,
	))

	emitBytesID := nodegraph.MustParseTypeID("source/test-bytes@1")
	captureID := nodegraph.MustParseTypeID("surface/test-capture@1")
	cat := DefaultCatalog()
	if err := cat.Register(nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       emitBytesID,
			Outlets:  []nodegraph.PortDef{{Name: "body", Type: nodegraph.TypeBytes}},
			Backends: []string{nebula.BackendName},
		},
		Factory: func(nebula.NodeInit) (nebula.Node, error) {
			return nopNode{}, nil
		},
	}); err != nil {
		t.Fatalf("Register test emitter: %v", err)
	}
	var (
		capMu       sync.Mutex
		capturedRaw []byte
	)
	if err := cat.Register(nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       captureID,
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeJSON, Required: true}},
			Backends: []string{nebula.BackendName},
		},
		Factory: func(nebula.NodeInit) (nebula.Node, error) {
			return captureJSONSinkFunc(func(b []byte) {
				capMu.Lock()
				capturedRaw = append([]byte(nil), b...)
				capMu.Unlock()
			}), nil
		},
	}); err != nil {
		t.Fatalf("Register test capture sink: %v", err)
	}

	hotColdSpecYAML := `version: 1
name: hot-cold-wiring
nodes:
  kw_src:
    type: source/test-bytes@1
  data_src:
    type: source/test-bytes@1
  filter:
    type: transform/filter@1
    params:
      keyword: "rust"
      field: "meta.tags"
  log_count:
    type: surface/log@1
    params:
      prefix: count
  capture:
    type: surface/test-capture@1
edges:
  - from: kw_src.body
    to: filter.keyword
  - from: data_src.body
    to: filter.in
  - from: filter.count
    to: log_count.in
  - from: filter.out
    to: capture.in
`
	hcSpec, err := nodegraph.ParseYAML([]byte(hotColdSpecYAML))
	if err != nil {
		t.Fatalf("ParseYAML hot-cold: %v", err)
	}

	var outBuf bytes.Buffer
	hcEng, err := nebula.NewEngine(hcSpec, cat, nebula.EngineOptions{
		Clock:  nebula.NewManualClock(time.Unix(0, 0)),
		Output: &outBuf,
	})
	if err != nil {
		t.Fatalf("NewEngine hot-cold: %v", err)
	}

	hcCtx, hcCancel := context.WithCancel(context.Background())
	hcDone := make(chan error, 1)
	go func() {
		hcDone <- hcEng.Run(hcCtx)
	}()

	beforeCold := hcEng.Stats().ColdUpdates

	// 1. Inject new keyword "go" on kw_src.body -> cold inlet filter.keyword: MUST NOT fire filter!
	if err := hcEng.Inject(hcCtx, "kw_src", "body", nebula.BytesValue([]byte("go"))); err != nil {
		t.Fatalf("Inject cold keyword: %v", err)
	}
	if got := outBuf.String(); got != "" {
		t.Fatalf("cold keyword inlet unexpectedly triggered filter emission: %q", got)
	}
	if hcEng.Stats().ColdUpdates != beforeCold+1 {
		t.Fatalf("ColdUpdates = %d, want %d", hcEng.Stats().ColdUpdates, beforeCold+1)
	}

	// 2. Inject JSON envelope on data_src.body -> hot inlet filter.in: MUST fire with keyword="go" (2 matches),
	// sort top-level envelope keys (a_meta, items, z_meta), and keep matched elements + sibling values byte-verbatim!
	if err := hcEng.Inject(hcCtx, "data_src", "body", nebula.BytesValue(payloadBytes)); err != nil {
		t.Fatalf("Inject hot data: %v", err)
	}
	if !strings.Contains(outBuf.String(), "count: number(2)") {
		t.Fatalf("expected 2 matches for cold keyword 'go', got: %q", outBuf.String())
	}

	capMu.Lock()
	gotJSON := string(capturedRaw)
	capMu.Unlock()
	wantJSON := fmt.Sprintf(`{"a_meta":"ok","items":[%s,%s],"z_meta":{ "keep_spaces":  true }}`, elem1, elem3)
	if gotJSON != wantJSON {
		t.Fatalf("filtered JSON is not byte-verbatim / deterministically sorted:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
	}

	hcCancel()
	if err := <-hcDone; err != nil {
		t.Fatalf("hcEng.Run: %v", err)
	}

	// 3. Verify case_sensitive and invert modes on top-level arrays.
	topArr := []byte(fmt.Sprintf("[ %s , %s , %s ]", elem1, elem2, elem3))

	csNode, err := newFilterTransformNode(nebula.NodeInit{
		ID:   "cs",
		Type: FilterTransformID,
		Params: nebula.NewParams(map[string]any{
			"keyword":        "Go",
			"field":          "title",
			"case_sensitive": true,
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	csOut, csKept, csTotal, err := csNode.(*filterTransformNode).filterPayload(context.Background(), topArr, "Go")
	if err != nil {
		t.Fatalf("case_sensitive filterPayload: %v", err)
	}
	if csKept != 1 || csTotal != 3 || string(csOut) != "["+elem1+"]" {
		t.Fatalf("case_sensitive mismatch: kept=%d total=%d out=%s", csKept, csTotal, csOut)
	}

	invNode, err := newFilterTransformNode(nebula.NodeInit{
		ID:   "inv",
		Type: FilterTransformID,
		Params: nebula.NewParams(map[string]any{
			"keyword": "go",
			"field":   "title",
			"invert":  true,
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	invOut, invKept, invTotal, err := invNode.(*filterTransformNode).filterPayload(context.Background(), topArr, "go")
	if err != nil {
		t.Fatalf("invert filterPayload: %v", err)
	}
	if invKept != 1 || invTotal != 3 || string(invOut) != "["+elem2+"]" {
		t.Fatalf("invert mismatch: kept=%d total=%d out=%s", invKept, invTotal, invOut)
	}

	// Empty keyword with invert=true drops all elements cleanly to [].
	emptyInvOut, emptyInvKept, emptyInvTotal, err := invNode.(*filterTransformNode).filterPayload(context.Background(), topArr, "")
	if err != nil {
		t.Fatalf("invert empty keyword: %v", err)
	}
	if emptyInvKept != 0 || emptyInvTotal != 3 || string(emptyInvOut) != "[]" {
		t.Fatalf("invert empty keyword mismatch: kept=%d total=%d out=%s", emptyInvKept, emptyInvTotal, emptyInvOut)
	}

	// 4. Non-array envelope field returns stable ErrInvalidValue without leaking internal Go type names.
	_, _, _, err = invNode.(*filterTransformNode).filterPayload(context.Background(), []byte(`{"stories": "oops"}`), "")
	if !errors.Is(err, nebula.ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue for non-array stories, got %v", err)
	}
	if strings.Contains(err.Error(), "RawMessage") || strings.Contains(err.Error(), "jsontext") || !strings.Contains(err.Error(), `field "stories" is not a JSON array`) {
		t.Fatalf("unexpected error text for non-array stories: %q", err.Error())
	}

	// 5. Reject malformed field paths at init time.
	_, err = newFilterTransformNode(nebula.NodeInit{
		ID:     "bad",
		Type:   FilterTransformID,
		Params: nebula.NewParams(map[string]any{"field": "meta..tags"}),
	})
	if !errors.Is(err, nodegraph.ErrInvalidParam) {
		t.Fatalf("expected ErrInvalidParam for malformed field path, got %v", err)
	}
}

func TestImageSurfaceNTPictureModesBoundsAndCapabilities(t *testing.T) {
	desc := ImageSurfaceDescriptor()
	if len(desc.TypeDef.Capabilities) != 0 {
		t.Fatalf("surface/image@1 must declare zero capabilities, got %v", desc.TypeDef.Capabilities)
	}

	img := image.NewRGBA(image.Rect(0, 0, 16, 8))
	for y := range 8 {
		for x := range 16 {
			img.SetRGBA(x, y, color.RGBA{R: 255, G: 102, B: 0, A: 255})
		}
	}
	frm, err := nebula.NewRGBAFrame(img)
	if err != nil {
		t.Fatalf("NewRGBAFrame: %v", err)
	}
	frmVal, err := nebula.FrameValue(frm)
	if err != nil {
		t.Fatalf("FrameValue: %v", err)
	}

	runMode := func(t *testing.T, mode string) (string, *ImageSurface) {
		t.Helper()
		specYAML := fmt.Sprintf(`version: 1
name: image-mode-%s
nodes:
  src:
    type: source/test-frame@1
  preview:
    type: surface/image@1
    params:
      mode: %s
      columns: 8
      max_rows: 4
      title: "Preview"
edges:
  - from: src.frame
    to: preview.frame
`, mode, mode)
		spec, err := nodegraph.ParseYAML([]byte(specYAML))
		if err != nil {
			t.Fatalf("ParseYAML: %v", err)
		}
		cat := DefaultCatalog()
		if err := cat.Register(nebula.NodeDescriptor{
			TypeDef: nodegraph.TypeDef{
				ID:       nodegraph.MustParseTypeID("source/test-frame@1"),
				Outlets:  []nodegraph.PortDef{{Name: "frame", Type: rgba8FrameType}},
				Backends: []string{nebula.BackendName},
			},
			Factory: func(nebula.NodeInit) (nebula.Node, error) { return nopNode{}, nil },
		}); err != nil {
			t.Fatalf("Register test-frame: %v", err)
		}

		clk := nebula.NewManualClock(time.Unix(0, 0))
		var outBuf bytes.Buffer
		eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
			Clock:  clk,
			Output: &outBuf,
		})
		if err != nil {
			t.Fatalf("NewEngine(%s): %v", mode, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- eng.Run(ctx) }()

		if err := eng.Inject(ctx, "src", "frame", frmVal); err != nil {
			t.Fatalf("Inject(%s): %v", mode, err)
		}
		if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
			t.Fatalf("Advance(%s): %v", mode, err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier(%s): %v", mode, err)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run(%s): %v", mode, err)
		}

		surfNode, ok := eng.Node("preview")
		if !ok {
			t.Fatal("missing preview node")
		}
		return outBuf.String(), surfNode.(*ImageSurface)
	}

	// 1. "auto" on a non-TTY buffer uses ntpicture glyph fallback deterministically without probing /dev/tty.
	autoOut, autoSurf := runMode(t, "auto")
	if autoSurf.RenderCount() != 1 || !strings.Contains(autoOut, "\x1b[48;2;255;102;0m") || !strings.Contains(autoOut, "▄") {
		t.Fatalf("unexpected auto (non-TTY) output: %q", autoOut)
	}

	// 2. "glyph" and "halfblock" alias both emit half-block glyphs.
	glyphOut, _ := runMode(t, "glyph")
	halfOut, _ := runMode(t, "halfblock")
	if glyphOut != halfOut {
		t.Fatalf("glyph vs halfblock mismatch:\nglyph: %q\nhalf:  %q", glyphOut, halfOut)
	}

	// 3. "kitty" emits Kitty graphics APC (\x1b_G) + Unicode placeholder grid (\U0010eeee).
	kittyOut, kittySurf := runMode(t, "kitty")
	if kittySurf.RenderCount() != 1 || !strings.Contains(kittyOut, "\x1b_G") || !strings.Contains(kittyOut, "\U0010eeee") {
		t.Fatalf("expected Kitty APC + placeholder grid in kitty mode, got: %q", kittyOut)
	}

	// 4. "discard" increments RenderCount and emits nothing to Output.
	discOut, discSurf := runMode(t, "discard")
	if discSurf.RenderCount() != 1 || discOut != "" {
		t.Fatalf("expected empty output in discard mode, got count=%d out=%q", discSurf.RenderCount(), discOut)
	}

	// 5. Verify validateImageSurfaceDimensions rejects oversized frames without 32-bit int wraparound.
	if err := validateImageSurfaceDimensions(9_000_000, 4); !errors.Is(err, nebula.ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue for oversized 9000000x4 frame, got %v", err)
	}
	if err := validateImageSurfaceDimensions(0, 10); !errors.Is(err, nebula.ErrInvalidValue) {
		t.Fatalf("expected ErrInvalidValue for zero-width frame, got %v", err)
	}
}

type captureJSONSinkFunc func([]byte)

func (f captureJSONSinkFunc) OnInput(_ context.Context, _ string, val nebula.Value, _ nebula.InletState, _ nebula.Emitter) error {
	raw, ok := val.JSON()
	if !ok {
		return nebula.ErrInvalidValue
	}
	f(raw)
	return nil
}

func (captureJSONSinkFunc) Close() error { return nil }

type nopNode struct{}

func (nopNode) Close() error { return nil }
