// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m9-browser is the Milestone 9 runnable browser & terminal Studio
// application. Compiled to GOOS=js GOARCH=wasm, it runs the full Split-Pane
// Nebula Studio, visual nodegraph editor (Kitty pixel graphics + GraphemeGrid),
// WebGPU / CPU-fallback 3D pipeline, and nested WASI guest hosting locally in
// the web browser via booba and ntwebterm with zero backend server required.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	booba "nimbleterminal.dev/booba"
	"nimbleterminal.dev/booba/actions"
	"nimbleterminal.dev/booba/actions/bubblehelp"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

type helpKeys []key.Binding

func (k helpKeys) ShortHelp() []key.Binding  { return k }
func (k helpKeys) FullHelp() [][]key.Binding { return [][]key.Binding{k} }

func bindAction(label string, keys ...string) key.Binding {
	return key.NewBinding(key.WithKeys(keys...), key.WithHelp(keys[0], label))
}

func studioHelpBindings(capturing bool) helpKeys {
	if capturing {
		return helpKeys{
			bindAction("Confirm", "enter"),
			bindAction("Cancel", "esc"),
		}
	}
	return helpKeys{
		bindAction("Layout", "F"),
		bindAction("Vector/Grid", "v"),
		bindAction("Params", "w"),
		bindAction("Preview", "o"),
		bindAction("Tap", "t"),
		bindAction("A/B", "m"),
		bindAction("Trigger", "b"),
		bindAction("Add node", "a"),
		bindAction("Inspector", "i"),
		bindAction("Export YAML", "ctrl+s"),
		bindAction("Help", "?"),
		bindAction("Quit", "q"),
	}
}

func main() {
	if err := runMain(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "m9-browser: %v\n", err)
		os.Exit(1)
	}
}

func runMain(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("m9-browser", flag.ContinueOnError)
	fs.SetOutput(stderr)

	presetID := fs.String("preset", "gpu-3d", "Preset patch to launch: gpu-3d, shader-lab, camera-fx, audio-fx, max-msp, video-fx, lyric-fx, subgraphs, layout-apps, wasm-hn, live-hn, or charts")
	gpuBackendRaw := fs.String("gpu-backend", "auto", "GPU backend: auto, wgpu, or software")
	modeRaw := fs.String("mode", "vector", "Initial editor render mode: vector or grid")
	layoutRaw := fs.String("layout", "split", "Initial Studio layout: split, graph, or output")
	demo := fs.Bool("demo", false, "Run deterministic headless Milestone 9 verification walkthrough and exit")

	if err := fs.Parse(args); err != nil {
		return err
	}

	gpuBackend, err := nebula.ParseGPUBackendMode(*gpuBackendRaw)
	if err != nil {
		return err
	}

	var mode editor.RenderMode
	switch strings.ToLower(strings.TrimSpace(*modeRaw)) {
	case "vector":
		mode = editor.RenderVector
	case "grid":
		mode = editor.RenderGrid
	default:
		return fmt.Errorf("invalid --mode %q (expected vector or grid)", *modeRaw)
	}

	var layout studio.LayoutMode
	switch strings.ToLower(strings.TrimSpace(*layoutRaw)) {
	case "split":
		layout = studio.LayoutSplit
	case "graph":
		layout = studio.LayoutGraphFull
	case "output":
		layout = studio.LayoutOutputFull
	default:
		return fmt.Errorf("invalid --layout %q (expected split, graph, or output)", *layoutRaw)
	}

	if *demo {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return runM9Walkthrough(ctx, gpuBackend, stdout)
	}

	preset, err := lookupPreset(*presetID)
	if err != nil {
		return err
	}

	spec, err := nodegraph.ParseYAML(preset.SpecYAML)
	if err != nil {
		return fmt.Errorf("parse preset %q: %w", preset.ID, err)
	}
	policy, err := buildPresetPolicy(preset, gpuBackend)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := studio.New(ctx, studio.Config{
		InitialSpec:         spec,
		OnSave:              exportCanonicalYAML,
		Catalog:             nodes.DefaultCatalog(),
		Policy:              policy,
		Mode:                mode,
		Layout:              layout,
		ShowInspector:       false,
		AutoTriggerOnReload: preset.ID != "max-msp",
	})
	if err != nil {
		return fmt.Errorf("init studio (%s): %w", preset.ID, err)
	}
	defer func() { _ = st.Shutdown() }()

	if preset.ID == "max-msp" {
		st.Editor().SelectNode("dub_fx")
		for _, id := range []string{"metro", "seq_arp", "dub_fx"} {
			_ = st.Editor().SetNodeParamsExpanded(id, true)
		}
		for _, id := range []string{"seq_chords", "seq_arp", "seq_bass"} {
			_ = st.Editor().SetNodePreviewExpanded(id, true)
		}
		st.SetPinnedParamNode("dub_fx")
	}

	wrapped, err := bubblehelp.NewModelWithFallback(st, func(inner tea.Model) bubblehelp.Description {
		m := inner.(*studio.Model)
		capturing := m.WantCaptureKeyboard()
		stats := m.Engine().Stats()
		gpuStats := m.Engine().GPUStats()
		summary := fmt.Sprintf("%s · deliveries=%d reloads=%d", preset.ID, stats.Delivered, stats.Reloads)
		if gpuStats.Backend != "" {
			summary += fmt.Sprintf(" · gpu=%s", gpuStats.Backend)
		}
		return bubblehelp.Description{
			Context: "nebula-studio-" + preset.ID,
			Keys:    studioHelpBindings(capturing),
			Status: actions.ProgramStatus{
				App:     "nebula-studio",
				Summary: summary,
			},
		}
	}, bubblehelp.ModelOptions{
		Adapter: bubblehelp.Options{
			Customize: func(_ key.Binding, a *actions.Action) error {
				first := 0
				a.Preferred = &first
				return nil
			},
		},
	})
	if err != nil {
		return err
	}

	progOpts := []tea.ProgramOption{tea.WithContext(ctx)}
	if runtime.GOOS == "js" {
		progOpts = append(progOpts, tea.WithFPS(30))
	}
	return booba.Run(wrapped, progOpts...)
}

