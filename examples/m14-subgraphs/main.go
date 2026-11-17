// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m14-subgraphs is the Milestone 14 runnable example demonstrating
// composable subgraphs (`graph/*`), 1:1 boundary port & parameter forwarding,
// fail-closed capability roll-up, embedded standard-library components plus
// confined workspace `--lib` libraries, direct boundary outlet tapping, and
// surgical live hot-reload across flattened subgraph boundaries without adding
// scripting or expressions to the MIT-licensed ntnodegraph spec.
//
// Run the deterministic walkthrough:
//
//	go run ./examples/m14-subgraphs
//
// Or launch interactive Split-Pane Nebula Studio (press Enter or double-click
// `cinema` or `lyrics` to drill into the reusable `graph/*` component):
//
//	./bin/m14-subgraphs -studio
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

//go:embed graph.yaml
var defaultGraphYAML []byte

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded graph.yaml)")
	libDir := flag.String("lib", "", "Optional workspace component library directory")
	launchStudio := flag.Bool("studio", false, "Launch interactive Split-Pane Nebula Studio")
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m14-subgraphs: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m14-subgraphs: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	if *launchStudio {
		if err := runInteractiveStudio(context.Background(), rawSpec, *specPath, *libDir, mode); err != nil {
			fmt.Fprintf(os.Stderr, "m14-subgraphs: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM14Walkthrough(ctx, rawSpec, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m14-subgraphs: %v\n", err)
		os.Exit(1)
	}
}

