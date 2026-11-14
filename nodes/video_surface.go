// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"math"
	"strings"
	"sync"

	"nimbleterminal.dev/ntpicture"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// VideoSurfaceID is the node type identifier for the GPU video presentation surface.
var VideoSurfaceID = nodegraph.MustParseTypeID("surface/video@1")

// VideoSurfaceDescriptor returns the NodeDescriptor for surface/video@1.
func VideoSurfaceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          VideoSurfaceID,
			Description: "Presents GPU-resident video textures to the terminal (Kitty graphics or half-block glyphs) and Nebula Studio with aspect-ratio fitting and broadcast timecode HUD.",
			Inlets: []nodegraph.PortDef{
				{Name: "texture", Type: textureRGBA8Type, Required: true, Description: "GPU-resident RGBA8 video texture to present (hot)."},
				{Name: "meta", Type: nodegraph.TypeJSON, Description: "Optional upstream source/video@1 metadata for timecode and decoder HUD (cold)."},
				{Name: "overlay", Type: nodegraph.TypeJSON, Description: "Optional CellOverlay JSON (such as animated transform/tuiffects@1 lyrics) composited over the video cell grid (cold)."},
				{Name: "mode", Type: nodegraph.TypeString, Description: "Dynamic presentation mode override: auto, kitty, glyph, halfblock, or discard (cold)."},
				{Name: "columns", Type: nodegraph.TypeNumber, Description: "Terminal cell width override 12..240 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "rendered", Type: nodegraph.TypeEvent, Description: "Emits after each presented video frame."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "mode",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "kitty", "glyph", "halfblock", "discard"},
					Description: "Presentation mode: auto (Kitty graphics when supported, else half-block glyphs), kitty, glyph/halfblock, or discard.",
				},
				{
					Name:        "fit",
					Type:        nodegraph.ParamString,
					Default:     "contain",
					Enum:        []string{"contain", "cover", "fill"},
					Description: "Aspect-ratio fit policy within the terminal cell viewport.",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamInt,
					Default:     72,
					Min:         nodegraph.FloatBound(12),
					Max:         nodegraph.FloatBound(240),
					Description: "Default presentation width in terminal character cells.",
				},
				{
					Name:        "max_rows",
					Type:        nodegraph.ParamInt,
					Default:     34,
					Min:         nodegraph.FloatBound(4),
					Max:         nodegraph.FloatBound(200),
					Description: "Maximum presentation height in terminal character rows.",
				},
				{
					Name:        "hud",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Display single-line broadcast timecode, resolution, and GPU backend HUD above the video frame.",
				},
				{
					Name:        "title",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional monitor title shown in the broadcast HUD.",
				},
			},
			Capabilities: []nodegraph.CapabilityRule{
				{
					Kind:        "gpu",
					Description: "GPU texture presentation readback.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"texture": true,
			"meta":    false,
			"overlay": false,
			"mode":    false,
			"columns": false,
		},
		FrameBound: true,
		Factory:    newVideoSurfaceNode,
	}
}

// VideoSurface is the concrete runtime instance for surface/video@1.
type VideoSurface struct {
	host       nebula.HostServices
	mode       string
	fit        string
	defaultCol int
	maxRows    int
	hud        bool
	title      string

	mu          sync.RWMutex
	renderCount uint64
	lastFrame   *nebula.Frame
	lastANSI    string
	lastHUD     string
	lastMode    string
	lastOverlay *nebula.CellOverlay
	ttyState    ttySurfaceState
}

func newVideoSurfaceNode(init nebula.NodeInit) (nebula.Node, error) {
	if err := init.Host.GPU().Authorized(); err != nil {
		return nil, err
	}
	mode := init.Params.String("mode", "auto")
	switch mode {
	case "auto", "kitty", "glyph", "halfblock", "discard":
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q", nodegraph.ErrInvalidParam, mode)
	}
	fit := init.Params.String("fit", "contain")
	switch fit {
	case "contain", "cover", "fill":
	default:
		return nil, fmt.Errorf("%w: unsupported fit %q", nodegraph.ErrInvalidParam, fit)
	}
	cols := int(init.Params.Int("columns", 72))
	if cols < 12 || cols > 240 {
		return nil, fmt.Errorf("%w: columns %d outside 12..240", nodegraph.ErrInvalidParam, cols)
	}
	maxRows := int(init.Params.Int("max_rows", 34))
	if maxRows < 4 || maxRows > 200 {
		return nil, fmt.Errorf("%w: max_rows %d outside 4..200", nodegraph.ErrInvalidParam, maxRows)
	}
	title := sanitizeSingleLineTitle(init.Params.String("title", ""))

	return &VideoSurface{
		host:       init.Host,
		mode:       mode,
		fit:        fit,
		defaultCol: cols,
		maxRows:    maxRows,
		hud:        init.Params.Bool("hud", true),
		title:      title,
	}, nil
}

