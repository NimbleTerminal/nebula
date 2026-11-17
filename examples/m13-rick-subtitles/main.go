// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m13-rick-subtitles is the Milestone 13 runnable example demonstrating
// how Nebula declaratively composes ../ntrick's PTS-locked video, SRT/WebVTT
// subtitle cue synchronization (via ntvideo), deterministic tuiffects lyric
// animations, WGSL radial swirl + 800ms stage curtain shaders, and per-cue
// Kitty ⇄ Glyph renderer alternation without adding scripting or expressions to
// the MIT-licensed ntnodegraph spec.
//
// Run the deterministic walkthrough:
//
//	go run ./examples/m13-rick-subtitles
//
// Or launch interactive Split-Pane Nebula Studio (pass -rick to wire
// ../ntrick/media/rick-320.mp4 + Never_Gonna_Give_You_Up.srt directly):
//
//	./bin/m13-rick-subtitles -studio
//	./bin/m13-rick-subtitles -studio -rick
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

//go:embed graph.yaml
var defaultGraphYAML []byte

//go:embed rick-subtitles.yaml
var rickSubtitlesYAML []byte

func main() {
	specPath := flag.String("spec", "", "Optional path to graph YAML file (defaults to embedded graph.yaml)")
	launchStudio := flag.Bool("studio", false, "Launch interactive Split-Pane Nebula Studio")
	useRickMedia := flag.Bool("rick", false, "Bind rick-subtitles.yaml against -media-dir (defaults to ../ntrick/media)")
	mediaDir := flag.String("media-dir", "../ntrick/media", "Media directory containing rick-320.mp4 and Never_Gonna_Give_You_Up.srt when -rick is set")
	gpuBackend := flag.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	flag.Parse()

	mode, err := nebula.ParseGPUBackendMode(*gpuBackend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m13-rick-subtitles: %v\n", err)
		os.Exit(2)
	}

	rawSpec := defaultGraphYAML
	grants := []nodegraph.Capability{nodegraph.MustParseCapability("gpu")}

	if *useRickMedia {
		spec, fsGrant, mErr := bindRickMediaSpec(*mediaDir)
		if mErr != nil {
			fmt.Fprintf(os.Stderr, "m13-rick-subtitles: %v\n", mErr)
			os.Exit(1)
		}
		rawSpec, err = nodegraph.MarshalYAML(spec)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m13-rick-subtitles: %v\n", err)
			os.Exit(1)
		}
		grants = append(grants, fsGrant)
	} else if *specPath != "" {
		rawSpec, err = os.ReadFile(*specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "m13-rick-subtitles: read spec: %v\n", err)
			os.Exit(1)
		}
	}

	if *launchStudio {
		if err := runInteractiveStudio(context.Background(), rawSpec, *specPath, grants, mode); err != nil {
			fmt.Fprintf(os.Stderr, "m13-rick-subtitles: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runM13Walkthrough(ctx, rawSpec, *mediaDir, mode, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m13-rick-subtitles: %v\n", err)
		os.Exit(1)
	}
}

func bindRickMediaSpec(rawMediaDir string) (*nodegraph.Spec, nodegraph.Capability, error) {
	absDir, err := filepath.Abs(rawMediaDir)
	if err != nil {
		return nil, nodegraph.Capability{}, fmt.Errorf("resolve media dir %q: %w", rawMediaDir, err)
	}
	if runtime.GOOS != "js" {
		if realDir, evalErr := filepath.EvalSymlinks(absDir); evalErr == nil {
			absDir = realDir
		}
	}
	mp4Path := filepath.ToSlash(filepath.Join(absDir, "rick-320.mp4"))
	srtPath := filepath.ToSlash(filepath.Join(absDir, "Never_Gonna_Give_You_Up.srt"))
	if _, err := os.Stat(srtPath); err != nil {
		return nil, nodegraph.Capability{}, fmt.Errorf("missing SRT sidecar %q: %w", srtPath, err)
	}
	if _, err := os.Stat(mp4Path); err != nil {
		return nil, nodegraph.Capability{}, fmt.Errorf("missing MP4 clip %q: %w", mp4Path, err)
	}

	scope := filepath.ToSlash(absDir) + "/*"
	fsCap, err := nodegraph.ParseCapability("fs:" + scope)
	if err != nil {
		return nil, nodegraph.Capability{}, err
	}

	spec, err := nodegraph.ParseYAML(rickSubtitlesYAML)
	if err != nil {
		return nil, nodegraph.Capability{}, err
	}
	vidNode := spec.Nodes["video"]
	vidNode.Capabilities = []nodegraph.Capability{fsCap}
	vidNode.Params["source"] = mp4Path
	spec.Nodes["video"] = vidNode

	srtNode := spec.Nodes["srt"]
	srtNode.Capabilities = []nodegraph.Capability{fsCap}
	srtNode.Params["path"] = srtPath
	spec.Nodes["srt"] = srtNode

	return spec, fsCap, nil
}

