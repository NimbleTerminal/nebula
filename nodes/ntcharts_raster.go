// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"image"
	"image/color"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/NimbleMarkets/ntcharts/v2/canvas/runes"
	"github.com/mattn/go-runewidth"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"nimbleterminal.dev/ntfonts"
)

const (
	chartCellW  = 10
	chartCellH  = 20
	chartPadPx  = 12
	chartFontPx = 14
)

var (
	chartCardBG     = color.RGBA{R: 11, G: 17, B: 27, A: 255}    // #0b111b
	chartCardBorder = color.RGBA{R: 30, G: 41, B: 59, A: 255}    // #1e293b
	chartDefaultFG  = color.RGBA{R: 226, G: 232, B: 240, A: 255} // #e2e8f0

	chartFontOnce sync.Once
	chartMonoFont *opentype.Font
	chartBoldFont *opentype.Font

	chartFontMu   sync.Mutex
	chartRegFace  font.Face
	chartBoldFace font.Face
)

func initChartFaces() {
	chartFontOnce.Do(func() {
		if raw, err := ntfonts.Embedded.Face("JetBrains Mono", "Regular"); err == nil {
			chartMonoFont, _ = opentype.Parse(raw)
		}
		if raw, err := ntfonts.Embedded.Face("JetBrains Mono", "Bold"); err == nil {
			chartBoldFont, _ = opentype.Parse(raw)
		}
		if chartMonoFont != nil {
			chartRegFace, _ = opentype.NewFace(chartMonoFont, &opentype.FaceOptions{
				Size:    chartFontPx,
				DPI:     72,
				Hinting: font.HintingFull,
			})
		}
		if chartBoldFont != nil {
			chartBoldFace, _ = opentype.NewFace(chartBoldFont, &opentype.FaceOptions{
				Size:    chartFontPx,
				DPI:     72,
				Hinting: font.HintingFull,
			})
		}
		if chartRegFace == nil {
			chartRegFace = basicfont.Face7x13
		}
		if chartBoldFace == nil {
			chartBoldFace = chartRegFace
		}
	})
}

type ansiCell struct {
	r       rune
	fg      color.RGBA
	bg      color.RGBA
	hasBG   bool
	bold    bool
	dim     bool
	reverse bool
}

type sgrState struct {
	fg      color.RGBA
	bg      color.RGBA
	hasBG   bool
	bold    bool
	dim     bool
	reverse bool
}

func defaultSGRState() sgrState {
	return sgrState{fg: chartDefaultFG}
}

// renderANSIChartToRGBA rasterizes an ANSI-styled ntcharts terminal view into
// a crisp RGBA8 image using sub-cell geometry for Braille curves, fractional
// bars, candlesticks, box-drawing axes, heatmap cells, and JetBrains Mono text.
func renderANSIChartToRGBA(ansiView string, minCols int) *image.RGBA {
	initChartFaces()

	grid, cols, rows := parseANSICellGrid(ansiView, minCols)
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}

	imgW := cols*chartCellW + 2*chartPadPx
	imgH := rows*chartCellH + 2*chartPadPx
	img := image.NewRGBA(image.Rect(0, 0, imgW, imgH))

	fillRectRGBA(img, 0, 0, imgW, imgH, chartCardBG)
	strokeRectRGBA(img, 0, 0, imgW, imgH, chartCardBorder)

	// Guard font.Face usage across concurrent chart surfaces.
	chartFontMu.Lock()
	defer chartFontMu.Unlock()

	for rowIdx, line := range grid {
		y0 := chartPadPx + rowIdx*chartCellH
		for colIdx, cell := range line {
			x0 := chartPadPx + colIdx*chartCellW
			drawANSICell(img, x0, y0, cell)
		}
	}
	return img
}

