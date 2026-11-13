// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m12-inspector-tap is the Milestone 12 runnable example demonstrating
// dual-surface parameter editing (collapsible inline card drawers in the MIT
// ntnodegraph editor + Studio's docked ntimgui parameter inspector with node
// pinning) and non-intrusive intermediate outlet previewing (on-card live
// thumbnails, Follow-Selection Viewer tapping, and A/B split-screen comparison).
//
// Run the deterministic walkthrough:
//
//	go run ./examples/m12-inspector-tap
//
// Or launch the interactive Split-Pane Studio pre-configured with inline drawers,
// on-card live previews, pinned grade controls, and an active intermediate tap:
//
//	./bin/m12-inspector-tap -studio
package main

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/nodegraph/editor"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
)

//go:embed graph.yaml
var defaultGraphYAML []byte

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded graph.yaml)")
	launchStudio := flag.Bool("studio", false, "Launch interactive Nebula Studio with inline drawers, card previews, and intermediate tap active")
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m12-inspector-tap: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m12-inspector-tap: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	if *launchStudio {
		if err := runInteractiveStudio(context.Background(), rawSpec, *specPath, mode); err != nil {
			fmt.Fprintf(os.Stderr, "m12-inspector-tap: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM12Walkthrough(ctx, rawSpec, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m12-inspector-tap: %v\n", err)
		os.Exit(1)
	}
}

