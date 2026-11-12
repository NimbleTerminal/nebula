// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package editor

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"
	"sync"

	"github.com/srwiley/rasterx"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
	"nimbleterminal.dev/ntfonts"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

const (
	MaxVectorEdgePx = 4096
)

var (
	fontInitOnce sync.Once
	parsedMono   *opentype.Font
	parsedBold   *opentype.Font

	fontMu    sync.Mutex
	monoFaces = make(map[int]font.Face)
	boldFaces = make(map[int]font.Face)
)

func initEmbeddedFonts() {
	fontInitOnce.Do(func() {
		if raw, err := ntfonts.Embedded.Face("JetBrains Mono", "Regular"); err == nil {
			parsedMono, _ = opentype.Parse(raw)
		}
		if raw, err := ntfonts.Embedded.Face("JetBrains Mono", "Bold"); err == nil {
			parsedBold, _ = opentype.Parse(raw)
		}
	})
}

// withFontFace acquires a cached font.Face at the quantized pixel size (8..32)
// under fontMu so concurrent vector renders remain 100% race-free.
func withFontFace(px int, bold bool, fn func(face font.Face)) {
	initEmbeddedFonts()
	sz := min(32, max(8, px))

	fontMu.Lock()
	defer fontMu.Unlock()

	cache := monoFaces
	src := parsedMono
	if bold {
		cache = boldFaces
		if parsedBold != nil {
			src = parsedBold
		}
	}
	face, ok := cache[sz]
	if !ok {
		if src != nil {
			if f, err := opentype.NewFace(src, &opentype.FaceOptions{
				Size:    float64(sz),
				DPI:     72,
				Hinting: font.HintingFull,
			}); err == nil {
				face = f
			}
		}
		if face == nil {
			face = basicfont.Face7x13
		}
		cache[sz] = face
	}
	fn(face)
}

type pathOp struct {
	x, y float32
	move bool
}

// boundedScanner implements rasterx.Scanner by buffering path vertices and
// rasterizing/compositing ONLY the tight integer bounding rectangle of each
// shape into dst. Standard rasterx.ScannerGV resets and sweeps the entire
// viewport buffer on every single Draw()/Clear() call, which costs hundreds of
// milliseconds per frame on Retina canvases with ~90 shapes.
type boundedScanner struct {
	r       vector.Rasterizer
	dst     *image.RGBA
	clip    image.Rectangle
	uniform image.Uniform
	src     image.Image
	ops     []pathOp
	minX    fixed.Int26_6
	minY    fixed.Int26_6
	maxX    fixed.Int26_6
	maxY    fixed.Int26_6
}

func (s *boundedScanner) resetTarget(dst *image.RGBA) {
	s.dst = dst
	s.clip = image.Rectangle{}
	s.uniform.C = color.RGBA{A: 255}
	s.src = &s.uniform
	s.Clear()
}

func (s *boundedScanner) recordBounds(a fixed.Point26_6) {
	if a.X < s.minX {
		s.minX = a.X
	}
	if a.X > s.maxX {
		s.maxX = a.X
	}
	if a.Y < s.minY {
		s.minY = a.Y
	}
	if a.Y > s.maxY {
		s.maxY = a.Y
	}
}

func (s *boundedScanner) Start(a fixed.Point26_6) {
	s.recordBounds(a)
	s.ops = append(s.ops, pathOp{x: float32(a.X) / 64.0, y: float32(a.Y) / 64.0, move: true})
}

func (s *boundedScanner) Line(b fixed.Point26_6) {
	s.recordBounds(b)
	s.ops = append(s.ops, pathOp{x: float32(b.X) / 64.0, y: float32(b.Y) / 64.0, move: false})
}

func (s *boundedScanner) Draw() {
	if len(s.ops) == 0 || s.dst == nil || s.minX > s.maxX || s.minY > s.maxY {
		return
	}
	x0 := int(s.minX>>6) - 1
	y0 := int(s.minY>>6) - 1
	x1 := int((s.maxX+63)>>6) + 1
	y1 := int((s.maxY+63)>>6) + 1
	bbox := image.Rect(x0, y0, x1, y1).Intersect(s.dst.Bounds())
	if !s.clip.Empty() {
		bbox = bbox.Intersect(s.clip)
	}
	if bbox.Empty() {
		return
	}

	s.r.Reset(bbox.Dx(), bbox.Dy())
	s.r.DrawOp = draw.Over
	ox := float32(bbox.Min.X)
	oy := float32(bbox.Min.Y)
	for _, op := range s.ops {
		if op.move {
			s.r.MoveTo(op.x-ox, op.y-oy)
		} else {
			s.r.LineTo(op.x-ox, op.y-oy)
		}
	}
	s.r.Draw(s.dst, bbox, s.src, bbox.Min)
}