func drawANSICell(img *image.RGBA, x0, y0 int, cell ansiCell) {
	fg := cell.fg
	bg := chartCardBG
	hasBG := cell.hasBG
	if cell.hasBG {
		bg = cell.bg
	}
	if cell.reverse {
		fg, bg = bg, fg
		hasBG = true
	}
	if cell.dim {
		fg = blendRGBA(chartCardBG, fg, 140)
	}
	if hasBG {
		fillRectRGBA(img, x0, y0, x0+chartCellW, y0+chartCellH, bg)
	}

	r := cell.r
	if r == 0 || r == ' ' {
		return
	}

	// 1. Unicode Braille patterns (U+2800..U+28FF).
	if runes.IsBraillePattern(r) {
		var dots runes.PatternDots
		runes.SetPatternDots(r, &dots)
		// Dot indices: 0,1,2 (left col rows 0..2), 3,4,5 (right col rows 0..2),
		// 6 (left col row 3), 7 (right col row 3).
		dotCoords := [8][2]int{
			{2, 2}, {2, 7}, {2, 12},
			{7, 2}, {7, 7}, {7, 12},
			{2, 17}, {7, 17},
		}
		for i, on := range dots {
			if !on {
				continue
			}
			cx, cy := x0+dotCoords[i][0], y0+dotCoords[i][1]
			fillRectRGBA(img, cx-1, cy-1, cx+2, cy+2, fg)
		}
		return
	}

	// 2. Unicode block & shade elements (U+2580..U+259F).
	if r >= 0x2580 && r <= 0x259F {
		drawBlockElement(img, x0, y0, r, fg)
		return
	}

	// 3. OHLC candlestick wicks & bodies (and vertical axis strokes).
	if runes.IsCandlestick(r) {
		var seg runes.CandlestickSegments
		runes.SetCandlestickSegments(r, &seg)
		midY := y0 + chartCellH/2
		if seg.UpHeavy {
			fillRectRGBA(img, x0+2, y0, x0+chartCellW-2, midY, fg)
		} else if seg.Up {
			fillRectRGBA(img, x0+4, y0, x0+6, midY, fg)
		}
		if seg.DownHeavy {
			fillRectRGBA(img, x0+2, midY, x0+chartCellW-2, y0+chartCellH, fg)
		} else if seg.Down {
			fillRectRGBA(img, x0+4, midY, x0+6, y0+chartCellH, fg)
		}
		return
	}

	// 4. Box-drawing & arc axis/line segments.
	if runes.IsLine(r) {
		var lseg runes.LineSegments
		runes.SetLineSegments(r, &lseg)
		mx := x0 + chartCellW/2
		my := y0 + chartCellH/2
		if lseg.Up {
			fillRectRGBA(img, mx-1, y0, mx+1, my+1, fg)
		}
		if lseg.Down {
			fillRectRGBA(img, mx-1, my-1, mx+1, y0+chartCellH, fg)
		}
		if lseg.Left {
			fillRectRGBA(img, x0, my-1, mx+1, my+1, fg)
		}
		if lseg.Right {
			fillRectRGBA(img, mx-1, my-1, x0+chartCellW, my+1, fg)
		}
		return
	}

	// 5. Scatter & legend markers.
	switch r {
	case '•', '●', '∙', '·':
		rad := 2
		if r == '●' || r == '•' {
			rad = 3
		}
		fillDiscRGBA(img, x0+chartCellW/2, y0+chartCellH/2, rad, fg)
		return
	case '▪', '■':
		fillRectRGBA(img, x0+2, y0+6, x0+chartCellW-2, y0+chartCellH-6, fg)
		return
	}

	// 6. Typography via embedded JetBrains Mono face.
	face := chartRegFace
	if cell.bold && chartBoldFace != nil {
		face = chartBoldFace
	}
	d := font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(fg),
		Face: face,
		Dot:  fixed.P(x0+1, y0+15),
	}
	d.DrawString(string(r))
}