func runInteractiveStudio(
	ctx context.Context,
	rawSpec []byte,
	specPath string,
	gpuBackend nebula.GPUBackendMode,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec,
		SpecPath:    specPath,
		Catalog:     nodes.DefaultCatalog(),
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
		Mode:                editor.RenderVector,
		Layout:              studio.LayoutSplit,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		return err
	}
	defer func() { _ = st.Shutdown() }()

	st.Editor().SelectNode("grade")
	_ = st.Editor().SetNodeParamsExpanded("grade", true)
	_ = st.Editor().SetNodePreviewExpanded("keyer", true)
	_ = st.Editor().SetNodePreviewExpanded("grade", true)
	_ = st.Editor().SetViewerNode("grade")
	st.SetPinnedParamNode("grade")

	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runM12Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	fmt.Fprintln(out, "=== Nebula Milestone 12: Parameter Drawers, ntimgui Dock & Intermediate Outlet Taps ===")

	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}
	cat := nodes.DefaultCatalog()

	// 1. Non-intrusive runtime Outlet Tap across intermediate GPU filter stages + cached replay.
	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 14, 0, 0, 0, time.UTC))
	var tapMu sync.Mutex
	stageTaps := make(map[string]nebula.OutletTapEvent)

	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
		Clock:  clk,
		Output: io.Discard,
	})
	if err != nil {
		return fmt.Errorf("NewEngine: %w", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- eng.Run(runCtx)
	}()

	stopEngine := func() error {
		cancelRun()
		return <-runDone
	}

	// Advance 1 frame BEFORE installing any tap -> zero PreviewReads on the hot path!
	if err := eng.Inject(runCtx, "clock", "tick", nebula.BangValue()); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(ctx); err != nil {
		_ = stopEngine()
		return err
	}
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		_ = stopEngine()
		return err
	}
	if err := eng.Barrier(ctx); err != nil {
		_ = stopEngine()
		return err
	}
	preTapGPU := eng.GPUStats()
	if preTapGPU.PreviewReads != 0 {
		_ = stopEngine()
		return fmt.Errorf("expected 0 PreviewReads before installing tap, got %d", preTapGPU.PreviewReads)
	}

	// Now install a live tap watching intermediate stages [keyer, grade, bloom] with ReplayCached: true!
	eng.SetTap(nebula.TapConfig{
		WatchedNodes: map[string]string{
			"keyer": "texture",
			"grade": "texture",
			"bloom": "texture",
		},
		MaxPreviewWidth:  160,
		MaxPreviewHeight: 90,
		ReplayCached:     true,
	}, func(ev nebula.OutletTapEvent) {
		tapMu.Lock()
		stageTaps[ev.NodeID] = ev
		tapMu.Unlock()
	})
	if err := eng.Barrier(ctx); err != nil {
		_ = stopEngine()
		return err
	}

	postTapGPU := eng.GPUStats()
	if err := stopEngine(); err != nil {
		return fmt.Errorf("Engine.Run: %w", err)
	}

	tapMu.Lock()
	keyerEv, okK := stageTaps["keyer"]
	gradeEv, okG := stageTaps["grade"]
	bloomEv, okB := stageTaps["bloom"]
	tapMu.Unlock()

	if !okK || !okG || !okB || keyerEv.Frame == nil || gradeEv.Frame == nil || bloomEv.Frame == nil {
		return fmt.Errorf("expected cached replay frames for keyer, grade, and bloom; got ok=(%v,%v,%v)", okK, okG, okB)
	}
	if postTapGPU.Downloads != preTapGPU.Downloads {
		return fmt.Errorf("expected tap readbacks to preserve GPUStats.Downloads (%d -> %d)", preTapGPU.Downloads, postTapGPU.Downloads)
	}
	if postTapGPU.PreviewReads < 3 {
		return fmt.Errorf("expected >= 3 GPUStats.PreviewReads from stage replay, got %d", postTapGPU.PreviewReads)
	}

	fmt.Fprintf(out, "\n1. Zero-Spec-Edit Intermediate Outlet Tap & Cached Replay (%s · %s):\n", postTapGPU.Backend, postTapGPU.AdapterName)
	fmt.Fprintf(out, "   keyer.texture -> %dx%d thumbnail (%s)\n", keyerEv.Frame.Width(), keyerEv.Frame.Height(), keyerEv.Summary)
	fmt.Fprintf(out, "   grade.texture -> %dx%d thumbnail (%s)\n", gradeEv.Frame.Width(), gradeEv.Frame.Height(), gradeEv.Summary)
	fmt.Fprintf(out, "   bloom.texture -> %dx%d thumbnail (%s)\n", bloomEv.Frame.Width(), bloomEv.Frame.Height(), bloomEv.Summary)
	fmt.Fprintf(out, "   GPU telemetry -> downloads=%d (unchanged) · preview_reads=%d\n", postTapGPU.Downloads, postTapGPU.PreviewReads)

	// 2. Live Split-Pane Studio: Inline Card Drawers + On-Card Thumbnails + ntimgui Dock + A/B Wipe Compare!
	stClk := nebula.NewManualClock(time.Date(2026, 11, 13, 14, 5, 0, 0, time.UTC))
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: spec.Clone(),
		Catalog:     cat,
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
		Clock:               stClk,
		Mode:                editor.RenderGrid,
		Layout:              studio.LayoutSplit,
		Width:               148,
		Height:              38,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		return fmt.Errorf("studio.New: %w", err)
	}
	defer func() { _ = st.Shutdown() }()

	// Expand inline parameters + live thumbnail preview on 'grade', pin 'grade' in the ntimgui dock,
	// tap 'keyer' into the Viewer, and enable A/B Split-Screen Wipe Compare!
	st.Editor().SelectNode("grade")
	_ = st.Editor().SetNodeParamsExpanded("grade", true)
	_ = st.Editor().SetNodePreviewExpanded("grade", true)
	st.SetPinnedParamNode("grade")
	_ = st.Editor().SetViewerNode("keyer")
	_ = st.ToggleABCompare()

	st.TriggerSources()
	if err := st.Engine().Barrier(ctx); err != nil {
		return err
	}
	if _, err := stClk.Advance(ctx, 16*time.Millisecond); err != nil {
		return err
	}
	if err := st.Engine().Barrier(ctx); err != nil {
		return err
	}
	_ = st.DrainEngineEvents()

	// Select 'bloom' on canvas while 'grade' remains pinned in the ntimgui Parameter Dock!
	st.Editor().SelectNode("bloom")
	viewStr := ansi.Strip(st.View().Content)
	if !strings.Contains(viewStr, "INSPECTOR [PINNED: grade]") || !strings.Contains(viewStr, "A/B COMPARE · keyer.texture ⇄ monitor") {
		return fmt.Errorf("unexpected Studio Split+Dock+A/B view:\n%s", viewStr)
	}
	cardPrev, hasCardPrev := st.Editor().NodePreview("grade")
	if !hasCardPrev || !cardPrev.Active || cardPrev.Image == nil {
		return fmt.Errorf("expected live on-card thumbnail on grade, got has=%v prev=%+v", hasCardPrev, cardPrev)
	}

	// Also verify crisp Vector rasterization of the expanded inline slider + live thumbnail card!
	vectorImg := editor.RenderSceneVector(
		editor.BuildSceneWithOptions(
			st.Editor().Spec(),
			cat.Registry(),
			st.Editor().Selection(),
			nil,
			editor.SceneOptions{
				ParamsExpanded:  map[string]bool{"grade": true},
				PreviewExpanded: map[string]bool{"grade": true},
				NodePreviews:    map[string]editor.NodePreview{"grade": cardPrev},
				ViewerNodeID:    "keyer",
			},
		),
		editor.DefaultCamera(),
		960,
		540,
		editor.DefaultTheme(),
		"M12 VECTOR CARD DRAWERS",
	)
	if vectorImg == nil || vectorImg.Bounds().Dx() != 960 {
		return fmt.Errorf("unexpected RenderSceneVector bounds")
	}

	fmt.Fprintln(out, "\n2. Dual-Surface Parameter Editing & Live Canvas/Viewer Previews:")
	fmt.Fprintf(out, "   Inline Card Drawer  -> grade params expanded + live %dx%d RGBA card thumbnail\n",
		cardPrev.Image.Bounds().Dx(), cardPrev.Image.Bounds().Dy())
	fmt.Fprintf(out, "   ntimgui Studio Dock -> pinned to %q while canvas selection is %q\n",
		st.PinnedParamNode(), st.Editor().Selection().PrimaryNode())
	fmt.Fprintf(out, "   Viewer Mode         -> A/B Split Compare (%s.texture ⇄ monitor) · %d spec edges mutated\n",
		st.ActiveViewerTap(), len(st.Editor().Spec().Edges)-len(spec.Edges))
	fmt.Fprintln(out, "\nMilestone 12 verification complete.")
	return nil
}
