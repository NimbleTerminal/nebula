// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func TestWASMHNTypesetterParityWithNativeGo(t *testing.T) {
	storiesPayload := buildRealistic30StoryHNJSON(t)

	// Verify invalid parameter in wasm/neomantra.hn-typesetter@1 fails at NewEngine time.
	badSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: bad-wasm-limit
nodes:
  hn:
    type: source/http@1
    capabilities: [net:127.0.0.1]
    params:
      url: "http://127.0.0.1:8080/topstories.json"
  typeset:
    type: wasm/neomantra.hn-typesetter@1
    params:
      limit: 500
edges:
  - from: hn.body
    to: typeset.json
`))
	if err != nil {
		t.Fatal(err)
	}
	// Mutate param past schema bound via direct NodeSpec to exercise nebula_init check via constructor.
	badInitDesc := WASMHNTypesetterDescriptor()
	_, err = badInitDesc.Factory(nebula.NodeInit{
		ID:     "typeset",
		Type:   WASMHNTypesetterID,
		Params: nebula.NewParams(map[string]any{"limit": int64(999)}),
	})
	if !errors.Is(err, nodegraph.ErrInvalidParam) {
		t.Fatalf("expected ErrInvalidParam for out-of-range WASM limit, got %v", err)
	}
	_ = badSpec

	runGraph := func(t *testing.T, typesetterType string) (docHTML []byte, ttyOut string, rasterPix []byte) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(storiesPayload)
		}))
		defer srv.Close()

		specYAML := fmt.Sprintf(`version: 1
name: hn-parity
nodes:
  hn:
    type: source/http@1
    capabilities: [net:127.0.0.1]
    params:
      poll: 0s
      url: %q
  typeset:
    type: %s
    params:
      limit: 15
      title: "Hacker News — Milestone 4 Parity"
  tty_view:
    type: surface/nthtml@1
    params:
      mode: tty
      columns: 84
  raster_view:
    type: surface/nthtml@1
    params:
      mode: raster
      width: 480
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: tty_view.document
  - from: typeset.document
    to: raster_view.document