func drawBlockElement(img *image.RGBA, x0, y0 int, r rune, fg color.RGBA) {
	switch {
	case r == 0x2580: // ▀ upper half
		fillRectRGBA(img, x0, y0, x0+chartCellW, y0+chartCellH/2, fg)
	case r >= 0x2581 && r <= 0x2588: // ▁..█ lower 1/8..8/8
		h := int(math.Round(float64(r-0x2580) * float64(chartCellH) / 8.0))
		fillRectRGBA(img, x0, y0+chartCellH-h, x0+chartCellW, y0+chartCellH, fg)
	case r >= 0x2589 && r <= 0x258F: // ▉..▏ left 7/8..1/8
		eighths := 8 - int(r-0x2588)
		w := int(math.Round(float64(eighths) * float64(chartCellW) / 8.0))
		fillRectRGBA(img, x0, y0, x0+w, y0+chartCellH, fg)
	case r == 0x2590: // ▐ right half
		fillRectRGBA(img, x0+chartCellW/2, y0, x0+chartCellW, y0+chartCellH, fg)
	case r >= 0x2591 && r <= 0x2593: // ░▒▓ shades
		alphas := [3]uint8{64, 128, 192}
		alpha := alphas[r-0x2591]
		blendRectRGBA(img, x0, y0, x0+chartCellW, y0+chartCellH, fg, alpha)
	case r == 0x2594: // ▔ upper 1/8
		h := max(1, chartCellH/8)
		fillRectRGBA(img, x0, y0, x0+chartCellW, y0+h, fg)
	case r == 0x2595: // ▕ right 1/8
		w := max(1, chartCellW/8)
		fillRectRGBA(img, x0+chartCellW-w, y0, x0+chartCellW, y0+chartCellH, fg)
	case r >= 0x2596 && r <= 0x259F: // quadrant blocks
		// Quadrant bitmask: UL=1, UR=2, LL=4, LR=8
		masks := [10]uint8{
			4,         // ▖ LL
			8,         // ▗ LR
			1,         // ▘ UL
			1 | 4 | 8, // ▙ UL+LL+LR
			1 | 8,     // ▚ UL+LR
			1 | 2 | 4, // ▛ UL+UR+LL
			1 | 2 | 8, // ▜ UL+UR+LR
			2,         // ▝ UR
			2 | 4,     // ▞ UR+LL
			2 | 4 | 8, // ▟ UR+LL+LR
		}
		m := masks[r-0x2596]
		mx, my := x0+chartCellW/2, y0+chartCellH/2
		if m&1 != 0 {
			fillRectRGBA(img, x0, y0, mx, my, fg)
		}
		if m&2 != 0 {
			fillRectRGBA(img, mx, y0, x0+chartCellW, my, fg)
		}
		if m&4 != 0 {
			fillRectRGBA(img, x0, my, mx, y0+chartCellH, fg)
		}
		if m&8 != 0 {
			fillRectRGBA(img, mx, my, x0+chartCellW, y0+chartCellH, fg)
		}
	}
}

func parseANSICellGrid(s string, minCols int) ([][]ansiCell, int, int) {
	rawLines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	st := defaultSGRState()
	lines := make([][]ansiCell, len(rawLines))
	maxCols := minCols

	for li, raw := range rawLines {
		var row []ansiCell
		i := 0
		for i < len(raw) {
			if raw[i] == '\x1b' {
				next, nextSt := consumeANSIEscape(raw, i, st)
				st = nextSt
				i = next
				continue
			}
			if raw[i] == '\r' {
				i++
				continue
			}
			if raw[i] == '\t' {
				for range 4 {
					row = append(row, ansiCell{
						r: ' ', fg: st.fg, bg: st.bg, hasBG: st.hasBG,
						bold: st.bold, dim: st.dim, reverse: st.reverse,
					})
				}
				i++
				continue
			}
			r, sz := decodeUTF8Rune(raw[i:])
			i += sz
			w := runewidth.RuneWidth(r)
			if w <= 0 {
				continue
			}
			row = append(row, ansiCell{
				r: r, fg: st.fg, bg: st.bg, hasBG: st.hasBG,
				bold: st.bold, dim: st.dim, reverse: st.reverse,
			})
			for pad := 1; pad < w; pad++ {
				row = append(row, ansiCell{
					r: 0, fg: st.fg, bg: st.bg, hasBG: st.hasBG,
					bold: st.bold, dim: st.dim, reverse: st.reverse,
				})
			}
		}
		if len(row) > maxCols {
			maxCols = len(row)
		}
		lines[li] = row
	}
	return lines, maxCols, len(lines)
}

func decodeUTF8Rune(s string) (rune, int) {
	for _, r := range s {
		return r, len(string(r))
	}
	return 0, 1
}

