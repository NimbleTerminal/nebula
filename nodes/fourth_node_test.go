// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func TestFourthNodeSpecOnlySpliceAndDualSurface(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	for _, previewEdgeKind := range []string{"signal", "frame"} {
		t.Run("edge_"+previewEdgeKind, func(t *testing.T) {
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
				t.Fatalf("NewEngine: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := eng.Run(ctx); err != nil {
				t.Fatalf("Engine.Run: %v", err)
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

			if ttyView.RenderCount() != 1 {
				t.Fatalf("ttyView.RenderCount = %d, want 1", ttyView.RenderCount())
			}
			if rasterView.RenderCount() != 1 {
				t.Fatalf("rasterView.RenderCount = %d, want 1", rasterView.RenderCount())
			}
			if previewSurf.RenderCount() != 1 {
				t.Fatalf("previewSurf.RenderCount = %d, want 1", previewSurf.RenderCount())
			}

			if previewEdgeKind == "signal" {
				// On a signal edge, topological frame ordering evaluates raster then preview in tick 1.
				if gotFrames := eng.Stats().Frames; gotFrames != 1 {
					t.Fatalf("signal-chained FrameBound nodes took %d frames, want 1", gotFrames)
				}
			} else {
				// On a frame edge, raster latches into the mailbox on tick 1 and preview renders on tick 2.
				if gotFrames := eng.Stats().Frames; gotFrames < 2 {
					t.Fatalf("frame-chained FrameBound nodes took %d frames, want >= 2", gotFrames)
				}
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

func TestFilterTransformColdKeywordAndNestedFieldDeterminism(t *testing.T) {
	payloadBytes := []byte(`{
		"z_meta": 1,
		"a_meta": "ok",
		"items": [
			{"id": 1, "meta": {"tags": ["go", "wasm"]}},
			{"id": 2, "meta": {"tags": ["rust", "gpu"]}},
			{"id": 3, "meta": {"tags": ["go", "tui"]}}
		]
	}`)

	hotColdSpecYAML := `version: 1
name: hot-cold-wiring
nodes:
  kw_src:
    type: source/http@1
    capabilities: [net:example.com]
    params:
      url: https://example.com/kw
      poll: 0s
  data_src:
    type: source/http@1
    capabilities: [net:example.com]
    params:
      url: https://example.com/data
      poll: 0s
  filter:
    type: transform/filter@1
    params:
      keyword: "rust"
      field: "meta.tags"
  log_count:
    type: surface/log@1
    params:
      prefix: count
  log_out:
    type: surface/log@1
    params:
      prefix: out
edges:
  - from: kw_src.body
    to: filter.keyword
  - from: data_src.body
    to: filter.in
  - from: filter.count
    to: log_count.in
  - from: filter.out
    to: log_out.in
`
	hcSpec, err := nodegraph.ParseYAML([]byte(hotColdSpecYAML))
	if err != nil {
		t.Fatalf("ParseYAML hot-cold: %v", err)
	}

	servedCh := make(chan struct{}, 2)
	nopTransport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		defer func() { servedCh <- struct{}{} }()
		hdr := make(http.Header)
		if req.URL.Path == "/kw" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       nopCloserBytes([]byte("rust")),
				Header:     hdr,
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       nopCloserBytes([]byte(`[]`)),
			Header:     hdr,
			Request:    req,
		}, nil
	})

	var outBuf bytes.Buffer
	hcEng, err := nebula.NewEngine(hcSpec, DefaultCatalog(), nebula.EngineOptions{
		Clock: nebula.NewManualClock(time.Unix(0, 0)),
		Policy: nebula.Policy{
			Grants:        []nodegraph.Capability{nodegraph.MustParseCapability("net:example.com")},
			HTTPTransport: nopTransport,
		},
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

	// Synchronize deterministically on both startup HTTP fetches completing and draining.
	<-servedCh
	<-servedCh
	// Wait until both source goroutines have emitted into ingressCh before draining via Barrier.
	for hcEng.Stats().Emitted < 2 {
		if err := hcEng.Barrier(hcCtx); err != nil {
			t.Fatal(err)
		}
	}
	if err := hcEng.Barrier(hcCtx); err != nil {
		t.Fatal(err)
	}
	outBuf.Reset()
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

	// 2. Inject JSON envelope on data_src.body -> hot inlet filter.in: MUST fire with keyword="go" (2 matches)
	// and preserve envelope keys in deterministic sorted order (a_meta, items, z_meta).
	if err := hcEng.Inject(hcCtx, "data_src", "body", nebula.BytesValue(payloadBytes)); err != nil {
		t.Fatalf("Inject hot data: %v", err)
	}
	gotOut := outBuf.String()
	if !strings.Contains(gotOut, "count: number(2)") {
		t.Fatalf("expected 2 matches for cold keyword 'go', got: %q", gotOut)
	}

	// 3. Reject malformed field paths at init time.
	hcCancel()
	if err := <-hcDone; err != nil {
		t.Fatalf("hcEng.Run: %v", err)
	}

	_, err = newFilterTransformNode(nebula.NodeInit{
		ID:     "bad",
		Type:   FilterTransformID,
		Params: nebula.NewParams(map[string]any{"field": "meta..tags"}),
	})
	if !errors.Is(err, nodegraph.ErrInvalidParam) {
		t.Fatalf("expected ErrInvalidParam for malformed field path, got %v", err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func nopCloserBytes(b []byte) *bytesReaderCloser {
	return &bytesReaderCloser{Reader: bytes.NewReader(b)}
}

type bytesReaderCloser struct{ *bytes.Reader }

func (*bytesReaderCloser) Close() error { return nil }
