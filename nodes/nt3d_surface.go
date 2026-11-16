// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"image"
	"math"
	"sync"

	"nimbleterminal.dev/nt3d"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// NT3DSurfaceID is the node type identifier for the 3D & GPU terminal surface.
var NT3DSurfaceID = nodegraph.MustParseTypeID("surface/nt3d@1")

// NT3DSurfaceDescriptor returns the NodeDescriptor for surface/nt3d@1.
//
// surface/nt3d@1 is FrameBound and bridges GPU-resident textures and 3D nt3d
// scenes to the terminal and Nebula Studio:
//   - When mesh is "quad" (default) and a GPU texture arrives on "texture",
//     it reads back once on the frame tick and displays via ntpicture (Kitty
//     graphics or half-block glyphs).
//   - When mesh is a 3D shape ("torus", "sphere", "cube", "cylinder", "cone",
//     "diorama"), or when "scene" / "trigger" drives 3D evaluation, it builds
//     the nt3d scene (mapping "texture" onto the 3D mesh when present) and
//     renders via WebGPU, CPU software, or terminal Braille/ASCII wireframe.
func NT3DSurfaceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          NT3DSurfaceID,
			Description: "Presents GPU-resident textures and interactive/animated 3D nt3d scenes to the terminal (WebGPU, software, or wireframe).",
			Inlets: []nodegraph.PortDef{
				{Name: "texture", Type: textureRGBA8Type, Description: "GPU-resident RGBA8 texture to display or map onto 3D geometry (hot)."},
				{Name: "geometry", Type: nodegraph.TypeScene, Description: "Optional 3D Nebula Scene geometry override (hot)."},
				{Name: "camera", Type: nodegraph.TypeJSON, Description: "Interactive 3D orbit/pan/zoom Camera3DPose JSON override (hot)."},
				{Name: "scene", Type: nodegraph.TypeJSON, Description: "Optional declarative 3D scene/camera JSON payload (hot)."},
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Advances 3D camera orbit and renders a frame (hot)."},
				{Name: "columns", Type: nodegraph.TypeNumber, Description: "Terminal cell width override 8..240 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "rendered", Type: nodegraph.TypeEvent, Description: "Emits after each completed surface render."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "renderer",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "webgpu", "software", "wireframe"},
					Description: "3D backend: auto (WebGPU with software fallback), webgpu, software, or terminal wireframe.",
				},
				{
					Name:        "mode",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "kitty", "glyph", "halfblock", "discard"},
					Description: "Terminal raster output mode via ntpicture (ignored in wireframe mode except discard).",
				},
				{
					Name:        "mesh",
					Type:        nodegraph.ParamString,
					Default:     "quad",
					Enum:        []string{"quad", "torus", "sphere", "cube", "cylinder", "cone", "diorama"},
					Description: "Display mode: quad presents incoming GPU textures fullscreen; 3D presets render an nt3d scene.",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     320,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(2048),
					Description: "3D render width in pixels when rendering an nt3d scene.",
				},
				{
					Name:        "height",
					Type:        nodegraph.ParamInt,
					Default:     200,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(2048),
					Description: "3D render height in pixels when rendering an nt3d scene.",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamInt,
					Default:     64,
					Min:         nodegraph.FloatBound(8),
					Max:         nodegraph.FloatBound(240),
					Description: "Default terminal width in character cells.",
				},
				{
					Name:        "max_rows",
					Type:        nodegraph.ParamInt,
					Default:     28,
					Min:         nodegraph.FloatBound(4),
					Max:         nodegraph.FloatBound(200),
					Description: "Maximum terminal height in character rows.",
				},
				{
					Name:        "fov",
					Type:        nodegraph.ParamNumber,
					Default:     45.0,
					Min:         nodegraph.FloatBound(15.0),
					Max:         nodegraph.FloatBound(110.0),
					Description: "Vertical perspective field of view in degrees.",
				},
				{
					Name:        "distance",
					Type:        nodegraph.ParamNumber,
					Default:     3.2,
					Min:         nodegraph.FloatBound(0.5),
					Max:         nodegraph.FloatBound(50.0),
					Description: "Camera orbit distance from origin.",
				},
				{
					Name:        "yaw",
					Type:        nodegraph.ParamNumber,
					Default:     32.0,
					Min:         nodegraph.FloatBound(-360.0),
					Max:         nodegraph.FloatBound(360.0),
					Description: "Initial camera azimuth angle in degrees.",
				},
				{
					Name:        "pitch",
					Type:        nodegraph.ParamNumber,
					Default:     24.0,
					Min:         nodegraph.FloatBound(-89.0),
					Max:         nodegraph.FloatBound(89.0),
					Description: "Initial camera elevation angle in degrees.",
				},
				{
					Name:        "spin",
					Type:        nodegraph.ParamNumber,
					Default:     12.0,
					Min:         nodegraph.FloatBound(-360.0),
					Max:         nodegraph.FloatBound(360.0),
					Description: "Camera azimuth step per rendered frame in degrees.",
				},
				{
					Name:        "background",
					Type:        nodegraph.ParamString,
					Default:     "#0b1020",
					Description: "Scene background hex color (#RRGGBB).",
				},
				{
					Name:        "grid",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Draw a 3D reference floor grid beneath 3D scenes.",
				},
				{
					Name:        "title",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional single-line caption printed above rendered output.",
				},
			},
			Capabilities: []nodegraph.CapabilityRule{
				{
					Kind:        "gpu",
					Description: "GPU texture presentation and nt3d WebGPU rendering.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"texture":  true,
			"geometry": true,
			"camera":   true,
			"scene":    true,
			"trigger":  true,
			"columns":  false,
		},
		FrameBound: true,
		Factory:    newNT3DSurfaceNode,
	}
}

