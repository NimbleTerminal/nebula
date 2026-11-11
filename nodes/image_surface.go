// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"image"
	"math"
	"strings"
	"sync"
	"unicode"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// ImageSurfaceID is the node type identifier for the terminal raster image surface.
var ImageSurfaceID = nodegraph.MustParseTypeID("surface/image@1")

// ImageSurfaceDescriptor returns the NodeDescriptor for surface/image@1.
//
// surface/image@1 is FrameBound: incoming frames on its hot "frame" inlet
// coalesce to the global 60 Hz frame clock and downsample to truecolor ANSI
// Unicode half-block cells, while cold inlet "columns" adjusts output width.
func ImageSurfaceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          ImageSurfaceID,
			Description: "Renders CPU image frames as truecolor ANSI Unicode half-block graphics.",
			Inlets: []nodegraph.PortDef{
				{Name: "frame", Type: nodegraph.TypeFrame, Required: true, Description: "Image frame to display (hot)."},
				{Name: "columns", Type: nodegraph.TypeNumber, Description: "Terminal cell width override 8..240 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "rendered", Type: nodegraph.TypeEvent, Description: "Emits after each completed frame render."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "mode",
					Type:        nodegraph.ParamString,
					Default:     "halfblock",
					Enum:        []string{"halfblock", "discard"},
					Description: "Surface output backend: halfblock (truecolor Unicode ▄ cells) or discard.",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamInt,
					Default:     60,
					Min:         nodegraph.FloatBound(8),
					Max:         nodegraph.FloatBound(240),
					Description: "Default terminal width in character cells.",
				},
				{
					Name:        "max_rows",
					Type:        nodegraph.ParamInt,
					Default:     32,
					Min:         nodegraph.FloatBound(2),
					Max:         nodegraph.FloatBound(200),
					Description: "Maximum terminal height in character rows.",
				},
				{
					Name:        "title",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional single-line caption printed above half-block output.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		FrameBound: true,
		Factory:    newImageSurfaceNode,
	}
}

// ImageSurface is the concrete runtime instance for surface/image@1, exposing
// thread-safe snapshots of the latest rendered frame and ANSI half-block text.
type ImageSurface struct {
	host       nebula.HostServices
	mode       string
	defaultCol int
	maxRows    int
	title      string

	mu          sync.RWMutex
	renderCount uint64
	lastFrame   *nebula.Frame
	lastANSI    string
}

func newImageSurfaceNode(init nebula.NodeInit) (nebula.Node, error) {
	mode := init.Params.String("mode", "halfblock")
	switch mode {
	case "halfblock", "discard":
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q", nodegraph.ErrInvalidParam, mode)
	}
	cols := int(init.Params.Int("columns", 60))
	if cols < 8 || cols > 240 {
		return nil, fmt.Errorf("%w: columns %d outside 8..240", nodegraph.ErrInvalidParam, cols)
	}
	maxRows := int(init.Params.Int("max_rows", 32))
	if maxRows < 2 || maxRows > 200 {
		return nil, fmt.Errorf("%w: max_rows %d outside 2..200", nodegraph.ErrInvalidParam, maxRows)
	}
	title := sanitizeSingleLineTitle(init.Params.String("title", ""))

	return &ImageSurface{
		host:       init.Host,
		mode:       mode,
		defaultCol: cols,
		maxRows:    maxRows,
		title:      title,
	}, nil
}

