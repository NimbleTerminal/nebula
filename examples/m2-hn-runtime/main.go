// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m2-hn-runtime is the Milestone 2 runnable example executing the
// Hacker News graph (source/http@1 -> transform/hn-typesetter@1 -> surface/nthtml@1)
// on the Nebula runtime with capability enforcement and a 60 Hz frame clock.
//
// By default it serves a deterministic offline Hacker News fixture through
// Policy.HTTPTransport so the verbatim hn-frontpage.yaml executes hermetically;
// pass -live to fetch directly from hacker-news.firebaseio.com.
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

//go:embed hn-frontpage.yaml
var defaultSpecYAML []byte

const fixtureTopStoriesJSON = `[
  {"id": 43910101, "title": "NimbleTerminal: Composable Vector Surfaces and Dataflow in Pure Go", "url": "https://nimbleterminal.dev/blog/nebula", "by": "neomantra", "score": 412, "descendants": 138},
  {"id": 43910042, "title": "Show HN: Constrained HTML/CSS Typesetting Without a Browser Engine", "url": "https://nimbleterminal.dev/nthtml", "by": "evan", "score": 289, "descendants": 94},
  {"id": 43909918, "title": "Max/MSP Hot and Cold Inlets Explained for Realtime Media Graphs", "url": "https://cycling74.com/articles/event-priority", "by": "dsp_wizard", "score": 215, "descendants": 61},
  {"id": 43909805, "title": "Running Sandboxed WASI Modules in Go with wazero", "url": "https://wazero.io/", "by": "wasm_fan", "score": 184, "descendants": 47},
  {"id": 43909711, "title": "Local-First Analytical State with DuckDB and Arrow", "url": "https://duckdb.org/", "by": "quack", "score": 163, "descendants": 52}
]`

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded hn-frontpage.yaml)")
	live := flag.Bool("live", false, "Fetch live data from hacker-news.firebaseio.com instead of the offline fixture")
	flag.Parse()

	var rawSpec []byte
	var err error
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m2-hn-runtime: read spec: %v\n", err)
			os.Exit(1)
		}
	} else {
		rawSpec = defaultSpecYAML
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := runHNExample(ctx, rawSpec, *live, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "m2-hn-runtime: %v\n", err)
		os.Exit(1)
	}
}

func runHNExample(ctx context.Context, rawSpec []byte, live bool, stdout, stderr io.Writer) error {
	spec, err := nodegraph.Parse(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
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

	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy:               policy,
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
		"\n--- Nebula Runtime Summary: frames=%d emitted=%d delivered=%d surface_renders=%d errors=%d ---\n",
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