// NT3DSurface is the concrete runtime instance for surface/nt3d@1.
type NT3DSurface struct {
	host       nebula.HostServices
	renderer   string
	mode       string
	defaultCol int
	maxRows    int
	title      string
	sceneCfg   scene3DConfig
	softRend   nt3d.Renderer

	mu          sync.RWMutex
	step        uint64
	renderCount uint64
	lastFrame   *nebula.Frame
	lastANSI    string
	ttyState    ttySurfaceState
}

func newNT3DSurfaceNode(init nebula.NodeInit) (nebula.Node, error) {
	if err := init.Host.GPU().Authorized(); err != nil {
		return nil, err
	}
	renderer := init.Params.String("renderer", "auto")
	switch renderer {
	case "auto", "webgpu", "software", "wireframe":
	default:
		return nil, fmt.Errorf("%w: unsupported renderer %q", nodegraph.ErrInvalidParam, renderer)
	}
	mode := init.Params.String("mode", "auto")
	switch mode {
	case "auto", "kitty", "glyph", "halfblock", "discard":
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q", nodegraph.ErrInvalidParam, mode)
	}
	cols := int(init.Params.Int("columns", 64))
	if cols < 8 || cols > 240 {
		return nil, fmt.Errorf("%w: columns %d outside 8..240", nodegraph.ErrInvalidParam, cols)
	}
	maxRows := int(init.Params.Int("max_rows", 28))
	if maxRows < 4 || maxRows > 200 {
		return nil, fmt.Errorf("%w: max_rows %d outside 4..200", nodegraph.ErrInvalidParam, maxRows)
	}
	sceneCfg, err := parseScene3DConfig(init.Params, true)
	if err != nil {
		return nil, err
	}

	return &NT3DSurface{
		host:       init.Host,
		renderer:   renderer,
		mode:       mode,
		defaultCol: cols,
		maxRows:    maxRows,
		title:      sanitizeSingleLineTitle(init.Params.String("title", "")),
		sceneCfg:   sceneCfg,
	}, nil
}

