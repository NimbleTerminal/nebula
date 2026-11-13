// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

type jsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f jsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestJSWASMHNTypesetterParityWithNativeGo(t *testing.T) {
	type item struct {
		ID          int64  `json:"id"`
		Title       string `json:"title"`
		URL         string `json:"url"`
		By          string `json:"by"`
		Score       int64  `json:"score"`
		Descendants int64  `json:"descendants"`
	}
	stories := make([]item, 15)
	for i := range stories {
		stories[i] = item{
			ID:          int64(43910000 + i),
			Title:       fmt.Sprintf("NimbleTerminal Browser Story #%d — Sandboxed WASI & WebGPU", i+1),
			URL:         fmt.Sprintf("https://nimbleterminal.dev/posts/story-%d", i+1),
			By:          fmt.Sprintf("author_%d", i+1),
			Score:       int64(120 + i*7),
			Descendants: int64(18 + i*3),
		}
	}
	storiesPayload, err := json.Marshal(map[string]any{"stories": stories})
	if err != nil {
		t.Fatal(err)
	}

	badInitDesc := WASMHNTypesetterDescriptor()
	_, err = badInitDesc.Factory(nebula.NodeInit{
		ID:     "typeset",
		Type:   WASMHNTypesetterID,
		Params: nebula.NewParams(map[string]any{"limit": int64(999)}),
	})
	if !errors.Is(err, nodegraph.ErrInvalidParam) {
		t.Fatalf("expected ErrInvalidParam for out-of-range WASM limit, got %v", err)
	}

	transport := jsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(storiesPayload)),
			Request:    req,
		}, nil
	})

	runGraph := func(t *testing.T, typesetterType string) (docHTML []byte, ttyOut string, rasterPix []byte) {
		t.Helper()
		specYAML := fmt.Sprintf(`version: 1
name: js-hn-parity
nodes:
  hn:
    type: source/http@1
    capabilities: [net:hn.nebula.test]
    params:
      poll: 0s
      url: "https://hn.nebula.test/v0/topstories.json"
  typeset:
    type: %s
    params:
      limit: 10
      title: "Hacker News — Milestone 9 Browser WASM Parity"
  tty_view:
    type: surface/nthtml@1
    params:
      mode: tty
      columns: 84
  raster_view:
    type: surface/nthtml@1
    params:
      mode: raster
      width: 420
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: tty_view.document
  - from: typeset.document
    to: raster_view.document
`, typesetterType)

		spec, err := nodegraph.ParseYAML([]byte(specYAML))
		if err != nil {
			t.Fatalf("ParseYAML(%s): %v", typesetterType, err)
		}

		var outBuf bytes.Buffer
		eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
			Policy: nebula.Policy{
				Grants:        []nodegraph.Capability{nodegraph.MustParseCapability("net:hn.nebula.test")},
				HTTPTransport: transport,
			},
			Output:               &outBuf,
			StopAfterFirstRender: true,
		})
		if err != nil {
			t.Fatalf("NewEngine(%s): %v", typesetterType, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
		t.Fatalf("HTML mismatch between native and JS-WASM typesetter:\nnative=%dB\nwasm=%dB", len(nativeHTML), len(wasmHTML))
	}
	if nativeTTY != wasmTTY {
		t.Fatalf("TTY surface output mismatch between native and JS-WASM typesetter")
	}
	if !bytes.Equal(nativePix, wasmPix) {
		t.Fatalf("RGBA8 raster output mismatch between native and JS-WASM typesetter")
	}
}