func consumeANSIEscape(s string, start int, st sgrState) (int, sgrState) {
	if start+1 >= len(s) {
		return len(s), st
	}
	switch s[start+1] {
	case '[': // CSI
		j := start + 2
		for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
			j++
		}
		if j >= len(s) {
			return len(s), st
		}
		final := s[j]
		params := s[start+2 : j]
		if final == 'm' {
			st = applySGRParams(params, st)
		}
		return j + 1, st

	case ']': // OSC (terminated by BEL or ST)
		j := start + 2
		for j < len(s) {
			if s[j] == '\x07' {
				return j + 1, st
			}
			if s[j] == '\x1b' && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2, st
			}
			j++
		}
		return len(s), st

	default:
		return min(len(s), start+2), st
	}
}

func applySGRParams(params string, st sgrState) sgrState {
	if params == "" {
		return defaultSGRState()
	}
	// Normalize ITU T.416 colon subparameters (e.g. 38:2::R:G:B) alongside semicolons.
	normalized := strings.ReplaceAll(params, ":", ";")
	parts := strings.Split(normalized, ";")
	nums := make([]int, len(parts))
	for i, p := range parts {
		if p == "" {
			nums[i] = -1
			continue
		}
		v, err := strconv.Atoi(p)
		if err != nil {
			nums[i] = -1
			continue
		}
		nums[i] = v
	}

	for i := 0; i < len(nums); i++ {
		code := nums[i]
		if code <= 0 {
			st = defaultSGRState()
			continue
		}
		switch {
		case code == 1:
			st.bold = true
		case code == 2:
			st.dim = true
		case code == 7:
			st.reverse = true
		case code == 22:
			st.bold = false
			st.dim = false
		case code == 27:
			st.reverse = false
		case code >= 30 && code <= 37:
			st.fg = ansi16Color(code - 30)
		case code == 39:
			st.fg = chartDefaultFG
		case code >= 40 && code <= 47:
			st.bg = ansi16Color(code - 40)
			st.hasBG = true
		case code == 49:
			st.hasBG = false
		case code >= 90 && code <= 97:
			st.fg = ansi16Color(8 + (code - 90))
		case code >= 100 && code <= 107:
			st.bg = ansi16Color(8 + (code - 100))
			st.hasBG = true
		case code == 38 || code == 48:
			c, consumed, ok := parseExtendedColor(nums[i+1:])
			if ok {
				if code == 38 {
					st.fg = c
				} else {
					st.bg = c
					st.hasBG = true
				}
				i += consumed
			}
		}
	}
	return st
}

func parseExtendedColor(rest []int) (color.RGBA, int, bool) {
	if len(rest) == 0 {
		return color.RGBA{}, 0, false
	}
	switch rest[0] {
	case 5: // 256-color: 5;N
		if len(rest) < 2 || rest[1] < 0 || rest[1] > 255 {
			return color.RGBA{}, 0, false
		}
		return ansi256Color(rest[1]), 2, true
	case 2: // truecolor: 2;R;G;B or 2;<colorspace>;R;G;B
		if len(rest) >= 5 && rest[1] == -1 {
			return clampRGB(rest[2], rest[3], rest[4]), 5, true
		}
		if len(rest) >= 4 {
			return clampRGB(rest[1], rest[2], rest[3]), 4, true
		}
	}
	return color.RGBA{}, 0, false
}

func clampRGB(r, g, b int) color.RGBA {
	return color.RGBA{
		R: uint8(max(0, min(255, r))),
		G: uint8(max(0, min(255, g))),
		B: uint8(max(0, min(255, b))),
		A: 255,
	}
}