func runInteractiveStudio(
	ctx context.Context,
	rawSpec []byte,
	specPath string,
	libDir string,
	gpuBackend nebula.GPUBackendMode,
) error {
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return err
	}
	var libDirs []string
	if strings.TrimSpace(libDir) != "" {
		libDirs = []string{libDir}
	}
	st, err := studio.New(ctx, studio.Config{
		InitialSpec:       spec,
		SpecPath:          specPath,
		LibraryDirs:       libDirs,
		PersistLibraryDir: libDir,
		Catalog:           nodes.DefaultCatalog(),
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

	st.Editor().SelectNode("lyrics")
	_ = st.Editor().SetNodeParamsExpanded("cinema", true)
	_ = st.Editor().SetNodeParamsExpanded("lyrics", true)
	st.SetPinnedParamNode("lyrics")

	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runM14Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	fmt.Fprintln(out, "=== Nebula Milestone 14: Composable Subgraphs (graph/*) & Component Libraries ===")

	cat := nodes.DefaultCatalog()

	// Stage 1: Fail-closed capability roll-up & host Policy gate.
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}
	missingCapSpec := spec.Clone()
	cinemaNoCap := missingCapSpec.Nodes["cinema"]
	cinemaNoCap.Capabilities = nil
	missingCapSpec.Nodes["cinema"] = cinemaNoCap
	_, _, flattenCapErr := nodegraph.Flatten(missingCapSpec, cat.SharedRegistry(), cat.Library(), nodegraph.FlattenOptions{
		Backend: nebula.BackendProfile(),
	})
	if !errors.Is(flattenCapErr, nodegraph.ErrUndeclaredCapability) {
		return fmt.Errorf("expected ErrUndeclaredCapability when cinema omits gpu capability, got %v", flattenCapErr)
	}
	_, deniedErr := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{GPUBackend: gpuBackend},
	})
	if !errors.Is(deniedErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied under zero-grant Policy, got %v", deniedErr)
	}
	fmt.Fprintln(out, "\n[1/4] Fail-Closed Subgraph Capability Roll-Up & Host Policy Gate")
	fmt.Fprintf(out, "  • cinema (graph/cinema-stage@1) without capabilities:[gpu] -> %v\n", flattenCapErr)
	fmt.Fprintf(out, "  • graph.yaml under zero-grant host Policy                  -> %v\n", deniedErr)

	// Stage 2: Execute composed graph/cinema-stage@1 + graph/lyric-overlay@1 with boundary outlet tap.
	runSpec, err := nodegraph.ApplyEdits(spec, nodegraph.RemoveNode("clock"))
	if err != nil {
		return err
	}

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 21, 0, 0, 0, time.UTC))
	var (
		mu             sync.Mutex
		latest         nebula.FrameRenderEvent
		tappedLyric    string
		gotCues        bool
		gotInitialMode bool
	)
	_, hasModeFlip := runSpec.Nodes["mode_flip"]
	eng, err := nebula.NewEngine(runSpec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
		Clock:  clk,
		Output: io.Discard,
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{
				"lyrics":    "text",
				"srt":       "cues",
				"mode_flip": "value",
			},
		},
		OnTap: func(ev nebula.OutletTapEvent) {
			mu.Lock()
			if ev.NodeID == "srt" && ev.Outlet == "cues" {
				gotCues = true
			}
			if ev.NodeID == "mode_flip" && ev.Outlet == "value" {
				gotInitialMode = true
			}
			if ev.NodeID == "lyrics" && ev.Outlet == "text" {
				if s, ok := ev.Value.StringVal(); ok && strings.TrimSpace(s) != "" {
					tappedLyric = strings.ReplaceAll(strings.TrimSpace(s), "\n", " / ")
				}
			}
			mu.Unlock()
		},
		OnRender: func(ev nebula.FrameRenderEvent) {
			if ev.NodeID == "stage_out" && ev.Frame != nil {
				mu.Lock()
				latest = ev
				mu.Unlock()
			}
		},
	})
	if err != nil {
		return fmt.Errorf("new engine: %w", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(runCtx) }()
	stopEngine := func() error {
		cancelRun()
		return <-runDone
	}

	if err := eng.SendInput(runCtx, "srt", "trigger", nebula.BangValue()); err != nil {
		_ = stopEngine()
		return err
	}
	for {
		if err := eng.Barrier(runCtx); err != nil {
			_ = stopEngine()
			return err
		}
		mu.Lock()
		ready := gotCues && (!hasModeFlip || gotInitialMode)
		mu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}

	stepPTS := func(pts float64) (nebula.FrameRenderEvent, string, error) {
		sv, _ := nebula.NumberValue(pts)
		if err := eng.SendInput(runCtx, "video", "seek", sv); err != nil {
			return nebula.FrameRenderEvent{}, "", err
		}
		if err := eng.SendInput(runCtx, "video", "trigger", nebula.BangValue()); err != nil {
			return nebula.FrameRenderEvent{}, "", err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return nebula.FrameRenderEvent{}, "", err
		}
		if _, err := clk.Advance(runCtx, 16*time.Millisecond); err != nil {
			return nebula.FrameRenderEvent{}, "", err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return nebula.FrameRenderEvent{}, "", err
		}
		mu.Lock()
		defer mu.Unlock()
		return latest, tappedLyric, nil
	}

	fmt.Fprintln(out, "\n[2/4] Composed Standard-Library Subgraphs & Direct Boundary Outlet Tap")
	checkpoints := []struct {
		pts   float64
		label string
	}{
		{0.05, "Intro Curtain Opening"},
		{0.30, "Cue #1 Entrance"},
		{1.50, "Cue #2 Entrance"},
		{3.40, "Cue #3 Entrance"},
	}
	for _, cp := range checkpoints {
		ev, tapTxt, sErr := stepPTS(cp.pts)
		if sErr != nil {
			_ = stopEngine()
			return sErr
		}
		eff := "none"
		if ev.Overlay != nil && ev.Overlay.Active {
			eff = ev.Overlay.Effect
		}
		if tapTxt == "" {
			tapTxt = "(curtain intro)"
		}
		fmt.Fprintf(out, "  • pts=%4.2fs %-22s -> mode=%-5s effect=%-10s lyrics.text=%q\n",
			cp.pts, "("+cp.label+")", ev.RenderMode, eff, tapTxt)
	}
	gpuStats := eng.GPUStats()
	fmt.Fprintf(out, "  • Flattened GPU Residency (%s) -> uploads=%d filter_passes=%d downloads=%d (zero mid-subgraph readbacks)\n",
		gpuStats.Backend, gpuStats.Uploads, gpuStats.RenderPasses, gpuStats.Downloads)

	// Stage 3: Live surgical hot-reload of forwarded parameter on graph/lyric-overlay@1.
	reloaded := runSpec.Clone()
	reloaded.Nodes["lyrics"].Params["preset"] = "decrypt"
	rep, err := eng.Reload(runCtx, reloaded)
	if err != nil {
		_ = stopEngine()
		return fmt.Errorf("reload: %w", err)
	}
	evDecrypt, _, err := stepPTS(1.50)
	if err != nil {
		_ = stopEngine()
		return err
	}
	if err := stopEngine(); err != nil {
		return err
	}
	if !slices.Equal(rep.RestartedNodes, []string{"lyrics__fx"}) {
		return fmt.Errorf("expected surgical reload to restart only [lyrics__fx], got kept=%v restarted=%v", rep.KeptNodes, rep.RestartedNodes)
	}
	if evDecrypt.Overlay == nil || evDecrypt.Overlay.Effect != "decrypt" {
		return fmt.Errorf("expected decrypt overlay after live parameter reload, got %+v", evDecrypt.Overlay)
	}
	fmt.Fprintln(out, "\n[3/4] Surgical Live Hot-Reload Across Flattened Subgraph Boundaries")
	fmt.Fprintf(out, "  • Patched lyrics.params.preset=decrypt -> kept=%d concrete nodes, restarted=%v\n",
		len(rep.KeptNodes), rep.RestartedNodes)
	fmt.Fprintf(out, "  • Verified pts=1.50s overlay           -> effect=%s cue_id=%s cells=%d\n",
		evDecrypt.Overlay.Effect, evDecrypt.Overlay.CueID, len(evDecrypt.Overlay.Cells))

	// Stage 4: Group-to-Subgraph promotion, confined workspace --lib persistence, & LLM catalog discovery.
	fmt.Fprintln(out, "\n[4/4] Group Promotion, Confined Workspace Library (--lib), & LLM Catalog Discovery")
	if err := verifyGroupPromotionAndLibrary(out); err != nil {
		return err
	}

	fmt.Fprintln(out, "\nMilestone 14 verification complete.")
	return nil
}

