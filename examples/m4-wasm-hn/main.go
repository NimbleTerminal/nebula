// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m4-wasm-hn is the Milestone 4 runnable example executing the Hacker
// News pipeline with the typesetter hosted inside a WASI preview 1 sandbox via
// Extism and wazero (source/http@1 -> wasm/neomantra.hn-typesetter@1 -> surface/nthtml@1).
//
// In offline mode (default), it proves:
//  1. Structural diff against the Milestone 2 native spec touches only typeset.type.
//  2. Fail-closed capability enforcement denies ungranted network capabilities.
//  3. Byte-for-byte output parity between transform/hn-typesetter@1 (native Go)
//     and wasm/neomantra.hn-typesetter@1 (sandboxed WASI).
//
// Pass -live to fetch directly from hacker-news.firebaseio.com.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

//go:embed hn-frontpage-wasm.yaml
var defaultWASMSpecYAML []byte

const fixtureTopStoriesJSON = `[
  {"id": 43910101, "title": "NimbleTerminal: Composable Vector Surfaces and Dataflow in Pure Go", "url": "https://nimbleterminal.dev/blog/nebula", "by": "neomantra", "score": 412, "descendants": 138},
  {"id": 43910042, "title": "Show HN: Constrained HTML/CSS Typesetting Without a Browser Engine", "url": "https://nimbleterminal.dev/nthtml", "by": "evan", "score": 289, "descendants": 94},
  {"id": 43909918, "title": "Max/MSP Hot and Cold Inlets Explained for Realtime Media Graphs", "url": "https://cycling74.com/articles/event-priority", "by": "dsp_wizard", "score": 215, "descendants": 61},
  {"id": 43909805, "title": "Running Sandboxed WASI Modules in Go with wazero", "url": "https://wazero.io/", "by": "wasm_fan", "score": 184, "descendants": 47},
  {"id": 43909711, "title": "Local-First Analytical State with DuckDB and Arrow", "url": "https://duckdb.org/", "by": "quack", "score": 163, "descendants": 52}
]`

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded hn-frontpage-wasm.yaml)")
	live := flag.Bool("live", false, "Fetch live data from hacker-news.firebaseio.com instead of the offline fixture")
	flag.Parse()

	var rawSpec []byte
	var err error
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m4-wasm-hn: read spec: %v\n", err)
			os.Exit(1)
		}
	} else {
		rawSpec = defaultWASMSpecYAML
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := runM4Example(ctx, rawSpec, *live, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "m4-wasm-hn: %v\n", err)
		os.Exit(1)
	}
}

func runM4Example(ctx context.Context, rawSpec []byte, live bool, stdout, stderr io.Writer) error {
	wasmSpec, err := nodegraph.Parse(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}

	cat := nodes.DefaultCatalog()

	// 1. Prove fail-closed capability enforcement before granting network access.
	if len(wasmSpec.Nodes["hn"].Capabilities) > 0 {
		if _, err := nebula.NewEngine(wasmSpec, cat, nebula.EngineOptions{Policy: nebula.Policy{}}); !errors.Is(err, nebula.ErrCapabilityDenied) {
			return fmt.Errorf("expected zero-grant Policy to fail closed with ErrCapabilityDenied, got: %v", err)
		}
	}

	var transport http.RoundTripper
	if !live {
		transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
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
				Body:       io.NopCloser(bytes.NewReader([]byte(fixtureTopStoriesJSON))),
				Header:     hdr,
				Request:    req,
			}, nil
		})
	}

	policy := nebula.Policy{
		Grants: []nodegraph.Capability{
			nodegraph.MustParseCapability("net:hacker-news.firebaseio.com"),
		},
		HTTPTransport: transport,
	}

	// 2. Execute the WASM-hosted pipeline.
	var wasmBuf bytes.Buffer
	wasmStats, err := runOnce(ctx, wasmSpec, cat, policy, &wasmBuf, stderr)
	if err != nil {
		return fmt.Errorf("WASM pipeline: %w", err)
	}

	// 3. In hermetic mode, swap typeset back to native transform/hn-typesetter@1,
	// verify the structural diff is strictly typeset.type, and prove byte-for-byte
	// output parity ("Same graph, same result. Capability declarations enforced.").
	parityNote := "skipped (-live)"
	if !live {
		if typesetNode, ok := wasmSpec.Nodes["typeset"]; ok &&
			typesetNode.Type == nodegraph.MustParseTypeID("wasm/neomantra.hn-typesetter@1") {
			nativeSpec := wasmSpec.Clone()
			typesetNode = nativeSpec.Nodes["typeset"]
			typesetNode.Type = nodegraph.MustParseTypeID("transform/hn-typesetter@1")
			nativeSpec.Nodes["typeset"] = typesetNode
			diff := nodegraph.Diff(nativeSpec, wasmSpec)
			if len(diff.ModifiedNodes) != 1 || diff.ModifiedNodes[0].ID != "typeset" || !diff.ModifiedNodes[0].TypeChanged {
				return fmt.Errorf("unexpected structural diff between native and WASM specs: %+v", diff)
			}

			var nativeBuf bytes.Buffer
			if _, err := runOnce(ctx, nativeSpec, cat, policy, &nativeBuf, stderr); err != nil {
				return fmt.Errorf("native comparison pipeline: %w", err)
			}
			if !bytes.Equal(wasmBuf.Bytes(), nativeBuf.Bytes()) {
				return errors.New("WASM rendered output differed from native Go typesetter output")
			}
			parityNote = fmt.Sprintf("byte-identical (%dB)", wasmBuf.Len())
		}
	}

	if _, err := stdout.Write(wasmBuf.Bytes()); err != nil {
		return err
	}

	fmt.Fprintf(
		stdout,
		"\n--- Nebula M4 WASM Summary: host=extism/wazero parity=%s frames=%d emitted=%d delivered=%d surface_renders=%d errors=%d ---\n",
		parityNote,
		wasmStats.Frames,
		wasmStats.Emitted,
		wasmStats.Delivered,
		wasmStats.SurfaceRenders,
		wasmStats.Errors,
	)
	return nil
}

func runOnce(
	ctx context.Context,
	spec *nodegraph.Spec,
	cat *nebula.Catalog,
	policy nebula.Policy,
	out io.Writer,
	stderr io.Writer,
) (nebula.Stats, error) {
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy:               policy,
		Output:               out,
		StopAfterFirstRender: true,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				fmt.Fprintf(stderr, "[%s] %s: %s: %v\n", d.Level, d.NodeID, d.Message, d.Err)
			}
		},
	})
	if err != nil {
		return nebula.Stats{}, err
	}
	if err := eng.Run(ctx); err != nil {
		return nebula.Stats{}, err
	}
	return eng.Stats(), nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