func runM9Walkthrough(ctx context.Context, gpuBackend nebula.GPUBackendMode, out io.Writer) error {
	fmt.Fprintln(out, "=== Nebula Milestone 9: Browser Build & Nested WASI Studio Walkthrough ===")

	for _, presetID := range []string{"gpu-3d", "shader-lab", "camera-fx", "audio-fx", "max-msp", "video-fx", "lyric-fx", "subgraphs", "layout-apps", "wasm-hn", "charts"} {
		p, err := lookupPreset(presetID)
		if err != nil {
			return err
		}
		spec, err := nodegraph.ParseYAML(p.SpecYAML)
		if err != nil {
			return fmt.Errorf("parse %s: %w", p.ID, err)
		}
		policy, err := buildPresetPolicy(p, gpuBackend)
		if err != nil {
			return err
		}

		clk := nebula.NewManualClock(time.Date(2026, 11, 12, 20, 0, 0, 0, time.UTC))
		st, err := studio.New(ctx, studio.Config{
			InitialSpec:         spec,
			OnSave:              exportCanonicalYAML,
			Catalog:             nodes.DefaultCatalog(),
			Policy:              policy,
			Clock:               clk,
			Mode:                editor.RenderGrid,
			Layout:              studio.LayoutSplit,
			Width:               132,
			Height:              34,
			AutoTriggerOnReload: true,
		})
		if err != nil {
			return fmt.Errorf("studio.New(%s): %w", p.ID, err)
		}

		// Trigger live sources and drive deterministic ticks to verify live surface output + YAML export.
		st.TriggerSources()
		renderDeadline := time.Now().Add(2 * time.Second)
		for range 20 {
			if _, err := clk.Advance(ctx, 120*time.Millisecond); err != nil {
				_ = st.Shutdown()
				return err
			}
			if err := st.Engine().Barrier(ctx); err != nil {
				_ = st.Shutdown()
				return err
			}
			if st.Engine().Stats().SurfaceRenders > 0 || time.Now().After(renderDeadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = st.DrainEngineEvents()

		if err := st.SaveSpec(); err != nil {
			_ = st.Shutdown()
			return fmt.Errorf("SaveSpec(%s): %w", p.ID, err)
		}

		view := st.View()
		stats := st.Engine().Stats()
		gpuStats := st.Engine().GPUStats()
		if err := st.Shutdown(); err != nil {
			return err
		}

		if stats.Errors != 0 || stats.FaultedNodes != 0 {
			return fmt.Errorf("preset %s reported errors=%d faults=%d", p.ID, stats.Errors, stats.FaultedNodes)
		}
		if stats.SurfaceRenders == 0 {
			return fmt.Errorf("preset %s produced 0 surface renders", p.ID)
		}
		if view.Content == "" {
			return fmt.Errorf("preset %s rendered empty Studio view", p.ID)
		}

		fmt.Fprintf(out, "\n[%s] %s\n", p.ID, p.Title)
		fmt.Fprintf(out, "  nodes=%d edges=%d capabilities=%v\n", len(spec.Nodes), len(spec.Edges), p.Grants)
		fmt.Fprintf(out, "  deliveries=%d frames=%d errors=%d\n", stats.Delivered, stats.Frames, stats.Errors)
		if gpuStats.Backend != "" {
			fmt.Fprintf(out, "  gpu_backend=%s adapter=%q compute=%d render=%d downloads=%d\n",
				gpuStats.Backend, gpuStats.AdapterName, gpuStats.ComputePasses, gpuStats.RenderPasses, gpuStats.Downloads)
		}
	}

	fmt.Fprintln(out, "\nBrowser site tasks:")
	fmt.Fprintln(out, "  task build-wasm-site   # Build web/demos/nebula-studio.wasm + booba/ntwebterm runtime + smoke checks")
	fmt.Fprintln(out, "  task serve-wasm-site   # Serve locally at http://127.0.0.1:8000/web/")
	return nil
}
