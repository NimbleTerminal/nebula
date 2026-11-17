// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestStdlibRegisteredAndExecutable(t *testing.T) {
	cat := nodes.DefaultCatalog()
	reg := cat.Registry()

	for _, rawID := range []string{
		"graph/cinema-stage@1",
		"graph/control-room-wall@1",
		"graph/lyric-overlay@1",
		"graph/table-rollup-chart@1",
	} {
		tid := nodegraph.MustParseTypeID(rawID)
		def, ok := reg.Lookup(tid)
		if !ok {
			t.Fatalf("expected %s in DefaultCatalog()", rawID)
		}
		entry, ok := cat.Library().Get(tid)
		if !ok || entry.Origin != nodes.StdlibOrigin {
			t.Fatalf("expected %s in Library() with origin %q, got %+v (ok=%v)", rawID, nodes.StdlibOrigin, entry, ok)
		}
		if rawID == "graph/cinema-stage@1" || rawID == "graph/control-room-wall@1" {
			if len(def.Capabilities) != 1 || def.Capabilities[0].Kind != "gpu" {
				t.Fatalf("expected %s to require gpu capability, got %+v", rawID, def.Capabilities)
			}
		}
	}

	// Execute graph/lyric-overlay@1 end-to-end inside nebula.Engine!
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: stdlib-lyric-smoke
nodes:
  subs:
    type: source/subtitles@1
    params:
      path: synth:demo
  lyrics:
    type: graph/lyric-overlay@1
    params:
      preset: scattered
      palette: cyan_magenta
      box_width: 48
edges:
  - from: subs.cues
    to: lyrics.cues
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk := nebula.NewManualClock(time.Unix(0, 0))
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{Clock: clk})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var (
		tapMu          sync.Mutex
		gotCues        bool
		overlayPayload map[string]any
	)
	eng.SetTap(nebula.TapConfig{
		WatchedNodes: map[string]string{
			"subs":   "cues",
			"lyrics": "overlay",
		},
	}, func(ev nebula.OutletTapEvent) {
		tapMu.Lock()
		defer tapMu.Unlock()
		switch {
		case ev.NodeID == "subs" && ev.Outlet == "cues":
			gotCues = true
		case ev.NodeID == "lyrics" && ev.Outlet == "overlay":
			if raw, ok := ev.Value.JSON(); ok {
				_ = json.Unmarshal(raw, &overlayPayload)
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier 1: %v", err)
		}
		tapMu.Lock()
		ready := gotCues
		tapMu.Unlock()
		if ready {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	ptsVal, _ := nebula.NumberValue(2.0)
	if err := eng.SendInput(ctx, "lyrics", "pts", ptsVal); err != nil {
		t.Fatalf("SendInput pts: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier 2: %v", err)
	}
	tapMu.Lock()
	active := overlayPayload["active"]
	snap := overlayPayload
	tapMu.Unlock()
	if active != true {
		t.Fatalf("expected lyrics.overlay active=true at pts=2.0s, got %+v", snap)
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Engine.Run exit: %v", err)
	}
}

func TestLoadAndSaveLibraryDirWithNestedDependenciesAndConfinement(t *testing.T) {
	libDir := t.TempDir()

	// Write "a-outer.yaml" (depends on graph/z-inner@1) and "z-inner.yaml" to prove
	// LoadLibraryDir resolves cross-file dependencies regardless of lexical filename order.
	innerSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: z-inner
component_version: 1
nodes:
  tog:
    type: transform/toggle@1
edges: []
inlets:
  - name: trigger
    type: event
    target: tog.trigger
outlets:
  - name: active
    type: bool
    target: tog.active
`))
	if err != nil {
		t.Fatalf("ParseYAML inner: %v", err)
	}
	outerSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: a-outer
component_version: 1
nodes:
  inner:
    type: graph/z-inner@1
edges: []
inlets:
  - name: trigger
    type: event
    target: inner.trigger
outlets:
  - name: active
    type: bool
    target: inner.active
`))
	if err != nil {
		t.Fatalf("ParseYAML outer: %v", err)
	}

	outerPath, err := nodes.SaveComponentToDir(libDir, outerSpec)
	if err != nil {
		t.Fatalf("SaveComponentToDir outer: %v", err)
	}
	innerPath, err := nodes.SaveComponentToDir(libDir, innerSpec)
	if err != nil {
		t.Fatalf("SaveComponentToDir inner: %v", err)
	}
	if filepath.Base(outerPath) != "a-outer.yaml" || filepath.Base(innerPath) != "z-inner.yaml" {
		t.Fatalf("unexpected saved filenames: %q, %q", outerPath, innerPath)
	}

	cat := nodes.DefaultCatalog()
	defs, err := nodes.LoadLibraryDir(cat, libDir)
	if err != nil {
		t.Fatalf("LoadLibraryDir: %v", err)
	}
	if len(defs) != 2 {
		t.Fatalf("loaded %d defs, want 2", len(defs))
	}
	if _, ok := cat.Registry().Lookup(nodegraph.MustParseTypeID("graph/a-outer@1")); !ok {
		t.Fatalf("expected graph/a-outer@1 registered")
	}

	// Symlink escaping libDir must be rejected fail-closed!
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "escaped.yaml")
	if err := os.WriteFile(outsideFile, []byte("version: 1\nname: escaped\nnodes: {}\n"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(libDir, "escaped.yaml")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	cat2 := nodes.DefaultCatalog()
	if _, err := nodes.LoadLibraryDir(cat2, libDir); !errors.Is(err, nebula.ErrPathBlocked) {
		t.Fatalf("expected ErrPathBlocked on symlink escape, got: %v", err)
	}
}
