// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"math"
	"sync"

	"nimbleterminal.dev/ntfonts"
	nthtmldoc "nimbleterminal.dev/nthtml/document"
	"nimbleterminal.dev/nthtml/typeset"
	"nimbleterminal.dev/nttypeset"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// NTHTMLSurfaceID is the node type identifier for the NT HTML document surface.
var NTHTMLSurfaceID = nodegraph.MustParseTypeID("surface/nthtml@1")

var rgba8FrameType = nodegraph.MustParseDataType("frame<rgba8>")

// NTHTMLSurfaceDescriptor returns the NodeDescriptor for surface/nthtml@1.
//
// surface/nthtml@1 is FrameBound: incoming documents on its hot "document" inlet
// coalesce to the global 60 Hz frame clock, while cold inlets "columns" and
// "width" update layout geometry without triggering immediate re-renders.
func NTHTMLSurfaceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          NTHTMLSurfaceID,
			Description: "Renders a typeset document on the NimbleTerminal NT HTML surface.",
			Inlets: []nodegraph.PortDef{
				{Name: "document", Type: nodegraph.TypeDocument, Required: true, Description: "Typeset document to display (hot)."},
				{Name: "columns", Type: nodegraph.TypeNumber, Description: "Terminal cell width override 20..500 (cold)."},
				{Name: "width", Type: nodegraph.TypeNumber, Description: "Raster pixel width override 32..8192 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "rendered", Type: nodegraph.TypeEvent, Description: "Emits after each completed frame render."},
				{Name: "frame", Type: rgba8FrameType, Description: "Rendered RGBA8 image when mode is raster."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "mode",
					Type:        nodegraph.ParamString,
					Default:     "tty",
					Enum:        []string{"tty", "raster", "discard"},
					Description: "Surface output backend: tty (styled terminal layout), raster (nttypeset RGBA8 frame), or discard.",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamInt,
					Default:     88,
					Min:         nodegraph.FloatBound(20),
					Max:         nodegraph.FloatBound(500),
					Description: "Default terminal width in cells for tty mode.",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     800,
					Min:         nodegraph.FloatBound(32),
					Max:         nodegraph.FloatBound(8192),
					Description: "Default pixel width for raster mode.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		FrameBound: true,
		Factory:    newNTHTMLSurfaceNode,
	}
}

// NTHTMLSurface is the concrete runtime instance for surface/nthtml@1, exposing
// thread-safe snapshots of the latest rendered document, TTY text, and frame.
type NTHTMLSurface struct {
	host       nebula.HostServices
	mode       string
	defaultCol int
	defaultW   int
	engine     *nttypeset.Engine

	mu          sync.RWMutex
	renderCount uint64
	lastDoc     *nebula.Document
	lastTTY     string
	lastFrame   *nebula.Frame
	ttyState    ttySurfaceState
}

func newNTHTMLSurfaceNode(init nebula.NodeInit) (nebula.Node, error) {
	mode := init.Params.String("mode", "tty")
	switch mode {
	case "tty", "raster", "discard":
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q", nodegraph.ErrInvalidParam, mode)
	}
	cols := int(init.Params.Int("columns", 88))
	if cols < 20 || cols > 500 {
		return nil, fmt.Errorf("%w: columns %d outside 20..500", nodegraph.ErrInvalidParam, cols)
	}
	width := int(init.Params.Int("width", 800))
	if width < 32 || width > 8192 {
		return nil, fmt.Errorf("%w: width %d outside 32..8192", nodegraph.ErrInvalidParam, width)
	}

	var tsEng *nttypeset.Engine
	if mode == "raster" {
		var err error
		tsEng, err = nttypeset.NewEngine(nttypeset.WithFonts(ntfonts.Embedded))
		if err != nil {
			return nil, fmt.Errorf("nttypeset engine init: %w", err)
		}
	}

	return &NTHTMLSurface{
		host:       init.Host,
		mode:       mode,
		defaultCol: cols,
		defaultW:   width,
		engine:     tsEng,
	}, nil
}

// OnFrame implements nebula.FrameNode.
func (s *NTHTMLSurface) OnFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	docVal, ok := state.Get("document")
	if !ok {
		return nil
	}
	doc, ok := docVal.Document()
	if !ok || doc == nil {
		return fmt.Errorf("%w: surface/nthtml expected document value", nebula.ErrInvalidValue)
	}

	parsed, err := doc.Parse(ctx)
	if err != nil {
		return fmt.Errorf("nthtml parse: %w", err)
	}

	cols := s.defaultCol
	if cv, ok := state.Get("columns"); ok {
		if n, ok := cv.Number(); ok && !math.IsNaN(n) {
			cols = max(20, min(500, int(math.Round(n))))
		}
	}
	width := s.defaultW
	if wv, ok := state.Get("width"); ok {
		if n, ok := wv.Number(); ok && !math.IsNaN(n) {
			width = max(32, min(8192, int(math.Round(n))))
		}
	}

	var (
		ttyText string
		frm     *nebula.Frame
	)

	switch s.mode {
	case "tty":
		ttyText, err = parsed.TTY(ctx, cols)
		if err != nil {
			return fmt.Errorf("nthtml tty layout: %w", err)
		}
		if err := s.ttyState.writeFrame(s.host.Output(), ttyText, nil); err != nil {
			return fmt.Errorf("nthtml output write: %w", err)
		}

	case "raster":
		res, _, _, err := typeset.RenderResult(
			ctx,
			s.engine,
			parsed,
			width,
			typeset.Options{Document: nthtmldoc.Options{Width: width}},
		)
		if err != nil {
			return fmt.Errorf("nthtml typeset raster: %w", err)
		}
		frm, err = nebula.NewRGBAFrame(res.Image)
		if err != nil {
			return err
		}
		frmVal, err := nebula.FrameValue(frm)
		if err != nil {
			return err
		}
		if err := out.Emit(ctx, "frame", frmVal); err != nil {
			return err
		}

	case "discard":
		// Parsed above; skip layout output.
	}

	s.mu.Lock()
	s.renderCount++
	s.lastDoc = doc
	s.lastTTY = ttyText
	s.lastFrame = frm
	s.mu.Unlock()

	s.host.NotifyRender(nebula.FrameRenderEvent{
		Tick:     tick,
		Document: doc,
		TTY:      ttyText,
		Frame:    frm,
	})

	return out.Emit(ctx, "rendered", nebula.BangValue())
}

// Close implements nebula.Node.
func (s *NTHTMLSurface) Close() error { return nil }

// RenderCount returns the number of frames rendered by this surface.
func (s *NTHTMLSurface) RenderCount() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.renderCount
}

// LastDocument returns the most recently rendered *nebula.Document.
func (s *NTHTMLSurface) LastDocument() *nebula.Document {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastDoc
}

// LastTTY returns the most recently rendered terminal layout string (in "tty" mode).
func (s *NTHTMLSurface) LastTTY() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastTTY
}

// LastFrame returns the most recently rendered RGBA8 frame (in "raster" mode).
func (s *NTHTMLSurface) LastFrame() *nebula.Frame {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastFrame
}