func (s *boundedScanner) GetPathExtent() fixed.Rectangle26_6 {
	return fixed.Rectangle26_6{
		Min: fixed.Point26_6{X: s.minX, Y: s.minY},
		Max: fixed.Point26_6{X: s.maxX, Y: s.maxY},
	}
}

func (s *boundedScanner) SetBounds(_, _ int) {
	s.Clear()
}

func (s *boundedScanner) SetColor(clr any) {
	switch c := clr.(type) {
	case color.Color:
		s.uniform.C = c
		s.src = &s.uniform
	case rasterx.ColorFunc:
		s.src = colorFuncImg(c)
	}
}

type colorFuncImg rasterx.ColorFunc

func (f colorFuncImg) ColorModel() color.Model { return color.RGBAModel }
func (f colorFuncImg) Bounds() image.Rectangle { return image.Rect(-1e9, -1e9, 1e9, 1e9) }
func (f colorFuncImg) At(x, y int) color.Color { return f(x, y) }

func (s *boundedScanner) SetWinding(_ bool) {}

func (s *boundedScanner) SetClip(rect image.Rectangle) {
	s.clip = rect
}

func (s *boundedScanner) Clear() {
	s.ops = s.ops[:0]
	const mxfi = fixed.Int26_6(math.MaxInt32)
	s.minX, s.minY = mxfi, mxfi
	s.maxX, s.maxY = -mxfi, -mxfi
}

type vectorRenderCtx struct {
	scanner boundedScanner
	filler  *rasterx.Filler
	dasher  *rasterx.Dasher
}

var vectorCtxPool = sync.Pool{
	New: func() any {
		ctx := &vectorRenderCtx{
			scanner: boundedScanner{ops: make([]pathOp, 0, 256)},
		}
		ctx.filler = rasterx.NewFiller(64, 64, &ctx.scanner)
		ctx.dasher = rasterx.NewDasher(64, 64, &ctx.scanner)
		return ctx
	},
}

func fillSolidRGBA(dst *image.RGBA, c color.NRGBA) {
	pix := dst.Pix
	if len(pix) < 4 {
		return
	}
	wBytes := dst.Bounds().Dx() * 4
	if wBytes <= 0 {
		return
	}
	// Seed first pixel and exponentially double across row 0, then across rows.
	pix[0], pix[1], pix[2], pix[3] = c.R, c.G, c.B, c.A
	for filled := 4; filled < wBytes; filled *= 2 {
		copy(pix[filled:wBytes], pix[:filled])
	}
	h := dst.Bounds().Dy()
	if dst.Stride == wBytes {
		total := wBytes * h
		for filled := wBytes; filled < total; filled *= 2 {
			copy(pix[filled:total], pix[:filled])
		}
		return
	}
	row0 := pix[:wBytes]
	for y := 1; y < h; y++ {
		off := y * dst.Stride
		copy(pix[off:off+wBytes], row0)
	}
}