func runInteractiveStudio(
	ctx context.Context,
	rawSpec []byte,
	specPath string,
	grants []nodegraph.Capability,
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
			Grants:     grants,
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

	st.Editor().SelectNode("lyrics_fx")
	_ = st.Editor().SetNodeParamsExpanded("timeline_mod", true)
	_ = st.Editor().SetNodeParamsExpanded("lyrics_fx", true)
	_ = st.Editor().SetNodePreviewExpanded("curtain", true)
	st.SetPinnedParamNode("lyrics_fx")

	p := tea.NewProgram(st)
	_, err = p.Run()
	return err
}

func runM13Walkthrough(
	ctx context.Context,
	rawSpec []byte,
	ntrickMediaDir string,
	gpuBackend nebula.GPUBackendMode,
	out io.Writer,
) error {
	fmt.Fprintln(out, "=== Nebula Milestone 13: PTS-Locked Subtitles, tuiffects Overlays & Stage Shaders ===")

	cat := nodes.DefaultCatalog()

	// Stage 1: Fail-closed capability & traversal gate on rick-subtitles.yaml.
	rickSpec, err := nodegraph.ParseYAML(rickSubtitlesYAML)
	if err != nil {
		return fmt.Errorf("parse rick-subtitles.yaml: %w", err)
	}
	_, deniedErr := nebula.NewEngine(rickSpec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
	})
	if !errors.Is(deniedErr, nebula.ErrCapabilityDenied) {
		return fmt.Errorf("expected ErrCapabilityDenied when fs:media/* is ungranted, got %v", deniedErr)
	}
	fmt.Fprintln(out, "\n[1/4] Fail-Closed Subtitle & Media Capability Gate")
	fmt.Fprintf(out, "  • rick-subtitles.yaml without fs:media/* grant -> %v\n", deniedErr)

	// Stage 2: Full PTS-locked stage curtain + swirl + tuiffects 4-effect cycle + Kitty/Glyph toggle.
	spec, err := nodegraph.ParseYAML(rawSpec)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}
	// Pause the 24Hz wall-clock timer during deterministic PTS stepping.
	delete(spec.Nodes, "clock")
	filteredEdges := spec.Edges[:0]
	for _, e := range spec.Edges {
		if e.From.Node != "clock" {
			filteredEdges = append(filteredEdges, e)
		}
	}
	spec.Edges = filteredEdges

	clk := nebula.NewManualClock(time.Date(2026, 11, 13, 17, 0, 0, 0, time.UTC))
	var (
		mu             sync.Mutex
		latest         nebula.FrameRenderEvent
		gotCues        bool
		gotInitialMode bool
	)
	_, hasModeFlip := spec.Nodes["mode_flip"]
	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: gpuBackend,
		},
		Clock:  clk,
		Output: io.Discard,
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{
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
	eng.ClearTap()

	stepPTS := func(pts float64) (nebula.FrameRenderEvent, error) {
		sv, _ := nebula.NumberValue(pts)
		if err := eng.SendInput(runCtx, "video", "seek", sv); err != nil {
			return nebula.FrameRenderEvent{}, err
		}
		if err := eng.SendInput(runCtx, "video", "trigger", nebula.BangValue()); err != nil {
			return nebula.FrameRenderEvent{}, err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return nebula.FrameRenderEvent{}, err
		}
		if _, err := clk.Advance(runCtx, 16*time.Millisecond); err != nil {
			return nebula.FrameRenderEvent{}, err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return nebula.FrameRenderEvent{}, err
		}
		mu.Lock()
		defer mu.Unlock()
		return latest, nil
	}

	fmt.Fprintln(out, "\n[2/4] PTS-Locked Curtain, Radial Swirl, tuiffects Cycle & Renderer Alternation")
	checkpoints := []struct {
		pts   float64
		label string
	}{
		{0.05, "Intro Curtain Opening"},
		{0.30, "Cue #1 Entrance"},
		{1.50, "Cue #2 Entrance"},
		{3.40, "Cue #3 Entrance"},
		{5.45, "Cue #4 Entrance"},
		{6.40, "Cue #4 Settled Drift"},
	}
	for _, cp := range checkpoints {
		ev, sErr := stepPTS(cp.pts)
		if sErr != nil {
			_ = stopEngine()
			return sErr
		}
		eff := "none"
		lyric := "(stage curtain only)"
		if ev.Overlay != nil && ev.Overlay.Active {
			eff = ev.Overlay.Effect
			lyric = extractOverlayPreviewText(ev.Overlay)
		}
		fmt.Fprintf(out, "  • pts=%4.2fs %-22s -> mode=%-5s effect=%-10s lyric=%q\n",
			cp.pts, "("+cp.label+")", ev.RenderMode, eff, lyric)
	}

	gpuStats := eng.GPUStats()
	fmt.Fprintf(out, "  • GPU Residency (%s)       -> uploads=%d filter_passes=%d downloads=%d (1 upload + 1 download/frame)\n",
		gpuStats.Backend, gpuStats.Uploads, gpuStats.RenderPasses, gpuStats.Downloads)

	// Stage 3: Live Hot-Reload retuning lyrics_fx & cue_sync + non-linear backward seek.
	reloaded := spec.Clone()
	reloaded.Nodes["lyrics_fx"].Params["preset"] = "decrypt"
	reloaded.Nodes["cue_sync"].Params["lead_ms"] = 120.0
	rep, err := eng.Reload(runCtx, reloaded)
	if err != nil {
		_ = stopEngine()
		return fmt.Errorf("reload: %w", err)
	}
	evDecrypt, err := stepPTS(1.50)
	if err != nil {
		_ = stopEngine()
		return err
	}
	if err := stopEngine(); err != nil {
		return err
	}
	fmt.Fprintln(out, "\n[3/4] Live Hot-Reload & Non-Linear Backward PTS Seek")
	fmt.Fprintf(out, "  • Reload Report             -> kept=%d restarted=%v\n", len(rep.KeptNodes), rep.RestartedNodes)
	if evDecrypt.Overlay != nil {
		fmt.Fprintf(out, "  • Backward Seek (pts=1.50s) -> cue_id=%s effect=%s cells=%d\n",
			evDecrypt.Overlay.CueID, evDecrypt.Overlay.Effect, len(evDecrypt.Overlay.Cells))
	}

	// Stage 4: Optional real ../ntrick sidecar probe when present on disk.
	fmt.Fprintln(out, "\n[4/4] Sibling ../ntrick Real Subtitle & Chorus Seek Probe")
	if err := probeRealNTrickSRT(ctx, ntrickMediaDir, out); err != nil {
		return err
	}

	fmt.Fprintln(out, "\nMilestone 13 verification complete.")
	return nil
}