// OnFrame implements nebula.FrameNode.
func (s *VideoSurface) OnFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	texVal, ok := state.Get("texture")
	if !ok {
		return nil
	}
	tex, ok := texVal.Texture()
	if !ok || tex.ID == 0 {
		return fmt.Errorf("%w: surface/video expected texture<rgba8> handle", nebula.ErrInvalidValue)
	}

	frm, err := s.host.GPU().ReadTexture(ctx, tex)
	if err != nil {
		return err
	}
	if err := validateImageSurfaceDimensions(frm.Width(), frm.Height()); err != nil {
		return err
	}

	cols := s.defaultCol
	if cv, ok := state.Get("columns"); ok {
		if n, ok := cv.Number(); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
			cols = int(max(12.0, min(240.0, math.Round(n))))
		}
	}

	effMode := s.mode
	if mv, ok := state.Get("mode"); ok {
		if rawMode, ok := mv.StringVal(); ok {
			cand := strings.ToLower(strings.TrimSpace(rawMode))
			switch cand {
			case "auto", "kitty", "glyph", "halfblock", "discard":
				effMode = cand
			case "":
			default:
				return fmt.Errorf("%w: unsupported dynamic mode %q on surface/video", nebula.ErrInvalidValue, rawMode)
			}
		}
	}

	var overlay *nebula.CellOverlay
	if ovVal, ok := state.Get("overlay"); ok {
		if rawOV, ok := ovVal.JSON(); ok && len(rawOV) > 0 {
			decoded, ovErr := nebula.DecodeCellOverlayJSON(rawOV)
			if ovErr != nil {
				return ovErr
			}
			overlay = decoded
		}
	}

	hudLine := s.buildHUDLine(tick, frm.Width(), frm.Height(), state)

	var ansiText string
	if effMode != "discard" {
		img := frm.RGBA()
		if img == nil {
			return fmt.Errorf("%w: surface/video received empty RGBA buffer", nebula.ErrInvalidValue)
		}
		outWriter := s.host.Output()
		effMaxRows := clampTTYMaxRows(outWriter, s.maxRows, hudLine != "")
		rendered, cleanup, rErr := renderVideoWithNTPicture(img, effMode, s.fit, outWriter, cols, effMaxRows)
		if rErr != nil {
			return fmt.Errorf("ntpicture video render: %w", rErr)
		}
		if overlay != nil && overlay.Active {
			renderedRows := strings.Count(rendered, "\n") + 1
			rendered = nebula.CompositeCellOverlay(rendered, cols, renderedRows, overlay)
		}
		if hudLine != "" {
			ansiText = hudLine + "\n" + rendered
		} else {
			ansiText = rendered
		}
		if err := s.ttyState.writeFrame(outWriter, ansiText, cleanup); err != nil {
			return fmt.Errorf("video surface output write: %w", err)
		}
	} else if hudLine != "" {
		ansiText = hudLine
	}

	s.mu.Lock()
	s.renderCount++
	s.lastFrame = frm
	s.lastANSI = ansiText
	s.lastHUD = hudLine
	s.lastMode = effMode
	s.lastOverlay = overlay
	s.mu.Unlock()

	s.host.NotifyRender(nebula.FrameRenderEvent{
		Tick:       tick,
		TTY:        ansiText,
		Frame:      frm,
		RenderMode: effMode,
		Fit:        s.fit,
		Overlay:    overlay,
	})

	return out.Emit(ctx, "rendered", nebula.BangValue())
}