func verifyGroupPromotionAndLibrary(out io.Writer) error {
	groupedSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: hn-editorial-pipeline
groups:
  editorial:
    label: Editorial Filter & Typeset
    nodes: [filter, typeset]
nodes:
  hn:
    type: source/http@1
    capabilities: [net:hn.algolia.com]
    params:
      url: https://hn.algolia.com/api/v1/search?tags=front_page
  filter:
    type: transform/filter@1
    params:
      keyword: wasm
  typeset:
    type: transform/hn-typesetter@1
    params:
      limit: 8
  view:
    type: surface/nthtml@1
edges:
  - from: hn.body
    to: filter.in
  - from: filter.out
    to: typeset.json
  - from: typeset.document
    to: view.document
`))
	if err != nil {
		return err
	}

	baseCat := nodes.DefaultCatalog()
	comp, nextParent, _, err := nodegraph.PromoteGroupToSubgraph(
		groupedSpec,
		"editorial",
		baseCat.SharedRegistry(),
		nodegraph.ExtractOptions{
			ComponentName: "editorial-stage",
			Backend:       nebula.BackendProfile(),
		},
	)
	if err != nil {
		return fmt.Errorf("PromoteGroupToSubgraph: %w", err)
	}

	tmpLibDir, err := os.MkdirTemp("", "nebula-m14-lib-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpLibDir) }()

	savedPath, err := nodes.SaveComponentToDir(tmpLibDir, comp)
	if err != nil {
		return fmt.Errorf("SaveComponentToDir: %w", err)
	}

	freshCat := nodes.DefaultCatalog()
	loadedDefs, err := nodes.LoadLibraryDir(freshCat, tmpLibDir)
	if err != nil {
		return fmt.Errorf("LoadLibraryDir: %w", err)
	}
	if len(loadedDefs) != 1 || loadedDefs[0].ID.String() != "graph/editorial-stage@1" {
		return fmt.Errorf("unexpected loadedDefs: %+v", loadedDefs)
	}
	if _, _, err := nodegraph.Flatten(nextParent, freshCat.SharedRegistry(), freshCat.Library(), nodegraph.FlattenOptions{
		Backend: nebula.BackendProfile(),
	}); err != nil {
		return fmt.Errorf("Flatten(promoted parent): %w", err)
	}

	libJSON, err := freshCat.Library().LibraryJSON(freshCat.SharedRegistry())
	if err != nil {
		return err
	}
	var payload struct {
		Components []nodegraph.ComponentSummary `json:"components"`
	}
	if err := json.Unmarshal(libJSON, &payload); err != nil {
		return err
	}

	ids := make([]string, 0, len(payload.Components))
	for _, c := range payload.Components {
		ids = append(ids, c.ID.String())
	}
	fmt.Fprintf(out, "  • Promoted group 'editorial' -> %s (%s)\n", loadedDefs[0].ID, filepath.Base(savedPath))
	fmt.Fprintf(out, "  • Visible library components -> %v\n", ids)
	return nil
}