// OnFrame implements nebula.FrameNode.
func (s *NT3DSurface) OnFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		hasTex bool
		inTex  nebula.TextureHandle
	)
	if tv, ok := state.Get("texture"); ok {
		t, ok := tv.Texture()
		if !ok || t.ID == 0 {
			return fmt.Errorf("%w: surface/nt3d expected texture<rgba8> handle", nebula.ErrInvalidValue)
		}
		hasTex = true
		inTex = t
	}

	var customScene *nebula.Scene
	if gv, ok := state.Get("geometry"); ok {
		if scn, ok := gv.Scene(); ok && scn != nil {
			customScene = scn
		}
	}

	var camPose *nebula.Camera3DPose
	if cv, ok := state.Get("camera"); ok {
		if raw, ok := cv.Bytes(); ok && len(raw) > 0 {
			parsedCam, err := nebula.ParseCamera3DPose(raw)
			if err != nil {
				return err
			}
			camPose = &parsedCam
		}
	}

	var payload *Scene3DPayload
	if sv, ok := state.Get("scene"); ok {
		if raw, ok := sv.Bytes(); ok && len(raw) > 0 {
			parsed, err := ParseScene3DPayload(raw)
			if err != nil {
				return err
			}
			payload = &parsed
		}
	}

	_, hasTrigger := state.Get("trigger")
	if !hasTex && payload == nil && customScene == nil && camPose == nil && !hasTrigger {
		return nil
	}

	cols := s.defaultCol
	if cv, ok := state.Get("columns"); ok {
		if n, ok := cv.Number(); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
			cols = int(max(8.0, min(240.0, math.Round(n))))
		}
	}

	s.mu.Lock()
	step := s.step
	s.step++
	s.mu.Unlock()

	// Determine whether we are presenting a pre-rendered GPU texture fullscreen
	// ("quad" with no 3D scene override and non-wireframe) or evaluating a 3D nt3d scene.
	presentQuad := hasTex && s.sceneCfg.mesh == "quad" && payload == nil && customScene == nil && camPose == nil && s.renderer != "wireframe"

	if presentQuad {
		if s.mode == "discard" {
			s.mu.Lock()
			s.renderCount++
			s.lastFrame = nil
			s.lastANSI = ""
			s.mu.Unlock()
			s.host.NotifyRender(nebula.FrameRenderEvent{Tick: tick})
			return out.Emit(ctx, "rendered", nebula.BangValue())
		}

		frm, err := s.host.GPU().ReadTexture(ctx, inTex)
		if err != nil {
			return err
		}
		return s.presentFrame(ctx, tick, frm, cols, out)
	}

	// 3D nt3d scene path (wireframe, software, or WebGPU).
	if s.renderer == "wireframe" {
		litFrame, _, err := buildNT3DSceneFramesWithScene(ctx, s.sceneCfg, step, payload, customScene, camPose, nil, nil, false, nil)
		if err != nil {
			return err
		}
		var wireText string
		if s.mode != "discard" {
			outWriter := s.host.Output()
			effRows := clampTTYMaxRows(outWriter, s.maxRows, s.title != "")
			wire, wErr := nt3d.RenderWireframe(litFrame, cols, effRows)
			if wErr != nil {
				return fmt.Errorf("nt3d wireframe render: %w", wErr)
			}
			if s.title != "" {
				wireText = fmt.Sprintf("%s (wireframe %dx%d)\n%s", s.title, cols, effRows, wire)
			} else {
				wireText = wire
			}
			if err := s.ttyState.writeFrame(outWriter, wireText, nil); err != nil {
				return fmt.Errorf("nt3d wireframe write: %w", err)
			}
		}

		s.mu.Lock()
		s.renderCount++
		s.lastFrame = nil
		s.lastANSI = wireText
		s.mu.Unlock()

		s.host.NotifyRender(nebula.FrameRenderEvent{
			Tick: tick,
			TTY:  wireText,
		})
		return out.Emit(ctx, "rendered", nebula.BangValue())
	}

	if s.renderer == "software" {
		var softTex *nt3d.Texture
		if hasTex {
			albedoFrm, err := s.host.GPU().ReadTexture(ctx, inTex)
			if err != nil {
				return err
			}
			softTex, err = nt3d.NewTexture(albedoFrm.RGBA())
			if err != nil {
				return err
			}
		}
		litFrame, _, err := buildNT3DSceneFramesWithScene(ctx, s.sceneCfg, step, payload, customScene, camPose, nil, nil, false, softTex)
		if err != nil {
			return err
		}
		img, err := s.renderSoftware(litFrame)
		if err != nil {
			return err
		}
		frm, err := imageToNebulaFrame(img)
		if err != nil {
			return err
		}
		return s.presentFrame(ctx, tick, frm, cols, out)
	}

	// "auto" or "webgpu": render via Engine's GPURuntime.
	if s.renderer == "webgpu" {
		st, err := s.host.GPU().Stats()
		if err != nil {
			return err
		}
		// Trigger lazy init if needed via RenderScene3D, then verify active backend is wgpu.
		_ = st
	}

	litFrame, uvFrame, err := buildNT3DSceneFramesWithScene(ctx, s.sceneCfg, step, payload, customScene, camPose, nil, nil, hasTex, nil)
	if err != nil {
		return err
	}
	var albedo nebula.TextureHandle
	if hasTex {
		albedo = inTex
	}
	renderedTex, err := s.host.GPU().RenderScene3D(ctx, "surface", nebula.GPUScene3DSpec{
		LitFrame: litFrame,
		UVFrame:  uvFrame,
		Albedo:   albedo,
		AlbedoSoftware: func(albedoImg *image.NRGBA) (nt3d.Frame, error) {
			tex3d, tErr := nt3d.NewTexture(albedoImg)
			if tErr != nil {
				return nt3d.Frame{}, tErr
			}
			frm, _, bErr := buildNT3DSceneFramesWithScene(ctx, s.sceneCfg, step, payload, customScene, camPose, nil, nil, false, tex3d)
			return frm, bErr
		},
	})
	if err != nil {
		return err
	}
	if s.renderer == "webgpu" {
		st, stErr := s.host.GPU().Stats()
		if stErr != nil {
			return stErr
		}
		if st.Backend != nebula.GPUBackendWGPU {
			return fmt.Errorf("%w: surface/nt3d renderer=webgpu requires a hardware WebGPU adapter (active=%q)", nebula.ErrGPUUnavailable, st.Backend)
		}
	}

	if s.mode == "discard" {
		s.mu.Lock()
		s.renderCount++
		s.lastFrame = nil
		s.lastANSI = ""
		s.mu.Unlock()
		s.host.NotifyRender(nebula.FrameRenderEvent{Tick: tick})
		return out.Emit(ctx, "rendered", nebula.BangValue())
	}

	frm, err := s.host.GPU().ReadTexture(ctx, renderedTex)
	if err != nil {
		return err
	}
	return s.presentFrame(ctx, tick, frm, cols, out)
}