func probeRealNTrickSRT(ctx context.Context, mediaDir string, out io.Writer) error {
	if runtime.GOOS == "js" || mediaDir == "" {
		fmt.Fprintln(out, "  • Skipped real ../ntrick media probe (hermetic WASM / empty media-dir mode)")
		return nil
	}
	absDir, err := filepath.Abs(mediaDir)
	if err != nil {
		fmt.Fprintln(out, "  • Skipped real ../ntrick media probe (hermetic environment)")
		return nil
	}
	if realDir, evalErr := filepath.EvalSymlinks(absDir); evalErr == nil {
		absDir = realDir
	}
	srtPath := filepath.ToSlash(filepath.Join(absDir, "Never_Gonna_Give_You_Up.srt"))
	if _, statErr := os.Stat(srtPath); statErr != nil {
		fmt.Fprintln(out, "  • Skipped real ../ntrick media probe (../ntrick/media not present; hermetic CI green)")
		return nil
	}

	scope := filepath.ToSlash(absDir) + "/*"
	probeSpec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: ntrick-srt-chorus-probe
nodes:
  srt:
    type: source/subtitles@1
    capabilities:
      - fs:%s
    params:
      format: srt
      path: %s
  cue_sync:
    type: transform/cue-sync@1
  lyrics_fx:
    type: transform/tuiffects@1
    params:
      box_height: 8
      box_width: 64
      preset: cycle_ntrick
edges:
  - from: srt.cues
    to: cue_sync.cues
  - from: cue_sync.cue
    to: lyrics_fx.cue
`, scope, srtPath)))
	if err != nil {
		return err
	}

	var (
		mu      sync.Mutex
		cueText string
		ovCells int
	)
	eng, err := nebula.NewEngine(probeSpec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("fs:" + scope)},
		},
		Tap: nebula.TapConfig{AllNodes: true},
		OnTap: func(ev nebula.OutletTapEvent) {
			mu.Lock()
			defer mu.Unlock()
			if ev.NodeID == "cue_sync" && ev.Outlet == "text" {
				if s, ok := ev.Value.StringVal(); ok {
					cueText = s
				}
			}
			if ev.NodeID == "lyrics_fx" && ev.Outlet == "overlay" {
				if raw, ok := ev.Value.JSON(); ok {
					if ov, dErr := nebula.DecodeCellOverlayJSON(raw); dErr == nil && ov != nil {
						ovCells = len(ov.Cells)
					}
				}
			}
		},
	})
	if err != nil {
		return err
	}

	pCtx, pCancel := context.WithCancel(ctx)
	defer pCancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(pCtx) }()

	if err := eng.SendInput(pCtx, "srt", "trigger", nebula.BangValue()); err != nil {
		return err
	}
	ptsVal, _ := nebula.NumberValue(43.5)
	if err := eng.SendInput(pCtx, "cue_sync", "pts", ptsVal); err != nil {
		return err
	}
	if err := eng.Barrier(pCtx); err != nil {
		return err
	}

	rawNode, _ := eng.Node("srt")
	cueRows := rawNode.(*nodes.SubtitleSourceNode).LastTable().NumRows()
	pCancel()
	if err := <-done; err != nil {
		return err
	}

	mu.Lock()
	gotText := strings.ReplaceAll(cueText, "\n", " / ")
	gotCells := ovCells
	mu.Unlock()

	fmt.Fprintf(out, "  • Loaded Never_Gonna_Give_You_Up.srt -> %d cues; pts=43.5s lyric=%q (%d overlay cells)\n",
		cueRows, ansi.Strip(gotText), gotCells)
	return nil
}

func extractOverlayPreviewText(ov *nebula.CellOverlay) string {
	if ov == nil || len(ov.Cells) == 0 {
		return ""
	}
	grid := make([][]string, ov.BoxHeight)
	for r := range grid {
		grid[r] = make([]string, ov.BoxWidth)
		for c := range grid[r] {
			grid[r][c] = " "
		}
	}
	for _, cell := range ov.Cells {
		if cell.Y >= 0 && cell.Y < ov.BoxHeight && cell.X >= 0 && cell.X < ov.BoxWidth {
			grid[cell.Y][cell.X] = cell.Symbol
		}
	}
	var lines []string
	for _, row := range grid {
		line := strings.TrimSpace(strings.Join(row, ""))
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, " / ")
}