`, srv.URL+"/v0/topstories.json", typesetterType)

		spec, err := nodegraph.ParseYAML([]byte(specYAML))
		if err != nil {
			t.Fatalf("ParseYAML(%s): %v", typesetterType, err)
		}

		var outBuf bytes.Buffer
		eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
			Policy: nebula.Policy{
				Grants:          []nodegraph.Capability{nodegraph.MustParseCapability("net:127.0.0.1")},
				AllowPrivateNet: true,
			},
			Output:               &outBuf,
			StopAfterFirstRender: true,
		})
		if err != nil {
			t.Fatalf("NewEngine(%s): %v", typesetterType, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := eng.Run(ctx); err != nil {
			t.Fatalf("Run(%s): %v", typesetterType, err)
		}
		if eng.Stats().Errors != 0 {
			t.Fatalf("Run(%s) had %d errors", typesetterType, eng.Stats().Errors)
		}

		ttyNode, _ := eng.Node("tty_view")
		rasterNode, _ := eng.Node("raster_view")
		ttySurf := ttyNode.(*NTHTMLSurface)
		rasterSurf := rasterNode.(*NTHTMLSurface)

		doc := ttySurf.LastDocument()
		frm := rasterSurf.LastFrame()
		if doc == nil || frm == nil {
			t.Fatalf("missing rendered document/frame for %s", typesetterType)
		}
		return doc.HTMLBytes(), ttySurf.LastTTY(), frm.RGBA().Pix
	}

	nativeHTML, nativeTTY, nativePix := runGraph(t, "transform/hn-typesetter@1")
	wasmHTML, wasmTTY, wasmPix := runGraph(t, "wasm/neomantra.hn-typesetter@1")

	if !bytes.Equal(nativeHTML, wasmHTML) {
		t.Fatalf("HTML mismatch between native and WASM typesetter:\nnative=%dB\nwasm=%dB", len(nativeHTML), len(wasmHTML))
	}
	if nativeTTY != wasmTTY {
		t.Fatalf("TTY surface output mismatch between native and WASM typesetter")
	}
	if !bytes.Equal(nativePix, wasmPix) {
		t.Fatalf("RGBA8 raster output mismatch between native and WASM typesetter")
	}

	// Also verify cold "limit" inlet parity on wasm/neomantra.hn-typesetter@1.
	coldSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: wasm-cold-limit
nodes:
  src:
    type: source/test-hn@1
  typeset:
    type: wasm/neomantra.hn-typesetter@1
    params:
      limit: 20
  log_count:
    type: surface/log@1
    params:
      prefix: count
edges:
  - from: src.limit
    to: typeset.limit
  - from: src.json
    to: typeset.json
  - from: typeset.count
    to: log_count.in
`))
	if err != nil {
		t.Fatal(err)
	}
	cat := DefaultCatalog()
	cat.MustRegister(nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("source/test-hn@1"),
			Outlets: []nodegraph.PortDef{
				{Name: "json", Type: nodegraph.TypeJSON},
				{Name: "limit", Type: nodegraph.TypeNumber},
			},
			Backends: []string{nebula.BackendName},
		},
		Factory: func(nebula.NodeInit) (nebula.Node, error) { return nopNode{}, nil },
	})
	var logBuf bytes.Buffer
	eng, err := nebula.NewEngine(coldSpec, cat, nebula.EngineOptions{
		Clock:  nebula.NewManualClock(time.Unix(0, 0)),
		Output: &logBuf,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	limVal, _ := nebula.NumberValue(3)
	if err := eng.Inject(ctx, "src", "limit", limVal); err != nil {
		t.Fatal(err)
	}
	if logBuf.Len() != 0 {
		t.Fatalf("cold limit inlet unexpectedly fired WASM typesetter: %q", logBuf.String())
	}
	jsonVal, _ := nebula.JSONValue(storiesPayload)
	if err := eng.Inject(ctx, "src", "json", jsonVal); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := logBuf.String(); got != "count: number(3)\n" {
		t.Fatalf("cold limit override produced %q, want %q", got, "count: number(3)\n")
	}
}

func BenchmarkHNTypesetterNativeVsWASM(b *testing.B) {
	payload := buildRealistic30StoryHNJSON(b)
	jsonVal, err := nebula.JSONValue(payload)
	if err != nil {
		b.Fatal(err)
	}
	state := buildSingleInletState(b, "json", jsonVal)

	for _, tc := range []struct {
		name string
		desc nebula.NodeDescriptor
	}{
		{name: "Native_Go", desc: HNTypesetterDescriptor()},
		{name: "WASM_Extism_Wazero", desc: WASMHNTypesetterDescriptor()},
	} {
		b.Run(tc.name, func(b *testing.B) {
			node, err := tc.desc.Factory(nebula.NodeInit{
				ID:     "typeset",
				Type:   tc.desc.TypeDef.ID,
				Params: nebula.NewParams(map[string]any{"limit": int64(30), "title": "HN Benchmark"}),
			})
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = node.Close() }()

			inNode := node.(nebula.InputNode)
			ctx := context.Background()
			sink := discardEmitter{}

			// Warm up once before timing.
			if err := inNode.OnInput(ctx, "json", jsonVal, state, sink); err != nil {
				b.Fatal(err)
			}

			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if err := inNode.OnInput(ctx, "json", jsonVal, state, sink); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkFullHNGraphWaveNativeVsWASM(b *testing.B) {
	payload := buildRealistic30StoryHNJSON(b)
	bytesVal := nebula.BytesValue(payload)

	for _, tc := range []struct {
		name     string
		nodeType string
	}{
		{name: "Native_Go_Graph", nodeType: "transform/hn-typesetter@1"},
		{name: "WASM_Extism_Graph", nodeType: "wasm/neomantra.hn-typesetter@1"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			cat := DefaultCatalog()
			cat.MustRegister(nebula.NodeDescriptor{
				TypeDef: nodegraph.TypeDef{
					ID:       nodegraph.MustParseTypeID("source/bench-bytes@1"),
					Outlets:  []nodegraph.PortDef{{Name: "body", Type: nodegraph.TypeBytes}},
					Backends: []string{nebula.BackendName},
				},
				Factory: func(nebula.NodeInit) (nebula.Node, error) { return nopNode{}, nil },
			})

			specYAML := fmt.Sprintf(`version: 1
name: bench-hn
nodes:
  hn:
    type: source/bench-bytes@1
  typeset:
    type: %s
    params:
      limit: 30
  view:
    type: surface/nthtml@1
    params:
      mode: tty
      columns: 80
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
`, tc.nodeType)
			spec, err := nodegraph.ParseYAML([]byte(specYAML))
			if err != nil {
				b.Fatal(err)
			}

			clk := nebula.NewManualClock(time.Unix(0, 0))
			eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
				Clock: clk,
			})
			if err != nil {
				b.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- eng.Run(ctx) }()
			defer func() {
				cancel()
				<-done
			}()

			// Warm up one complete wave + frame render.
			if err := eng.Inject(ctx, "hn", "body", bytesVal); err != nil {
				b.Fatal(err)
			}
			if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
				b.Fatal(err)
			}

			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if err := eng.Inject(ctx, "hn", "body", bytesVal); err != nil {
					b.Fatal(err)
				}
				if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

type discardEmitter struct{}

func (discardEmitter) Emit(context.Context, string, nebula.Value) error { return nil }

func buildSingleInletState(tb testing.TB, inlet string, val nebula.Value) nebula.InletState {
	tb.Helper()
	var captured nebula.InletState
	cat := nebula.NewCatalog()
	cat.MustRegister(nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("source/s@1"),
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: val.Type()}},
			Backends: []string{nebula.BackendName},
		},
		Factory: func(nebula.NodeInit) (nebula.Node, error) { return nopNode{}, nil },
	})
	cat.MustRegister(nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/c@1"),
			Inlets:   []nodegraph.PortDef{{Name: inlet, Type: val.Type(), Required: true}},
			Backends: []string{nebula.BackendName},
		},
		Factory: func(nebula.NodeInit) (nebula.Node, error) {
			return stateCaptureNode(func(s nebula.InletState) { captured = s }), nil
		},
	})
	spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: state-capture
