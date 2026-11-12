// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m5-hot-reload is the Milestone 5 runnable example demonstrating
// Max/MSP-style live graph hot reload on a running Nebula instance without
// restarting unaffected native or WASI nodes.
//
// Starting from hn-live-patch.yaml (source/http@1 -> wasm/neomantra.hn-typesetter@1
// -> surface/nthtml@1), it keeps one Engine running continuously while:
//  1. Rendering the initial 5-story feed.
//  2. Splicing transform/filter@1 ("wazero") + surface/log@1 live without restarting
//     bang, hn, typeset (WASI), or view.
//  3. Retuning filter.keyword to "DuckDB" (restarting only filter).
//  4. Rejecting an unauthorized capability edit transactionally with zero disruption.
//  5. Unpatching filter + count_log back to the original 5-story feed, proving all
//     four original nodes kept their exact live instances throughout.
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
	"slices"
	"strings"
	"sync"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

//go:embed hn-live-patch.yaml
var defaultPatchYAML []byte

const fixtureTopStoriesJSON = `[
  {"id": 43910101, "title": "NimbleTerminal: Composable Vector Surfaces and Dataflow in Pure Go", "url": "https://nimbleterminal.dev/blog/nebula", "by": "neomantra", "score": 412, "descendants": 138},
  {"id": 43910042, "title": "Show HN: Constrained HTML/CSS Typesetting Without a Browser Engine", "url": "https://nimbleterminal.dev/nthtml", "by": "evan", "score": 289, "descendants": 94},
  {"id": 43909918, "title": "Max/MSP Hot and Cold Inlets Explained for Realtime Media Graphs", "url": "https://cycling74.com/articles/event-priority", "by": "dsp_wizard", "score": 215, "descendants": 61},
  {"id": 43909805, "title": "Running Sandboxed WASI Modules in Go with wazero", "url": "https://wazero.io/", "by": "wasm_fan", "score": 184, "descendants": 47},
  {"id": 43909711, "title": "Local-First Analytical State with DuckDB and Arrow", "url": "https://duckdb.org/", "by": "quack", "score": 163, "descendants": 52}
]`

func main() {
	specPath := flag.String("spec", "", "Optional path to initial graph YAML file (defaults to embedded hn-live-patch.yaml)")
	flag.Parse()

	rawSpec := defaultPatchYAML
	if *specPath != "" {
		var err error
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m5-hot-reload: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := runM5Example(ctx, rawSpec, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "m5-hot-reload: %v\n", err)
		os.Exit(1)
	}
}