// RenderSceneVector renders sc through cam into a fresh *image.RGBA of size
// (widthPx, heightPx) using pure-Go anti-aliased vector geometry and embedded
// NimbleTerminal fonts.
func RenderSceneVector(sc *Scene, cam Camera, widthPx, heightPx int, theme Theme, hudLabel string) *image.RGBA {
	w := min(MaxVectorEdgePx, max(16, widthPx))
	h := min(MaxVectorEdgePx, max(16, heightPx))
	cam = cam.normalized()

	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	fillSolidRGBA(dst, theme.CanvasBG)

	drawVectorGrid(dst, cam, w, h, theme)
	if sc == nil {
		return dst
	}

	vctx := vectorCtxPool.Get().(*vectorRenderCtx)
	vctx.scanner.resetTarget(dst)
	filler := vctx.filler
	dasher := vctx.dasher
	defer func() {
		vctx.scanner.dst = nil
		filler.Clear()
		dasher.Clear()
		vectorCtxPool.Put(vctx)
	}()

	// 1. Groups (drawn behind wires and nodes).
	for _, gb := range sc.Groups {
		drawVectorGroup(dst, filler, dasher, gb, cam, theme)
	}

	// 2. Existing wires (cubic Bezier curves with casing, type color, and kind styling).
	for _, wp := range sc.Wires {
		drawVectorWire(filler, dasher, wp, cam, theme)
	}

	// 3. Interactive wire-drag preview (drawn behind sockets, above settled wires).
	if sc.DragPreview != nil && sc.DragPreview.Active {
		drawVectorDragPreview(dasher, *sc.DragPreview, cam, theme)
	}

	// 4. Nodes and typed port sockets.
	for _, nb := range sc.Nodes {
		if nb.GroupHidden {
			continue
		}
		drawVectorNode(dst, filler, dasher, nb, cam, theme)
	}

	// 5. Marquee box selection overlay.
	if sc.Marquee != nil && (sc.Marquee.W > 1 || sc.Marquee.H > 1) {
		drawVectorMarquee(filler, dasher, *sc.Marquee, cam, theme)
	}

	// 6. Crisp HUD badge in bottom-left corner.
	if hudLabel != "" && w >= 180 && h >= 48 {
		drawVectorHUD(dst, filler, hudLabel, w, h, theme)
	}

	// 7. Floating right-click context menu overlay.
	if sc.ContextMenu != nil && len(sc.ContextMenu.Items) > 0 {
		drawVectorContextMenu(dst, filler, dasher, *sc.ContextMenu, w, h, theme)
	}

	return dst
}

func drawVectorGrid(dst *image.RGBA, cam Camera, w, h int, theme Theme) {
	worldStep := 24.0
	for worldStep*cam.Zoom < 14.0 {
		worldStep *= 2
	}
	majorEvery := 4

	startWorld := cam.ScreenToWorld(0, 0)
	endWorld := cam.ScreenToWorld(float64(w), float64(h))

	firstCol := int(math.Floor(startWorld.X / worldStep))
	lastCol := int(math.Ceil(endWorld.X / worldStep))
	firstRow := int(math.Floor(startWorld.Y / worldStep))
	lastRow := int(math.Ceil(endWorld.Y / worldStep))

	if (lastCol-firstCol)*(lastRow-firstRow) > 25000 {
		return
	}

	for gx := firstCol; gx <= lastCol; gx++ {
		sx := int(math.Round((float64(gx)*worldStep - cam.PanX) * cam.Zoom))
		if sx < 0 || sx >= w {
			continue
		}
		isMajorX := gx%majorEvery == 0
		for gy := firstRow; gy <= lastRow; gy++ {
			sy := int(math.Round((float64(gy)*worldStep - cam.PanY) * cam.Zoom))
			if sy < 0 || sy >= h {
				continue
			}
			isMajor := isMajorX && (gy%majorEvery == 0)
			if isMajor {
				setDot(dst, sx, sy, theme.GridMajor, 1)
			} else {
				dst.SetRGBA(sx, sy, color.RGBA{R: theme.GridMinor.R, G: theme.GridMinor.G, B: theme.GridMinor.B, A: 255})
			}
		}
	}
}

func setDot(dst *image.RGBA, cx, cy int, c color.NRGBA, radius int) {
	b := dst.Bounds()
	rc := color.RGBA{R: c.R, G: c.G, B: c.B, A: 255}
	for dy := -radius; dy <= radius; dy++ {
		for dx := -radius; dx <= radius; dx++ {
			if dx != 0 && dy != 0 {
				continue
			}
			px, py := cx+dx, cy+dy
			if px >= b.Min.X && px < b.Max.X && py >= b.Min.Y && py < b.Max.Y {
				dst.SetRGBA(px, py, rc)
			}
		}
	}
}