nodes:
  s:
    type: source/s@1
  c:
    type: surface/c@1
edges:
  - from: s.out
    to: c.%s
`, inlet)))
	if err != nil {
		tb.Fatal(err)
	}
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Clock: nebula.NewManualClock(time.Unix(0, 0)),
	})
	if err != nil {
		tb.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()
	_ = eng.Inject(ctx, "s", "out", val)
	cancel()
	<-done
	return captured
}

type stateCaptureNode func(nebula.InletState)

func (f stateCaptureNode) OnInput(_ context.Context, _ string, _ nebula.Value, state nebula.InletState, _ nebula.Emitter) error {
	f(state)
	return nil
}

func (stateCaptureNode) Close() error { return nil }

func buildRealistic30StoryHNJSON(tb testing.TB) []byte {
	tb.Helper()
	type item struct {
		ID          int64  `json:"id"`
		Title       string `json:"title"`
		URL         string `json:"url"`
		By          string `json:"by"`
		Score       int64  `json:"score"`
		Descendants int64  `json:"descendants"`
	}
	stories := make([]item, 30)
	for i := range stories {
		stories[i] = item{
			ID:          int64(43910000 + i),
			Title:       fmt.Sprintf("NimbleTerminal Story #%d: Sandboxed WASI Dataflow & Vector Surfaces", i+1),
			URL:         fmt.Sprintf("https://nimbleterminal.dev/posts/story-%d", i+1),
			By:          fmt.Sprintf("author_%d", i+1),
			Score:       int64(120 + i*7),
			Descendants: int64(18 + i*3),
		}
	}
	raw, err := json.Marshal(map[string]any{"stories": stories})
	if err != nil {
		tb.Fatal(err)
	}
	return raw
}