func (s *VideoSurface) buildHUDLine(tick nebula.FrameTick, width, height int, state nebula.InletState) string {
	if !s.hud && s.title == "" {
		return ""
	}
	if !s.hud {
		return fmt.Sprintf("%s (%dx%d)", s.title, width, height)
	}

	ptsSec := float64(tick.Seq) / nebula.DefaultFPS
	fps := 24.0
	var decoderBadge string
	if mv, ok := state.Get("meta"); ok {
		if raw, ok := mv.JSON(); ok && len(raw) <= 16384 {
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				if p, ok := jsonFloat(m["pts_sec"]); ok && p >= 0 {
					ptsSec = p
				}
				if f, ok := jsonFloat(m["fps"]); ok && f > 0 {
					fps = f
				}
				if b, ok := m["backend"].(string); ok && b != "" {
					decoderBadge = sanitizeSingleLineTitle(b)
				}
			}
		}
	}

	gpuTag := "gpu"
	if gs, err := s.host.GPU().Stats(); err == nil && gs.Backend != "" {
		gpuTag = string(gs.Backend)
	}

	tc := formatSMPTETimecode(ptsSec, fps)
	label := s.title
	if label == "" {
		label = "VIDEO MONITOR"
	}
	if decoderBadge != "" {
		return fmt.Sprintf("%s | TC %s | %dx%d @ %.0ffps | dec:%s | %s | fit:%s",
			label, tc, width, height, fps, decoderBadge, gpuTag, s.fit)
	}
	return fmt.Sprintf("%s | TC %s | %dx%d | %s | fit:%s",
		label, tc, width, height, gpuTag, s.fit)
}

func formatSMPTETimecode(ptsSec, fps float64) string {
	if math.IsNaN(ptsSec) || math.IsInf(ptsSec, 0) || ptsSec < 0 {
		ptsSec = 0
	}
	nomFPS := int(math.Max(1, math.Round(fps)))
	totalFrames := int(math.Floor(ptsSec*float64(nomFPS) + 1e-6))
	ff := totalFrames % nomFPS
	totalSec := totalFrames / nomFPS
	ss := totalSec % 60
	mm := (totalSec / 60) % 60
	hh := (totalSec / 3600) % 100
	return fmt.Sprintf("%02d:%02d:%02d:%02d", hh, mm, ss, ff)
}

func jsonFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	default:
		return 0, false
	}
}

func renderVideoWithNTPicture(img image.Image, mode, fit string, out io.Writer, cols, maxRows int) (string, func(), error) {
	var renderMode ntpicture.RenderMode
	switch mode {
	case "kitty":
		renderMode = ntpicture.RenderKitty
	case "glyph", "halfblock":
		renderMode = ntpicture.RenderGlyph
	default:
		renderMode = ntpicture.RenderAuto
	}

	var fitMode ntpicture.FitMode
	switch fit {
	case "cover":
		fitMode = ntpicture.FitCover
	case "fill":
		fitMode = ntpicture.FitFill
	default:
		fitMode = ntpicture.FitContain
	}

	opts := ntpicture.RenderOptions{
		MaxWidth:  cols,
		MaxHeight: maxRows,
		Fit:       fitMode,
		Mode:      renderMode,
		Output:    out,
	}
	if isTerminalWriter(out) {
		return ntpicture.Render(img, opts)
	}
	var sb strings.Builder
	if err := ntpicture.Print(&sb, img, opts); err != nil {
		return "", nil, err
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil, nil
}

// Close implements nebula.Node.
func (s *VideoSurface) Close() error { return nil }

// RenderCount returns the number of frames presented by this surface.
func (s *VideoSurface) RenderCount() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.renderCount
}

// LastFrame returns the most recently presented *nebula.Frame.
func (s *VideoSurface) LastFrame() *nebula.Frame {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastFrame
}

// LastANSI returns the most recently formatted terminal output string.
func (s *VideoSurface) LastANSI() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastANSI
}

// LastHUD returns the most recently formatted broadcast HUD header line.
func (s *VideoSurface) LastHUD() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastHUD
}

// LastMode returns the effective presentation mode used on the latest frame.
func (s *VideoSurface) LastMode() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastMode
}

// LastOverlay returns the most recently composited CellOverlay (if any).
func (s *VideoSurface) LastOverlay() *nebula.CellOverlay {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastOverlay
}
