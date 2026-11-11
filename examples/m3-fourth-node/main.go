// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m3-fourth-node is the Milestone 3 runnable example demonstrating the
// fourth-node test: splicing an unplanned keyword filter (transform/filter@1)
// and fanning out to a second visual surface (surface/nthtml@1 raster ->
// surface/image@1 truecolor half-blocks) purely by editing the YAML spec.
package main

import (
	"bytes"
	"context"
	_ "embed"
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

//go:embed hn-filtered-dual-surface.yaml
var defaultFilteredSpecYAML []byte

//go:embed hn-algolia-live.yaml
var liveAlgoliaSpecYAML []byte

const baselineM2SpecYAML = `version: 1
name: hn-frontpage
nodes:
  hn:
    type: source/http@1
    capabilities:
      - net:hacker-news.firebaseio.com
    params:
      poll: 60s
      url: https://hacker-news.firebaseio.com/v0/topstories.json
    ui:
      x: 40
      y: 120
  typeset:
    type: transform/hn-typesetter@1
    params:
      limit: 30
    ui:
      x: 320
      y: 120
  view:
    type: surface/nthtml@1
    ui:
      x: 600
      y: 120
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
`

const fixtureMixedStoriesJSON = `[
  {"id": 43910101, "title": "NimbleTerminal: Composable Vector Surfaces and Dataflow in Pure Go", "url": "https://nimbleterminal.dev/blog/nebula", "by": "neomantra", "score": 412, "descendants": 138},
  {"id": 43910088, "title": "Designing Low-Jitter Audio Graphs in Rust", "url": "https://audio.example.org/dsp", "by": "synth", "score": 267, "descendants": 71},
  {"id": 43910042, "title": "Show HN: Constrained HTML/CSS Typesetting in Go Without a Browser Engine", "url": "https://nimbleterminal.dev/nthtml", "by": "evan", "score": 289, "descendants": 94},
  {"id": 43909918, "title": "Max/MSP Hot and Cold Inlets Explained for Realtime Media Graphs", "url": "https://cycling74.com/articles/event-priority", "by": "dsp_wizard", "score": 215, "descendants": 61},
  {"id": 43909805, "title": "Running Sandboxed WASI Modules in Go with wazero", "url": "https://wazero.io/", "by": "wasm_fan", "score": 184, "descendants": 47},
  {"id": 43909711, "title": "Local-First Analytical State with DuckDB and Arrow", "url": "https://duckdb.org/", "by": "quack", "score": 163, "descendants": 52},
  {"id": 43909640, "title": "Zero-CGO Cross-Compilation to js/wasm in Go 1.26", "url": "https://go.dev/wiki/WebAssembly", "by": "gopher", "score": 149, "descendants": 39}
]`

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file")
	live := flag.Bool("live", false, "Fetch live front-page stories from hn.algolia.com instead of offline fixture")
	keyword := flag.String("keyword", "", "Optional keyword override applied via SetParam edit before execution")
	hasKeywordFlag := false
	flag.Parse()
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "keyword" {
			hasKeywordFlag = true
		}
	})

	var rawSpec []byte
	var err error
	switch {
	case *specPath != "":
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m3-fourth-node: read spec: %v\n", err)
			os.Exit(1)
		}
	case *live:
		rawSpec = liveAlgoliaSpecYAML
	default:
		rawSpec = defaultFilteredSpecYAML
	}

	var kwOverride *string
	if hasKeywordFlag {
		kwOverride = keyword
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := runFourthNodeExample(ctx, rawSpec, *live, kwOverride, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "m3-fourth-node: %v\n", err)
		os.Exit(1)
	}
}

func runFourthNodeExample(
	ctx context.Context,
	rawSpec []byte,
	live bool,
	keywordOverride *string,
	stdout, stderr io.Writer,
) error {
	baseSpec, err := nodegraph.ParseYAML([]byte(baselineM2SpecYAML))
	if err != nil {
		return fmt.Errorf("parse baseline spec: %w", err)
	}
	spec, err := nodegraph.Parse(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}

	if keywordOverride != nil {
		if _, hasFilter := spec.Nodes["filter"]; hasFilter {
			if err := nodegraph.SetParam("filter", "keyword", *keywordOverride).Apply(spec); err != nil {
				return fmt.Errorf("apply keyword override: %w", err)
			}
		}
	}

	diff := nodegraph.Diff(baseSpec, spec)
	fmt.Fprintf(
		stdout,
		"=== Spec Diff vs Milestone 2 Baseline (runtime_changes=%t) ===\n",
		diff.HasRuntimeChanges(),
	)
	for _, id := range diff.AddedNodes {
		fmt.Fprintf(stdout, "  + node %-12s (%s)\n", id, spec.Nodes[id].Type)
	}
	for _, e := range diff.AddedEdges {
		kindSuffix := ""
		if e.Kind != "" {
			kindSuffix = fmt.Sprintf(" [kind=%s]", e.Kind)
		}
		fmt.Fprintf(stdout, "  + edge %s -> %s%s\n", e.From, e.To, kindSuffix)
	}
	for _, e := range diff.RemovedEdges {
		fmt.Fprintf(stdout, "  - edge %s -> %s\n", e.From, e.To)
	}
	fmt.Fprintln(stdout)

	var (
		transport http.RoundTripper
		grants    []nodegraph.Capability
	)
	if live {
		grants = []nodegraph.Capability{
			nodegraph.MustParseCapability("net:hn.algolia.com"),
			nodegraph.MustParseCapability("net:hacker-news.firebaseio.com"),
		}
	} else {
		grants = []nodegraph.Capability{
			nodegraph.MustParseCapability("net:hacker-news.firebaseio.com"),
		}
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
				Body:       io.NopCloser(bytes.NewReader([]byte(fixtureMixedStoriesJSON))),
				Header:     hdr,
				Request:    req,
			}, nil
		})
	}

	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:        grants,
			HTTPTransport: transport,
		},
		Output:               stdout,
		StopAfterFirstRender: true,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				fmt.Fprintf(stderr, "[%s] %s: %s: %v\n", d.Level, d.NodeID, d.Message, d.Err)
			}
		},
	})
	if err != nil {
		return err
	}

	if err := eng.Run(ctx); err != nil {
		return err
	}

	stats := eng.Stats()
	fmt.Fprintf(
		stdout,
		"\n--- Nebula M3 Summary: frames=%d emitted=%d delivered=%d surface_renders=%d errors=%d ---\n",
		stats.Frames,
		stats.Emitted,
		stats.Delivered,
		stats.SurfaceRenders,
		stats.Errors,
	)
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