func drawVectorGroup(dst *image.RGBA, filler *rasterx.Filler, dasher *rasterx.Dasher, gb GroupBox, cam Camera, theme Theme) {
	tl := cam.WorldToScreen(gb.Bounds.X, gb.Bounds.Y)
	br := cam.WorldToScreen(gb.Bounds.X+gb.Bounds.W, gb.Bounds.Y+gb.Bounds.H)
	if br.X < 0 || br.Y < 0 || tl.X > float64(dst.Bounds().Dx()) || tl.Y > float64(dst.Bounds().Dy()) {
		return
	}
	radius := max(4.0, 10.0*cam.Zoom)
	hdrH := min(br.Y-tl.Y, max(13.0, GroupHeaderHeight*cam.Zoom))

	filler.SetColor(theme.GroupFill)
	rasterx.AddRoundRect(tl.X, tl.Y, br.X, br.Y, radius, radius, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	filler.SetColor(theme.GroupHeader)
	rasterx.AddRoundRect(tl.X, tl.Y, br.X, tl.Y+hdrH, radius, radius, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	borderCol := theme.GroupBorder
	strokeW := max(1.2, 1.5*cam.Zoom)
	var dashes []float64
	if gb.Selected {
		borderCol = theme.SelectGlow
		strokeW = max(2.0, 2.5*cam.Zoom)
	} else if gb.Hovered {
		borderCol = rgba(125, 211, 252, 225)
		strokeW = max(1.6, 2.0*cam.Zoom)
		dashes = []float64{6 * cam.Zoom, 4 * cam.Zoom}
	} else {
		dashes = []float64{6 * cam.Zoom, 4 * cam.Zoom}
	}
	dasher.SetColor(borderCol)
	dasher.SetStroke(fixedFloat(strokeW), fixedFloat(4), rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.ArcClip, dashes, 0)
	rasterx.AddRoundRect(tl.X, tl.Y, br.X, br.Y, radius, radius, 0, rasterx.RoundGap, dasher)
	dasher.Draw()
	dasher.Clear()

	glyph := "▾"
	if gb.Collapsed {
		glyph = "▸"
	}
	title := fmt.Sprintf("%s %s (%d)", glyph, gb.Label, len(gb.Members))
	fontPx := max(8, int(math.Round(12.0*cam.Zoom)))
	padX := max(4.0, 6.0*cam.Zoom)
	clip := rectClip(dst.Bounds(), tl.X+padX, tl.Y+1, br.X-padX, tl.Y+hdrH)
	drawClippedText(dst, clip, int(math.Round(tl.X+max(5.0, 8.0*cam.Zoom))), int(math.Round(tl.Y+hdrH*0.74)), title, fontPx, true, theme.TextPrimary)
}

func drawVectorWire(filler *rasterx.Filler, dasher *rasterx.Dasher, wp WirePath, cam Camera, theme Theme) {
	p0 := cam.WorldToScreen(wp.FromPos.X, wp.FromPos.Y)
	c1 := cam.WorldToScreen(wp.Ctrl1.X, wp.Ctrl1.Y)
	c2 := cam.WorldToScreen(wp.Ctrl2.X, wp.Ctrl2.Y)
	p3 := cam.WorldToScreen(wp.ToPos.X, wp.ToPos.Y)

	wireColor := theme.TypeColor(wp.DataType)
	if wp.Compat == nodegraph.CompatIncompatible {
		wireColor = theme.CompatBad
	}
	if wp.Selected {
		wireColor = theme.SelectGlow
	} else if wp.Hovered {
		wireColor = rgba(186, 230, 253, 255)
	}

	coreWidth := max(1.8, 2.6*cam.Zoom)
	if wp.Selected {
		coreWidth = max(3.0, 4.0*cam.Zoom)
	} else if wp.Hovered {
		coreWidth = max(2.5, 3.4*cam.Zoom)
	}

	// Dark outer casing so overlapping wires read cleanly at crossings.
	dasher.SetColor(theme.WireCasing)
	dasher.SetStroke(fixedFloat(coreWidth+2.2*cam.Zoom), fixedFloat(4), rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.ArcClip, nil, 0)
	dasher.Start(rasterx.ToFixedP(p0.X, p0.Y))
	dasher.CubeBezier(rasterx.ToFixedP(c1.X, c1.Y), rasterx.ToFixedP(c2.X, c2.Y), rasterx.ToFixedP(p3.X, p3.Y))
	dasher.Stop(false)
	dasher.Draw()
	dasher.Clear()

	var dashes []float64
	switch wp.Edge.Kind {
	case "frame":
		dashes = []float64{max(4, 9*cam.Zoom), max(3, 5*cam.Zoom)}
	case "event":
		dashes = []float64{max(2, 3*cam.Zoom), max(3, 5*cam.Zoom)}
	}

	dasher.SetColor(wireColor)
	dasher.SetStroke(fixedFloat(coreWidth), fixedFloat(4), rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.ArcClip, dashes, 0)
	dasher.Start(rasterx.ToFixedP(p0.X, p0.Y))
	dasher.CubeBezier(rasterx.ToFixedP(c1.X, c1.Y), rasterx.ToFixedP(c2.X, c2.Y), rasterx.ToFixedP(p3.X, p3.Y))
	dasher.Stop(false)
	dasher.Draw()
	dasher.Clear()

	// Midpoint directional arrow chevron.
	mid := evalCubicBezier(p0, c1, c2, p3, 0.50)
	ahead := evalCubicBezier(p0, c1, c2, p3, 0.54)
	dirX := ahead.X - mid.X
	dirY := ahead.Y - mid.Y
	norm := math.Hypot(dirX, dirY)
	if norm > 0.5 {
		ux, uy := dirX/norm, dirY/norm
		px, py := -uy, ux
		sz := max(3.5, 5.2*cam.Zoom)
		tip := Point{X: mid.X + ux*sz, Y: mid.Y + uy*sz}
		w1 := Point{X: mid.X - ux*sz + px*sz*0.72, Y: mid.Y - uy*sz + py*sz*0.72}
		w2 := Point{X: mid.X - ux*sz - px*sz*0.72, Y: mid.Y - uy*sz - py*sz*0.72}
		filler.SetColor(wireColor)
		filler.Start(rasterx.ToFixedP(tip.X, tip.Y))
		filler.Line(rasterx.ToFixedP(w1.X, w1.Y))
		filler.Line(rasterx.ToFixedP(w2.X, w2.Y))
		filler.Stop(true)
		filler.Draw()
		filler.Clear()
	}
}

func drawVectorDragPreview(dasher *rasterx.Dasher, drag WireDragPreview, cam Camera, theme Theme) {
	var from, to Point
	if drag.FromOutlet {
		from = drag.AnchorPos
		to = drag.CursorPos
	} else {
		from = drag.CursorPos
		to = drag.AnchorPos
	}
	c1, c2 := bezierControls(from, to)
	p0 := cam.WorldToScreen(from.X, from.Y)
	sc1 := cam.WorldToScreen(c1.X, c1.Y)
	sc2 := cam.WorldToScreen(c2.X, c2.Y)
	p3 := cam.WorldToScreen(to.X, to.Y)

	col := theme.TypeColor(drag.AnchorType)
	dashes := []float64{max(4, 7*cam.Zoom), max(3, 5*cam.Zoom)}
	if drag.SnapTarget != nil {
		col = theme.CompatOK
		dashes = nil
	}

	dasher.SetColor(col)
	dasher.SetStroke(fixedFloat(max(2.2, 3.0*cam.Zoom)), fixedFloat(4), rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.ArcClip, dashes, 0)
	dasher.Start(rasterx.ToFixedP(p0.X, p0.Y))
	dasher.CubeBezier(rasterx.ToFixedP(sc1.X, sc1.Y), rasterx.ToFixedP(sc2.X, sc2.Y), rasterx.ToFixedP(p3.X, p3.Y))
	dasher.Stop(false)
	dasher.Draw()
	dasher.Clear()
}

func drawVectorNode(dst *image.RGBA, filler *rasterx.Filler, dasher *rasterx.Dasher, nb NodeBox, cam Camera, theme Theme) {
	tl := cam.WorldToScreen(nb.Bounds.X, nb.Bounds.Y)
	br := cam.WorldToScreen(nb.Bounds.X+nb.Bounds.W, nb.Bounds.Y+nb.Bounds.H)
	imgB := dst.Bounds()
	if br.X < -16 || br.Y < -16 || tl.X > float64(imgB.Dx())+16 || tl.Y > float64(imgB.Dy())+16 {
		return
	}

	radius := max(3.5, 8.0*cam.Zoom)
	shadowOff := max(2.0, 4.0*cam.Zoom)

	// Drop shadow.
	filler.SetColor(theme.CardShadow)
	rasterx.AddRoundRect(tl.X+shadowOff, tl.Y+shadowOff, br.X+shadowOff, br.Y+shadowOff, radius, radius, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	// Card body.
	bodyCol := theme.CardBG
	if nb.Selected {
		bodyCol = theme.CardBGSelect
	}
	filler.SetColor(bodyCol)
	rasterx.AddRoundRect(tl.X, tl.Y, br.X, br.Y, radius, radius, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	// Namespace header bar (at least 13px tall when card allows so header title is never clipped at low zoom).
	hdrH := min(br.Y-tl.Y, max(13.0, HeaderHeight*cam.Zoom))
	hdrCol := theme.NamespaceColor(nb.Namespace)
	filler.SetColor(hdrCol)
	rasterx.AddRoundRect(tl.X, tl.Y, br.X, tl.Y+hdrH, radius, radius, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	// Card outline / selection or hover glow.
	borderCol := theme.CardBorder
	borderW := max(1.1, 1.4*cam.Zoom)
	if nb.Selected {
		borderCol = theme.SelectGlow
		borderW = max(2.2, 2.6*cam.Zoom)
	} else if nb.Hovered {
		borderCol = rgba(148, 163, 184, 210)
		borderW = max(1.5, 1.8*cam.Zoom)
	}
	dasher.SetColor(borderCol)
	dasher.SetStroke(fixedFloat(borderW), fixedFloat(4), rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.ArcClip, nil, 0)
	rasterx.AddRoundRect(tl.X, tl.Y, br.X, br.Y, radius, radius, 0, rasterx.RoundGap, dasher)
	dasher.Draw()
	dasher.Clear()

	// Card header title renders at EVERY zoom level (MinZoom..MaxZoom) so cards are never blank.
	titlePx := max(8, int(math.Round(13.0*cam.Zoom)))
	subPx := max(8, int(math.Round(11.0*cam.Zoom)))
	leftPad := max(4.0, 8.0*cam.Zoom)
	rightToggleReserve := max(10.0, 18.0*cam.Zoom)
	if br.X-tl.X < 42 {
		rightToggleReserve = 3.0
	}
	hdrClip := rectClip(imgB, tl.X+leftPad-1, tl.Y+1, br.X-rightToggleReserve, tl.Y+hdrH)
	showSubtitle := cam.Zoom >= 0.62 && !nb.Collapsed && hdrH >= 20.0
	titleBaselineY := int(math.Round(tl.Y + hdrH*0.74))
	if showSubtitle {
		titleBaselineY = int(math.Round(tl.Y + hdrH*0.52))
	}
	drawClippedText(dst, hdrClip, int(math.Round(tl.X+leftPad)), titleBaselineY, nb.Title, titlePx, true, theme.TextPrimary)
	if showSubtitle {
		drawClippedText(dst, hdrClip, int(math.Round(tl.X+leftPad)), int(math.Round(tl.Y+hdrH*0.88)), nb.Subtitle, max(8, subPx-1), false, rgba(226, 232, 240, 215))
	}
	if br.X-tl.X >= 42 {
		collapseGlyph := "▾"
		if nb.Collapsed {
			collapseGlyph = "▸"
		}
		toggleClip := rectClip(imgB, br.X-rightToggleReserve, tl.Y+1, br.X-2, tl.Y+hdrH)
		drawClippedText(dst, toggleClip, int(math.Round(br.X-max(9.0, 15.0*cam.Zoom))), int(math.Round(tl.Y+hdrH*0.70)), collapseGlyph, titlePx, true, theme.TextPrimary)
	}

	if !nb.Collapsed && cam.Zoom >= 0.30 {
		portRows := max(len(nb.Inlets), len(nb.Outlets))
		rowHalfClipH := max(7.0, 10.0*cam.Zoom)
		portPadX := max(5.0, 10.0*cam.Zoom)
		portBaseOffY := max(3.5, 4.0*cam.Zoom)
		for _, in := range nb.Inlets {
			sp := cam.WorldToScreen(in.Center.X, in.Center.Y)
			label := in.Name
			if in.Required {
				label += "*"
			}
			rowClip := rectClip(imgB, tl.X+portPadX, sp.Y-rowHalfClipH, (tl.X+br.X)*0.54, sp.Y+rowHalfClipH)
			drawClippedText(dst, rowClip, int(math.Round(tl.X+portPadX+1)), int(math.Round(sp.Y+portBaseOffY)), label, subPx, false, theme.TextSecondary)
		}
		for _, out := range nb.Outlets {
			sp := cam.WorldToScreen(out.Center.X, out.Center.Y)
			rowClip := rectClip(imgB, (tl.X+br.X)*0.46, sp.Y-rowHalfClipH, br.X-portPadX, sp.Y+rowHalfClipH)
			textW := measureTextWidth(out.Name, subPx, false)
			tx := max(int((tl.X+br.X)*0.48), int(math.Round(br.X-portPadX-1))-textW)
			drawClippedText(dst, rowClip, tx, int(math.Round(sp.Y+portBaseOffY)), out.Name, subPx, false, theme.TextSecondary)
		}

		// Summary pills (capabilities + top params).
		if cam.Zoom >= 0.42 {
			extraY := tl.Y + hdrH + float64(max(1, portRows))*PortRowHeight*cam.Zoom + 3*cam.Zoom
			pillH := max(10.0, SummaryRowHeight*0.86*cam.Zoom)
			if len(nb.CapBadges) > 0 {
				badgeText := "cap: " + strings.Join(nb.CapBadges, ", ")
				drawSummaryPill(dst, filler, tl.X+8*cam.Zoom, extraY, br.X-8*cam.Zoom, pillH, badgeText, max(8, subPx-1), theme)
				extraY += max(pillH+2, SummaryRowHeight*cam.Zoom)
			}
			for i := 0; i < min(2, len(nb.ParamSummary)); i++ {
				drawSummaryPill(dst, filler, tl.X+8*cam.Zoom, extraY, br.X-8*cam.Zoom, pillH, nb.ParamSummary[i], max(8, subPx-1), theme)
				extraY += max(pillH+2, SummaryRowHeight*cam.Zoom)
			}
		}
	}

	// Draw port sockets on top of card edges.
	for _, p := range nb.Inlets {
		drawPortSocket(filler, dasher, p, cam, theme)
	}
	for _, p := range nb.Outlets {
		drawPortSocket(filler, dasher, p, cam, theme)
	}
}

func drawSummaryPill(dst *image.RGBA, filler *rasterx.Filler, x0, y0, x1, h float64, text string, fontPx int, theme Theme) {
	if x1-x0 < 24 || h < 7 {
		return
	}
	r := min(4.0, h*0.35)
	filler.SetColor(theme.BadgeBG)
	rasterx.AddRoundRect(x0, y0, x1, y0+h, r, r, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	clip := rectClip(dst.Bounds(), x0+4, y0, x1-4, y0+h)
	drawClippedText(dst, clip, int(x0+6), int(y0+h*0.74), text, fontPx, false, theme.TextMuted)
}

func drawPortSocket(filler *rasterx.Filler, dasher *rasterx.Dasher, p PortAnchor, cam Camera, theme Theme) {
	sp := cam.WorldToScreen(p.Center.X, p.Center.Y)
	r := max(3.2, PortSocketRadius*cam.Zoom)
	col := theme.TypeColor(p.Type)

	switch p.CompatState {
	case PortCompatValid:
		col = theme.CompatOK
		r *= 1.32
	case PortCompatInvalid:
		col = rgba(col.R/2, col.G/2, col.B/2, 130)
	}
	if p.Hovered {
		r *= 1.28
		filler.SetColor(rgba(col.R, col.G, col.B, 90))
		rasterx.AddCircle(sp.X, sp.Y, r*1.65, filler)
		filler.Draw()
		filler.Clear()
	}

	// Dark socket backing ring.
	filler.SetColor(theme.CardBG)
	rasterx.AddCircle(sp.X, sp.Y, r+1.6*cam.Zoom, filler)
	filler.Draw()
	filler.Clear()

	if p.Connected || p.CompatState == PortCompatValid {
		filler.SetColor(col)
		rasterx.AddCircle(sp.X, sp.Y, r, filler)
		filler.Draw()
		filler.Clear()
	} else {
		dasher.SetColor(col)
		dasher.SetStroke(fixedFloat(max(1.5, 2.0*cam.Zoom)), fixedFloat(4), rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.ArcClip, nil, 0)
		rasterx.AddCircle(sp.X, sp.Y, r*0.85, dasher)
		dasher.Draw()
		dasher.Clear()
	}
}

func drawVectorHUD(dst *image.RGBA, filler *rasterx.Filler, label string, w, h int, theme Theme) {
	const fontPx = 11
	tw := measureTextWidth(label, fontPx, false)
	boxW := float64(min(w-16, tw+20))
	boxH := 22.0
	x0 := 8.0
	y0 := float64(h) - boxH - 8.0

	filler.SetColor(rgba(15, 23, 42, 215))
	rasterx.AddRoundRect(x0, y0, x0+boxW, y0+boxH, 5, 5, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	clip := rectClip(dst.Bounds(), x0+4, y0, x0+boxW-4, y0+boxH)
	drawClippedText(dst, clip, int(x0+9), int(y0+15), label, fontPx, false, theme.TextSecondary)
}

func drawVectorMarquee(filler *rasterx.Filler, dasher *rasterx.Dasher, r Rect, cam Camera, theme Theme) {
	tl := cam.WorldToScreen(r.X, r.Y)
	br := cam.WorldToScreen(r.X+r.W, r.Y+r.H)
	filler.SetColor(rgba(56, 189, 248, 36))
	rasterx.AddRect(tl.X, tl.Y, br.X, br.Y, 0, filler)
	filler.Draw()
	filler.Clear()

	dasher.SetColor(theme.SelectGlow)
	dasher.SetStroke(fixedFloat(1.6), fixedFloat(4), rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.ArcClip, []float64{5, 3}, 0)
	rasterx.AddRect(tl.X, tl.Y, br.X, br.Y, 0, dasher)
	dasher.Draw()
	dasher.Clear()
}

func drawVectorContextMenu(dst *image.RGBA, filler *rasterx.Filler, dasher *rasterx.Dasher, cm ContextMenuOverlay, w, h int, theme Theme) {
	cols := max(20, cm.CanvasCols)
	rows := max(8, cm.CanvasRows)
	c0, r0, c1, r1 := cm.CellBounds(cols, rows)
	cellW := float64(w) / float64(cols)
	cellH := float64(h) / float64(rows)

	x0 := float64(c0) * cellW
	y0 := float64(r0) * cellH
	x1 := float64(c1+1) * cellW
	y1 := float64(r1+1) * cellH
	radius := 6.0

	// Drop shadow.
	filler.SetColor(rgba(2, 6, 23, 180))
	rasterx.AddRoundRect(x0+4, y0+4, x1+4, y1+4, radius, radius, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	// Menu card body + header bar.
	filler.SetColor(rgba(15, 23, 42, 248))
	rasterx.AddRoundRect(x0, y0, x1, y1, radius, radius, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	hdrY1 := y0 + 2.0*cellH
	filler.SetColor(rgba(30, 41, 59, 255))
	rasterx.AddRoundRect(x0, y0, x1, hdrY1, radius, radius, 0, rasterx.RoundGap, filler)
	filler.Draw()
	filler.Clear()

	fontPx := max(9, min(14, int(math.Round(cellH*0.64))))
	hdrClip := rectClip(dst.Bounds(), x0+4, y0, x1-4, hdrY1)
	drawClippedText(dst, hdrClip, int(x0+8), int(y0+cellH*1.32), cm.Title, fontPx, true, theme.TextPrimary)

	for i, item := range cm.Items {
		iy0 := y0 + float64(i+2)*cellH
		iy1 := iy0 + cellH
		fg := theme.TextSecondary
		prefix := "  "
		if i == cm.HoverIdx {
			filler.SetColor(rgba(2, 132, 199, 230))
			rasterx.AddRoundRect(x0+3, iy0+1, x1-3, iy1-1, 4, 4, 0, rasterx.RoundGap, filler)
			filler.Draw()
			filler.Clear()
			fg = theme.TextPrimary
			prefix = "▸ "
		}
		rowClip := rectClip(dst.Bounds(), x0+4, iy0, x1-4, iy1)
		drawClippedText(dst, rowClip, int(x0+7), int(iy0+cellH*0.74), prefix+item, fontPx, i == cm.HoverIdx, fg)
	}

	dasher.SetColor(theme.SelectGlow)
	dasher.SetStroke(fixedFloat(1.5), fixedFloat(4), rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.ArcClip, nil, 0)
	rasterx.AddRoundRect(x0, y0, x1, y1, radius, radius, 0, rasterx.RoundGap, dasher)
	dasher.Draw()
	dasher.Clear()
}

func measureTextWidth(s string, fontPx int, bold bool) int {
	var adv fixed.Int26_6
	withFontFace(fontPx, bold, func(face font.Face) {
		adv = font.MeasureString(face, s)
	})
	return adv.Ceil()
}

func drawClippedText(dst *image.RGBA, clip image.Rectangle, x, y int, s string, fontPx int, bold bool, col color.NRGBA) {
	if s == "" || clip.Empty() {
		return
	}
	sub := dst.SubImage(clip).(*image.RGBA)
	withFontFace(fontPx, bold, func(face font.Face) {
		d := font.Drawer{
			Dst:  sub,
			Src:  &image.Uniform{C: col},
			Face: face,
			Dot:  fixed.P(x, y),
		}
		d.DrawString(s)
	})
}

func rectClip(bounds image.Rectangle, x0, y0, x1, y1 float64) image.Rectangle {
	r := image.Rect(
		int(math.Floor(x0)),
		int(math.Floor(y0)),
		int(math.Ceil(x1)),
		int(math.Ceil(y1)),
	)
	return r.Intersect(bounds)
}

func fixedFloat(v float64) fixed.Int26_6 {
	return fixed.Int26_6(math.Round(v * 64.0))
}
