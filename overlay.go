// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"unicode/utf8"

	"nimbleterminal.dev/ntvideo"
)

const (
	// MaxCellOverlayJSONBytes caps serialized CellOverlay JSON payloads.
	MaxCellOverlayJSONBytes = 256 << 10
	// MaxCellOverlayCells caps individual cell overrides per overlay frame.
	MaxCellOverlayCells = 4096
	// MaxCellOverlayBoxCols caps overlay box widths in terminal character cells.
	MaxCellOverlayBoxCols = 240
	// MaxCellOverlayBoxRows caps overlay box heights in terminal character rows.
	MaxCellOverlayBoxRows = 120
)

// OverlayCellSpec describes one styled character cell inside a CellOverlay box.
type OverlayCellSpec struct {
	X      int      `json:"x"`
	Y      int      `json:"y"`
	Symbol string   `json:"symbol"`
	Fg     [4]uint8 `json:"fg,omitempty"`
	HasFg  bool     `json:"has_fg,omitempty"`
	Bg     [4]uint8 `json:"bg,omitempty"`
	HasBg  bool     `json:"has_bg,omitempty"`
	Bold   bool     `json:"bold,omitempty"`
	Italic bool     `json:"italic,omitempty"`
}

// CellOverlay represents an immutable, viewport-independent terminal character
// overlay (such as animated tuiffects lyrics) composited over a surface view.
type CellOverlay struct {
	Version   int               `json:"version"`
	Active    bool              `json:"active"`
	CueID     string            `json:"cue_id,omitempty"`
	Effect    string            `json:"effect,omitempty"`
	Anchor    string            `json:"anchor,omitempty"`
	BoxWidth  int               `json:"box_width"`
	BoxHeight int               `json:"box_height"`
	OffsetX   int               `json:"offset_x,omitempty"`
	OffsetY   int               `json:"offset_y,omitempty"`
	Cells     []OverlayCellSpec `json:"cells,omitempty"`
}

// EncodeCellOverlayJSON encodes ov into canonical bounded JSON bytes.
func EncodeCellOverlayJSON(ov CellOverlay) ([]byte, error) {
	ov.Version = 1
	if len(ov.Cells) > MaxCellOverlayCells {
		return nil, fmt.Errorf("%w: overlay exceeds %d cells", ErrInvalidValue, MaxCellOverlayCells)
	}
	raw, err := json.Marshal(ov)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxCellOverlayJSONBytes {
		return nil, fmt.Errorf("%w: overlay JSON exceeds %d bytes", ErrInvalidValue, MaxCellOverlayJSONBytes)
	}
	return raw, nil
}

// DecodeCellOverlayJSON strictly validates and decodes a CellOverlay JSON document.
func DecodeCellOverlayJSON(raw []byte) (*CellOverlay, error) {
	if len(raw) == 0 || len(raw) > MaxCellOverlayJSONBytes || !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: invalid or oversized cell overlay JSON", ErrInvalidValue)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var ov CellOverlay
	if err := dec.Decode(&ov); err != nil {
		return nil, fmt.Errorf("%w: decode cell overlay: %v", ErrInvalidValue, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing data in cell overlay JSON", ErrInvalidValue)
	}
	if ov.Version != 1 {
		return nil, fmt.Errorf("%w: unsupported cell overlay version %d", ErrInvalidValue, ov.Version)
	}
	if !ov.Active {
		return &CellOverlay{Version: 1, Active: false, CueID: ov.CueID}, nil
	}
	if ov.BoxWidth < 1 || ov.BoxWidth > MaxCellOverlayBoxCols || ov.BoxHeight < 1 || ov.BoxHeight > MaxCellOverlayBoxRows {
		return nil, fmt.Errorf("%w: cell overlay box %dx%d outside 1..%dx%d",
			ErrInvalidValue, ov.BoxWidth, ov.BoxHeight, MaxCellOverlayBoxCols, MaxCellOverlayBoxRows)
	}
	if len(ov.Cells) > MaxCellOverlayCells {
		return nil, fmt.Errorf("%w: cell overlay cell count %d exceeds %d",
			ErrInvalidValue, len(ov.Cells), MaxCellOverlayCells)
	}
	switch ov.Anchor {
	case "", "bottom", "center", "top":
	default:
		return nil, fmt.Errorf("%w: unsupported cell overlay anchor %q", ErrInvalidValue, ov.Anchor)
	}
	for i := range ov.Cells {
		c := &ov.Cells[i]
		if len(c.Symbol) > 32 || !utf8.ValidString(c.Symbol) {
			return nil, fmt.Errorf("%w: invalid cell overlay symbol at index %d", ErrInvalidValue, i)
		}
	}
	return &ov, nil
}

// CompositeCellOverlay anchors ov inside a viewCols x viewRows terminal view
// and composites its styled cells in a single pass per touched row via
// ntvideo.OverlayCells, preserving adjacent Kitty placeholders and preventing
// SGR growth.
func CompositeCellOverlay(view string, viewCols, viewRows int, ov *CellOverlay) string {
	if ov == nil || !ov.Active || len(ov.Cells) == 0 || viewCols < 3 || viewRows < 2 {
		return view
	}
	baseX := (viewCols-ov.BoxWidth)/2 + ov.OffsetX
	var baseY int
	switch ov.Anchor {
	case "top":
		baseY = 1 + ov.OffsetY
	case "center":
		baseY = (viewRows-ov.BoxHeight)/2 + ov.OffsetY
	default:
		baseY = viewRows - ov.BoxHeight + ov.OffsetY
	}

	cells := make([]ntvideo.OverlayCell, 0, len(ov.Cells))
	for _, spec := range ov.Cells {
		tx := baseX + spec.X
		ty := baseY + spec.Y
		// Keep row 0 intact (matches ntrick's top-row protection for Kitty/HUD headers).
		if ty < 1 || ty >= viewRows || tx < 0 || tx >= viewCols {
			continue
		}
		var fg, bg color.Color
		if spec.HasFg {
			fg = color.RGBA{R: spec.Fg[0], G: spec.Fg[1], B: spec.Fg[2], A: spec.Fg[3]}
		}
		if spec.HasBg {
			bg = color.RGBA{R: spec.Bg[0], G: spec.Bg[1], B: spec.Bg[2], A: spec.Bg[3]}
		}
		cells = append(cells, ntvideo.OverlayCell{
			X:      tx,
			Y:      ty,
			Symbol: spec.Symbol,
			Fg:     fg,
			Bg:     bg,
			Bold:   spec.Bold,
			Italic: spec.Italic,
		})
	}
	if len(cells) == 0 {
		return view
	}
	return ntvideo.OverlayCells(view, viewCols, viewRows, cells)
}