func runM5Example(ctx context.Context, rawSpec []byte, stdout, stderr io.Writer) error {
	spec, err := nodegraph.Parse(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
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

	var surfOut syncBuffer
	renderSignal := make(chan nebula.FrameRenderEvent, 16)
	clk := nebula.NewManualClock(time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC))

	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{
				nodegraph.MustParseCapability("net:hacker-news.firebaseio.com"),
			},
			HTTPTransport: transport,
		},
		Clock:  clk,
		Output: &surfOut,
		OnRender: func(ev nebula.FrameRenderEvent) {
			renderSignal <- ev
		},
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				fmt.Fprintf(stderr, "[%s] %s: %s: %v\n", d.Level, d.NodeID, d.Message, d.Err)
			}
		},
	})
	if err != nil {
		return err
	}

	origBang, _ := eng.Node("bang")
	origHN, _ := eng.Node("hn")
	origTypeset, _ := eng.Node("typeset")
	origView, _ := eng.Node("view")

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()

	awaitNextRender := func(step string) (string, error) {
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			if err := eng.Barrier(runCtx); err != nil {
				return "", err
			}
			if _, err := clk.Advance(runCtx, 16*time.Millisecond); err != nil {
				return "", err
			}
			if err := eng.Barrier(runCtx); err != nil {
				return "", err
			}
			select {
			case <-renderSignal:
				return surfOut.ResetAndRead(), nil
			default:
			}
			select {
			case <-deadline.C:
				return "", fmt.Errorf("%s: timed out waiting for surface render", step)
			case <-runCtx.Done():
				return "", runCtx.Err()
			default:
				time.Sleep(5 * time.Millisecond)
			}
		}
	}

	// Phase 1: Initial 5-story render from source/http@1 -> wasm/neomantra.hn-typesetter@1 -> surface/nthtml@1.
	out1, err := awaitNextRender("phase 1 (initial)")
	if err != nil {
		return err
	}
	if !strings.Contains(out1, "Hacker News — Top Stories (5)") {
		return fmt.Errorf("phase 1 expected 5 stories, got:\n%s", out1)
	}
	fmt.Fprintf(stdout, "=== Phase 1 [Initial Live Graph] ===\n%s\n", strings.TrimSpace(out1))

	// Phase 2: Live splice transform/filter@1 (keyword="wazero") + surface/log@1 without restarting existing nodes.
	rep2, err := eng.ApplyEdits(
		runCtx,
		nodegraph.AddNode("filter", nodegraph.NodeSpec{
			Type:   nodes.FilterTransformID,
			Params: map[string]any{"field": "title", "keyword": "wazero"},
			UI:     &nodegraph.NodeUI{X: 190, Y: 160},
		}),
		nodegraph.AddNode("count_log", nodegraph.NodeSpec{
			Type:   nodes.LogSurfaceID,
			Params: map[string]any{"prefix": "filtered_count"},
			UI:     &nodegraph.NodeUI{X: 640, Y: 60},
		}),
		nodegraph.Disconnect(
			nodegraph.PortRef{Node: "hn", Port: "body"},
			nodegraph.PortRef{Node: "typeset", Port: "json"},
			"",
		),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "hn", Port: "body"},
			nodegraph.PortRef{Node: "filter", Port: "in"},
			"",
		),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "filter", Port: "out"},
			nodegraph.PortRef{Node: "typeset", Port: "json"},
			"",
		),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "typeset", Port: "count"},
			nodegraph.PortRef{Node: "count_log", Port: "in"},
			"",
		),
	)
	if err != nil {
		return fmt.Errorf("phase 2 splice reload: %w", err)
	}
	if !slices.Equal(rep2.KeptNodes, []string{"bang", "hn", "typeset", "view"}) || len(rep2.RestartedNodes) != 0 {
		return fmt.Errorf("phase 2 unexpected ReloadReport: %+v", rep2)
	}
	if err := eng.Inject(runCtx, "bang", "tick", nebula.BangValue()); err != nil {
		return err
	}
	out2, err := awaitNextRender("phase 2 (spliced wazero filter)")
	if err != nil {
		return err
	}
	if !strings.Contains(out2, "Hacker News — Top Stories (1)") || !strings.Contains(out2, "wazero") {
		return fmt.Errorf("phase 2 expected 1 wazero story, got:\n%s", out2)
	}
	fmt.Fprintf(
		stdout,
		"\n=== Phase 2 [Hot-Reloaded Splice: kept=%v added=%v restarted=%v] ===\n%s\n",
		rep2.KeptNodes, rep2.AddedNodes, rep2.RestartedNodes, strings.TrimSpace(out2),
	)

	// Phase 3: Retune filter.keyword -> "DuckDB" (restarts ONLY filter; hn, typeset, view, count_log kept!).
	rep3, err := eng.ApplyEdits(runCtx, nodegraph.SetParam("filter", "keyword", "DuckDB"))
	if err != nil {
		return fmt.Errorf("phase 3 retune reload: %w", err)
	}
	if !slices.Equal(rep3.RestartedNodes, []string{"filter"}) {
		return fmt.Errorf("phase 3 expected only [filter] restarted, got %+v", rep3)
	}
	if err := eng.Inject(runCtx, "bang", "tick", nebula.BangValue()); err != nil {
		return err
	}
	out3, err := awaitNextRender("phase 3 (retuned DuckDB filter)")
	if err != nil {
		return err
	}
	if !strings.Contains(out3, "DuckDB") || !strings.Contains(out3, "filtered_count: number(1)") {
		return fmt.Errorf("phase 3 expected DuckDB story and count=1, got:\n%s", out3)
	}
	fmt.Fprintf(
		stdout,
		"\n=== Phase 3 [Hot-Reloaded Param Retune: kept=%v restarted=%v] ===\n%s\n",
		rep3.KeptNodes, rep3.RestartedNodes, strings.TrimSpace(out3),
	)

	// Phase 4: Transactional capability rejection leaves live graph running untouched.
	_, capErr := eng.ApplyEdits(
		runCtx,
		nodegraph.AddNode("rogue", nodegraph.NodeSpec{
			Type:         nodes.HTTPSourceID,
			Capabilities: []nodegraph.Capability{nodegraph.MustParseCapability("net:evil.example.com")},
			Params:       map[string]any{"url": "https://evil.example.com/steal"},
		}),
	)
	if !errors.Is(capErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("phase 4 expected ErrCapabilityDenied, got: %v", capErr)
	}

	// Phase 5: Unpatch filter and count_log back to direct hn.body -> typeset.json wiring.
	rep5, err := eng.ApplyEdits(
		runCtx,
		nodegraph.RemoveNode("filter"),
		nodegraph.RemoveNode("count_log"),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "hn", Port: "body"},
			nodegraph.PortRef{Node: "typeset", Port: "json"},
			"",
		),
	)
	if err != nil {
		return fmt.Errorf("phase 5 unpatch reload: %w", err)
	}
	if err := eng.Inject(runCtx, "bang", "tick", nebula.BangValue()); err != nil {
		return err
	}
	out5, err := awaitNextRender("phase 5 (unpatched full feed)")
	if err != nil {
		return err
	}
	if !strings.Contains(out5, "Hacker News — Top Stories (5)") {
		return fmt.Errorf("phase 5 expected full 5-story feed restored, got:\n%s", out5)
	}

	// Prove pointer identity of all four original nodes survived every hot reload!
	curBang, _ := eng.Node("bang")
	curHN, _ := eng.Node("hn")
	curTypeset, _ := eng.Node("typeset")
	curView, _ := eng.Node("view")
	if curBang != origBang || curHN != origHN || curTypeset != origTypeset || curView != origView {
		return errors.New("one or more unaffected nodes were unexpectedly recreated during hot reload")
	}

	cancelRun()
	if err := <-runDone; err != nil {
		return err
	}

	stats := eng.Stats()
	fmt.Fprintf(
		stdout,
		"\n=== Phase 5 [Restored Full Feed: removed=%v core_restarts=0] ===\n--- Nebula M5 Hot-Reload Summary: reloads=%d surface_renders=%d frames=%d errors=%d ---\n",
		rep5.RemovedNodes,
		stats.Reloads,
		stats.SurfaceRenders,
		stats.Frames,
		stats.Errors,
	)
	return nil
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) ResetAndRead() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.buf.String()
	s.buf.Reset()
	return out
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