func ansi16Color(idx int) color.RGBA {
	palette := [16]color.RGBA{
		{R: 15, G: 23, B: 42, A: 255},    // 0 black
		{R: 239, G: 68, B: 68, A: 255},   // 1 red
		{R: 34, G: 197, B: 94, A: 255},   // 2 green
		{R: 234, G: 179, B: 8, A: 255},   // 3 yellow
		{R: 59, G: 130, B: 246, A: 255},  // 4 blue
		{R: 168, G: 85, B: 247, A: 255},  // 5 magenta
		{R: 45, G: 212, B: 191, A: 255},  // 6 cyan
		{R: 203, G: 213, B: 225, A: 255}, // 7 white
		{R: 100, G: 116, B: 139, A: 255}, // 8 bright black
		{R: 248, G: 113, B: 113, A: 255}, // 9 bright red
		{R: 74, G: 222, B: 128, A: 255},  // 10 bright green
		{R: 250, G: 204, B: 21, A: 255},  // 11 bright yellow
		{R: 96, G: 165, B: 250, A: 255},  // 12 bright blue
		{R: 192, G: 132, B: 252, A: 255}, // 13 bright magenta
		{R: 94, G: 234, B: 212, A: 255},  // 14 bright cyan
		{R: 248, G: 250, B: 252, A: 255}, // 15 bright white
	}
	if idx < 0 || idx >= len(palette) {
		return chartDefaultFG
	}
	return palette[idx]
}

func ansi256Color(n int) color.RGBA {
	if n < 16 {
		return ansi16Color(n)
	}
	if n >= 232 {
		v := uint8(8 + (n-232)*10)
		return color.RGBA{R: v, G: v, B: v, A: 255}
	}
	idx := n - 16
	r := idx / 36
	g := (idx % 36) / 6
	b := idx % 6
	steps := [6]uint8{0, 95, 135, 175, 215, 255}
	return color.RGBA{R: steps[r], G: steps[g], B: steps[b], A: 255}
}

func fillRectRGBA(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	b := img.Bounds()
	x0 = max(b.Min.X, x0)
	y0 = max(b.Min.Y, y0)
	x1 = min(b.Max.X, x1)
	y1 = min(b.Max.Y, y1)
	if x0 >= x1 || y0 >= y1 {
		return
	}
	for y := y0; y < y1; y++ {
		off := img.PixOffset(x0, y)
		for x := x0; x < x1; x++ {
			img.Pix[off+0] = c.R
			img.Pix[off+1] = c.G
			img.Pix[off+2] = c.B
			img.Pix[off+3] = c.A
			off += 4
		}
	}
}

func blendRectRGBA(img *image.RGBA, x0, y0, x1, y1 int, fg color.RGBA, alpha uint8) {
	b := img.Bounds()
	x0 = max(b.Min.X, x0)
	y0 = max(b.Min.Y, y0)
	x1 = min(b.Max.X, x1)
	y1 = min(b.Max.Y, y1)
	if x0 >= x1 || y0 >= y1 {
		return
	}
	for y := y0; y < y1; y++ {
		off := img.PixOffset(x0, y)
		for x := x0; x < x1; x++ {
			dst := color.RGBA{
				R: img.Pix[off+0],
				G: img.Pix[off+1],
				B: img.Pix[off+2],
				A: 255,
			}
			out := blendRGBA(dst, fg, alpha)
			img.Pix[off+0] = out.R
			img.Pix[off+1] = out.G
			img.Pix[off+2] = out.B
			img.Pix[off+3] = 255
			off += 4
		}
	}
}

func blendRGBA(dst, src color.RGBA, alpha uint8) color.RGBA {
	a := uint16(alpha)
	inv := 255 - a
	return color.RGBA{
		R: uint8((uint16(dst.R)*inv + uint16(src.R)*a + 127) / 255),
		G: uint8((uint16(dst.G)*inv + uint16(src.G)*a + 127) / 255),
		B: uint8((uint16(dst.B)*inv + uint16(src.B)*a + 127) / 255),
		A: 255,
	}
}

func strokeRectRGBA(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	fillRectRGBA(img, x0, y0, x1, y0+1, c)
	fillRectRGBA(img, x0, y1-1, x1, y1, c)
	fillRectRGBA(img, x0, y0, x0+1, y1, c)
	fillRectRGBA(img, x1-1, y0, x1, y1, c)
}

func fillDiscRGBA(img *image.RGBA, cx, cy, r int, c color.RGBA) {
	r2 := r * r
	for dy := -r; dy <= r; dy++ {
		for dx := -r; dx <= r; dx++ {
			if dx*dx+dy*dy <= r2 {
				fillRectRGBA(img, cx+dx, cy+dy, cx+dx+1, cy+dy+1, c)
			}
		}
	}
}