// OnFrame implements nebula.FrameNode.
func (s *ImageSurface) OnFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	frmVal, ok := state.Get("frame")
	if !ok {
		return nil
	}
	frm, ok := frmVal.Frame()
	if !ok || frm == nil {
		return fmt.Errorf("%w: surface/image expected frame value", nebula.ErrInvalidValue)
	}
	if frm.Format() != "" && frm.Format() != "rgba8" {
		return fmt.Errorf("%w: surface/image unsupported frame format %q", nebula.ErrInvalidValue, frm.Format())
	}

	cols := s.defaultCol
	if cv, ok := state.Get("columns"); ok {
		if n, ok := cv.Number(); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
			rounded := math.Round(n)
			cols = int(max(8.0, min(240.0, rounded)))
		}
	}

	var ansiText string
	if s.mode == "halfblock" {
		img := frm.RGBA()
		if img == nil {
			return fmt.Errorf("%w: surface/image received empty RGBA buffer", nebula.ErrInvalidValue)
		}
		ansiText = renderHalfBlockANSI(img, cols, s.maxRows, s.title)
		if _, err := fmt.Fprintln(s.host.Output(), ansiText); err != nil {
			return fmt.Errorf("image surface output write: %w", err)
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
func (s *ImageSurface) Close() error { return nil }

// RenderCount returns the number of frames rendered by this surface.
func (s *ImageSurface) RenderCount() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.renderCount
}

// LastFrame returns the most recently rendered *nebula.Frame.
func (s *ImageSurface) LastFrame() *nebula.Frame {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastFrame
}

// LastANSI returns the most recently rendered truecolor half-block string (in "halfblock" mode).
func (s *ImageSurface) LastANSI() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastANSI
}

func sanitizeSingleLineTitle(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func renderHalfBlockANSI(img *image.RGBA, maxCols, maxRows int, title string) string {
	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return ""
	}

	dstW := maxCols
	dstH := max(2, int(math.Round(float64(srcH)*float64(dstW)/float64(srcW))))
	if dstH%2 != 0 {
		dstH++
	}
	maxPixH := maxRows * 2
	if dstH > maxPixH {
		dstH = maxPixH
		dstW = max(2, min(maxCols, int(math.Round(float64(srcW)*float64(dstH)/float64(srcH)))))
	}

	cellRows := dstH / 2
	var sb strings.Builder
	sb.Grow(cellRows * dstW * 38)

	if title != "" {
		fmt.Fprintf(&sb, "%s (%dx%d -> %dx%d cells)\n", title, srcW, srcH, dstW, cellRows)
	}

	for row := range cellRows {
		if row > 0 {
			sb.WriteByte('\n')
		}
		yTop := row * 2
		yBot := yTop + 1
		for x := range dstW {
			tr, tg, tb := sampleBoxRGB(img, x, yTop, dstW, dstH)
			br, bg, bb := sampleBoxRGB(img, x, yBot, dstW, dstH)
			fmt.Fprintf(&sb, "\x1b[48;2;%d;%d;%dm\x1b[38;2;%d;%d;%dm▄", tr, tg, tb, br, bg, bb)
		}
		sb.WriteString("\x1b[0m")
	}
	return sb.String()
}

// sampleBoxRGB area-averages the source rectangle mapping to destination pixel
// (dstX, dstY) and composites premultiplied RGBA8 over a dark (#111111) matte.
func sampleBoxRGB(img *image.RGBA, dstX, dstY, dstW, dstH int) (uint8, uint8, uint8) {
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()

	x0 := dstX * srcW / dstW
	x1 := max(x0+1, (dstX+1)*srcW/dstW)
	x1 = min(x1, srcW)

	y0 := dstY * srcH / dstH
	y1 := max(y0+1, (dstY+1)*srcH/dstH)
	y1 = min(y1, srcH)

	var sumR, sumG, sumB, count uint64
	const matte = 17
	for y := y0; y < y1; y++ {
		rowOff := img.PixOffset(b.Min.X+x0, b.Min.Y+y)
		for x := x0; x < x1; x++ {
			p := img.Pix[rowOff : rowOff+4 : rowOff+4]
			r, g, bl, a := uint64(p[0]), uint64(p[1]), uint64(p[2]), uint64(p[3])
			invA := 255 - a
			cr := min(255, r+(matte*invA+127)/255)
			cg := min(255, g+(matte*invA+127)/255)
			cb := min(255, bl+(matte*invA+127)/255)
			sumR += cr
			sumG += cg
			sumB += cb
			count++
			rowOff += 4
		}
	}
	if count == 0 {
		return 0, 0, 0
	}
	half := count / 2
	return uint8((sumR + half) / count), uint8((sumG + half) / count), uint8((sumB + half) / count)
}
