// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"image"
	"io"
	"math"
	"strings"
	"sync"
	"unicode"

	"github.com/charmbracelet/x/term"
	"nimbleterminal.dev/ntpicture"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// ImageSurfaceID is the node type identifier for the terminal raster image surface.
var ImageSurfaceID = nodegraph.MustParseTypeID("surface/image@1")

// maxImageSurfacePixels caps the source frame area accepted by surface/image@1
// (matching ntpicture.MaxImagePixels = 32 Mi pixels).
const maxImageSurfacePixels = int64(ntpicture.MaxImagePixels)

// ImageSurfaceDescriptor returns the NodeDescriptor for surface/image@1.
//
// surface/image@1 is FrameBound: incoming frames on its hot "frame" inlet
// coalesce to the global 60 Hz frame clock and render through ntpicture
// (Kitty graphics when supported by the terminal, colored half-block glyphs
// elsewhere), while cold inlet "columns" adjusts output width.
func ImageSurfaceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          ImageSurfaceID,
			Description: "Renders CPU image frames to the terminal via ntpicture (Kitty graphics or half-block glyphs).",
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
					Default:     "auto",
					Enum:        []string{"auto", "kitty", "glyph", "halfblock", "discard"},
					Description: "Surface output mode: auto (Kitty graphics when supported, else half-block glyphs), kitty, glyph/halfblock, or discard.",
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
					Description: "Optional single-line caption printed above rendered output.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		FrameBound: true,
		Factory:    newImageSurfaceNode,
	}
}

// ImageSurface is the concrete runtime instance for surface/image@1, exposing
// thread-safe snapshots of the latest rendered frame and terminal output string.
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
	ttyState    ttySurfaceState
}

func newImageSurfaceNode(init nebula.NodeInit) (nebula.Node, error) {
	mode := init.Params.String("mode", "auto")
	switch mode {
	case "auto", "kitty", "glyph", "halfblock", "discard":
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
	if err := validateImageSurfaceDimensions(frm.Width(), frm.Height()); err != nil {
		return err
	}

	cols := s.defaultCol
	if cv, ok := state.Get("columns"); ok {
		if n, ok := cv.Number(); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
			rounded := math.Round(n)
			cols = int(max(8.0, min(240.0, rounded)))
		}
	}

	var ansiText string
	if s.mode != "discard" {
		img := frm.RGBA()
		if img == nil {
			return fmt.Errorf("%w: surface/image received empty RGBA buffer", nebula.ErrInvalidValue)
		}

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

// LastANSI returns the most recently rendered terminal output string (Kitty APC+grid or half-block glyphs).
func (s *ImageSurface) LastANSI() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastANSI
}

func renderWithNTPicture(img image.Image, mode string, out io.Writer, cols, maxRows int) (string, func(), error) {
	var renderMode ntpicture.RenderMode
	switch mode {
	case "kitty":
		renderMode = ntpicture.RenderKitty
	case "glyph", "halfblock":
		renderMode = ntpicture.RenderGlyph
	default: // "auto"
		renderMode = ntpicture.RenderAuto
	}

	opts := ntpicture.RenderOptions{
		MaxWidth:  cols,
		MaxHeight: maxRows,
		Fit:       ntpicture.FitContain,
		Mode:      renderMode,
		Output:    out,
	}

	if isTerminalWriter(out) {
		return ntpicture.Render(img, opts)
	}

	// Non-terminal writers (bytes.Buffer, pipes, files, WASM) go through
	// ntpicture.Print into an in-memory builder so ntpicture never opens /dev/tty
	// and uses deterministic 8x16 cell geometry.
	var sb strings.Builder
	if err := ntpicture.Print(&sb, img, opts); err != nil {
		return "", nil, err
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil, nil
}

// ttySurfaceState rewinds interactive terminal cursors in-place across frames
// (and deletes superseded Kitty image IDs) so inline surface rendering never
// floods terminal scrollback, while keeping non-TTY writers append-only.
type ttySurfaceState struct {
	mu          sync.Mutex
	prevLines   int
	prevCleanup func()
}

func (st *ttySurfaceState) writeFrame(out io.Writer, text string, cleanup func()) error {
	if !isTerminalWriter(out) {
		_, err := fmt.Fprintln(out, text)
		return err
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	// DECSET 2026 synchronized output keeps Kitty deletion, cursor rewind, and
	// replacement frame emission inside a single atomic terminal update.
	if _, err := io.WriteString(out, "\x1b[?2026h"); err != nil {
		return err
	}
	if st.prevCleanup != nil {
		st.prevCleanup()
		st.prevCleanup = nil
	}

	var buf strings.Builder
	buf.Grow(len(text) + 48)
	if st.prevLines > 0 {
		fmt.Fprintf(&buf, "\x1b[%dA\r\x1b[J", st.prevLines)
	}
	buf.WriteString(text)
	buf.WriteByte('\n')
	buf.WriteString("\x1b[?2026l")

	_, err := io.WriteString(out, buf.String())
	if err != nil {
		return err
	}
	st.prevLines = strings.Count(text, "\n") + 1
	st.prevCleanup = cleanup
	return nil
}

func clampTTYMaxRows(out io.Writer, maxRows int, hasTitle bool) int {
	fw, ok := out.(interface{ Fd() uintptr })
	if !ok || !term.IsTerminal(fw.Fd()) {
		return maxRows
	}
	_, termRows, err := term.GetSize(fw.Fd())
	if err != nil || termRows <= 0 {
		return maxRows
	}
	// Reserve 2 rows for trailing newline + shell prompt (plus 1 row if titled)
	// so inline cursor-up (\x1b[NA) never exceeds visible viewport height.
	reserve := 2
	if hasTitle {
		reserve = 3
	}
	avail := max(2, termRows-reserve)
	return min(maxRows, avail)
}

func isTerminalWriter(w io.Writer) bool {
	fw, ok := w.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(fw.Fd())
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

func validateImageSurfaceDimensions(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("%w: surface/image non-positive frame dimensions %dx%d", nebula.ErrInvalidValue, w, h)
	}
	if int64(w)*int64(h) > maxImageSurfacePixels {
		return fmt.Errorf(
			"%w: surface/image frame %dx%d exceeds max %d pixels",
			nebula.ErrInvalidValue,
			w,
			h,
			maxImageSurfacePixels,
		)
	}
	return nil
}