func (s *NT3DSurface) renderSoftware(f nt3d.Frame) (image.Image, error) {
	s.mu.Lock()
	if s.softRend == nil {
		s.softRend = nt3d.NewSoftwareRenderer()
	}
	r := s.softRend
	s.mu.Unlock()
	return r.Render(f)
}

func (s *NT3DSurface) presentFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	frm *nebula.Frame,
	cols int,
	out nebula.Emitter,
) error {
	var ansiText string
	if s.mode != "discard" {
		img := frm.RGBA()
		outWriter := s.host.Output()
		effMaxRows := clampTTYMaxRows(outWriter, s.maxRows, s.title != "")
		rendered, cleanup, err := renderWithNTPicture(img, s.mode, outWriter, cols, effMaxRows)
		if err != nil {
			return fmt.Errorf("ntpicture render: %w", err)
		}
		if s.title != "" {
			ansiText = fmt.Sprintf("%s (%dx%d)\n%s", s.title, frm.Width(), frm.Height(), rendered)
		} else {
			ansiText = rendered
		}
		if err := s.ttyState.writeFrame(outWriter, ansiText, cleanup); err != nil {
			return fmt.Errorf("nt3d surface output write: %w", err)
		}
	}

	s.mu.Lock()
	s.renderCount++
	s.lastFrame = frm
	s.lastANSI = ansiText
	s.mu.Unlock()

	s.host.NotifyRender(nebula.FrameRenderEvent{
		Tick:  tick,
		TTY:   ansiText,
		Frame: frm,
	})
	return out.Emit(ctx, "rendered", nebula.BangValue())
}

// Close implements nebula.Node.
func (s *NT3DSurface) Close() error {
	s.mu.Lock()
	r := s.softRend
	s.softRend = nil
	s.mu.Unlock()
	if r != nil {
		return r.Close()
	}
	return nil
}

// RenderCount returns the number of frames rendered by this surface.
func (s *NT3DSurface) RenderCount() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.renderCount
}

// LastFrame returns the most recently rendered *nebula.Frame (nil in wireframe or discard mode).
func (s *NT3DSurface) LastFrame() *nebula.Frame {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastFrame
}

// LastANSI returns the most recently rendered terminal output string.
func (s *NT3DSurface) LastANSI() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastANSI
}

func imageToNebulaFrame(src image.Image) (*nebula.Frame, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			off := y*rgba.Stride + x*4
			rgba.Pix[off] = uint8(r >> 8)
			rgba.Pix[off+1] = uint8(g >> 8)
			rgba.Pix[off+2] = uint8(bl >> 8)
			rgba.Pix[off+3] = uint8(a >> 8)
		}
	}
	return nebula.NewRGBAFrame(rgba)
}
