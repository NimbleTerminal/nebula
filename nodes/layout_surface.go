// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	nthtmldoc "nimbleterminal.dev/nthtml/document"
	"nimbleterminal.dev/nthtml/typeset"
	"nimbleterminal.dev/ntlayout"
	"nimbleterminal.dev/ntlayout/px"
	"nimbleterminal.dev/ntlayout/spec"
	"nimbleterminal.dev/ntlayout/term"
	"nimbleterminal.dev/nttypeset"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// LayoutSurfaceID is the node type identifier for the ntlayout multi-surface composition node.
var LayoutSurfaceID = nodegraph.MustParseTypeID("surface/layout@1")

// LayoutBoxesPayload is the deterministic JSON geometry snapshot emitted on
// the "boxes" outlet of surface/layout@1 and accepted on the "boxes" inlet of
// transform/spatial-layout@1.
type LayoutBoxesPayload struct {
	Width  float64         `json:"width"`
	Height float64         `json:"height"`
	Slots  []LayoutBoxSlot `json:"slots"`
}

// LayoutBoxSlot describes a single visible solved layout slot rectangle inside
// the root 2D viewport (0, 0)-(Width, Height).
type LayoutBoxSlot struct {
	ID     string  `json:"id,omitempty"`
	Slot   string  `json:"slot"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

const (
	maxLayoutSpecBytes = 256 << 10 // 256 KiB
	maxLayoutNodes     = 2048
	maxLayoutSlotBytes = 1 << 20 // 1 MiB per text/JSON slot payload
	maxLayoutVars      = 128

	layoutPxPerCh  float32 = 10
	layoutPxPerRow float32 = 20
)

var layoutSlotInletNames = []string{
	"slot_a",
	"slot_b",
	"slot_c",
	"slot_d",
	"slot_e",
	"slot_f",
	"slot_g",
	"slot_h",
}

const defaultLayoutSurfaceSpec = `{
  "ntlayout": "1",
  "id": "nebula-app-surface",
  "vars": {
    "$sidebar": "30ch"
  },
  "root": {
    "id": "root",
    "display": "grid",
    "width": "100%",
    "height": "100%",
    "rows": "auto 1fr auto",
    "gap": "0",
    "children": [
      {
        "id": "header",
        "slot": "slot_a",
        "border": "1"
      },
      {
        "id": "body",
        "display": "grid",
        "columns": "1fr $sidebar",
        "breakpoints": [
          {
            "when": { "max-width": "72ch" },
            "columns": "1fr",
            "rows": "1fr auto"
          }
        ],
        "children": [
          {
            "id": "main",
            "slot": "slot_b",
            "border": "1",
            "overflow": { "x": "clip", "y": "clip" }
          },
          {
            "id": "sidebar",
            "slot": "slot_c",
            "border": "1",
            "overflow": { "x": "clip", "y": "clip" }
          }
        ]
      },
      {
        "id": "footer",
        "slot": "slot_d"
      }
    ]
  }
}`

// LayoutSurfaceDescriptor returns the NodeDescriptor for surface/layout@1.
//
// surface/layout@1 composes up to eight typed upstream streams (slot_a..slot_h)
// and/or a dynamic JSON slot map ("panels") into a declarative "ntlayout": "1"
// CSS Grid / Flexbox / Block layout, rendering to terminal character cells
// (via ntlayout/term), HiDPI RGBA8 pixel frames (via ntlayout/px + nttypeset),
// or both simultaneously.
func LayoutSurfaceDescriptor() nebula.NodeDescriptor {
	inlets := make([]nodegraph.PortDef, 0, len(layoutSlotInletNames)+4)
	hot := make(map[string]bool, len(layoutSlotInletNames)+1)
	for _, name := range layoutSlotInletNames {
		inlets = append(inlets, nodegraph.PortDef{
			Name:        name,
			Type:        nodegraph.TypeAny,
			Description: fmt.Sprintf("Upstream stream routed to layout slot %q (or mapped via slot_map) — accepts string/ANSI, table, document, json, or frame<rgba8> (hot).", name),
		})
		hot[name] = true
	}
	inlets = append(inlets,
		nodegraph.PortDef{
			Name:        "panels",
			Type:        nodegraph.TypeJSON,
			Description: "JSON object mapping semantic slot names to text, scalar, array, or object payloads (hot).",
		},
		nodegraph.PortDef{
			Name:        "columns",
			Type:        nodegraph.TypeNumber,
			Description: "Terminal viewport width override in character cells 8..240 (cold).",
		},
		nodegraph.PortDef{
			Name:        "rows",
			Type:        nodegraph.TypeNumber,
			Description: "Terminal viewport height override in character rows 4..120 (cold).",
		},
		nodegraph.PortDef{
			Name:        "vars",
			Type:        nodegraph.TypeJSON,
			Description: "JSON object of runtime \"$var\": \"value\" overrides applied before breakpoint evaluation (cold).",
		},
	)
	hot["panels"] = true

	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          LayoutSurfaceID,
			Description: "Composes multiple live Nebula streams (ANSI/text, tables, HTML documents, JSON, and RGBA8 frames) into a declarative ntlayout CSS Grid/Flexbox layout for terminal and pixel surfaces.",
			Inlets:      inlets,
			Outlets: []nodegraph.PortDef{
				{Name: "rendered", Type: nodegraph.TypeEvent, Description: "Emits after each completed layout composition frame."},
				{Name: "frame", Type: rgba8FrameType, Description: "Composed RGBA8 pixel frame emitted when backend is px or both."},
				{Name: "boxes", Type: nodegraph.TypeJSON, Description: "Solved 2D slot rectangles (width, height, slots) in deterministic pre-order for downstream spatial 3D projection."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "layout",
					Type:        nodegraph.ParamString,
					Default:     defaultLayoutSurfaceSpec,
					Description: "Declarative \"ntlayout\": \"1\" JSON or YAML layout document.",
				},
				{
					Name:        "slot_map",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional comma-separated (slot_a=header,slot_b=main) or JSON mapping from slot_a..slot_h inlets to semantic slot names in layout.",
				},
				{
					Name:        "backend",
					Type:        nodegraph.ParamString,
					Default:     "term",
					Enum:        []string{"term", "px", "both"},
					Description: "Composition backend: term (character-cell TUI), px (nttypeset RGBA8 frame), or both.",
				},
				{
					Name:        "mode",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "kitty", "glyph", "halfblock", "discard"},
					Description: "Terminal output presentation mode (discard suppresses host terminal writes).",
				},
				{
					Name:        "border_style",
					Type:        nodegraph.ParamString,
					Default:     "rounded",
					Enum:        []string{"light", "rounded", "heavy"},
					Description: "Box-drawing glyph style for 1-cell borders in terminal mode.",
				},
				{
					Name:        "merge_borders",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Collapse touching 1-cell borders into clean Unicode junctions (┬┼┴├┤).",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamInt,
					Default:     96,
					Min:         nodegraph.FloatBound(8),
					Max:         nodegraph.FloatBound(240),
					Description: "Default terminal viewport width in character columns.",
				},
				{
					Name:        "rows",
					Type:        nodegraph.ParamInt,
					Default:     28,
					Min:         nodegraph.FloatBound(4),
					Max:         nodegraph.FloatBound(120),
					Description: "Default terminal viewport height in character rows.",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     960,
					Min:         nodegraph.FloatBound(64),
					Max:         nodegraph.FloatBound(2048),
					Description: "Pixel surface width when backend is px or both.",
				},
				{
					Name:        "height",
					Type:        nodegraph.ParamInt,
					Default:     540,
					Min:         nodegraph.FloatBound(64),
					Max:         nodegraph.FloatBound(2048),
					Description: "Pixel surface height when backend is px or both.",
				},
				{
					Name:        "title",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional single-line caption printed above terminal output.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot:   hot,
		FrameBound: true,
		Factory:    newLayoutSurfaceNode,
	}
}

type slotKind uint8

const (
	slotText slotKind = iota
	slotTable
	slotDocument
	slotFrame
)

type slotPayload struct {
	kind  slotKind
	text  string
	table *nebula.Table
	doc   *nebula.Document
	frame *nebula.Frame
}

// LayoutSurface is the concrete runtime instance for surface/layout@1.
type LayoutSurface struct {
	host         nebula.HostServices
	backend      string
	mode         string
	borderGlyphs term.BorderGlyphs
	mergeBorders bool
	defaultCols  int
	defaultRows  int
	defaultPxW   int
	defaultPxH   int
	title        string
	slotMap      map[string]string
	baseVars     map[string]string

	termTree  *ntlayout.ArenaTree
	termRoot  ntlayout.NodeID
	termSlots map[string][]ntlayout.NodeID

	pxTree   *ntlayout.ArenaTree
	pxRoot   ntlayout.NodeID
	pxSlots  map[string][]ntlayout.NodeID
	pxEngine *nttypeset.Engine

	mu             sync.RWMutex
	renderCount    uint64
	lastTTY        string
	lastFrame      *nebula.Frame
	lastBoxesJSON  []byte
	lastTermSolved term.Solved
	lastPxSolved   px.Solved
	ttyState       ttySurfaceState
}

func newLayoutSurfaceNode(init nebula.NodeInit) (nebula.Node, error) {
	backend := strings.ToLower(strings.TrimSpace(init.Params.String("backend", "term")))
	switch backend {
	case "term", "px", "both":
	default:
		return nil, fmt.Errorf("%w: unsupported backend %q", nodegraph.ErrInvalidParam, backend)
	}

	mode := strings.ToLower(strings.TrimSpace(init.Params.String("mode", "auto")))
	switch mode {
	case "auto", "kitty", "glyph", "halfblock", "discard":
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q", nodegraph.ErrInvalidParam, mode)
	}

	borderStyleName := strings.ToLower(strings.TrimSpace(init.Params.String("border_style", "rounded")))
	var glyphs term.BorderGlyphs
	switch borderStyleName {
	case "light":
		glyphs = term.BorderLight
	case "rounded":
		glyphs = term.BorderRounded
	case "heavy":
		glyphs = term.BorderHeavy
	default:
		return nil, fmt.Errorf("%w: unsupported border_style %q", nodegraph.ErrInvalidParam, borderStyleName)
	}

	cols := int(init.Params.Int("columns", 96))
	if cols < 8 || cols > 240 {
		return nil, fmt.Errorf("%w: columns %d outside 8..240", nodegraph.ErrInvalidParam, cols)
	}
	rows := int(init.Params.Int("rows", 28))
	if rows < 4 || rows > 120 {
		return nil, fmt.Errorf("%w: rows %d outside 4..120", nodegraph.ErrInvalidParam, rows)
	}
	pxW := int(init.Params.Int("width", 960))
	if pxW < 64 || pxW > 2048 {
		return nil, fmt.Errorf("%w: width %d outside 64..2048", nodegraph.ErrInvalidParam, pxW)
	}
	pxH := int(init.Params.Int("height", 540))
	if pxH < 64 || pxH > 2048 {
		return nil, fmt.Errorf("%w: height %d outside 64..2048", nodegraph.ErrInvalidParam, pxH)
	}

	slotMap, err := parseLayoutSlotMap(init.Params.String("slot_map", ""))
	if err != nil {
		return nil, err
	}

	rawSpec := init.Params.String("layout", defaultLayoutSurfaceSpec)
	if strings.TrimSpace(rawSpec) == "" {
		rawSpec = defaultLayoutSurfaceSpec
	}
	if len(rawSpec) > maxLayoutSpecBytes {
		return nil, fmt.Errorf("%w: layout spec exceeds %d bytes", nodegraph.ErrInvalidParam, maxLayoutSpecBytes)
	}
	if !utf8.ValidString(rawSpec) {
		return nil, fmt.Errorf("%w: layout spec must be valid UTF-8", nodegraph.ErrInvalidParam)
	}

	doc, err := parseLayoutDocument([]byte(rawSpec))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}

	baseVars := make(map[string]string, len(doc.Vars))
	for k, v := range doc.Vars {
		baseVars[k] = v
	}

	node := &LayoutSurface{
		host:         init.Host,
		backend:      backend,
		mode:         mode,
		borderGlyphs: glyphs,
		mergeBorders: init.Params.Bool("merge_borders", true),
		defaultCols:  cols,
		defaultRows:  rows,
		defaultPxW:   pxW,
		defaultPxH:   pxH,
		title:        sanitizeSingleLineTitle(init.Params.String("title", "")),
		slotMap:      slotMap,
		baseVars:     baseVars,
	}

	// Validate units fail-closed on a probe tree before constructing working trees.
	probeTree, probeRoot, _, err := spec.BuildTree(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}
	if probeTree.Len() > maxLayoutNodes {
		return nil, fmt.Errorf("%w: layout node count %d exceeds limit %d", nodegraph.ErrInvalidParam, probeTree.Len(), maxLayoutNodes)
	}
	if err := term.ValidateAndScaleTree(probeTree, probeRoot, layoutTermUnitPolicy()); err != nil {
		return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}

	if backend == "term" || backend == "both" {
		node.termTree, node.termRoot, node.termSlots, err = spec.BuildTree(doc)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
		}
	}
	if backend == "px" || backend == "both" {
		node.pxTree, node.pxRoot, node.pxSlots, err = spec.BuildTree(doc)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
		}
		pxProbe, pxProbeRoot, _, err := spec.BuildTree(doc)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
		}
		if err := px.ValidateAndScaleTree(pxProbe, pxProbeRoot, layoutPxUnitPolicy()); err != nil {
			return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
		}
		node.pxEngine, err = px.NewDefaultEngine()
		if err != nil {
			return nil, fmt.Errorf("ntlayout/px engine init: %w", err)
		}
	}

	return node, nil
}

func layoutTermUnitPolicy() term.UnitPolicy {
	return term.UnitPolicy{
		CellAspect: 0.5,
		PxPerCol:   layoutPxPerCh,
		PxPerRow:   layoutPxPerRow,
	}
}

func layoutPxUnitPolicy() px.UnitPolicy {
	return px.UnitPolicy{
		PxPerCh:  layoutPxPerCh,
		PxPerRow: layoutPxPerRow,
	}
}

func parseLayoutDocument(raw []byte) (*spec.Document, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty layout spec")
	}
	if trimmed[0] == '{' {
		return spec.ParseJSON(trimmed)
	}
	return spec.ParseYAML(trimmed)
}

func parseLayoutSlotMap(raw string) (map[string]string, error) {
	out := make(map[string]string, len(layoutSlotInletNames))
	for _, name := range layoutSlotInletNames {
		out[name] = name
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return out, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var parsed map[string]string
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&parsed); err != nil {
			return nil, fmt.Errorf("%w: invalid slot_map JSON: %v", nodegraph.ErrInvalidParam, err)
		}
		keys := sortedStringMapKeys(parsed)
		for _, k := range keys {
			if !slices.Contains(layoutSlotInletNames, k) {
				return nil, fmt.Errorf("%w: slot_map key %q must be one of %v", nodegraph.ErrInvalidParam, k, layoutSlotInletNames)
			}
			v := strings.TrimSpace(parsed[k])
			if !ntlayout.IsIdent(v) {
				return nil, fmt.Errorf("%w: slot_map target %q for %s is not a valid slot identifier", nodegraph.ErrInvalidParam, v, k)
			}
			out[k] = v
		}
		return out, nil
	}

	for _, pair := range strings.Split(trimmed, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		eq := strings.IndexByte(pair, '=')
		if eq <= 0 || eq == len(pair)-1 {
			return nil, fmt.Errorf("%w: malformed slot_map entry %q (expected slot_a=name)", nodegraph.ErrInvalidParam, pair)
		}
		k := strings.TrimSpace(pair[:eq])
		v := strings.TrimSpace(pair[eq+1:])
		if !slices.Contains(layoutSlotInletNames, k) {
			return nil, fmt.Errorf("%w: slot_map key %q must be one of %v", nodegraph.ErrInvalidParam, k, layoutSlotInletNames)
		}
		if !ntlayout.IsIdent(v) {
			return nil, fmt.Errorf("%w: slot_map target %q for %s is not a valid slot identifier", nodegraph.ErrInvalidParam, v, k)
		}
		out[k] = v
	}
	return out, nil
}

// OnFrame implements nebula.FrameNode.
func (s *LayoutSurface) OnFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	payloads, hasAnySlot, err := s.collectSlotPayloads(state)
	if err != nil {
		return err
	}
	if !hasAnySlot {
		return nil
	}

	varOverrides, err := parseRuntimeVarsOverride(state)
	if err != nil {
		return err
	}

	cols := s.defaultCols
	if cv, ok := state.Get("columns"); ok {
		if n, ok := cv.Number(); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
			cols = int(max(8.0, min(240.0, math.Round(n))))
		}
	}
	rows := s.defaultRows
	if rv, ok := state.Get("rows"); ok {
		if n, ok := rv.Number(); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
			rows = int(max(4.0, min(120.0, math.Round(n))))
		}
	}

	var (
		ttyText    string
		frameOut   *nebula.Frame
		solvedTerm term.Solved
		solvedPx   px.Solved
		cleanupFn  func()
	)

	if s.backend == "term" || s.backend == "both" {
		solvedTerm, ttyText, err = s.renderTermBackend(ctx, cols, rows, payloads, varOverrides)
		if err != nil {
			return err
		}
	}

	if s.backend == "px" || s.backend == "both" {
		var rgba *image.RGBA
		solvedPx, rgba, err = s.renderPxBackend(ctx, s.defaultPxW, s.defaultPxH, payloads, varOverrides)
		if err != nil {
			return err
		}
		frameOut, err = nebula.NewRGBAFrame(rgba)
		if err != nil {
			return err
		}
		frmVal, err := nebula.FrameValue(frameOut)
		if err != nil {
			return err
		}
		if err := out.Emit(ctx, "frame", frmVal); err != nil {
			return err
		}

		if s.backend == "px" && s.mode != "discard" {
			outWriter := io.Discard
			if s.host != nil && s.host.Output() != nil {
				outWriter = s.host.Output()
			}
			effRows := clampTTYMaxRows(outWriter, rows, s.title != "")
			rendered, cleanup, err := renderWithNTPicture(rgba, s.mode, outWriter, cols, effRows)
			if err != nil {
				return fmt.Errorf("ntpicture render: %w", err)
			}
			cleanupFn = cleanup
			if s.title != "" {
				ttyText = fmt.Sprintf("%s (%dx%d)\n%s", s.title, s.defaultPxW, s.defaultPxH, rendered)
			} else {
				ttyText = rendered
			}
		}
	}

	var boxesRaw []byte
	if s.backend == "px" || s.backend == "both" {
		boxesRaw, err = buildPxBoxesJSON(s.pxTree, solvedPx, s.pxSlots)
	} else {
		boxesRaw, err = buildTermBoxesJSON(s.termTree, solvedTerm, s.termSlots)
	}
	if err != nil {
		return err
	}
	boxesVal, err := nebula.JSONValue(boxesRaw)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "boxes", boxesVal); err != nil {
		return err
	}

	if s.mode != "discard" && ttyText != "" && s.host != nil && s.host.Output() != nil {
		if err := s.ttyState.writeFrame(s.host.Output(), ttyText, cleanupFn); err != nil {
			return fmt.Errorf("layout surface output write: %w", err)
		}
	} else if s.mode == "discard" && s.backend == "term" {
		ttyText = ""
	}

	s.mu.Lock()
	s.renderCount++
	s.lastTTY = ttyText
	s.lastFrame = frameOut
	s.lastBoxesJSON = boxesRaw
	s.lastTermSolved = solvedTerm
	s.lastPxSolved = solvedPx
	s.mu.Unlock()

	if s.host != nil {
		s.host.NotifyRender(nebula.FrameRenderEvent{
			Tick:       tick,
			TTY:        ttyText,
			Frame:      frameOut,
			RenderMode: s.mode,
		})
	}

	return out.Emit(ctx, "rendered", nebula.BangValue())
}

// Close implements nebula.Node.
func (s *LayoutSurface) Close() error { return nil }

// RenderCount returns the number of completed layout frames.
func (s *LayoutSurface) RenderCount() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.renderCount
}

// LastTTY returns the most recently rendered terminal layout string.
func (s *LayoutSurface) LastTTY() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastTTY
}

// LastFrame returns the most recently rendered pixel layout *nebula.Frame (when backend is px or both).
func (s *LayoutSurface) LastFrame() *nebula.Frame {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastFrame
}

// LastBoxes returns a copy of the most recently emitted "boxes" JSON payload.
func (s *LayoutSurface) LastBoxes() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]byte(nil), s.lastBoxesJSON...)
}

// LastTermSolved returns the most recent solved character-cell layout geometry.
func (s *LayoutSurface) LastTermSolved() term.Solved {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastTermSolved
}

// LastPxSolved returns the most recent solved pixel layout geometry.
func (s *LayoutSurface) LastPxSolved() px.Solved {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastPxSolved
}

func buildPxBoxesJSON(tree *ntlayout.ArenaTree, solved px.Solved, slotMap map[string][]ntlayout.NodeID) ([]byte, error) {
	idToSlot := invertSlotNodeMap(slotMap)
	slots := make([]LayoutBoxSlot, 0, len(idToSlot))
	for _, box := range solved.Order {
		slotName, ok := idToSlot[box.ID]
		if !ok || box.OuterPx.Empty() {
			continue
		}
		var boxID string
		if tree != nil {
			boxID = tree.Meta(box.ID).ID
		}
		slots = append(slots, LayoutBoxSlot{
			ID:     boxID,
			Slot:   slotName,
			X:      float64(box.OuterPx.Min.X),
			Y:      float64(box.OuterPx.Min.Y),
			Width:  float64(box.OuterPx.Dx()),
			Height: float64(box.OuterPx.Dy()),
		})
	}
	return json.Marshal(LayoutBoxesPayload{
		Width:  float64(solved.DeviceSize.X),
		Height: float64(solved.DeviceSize.Y),
		Slots:  slots,
	})
}

func buildTermBoxesJSON(tree *ntlayout.ArenaTree, solved term.Solved, slotMap map[string][]ntlayout.NodeID) ([]byte, error) {
	idToSlot := invertSlotNodeMap(slotMap)
	slots := make([]LayoutBoxSlot, 0, len(idToSlot))
	for _, box := range solved.Order {
		slotName, ok := idToSlot[box.ID]
		if !ok || box.Outer.Empty() {
			continue
		}
		var boxID string
		if tree != nil {
			boxID = tree.Meta(box.ID).ID
		}
		slots = append(slots, LayoutBoxSlot{
			ID:     boxID,
			Slot:   slotName,
			X:      float64(box.Outer.X),
			Y:      float64(box.Outer.Y),
			Width:  float64(box.Outer.Width),
			Height: float64(box.Outer.Height),
		})
	}
	return json.Marshal(LayoutBoxesPayload{
		Width:  float64(solved.Cols),
		Height: float64(solved.Rows),
		Slots:  slots,
	})
}

func invertSlotNodeMap(slotMap map[string][]ntlayout.NodeID) map[ntlayout.NodeID]string {
	out := make(map[ntlayout.NodeID]string, len(slotMap))
	for _, slotName := range sortedStringSliceKeys(slotMap) {
		for _, id := range slotMap[slotName] {
			out[id] = slotName
		}
	}
	return out
}

func (s *LayoutSurface) collectSlotPayloads(state nebula.InletState) (map[string]slotPayload, bool, error) {
	payloads := make(map[string]slotPayload)
	hasAny := false

	if pv, ok := state.Get("panels"); ok {
		raw, ok := pv.JSON()
		if !ok {
			return nil, false, fmt.Errorf("%w: surface/layout panels inlet expected json value", nebula.ErrInvalidValue)
		}
		if len(raw) > maxLayoutSlotBytes {
			return nil, false, fmt.Errorf("%w: panels JSON exceeds %d bytes", nebula.ErrInvalidValue, maxLayoutSlotBytes)
		}
		var obj map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&obj); err != nil {
			return nil, false, fmt.Errorf("%w: invalid panels JSON object: %v", nebula.ErrInvalidValue, err)
		}
		var trailing any
		if err := dec.Decode(&trailing); err == nil {
			return nil, false, fmt.Errorf("%w: trailing data in panels JSON", nebula.ErrInvalidValue)
		}
		for _, k := range sortedAnyMapKeys(obj) {
			if !ntlayout.IsIdent(k) {
				return nil, false, fmt.Errorf("%w: invalid slot identifier %q in panels JSON", nebula.ErrInvalidValue, k)
			}
			payloads[k] = slotPayload{
				kind: slotText,
				text: formatJSONAnyForSlot(obj[k]),
			}
			hasAny = true
		}
	}

	for _, inletName := range layoutSlotInletNames {
		val, ok := state.Get(inletName)
		if !ok {
			continue
		}
		p, err := valueToSlotPayload(inletName, val)
		if err != nil {
			return nil, false, err
		}
		slotName := s.slotMap[inletName]
		if slotName == "" {
			slotName = inletName
		}
		payloads[slotName] = p
		hasAny = true
	}

	return payloads, hasAny, nil
}

func valueToSlotPayload(inlet string, val nebula.Value) (slotPayload, error) {
	switch val.Type().Base {
	case nodegraph.BaseString:
		str, _ := val.StringVal()
		if len(str) > maxLayoutSlotBytes {
			return slotPayload{}, fmt.Errorf("%w: %s string exceeds %d bytes", nebula.ErrInvalidValue, inlet, maxLayoutSlotBytes)
		}
		return slotPayload{kind: slotText, text: str}, nil

	case nodegraph.BaseBytes:
		b, _ := val.Bytes()
		if len(b) > maxLayoutSlotBytes {
			return slotPayload{}, fmt.Errorf("%w: %s bytes exceeds %d bytes", nebula.ErrInvalidValue, inlet, maxLayoutSlotBytes)
		}
		if utf8.Valid(b) {
			return slotPayload{kind: slotText, text: string(b)}, nil
		}
		return slotPayload{kind: slotText, text: fmt.Sprintf("<binary %d bytes>", len(b))}, nil

	case nodegraph.BaseJSON:
		b, _ := val.JSON()
		if len(b) > maxLayoutSlotBytes {
			return slotPayload{}, fmt.Errorf("%w: %s JSON exceeds %d bytes", nebula.ErrInvalidValue, inlet, maxLayoutSlotBytes)
		}
		var parsed any
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(&parsed); err != nil {
			return slotPayload{}, fmt.Errorf("%w: %s invalid JSON: %v", nebula.ErrInvalidValue, inlet, err)
		}
		return slotPayload{kind: slotText, text: formatJSONAnyForSlot(parsed)}, nil

	case nodegraph.BaseNumber:
		n, _ := val.Number()
		return slotPayload{kind: slotText, text: strconv.FormatFloat(n, 'g', -1, 64)}, nil

	case nodegraph.BaseBool:
		b, _ := val.Bool()
		return slotPayload{kind: slotText, text: strconv.FormatBool(b)}, nil

	case nodegraph.BaseEvent:
		return slotPayload{kind: slotText, text: "⚡ event"}, nil

	case nodegraph.BaseTable:
		tbl, ok := val.Table()
		if !ok || tbl == nil {
			return slotPayload{}, fmt.Errorf("%w: %s expected non-nil table", nebula.ErrInvalidValue, inlet)
		}
		return slotPayload{kind: slotTable, table: tbl}, nil

	case nodegraph.BaseDocument:
		doc, ok := val.Document()
		if !ok || doc == nil {
			return slotPayload{}, fmt.Errorf("%w: %s expected non-nil document", nebula.ErrInvalidValue, inlet)
		}
		return slotPayload{kind: slotDocument, doc: doc}, nil

	case nodegraph.BaseFrame:
		frm, ok := val.Frame()
		if !ok || frm == nil {
			return slotPayload{}, fmt.Errorf("%w: %s expected non-nil frame", nebula.ErrInvalidValue, inlet)
		}
		if frm.Format() != "" && frm.Format() != "rgba8" {
			return slotPayload{}, fmt.Errorf("%w: %s unsupported frame format %q", nebula.ErrInvalidValue, inlet, frm.Format())
		}
		if err := validateImageSurfaceDimensions(frm.Width(), frm.Height()); err != nil {
			return slotPayload{}, err
		}
		return slotPayload{kind: slotFrame, frame: frm}, nil

	default:
		return slotPayload{}, fmt.Errorf("%w: %s unsupported value type %s", nebula.ErrInvalidValue, inlet, val.Type())
	}
}

func parseRuntimeVarsOverride(state nebula.InletState) (map[string]string, error) {
	vv, ok := state.Get("vars")
	if !ok {
		return nil, nil
	}
	raw, ok := vv.JSON()
	if !ok {
		return nil, fmt.Errorf("%w: vars inlet expected json object", nebula.ErrInvalidValue)
	}
	if len(raw) > 32<<10 {
		return nil, fmt.Errorf("%w: vars JSON exceeds 32 KiB", nebula.ErrInvalidValue)
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("%w: invalid vars JSON object: %v", nebula.ErrInvalidValue, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return nil, fmt.Errorf("%w: trailing data in vars JSON", nebula.ErrInvalidValue)
	}
	if len(obj) > maxLayoutVars {
		return nil, fmt.Errorf("%w: vars count %d exceeds %d", nebula.ErrInvalidValue, len(obj), maxLayoutVars)
	}

	out := make(map[string]string, len(obj))
	for _, k := range sortedAnyMapKeys(obj) {
		if !ntlayout.IsVarName(k) {
			return nil, fmt.Errorf("%w: runtime var %q must match $<Ident>", nebula.ErrInvalidValue, k)
		}
		var strVal string
		switch x := obj[k].(type) {
		case string:
			strVal = strings.TrimSpace(x)
		case json.Number:
			strVal = x.String()
		default:
			return nil, fmt.Errorf("%w: runtime var %s must be string or number", nebula.ErrInvalidValue, k)
		}
		if strings.Contains(strVal, "$") {
			return nil, fmt.Errorf("%w: recursive runtime var reference in %s=%q", nebula.ErrInvalidValue, k, strVal)
		}
		if _, err := ntlayout.ParseGridTemplate(strVal, nil); err != nil {
			if _, err2 := ntlayout.ParseLengthPercent(strVal, true); err2 != nil {
				return nil, fmt.Errorf("%w: invalid runtime var %s=%q: %v", nebula.ErrInvalidValue, k, strVal, err)
			}
		}
		out[k] = strVal
	}
	return out, nil
}

func applyTreeVars(tree *ntlayout.ArenaTree, baseVars, overrides map[string]string) {
	for _, k := range sortedStringMapKeys(baseVars) {
		tree.SetVar(k, baseVars[k])
	}
	for _, k := range sortedStringMapKeys(overrides) {
		if _, declared := baseVars[k]; declared {
			tree.SetVar(k, overrides[k])
		}
	}
}

func scaleActiveTreeForTerm(tree *ntlayout.ArenaTree, root ntlayout.NodeID) error {
	var walk func(ntlayout.NodeID) error
	walk = func(id ntlayout.NodeID) error {
		cur := *tree.Style(id)
		scaled, err := scaleStyleUnits(cur, true)
		if err != nil {
			return err
		}
		tree.SetStyle(id, scaled)
		for _, ch := range tree.Children(id) {
			if err := walk(ch); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root)
}

func scaleActiveTreeForPx(tree *ntlayout.ArenaTree, root ntlayout.NodeID) error {
	var walk func(ntlayout.NodeID) error
	walk = func(id ntlayout.NodeID) error {
		cur := *tree.Style(id)
		scaled, err := scaleStyleUnits(cur, false)
		if err != nil {
			return err
		}
		tree.SetStyle(id, scaled)
		for _, ch := range tree.Children(id) {
			if err := walk(ch); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root)
}

func scaleStyleUnits(st ntlayout.Style, toCells bool) (ntlayout.Style, error) {
	conv := func(d ntlayout.Dimension, horiz bool) (ntlayout.Dimension, error) {
		if d.Kind != ntlayout.DimLength {
			return d, nil
		}
		if toCells {
			switch d.Unit {
			case ntlayout.UnitNone, ntlayout.UnitCh, ntlayout.UnitRow:
				return d, nil
			case ntlayout.UnitPx:
				div := layoutPxPerRow
				u := ntlayout.UnitRow
				if horiz {
					div = layoutPxPerCh
					u = ntlayout.UnitCh
				}
				return ntlayout.Dimension{Kind: ntlayout.DimLength, Value: d.Value / div, Unit: u}, nil
			default:
				return d, &ntlayout.UnitError{Token: ntlayout.FormatDimension(d), Unit: d.Unit.String()}
			}
		}
		switch d.Unit {
		case ntlayout.UnitNone, ntlayout.UnitPx:
			return d, nil
		case ntlayout.UnitCh:
			return ntlayout.Dimension{Kind: ntlayout.DimLength, Value: d.Value * layoutPxPerCh, Unit: ntlayout.UnitPx}, nil
		case ntlayout.UnitRow:
			return ntlayout.Dimension{Kind: ntlayout.DimLength, Value: d.Value * layoutPxPerRow, Unit: ntlayout.UnitPx}, nil
		default:
			return d, &ntlayout.UnitError{Token: ntlayout.FormatDimension(d), Unit: d.Unit.String()}
		}
	}

	convEdges := func(e ntlayout.EdgeDims) (ntlayout.EdgeDims, error) {
		var err error
		if e.Top, err = conv(e.Top, false); err != nil {
			return e, err
		}
		if e.Bottom, err = conv(e.Bottom, false); err != nil {
			return e, err
		}
		if e.Left, err = conv(e.Left, true); err != nil {
			return e, err
		}
		if e.Right, err = conv(e.Right, true); err != nil {
			return e, err
		}
		return e, nil
	}

	convBreadth := func(tb ntlayout.TrackBreadth, horiz bool) (ntlayout.TrackBreadth, error) {
		if tb.Kind != ntlayout.BreadthLength && !(tb.Kind == ntlayout.BreadthFitContent && tb.Value >= 0) {
			return tb, nil
		}
		d, err := conv(ntlayout.Dimension{Kind: ntlayout.DimLength, Value: tb.Value, Unit: tb.Unit}, horiz)
		if err != nil {
			return tb, err
		}
		tb.Value = d.Value
		tb.Unit = d.Unit
		return tb, nil
	}

	convTrack := func(ts ntlayout.TrackSize, horiz bool) (ntlayout.TrackSize, error) {
		var err error
		if ts.Min, err = convBreadth(ts.Min, horiz); err != nil {
			return ts, err
		}
		if ts.Max, err = convBreadth(ts.Max, horiz); err != nil {
			return ts, err
		}
		if ts.Syntax == ntlayout.TrackSyntaxFitContent {
			if ts.Limit, err = conv(ts.Limit, horiz); err != nil {
				return ts, err
			}
		}
		return ts, nil
	}

	convTracks := func(list []ntlayout.TrackSize, horiz bool) ([]ntlayout.TrackSize, error) {
		if len(list) == 0 {
			return nil, nil
		}
		out := make([]ntlayout.TrackSize, len(list))
		for i, ts := range list {
			var err error
			if out[i], err = convTrack(ts, horiz); err != nil {
				return nil, err
			}
		}
		return out, nil
	}

	convTemplate := func(tpl ntlayout.GridTemplate, horiz bool) (ntlayout.GridTemplate, error) {
		if len(tpl.Tracks) == 0 {
			return tpl, nil
		}
		out := tpl
		out.Tracks = make([]ntlayout.TrackDef, len(tpl.Tracks))
		copy(out.Tracks, tpl.Tracks)
		for i := range out.Tracks {
			var err error
			if out.Tracks[i].Repeat == ntlayout.RepeatNone {
				if out.Tracks[i].Single, err = convTrack(out.Tracks[i].Single, horiz); err != nil {
					return tpl, err
				}
			} else {
				if out.Tracks[i].Tracks, err = convTracks(out.Tracks[i].Tracks, horiz); err != nil {
					return tpl, err
				}
			}
		}
		return out, nil
	}

	var err error
	if st.Size.Width, err = conv(st.Size.Width, true); err != nil {
		return st, err
	}
	if st.Size.Height, err = conv(st.Size.Height, false); err != nil {
		return st, err
	}
	if st.MinSize.Width, err = conv(st.MinSize.Width, true); err != nil {
		return st, err
	}
	if st.MinSize.Height, err = conv(st.MinSize.Height, false); err != nil {
		return st, err
	}
	if st.MaxSize.Width, err = conv(st.MaxSize.Width, true); err != nil {
		return st, err
	}
	if st.MaxSize.Height, err = conv(st.MaxSize.Height, false); err != nil {
		return st, err
	}
	if st.FlexBasis, err = conv(st.FlexBasis, st.FlexDirection.IsRow()); err != nil {
		return st, err
	}
	if st.Gap.Width, err = conv(st.Gap.Width, true); err != nil {
		return st, err
	}
	if st.Gap.Height, err = conv(st.Gap.Height, false); err != nil {
		return st, err
	}
	if st.Padding, err = convEdges(st.Padding); err != nil {
		return st, err
	}
	if st.Border, err = convEdges(st.Border); err != nil {
		return st, err
	}
	if st.Margin, err = convEdges(st.Margin); err != nil {
		return st, err
	}
	if st.Inset, err = convEdges(st.Inset); err != nil {
		return st, err
	}
	if st.GridTemplateColumns, err = convTemplate(st.GridTemplateColumns, true); err != nil {
		return st, err
	}
	if st.GridTemplateRows, err = convTemplate(st.GridTemplateRows, false); err != nil {
		return st, err
	}
	if st.GridAutoColumns, err = convTracks(st.GridAutoColumns, true); err != nil {
		return st, err
	}
	if st.GridAutoRows, err = convTracks(st.GridAutoRows, false); err != nil {
		return st, err
	}
	return st, nil
}

func (s *LayoutSurface) renderTermBackend(
	ctx context.Context,
	cols, rows int,
	payloads map[string]slotPayload,
	varOverrides map[string]string,
) (term.Solved, string, error) {
	effRows := rows
	if s.title != "" && effRows > 4 {
		effRows--
	}

	applyTreeVars(s.termTree, s.baseVars, varOverrides)
	termScaleBp := func(d ntlayout.Dimension, horiz bool) float32 {
		if d.Unit == ntlayout.UnitPx {
			if horiz {
				return d.Value / layoutPxPerCh
			}
			return d.Value / layoutPxPerRow
		}
		return d.Value
	}
	if err := spec.EvaluateBreakpoints(s.termTree, s.termRoot, ntlayout.NewSize(float32(cols), float32(effRows)), termScaleBp); err != nil {
		return term.Solved{}, "", fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
	}
	if err := scaleActiveTreeForTerm(s.termTree, s.termRoot); err != nil {
		return term.Solved{}, "", fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
	}

	// Bind intrinsic MeasureFuncs in deterministic slot-name order before solving.
	for _, slotName := range sortedStringSliceKeys(s.termSlots) {
		ids := s.termSlots[slotName]
		p, has := payloads[slotName]
		for _, id := range ids {
			if !has {
				s.termTree.SetMeasure(id, nil)
				continue
			}
			switch p.kind {
			case slotText:
				s.termTree.SetMeasure(id, term.MeasureText(p.text, false))
			case slotTable:
				probe := formatTableForTermSlot(p.table, max(16, cols), 16)
				s.termTree.SetMeasure(id, term.MeasureText(probe, false))
			case slotDocument:
				s.termTree.SetMeasure(id, term.MeasureText(p.doc.Title(), true))
			case slotFrame:
				fw, fh := p.frame.Width(), p.frame.Height()
				cellW := float32(max(4, fw/8))
				cellH := float32(max(2, fh/16))
				s.termTree.SetMeasure(id, func(known ntlayout.Size[ntlayout.Option[float32]], _ ntlayout.Size[ntlayout.AvailableSpace]) ntlayout.Size[float32] {
					w, okW := known.Width.Unwrap()
					if !okW {
						w = cellW
					}
					h, okH := known.Height.Unwrap()
					if !okH {
						h = cellH
					}
					return ntlayout.NewSize(w, h)
				})
			}
		}
	}

	solved := term.Solve(s.termTree, s.termRoot, cols, effRows)
	views := make(map[ntlayout.NodeID]string, len(payloads))

	for _, slotName := range sortedStringSliceKeys(s.termSlots) {
		p, has := payloads[slotName]
		if !has {
			continue
		}
		for _, id := range s.termSlots[slotName] {
			box, vis := solved.Box(id)
			if !vis || box.Content.Empty() {
				continue
			}
			cw, ch := box.Content.Width, box.Content.Height
			switch p.kind {
			case slotText:
				views[id] = p.text
			case slotTable:
				views[id] = formatTableForTermSlot(p.table, cw, ch)
			case slotDocument:
				parsed, err := p.doc.Parse(ctx)
				if err != nil {
					return term.Solved{}, "", fmt.Errorf("nthtml slot %q parse: %w", slotName, err)
				}
				ttyDoc, err := parsed.TTY(ctx, max(20, cw))
				if err != nil {
					return term.Solved{}, "", fmt.Errorf("nthtml slot %q tty: %w", slotName, err)
				}
				views[id] = strings.TrimRight(ttyDoc, "\n")
			case slotFrame:
				rendered, _, err := renderWithNTPicture(p.frame.RGBA(), "glyph", nil, cw, ch)
				if err != nil {
					return term.Solved{}, "", fmt.Errorf("frame slot %q render: %w", slotName, err)
				}
				views[id] = rendered
			}
		}
	}

	composed := term.Render(solved, term.RenderOptions{
		Views:        views,
		BorderGlyphs: s.borderGlyphs,
		BorderStyle:  lipgloss.NewStyle().Foreground(lipgloss.Color("#475569")),
		MergeBorders: s.mergeBorders,
	})
	if s.title != "" {
		composed = s.title + "\n" + composed
	}
	return solved, composed, nil
}

func (s *LayoutSurface) renderPxBackend(
	ctx context.Context,
	pxW, pxH int,
	payloads map[string]slotPayload,
	varOverrides map[string]string,
) (px.Solved, *image.RGBA, error) {
	applyTreeVars(s.pxTree, s.baseVars, varOverrides)
	pxScaleBp := func(d ntlayout.Dimension, _ bool) float32 {
		switch d.Unit {
		case ntlayout.UnitCh:
			return d.Value * layoutPxPerCh
		case ntlayout.UnitRow:
			return d.Value * layoutPxPerRow
		default:
			return d.Value
		}
	}
	if err := spec.EvaluateBreakpoints(s.pxTree, s.pxRoot, ntlayout.NewSize(float32(pxW), float32(pxH)), pxScaleBp); err != nil {
		return px.Solved{}, nil, fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
	}
	if err := scaleActiveTreeForPx(s.pxTree, s.pxRoot); err != nil {
		return px.Solved{}, nil, fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
	}

	typesetSlots := make(map[ntlayout.NodeID]*px.TypesetSlot)
	painters := make(map[ntlayout.NodeID]px.SlotPainter)
	bgs := make(map[ntlayout.NodeID]color.Color)
	borders := make(map[ntlayout.NodeID]color.Color)

	ink := color.RGBA{R: 226, G: 232, B: 240, A: 255}
	for _, slotName := range sortedStringSliceKeys(s.pxSlots) {
		p, has := payloads[slotName]
		for _, id := range s.pxSlots[slotName] {
			bgs[id] = color.RGBA{R: 15, G: 23, B: 42, A: 255}
			if !has {
				s.pxTree.SetMeasure(id, nil)
				s.pxTree.SetBaseline(id, nil)
				continue
			}
			switch p.kind {
			case slotText:
				clean := ansi.Strip(p.text)
				ts := px.NewTypesetSlot(s.pxEngine, px.ParagraphDocument(clean, 16, ink))
				s.pxTree.SetMeasure(id, ts.Measure())
				s.pxTree.SetBaseline(id, ts.Baseline())
				typesetSlots[id] = ts

			case slotTable:
				plain := ansi.Strip(formatTableForTermSlot(p.table, 80, 32))
				ts := px.NewTypesetSlot(s.pxEngine, px.ParagraphDocument(plain, 14, ink))
				s.pxTree.SetMeasure(id, ts.Measure())
				s.pxTree.SetBaseline(id, ts.Baseline())
				typesetSlots[id] = ts

			case slotDocument:
				docCopy := p.doc
				s.pxTree.SetMeasure(id, nil)
				s.pxTree.SetBaseline(id, nil)
				parsed, err := docCopy.Parse(ctx)
				if err != nil {
					return px.Solved{}, nil, fmt.Errorf("nthtml px slot %q parse: %w", slotName, err)
				}
				painters[id] = func(dst *image.RGBA, contentPx, clipPx image.Rectangle) {
					w := max(32, contentPx.Dx())
					res, _, _, renderErr := typeset.RenderResult(
						ctx,
						s.pxEngine,
						parsed,
						w,
						typeset.Options{Document: nthtmldoc.Options{Width: w}},
					)
					if renderErr != nil || res.Image == nil {
						return
					}
					vis := contentPx.Intersect(clipPx)
					if vis.Empty() {
						return
					}
					srcPt := res.Image.Bounds().Min.Add(vis.Min.Sub(contentPx.Min))
					draw.Draw(dst, vis, res.Image, srcPt, draw.Over)
				}

			case slotFrame:
				img := p.frame.RGBA()
				fw, fh := float32(p.frame.Width()), float32(p.frame.Height())
				s.pxTree.SetMeasure(id, func(known ntlayout.Size[ntlayout.Option[float32]], _ ntlayout.Size[ntlayout.AvailableSpace]) ntlayout.Size[float32] {
					w, okW := known.Width.Unwrap()
					if !okW {
						w = fw
					}
					h, okH := known.Height.Unwrap()
					if !okH {
						h = fh
					}
					return ntlayout.NewSize(w, h)
				})
				s.pxTree.SetBaseline(id, nil)
				painters[id] = func(dst *image.RGBA, contentPx, clipPx image.Rectangle) {
					blitContainRGBA(dst, img, contentPx, clipPx)
				}
			}
		}
	}

	solved := px.Solve(s.pxTree, s.pxRoot, float32(pxW), float32(pxH), 1.0)
	for _, box := range solved.Order {
		if box.BorderPx.Min.X > 0 || box.BorderPx.Min.Y > 0 || box.BorderPx.Max.X > 0 || box.BorderPx.Max.Y > 0 {
			borders[box.ID] = color.RGBA{R: 56, G: 189, B: 248, A: 255}
		}
	}

	rgba, err := px.Render(ctx, solved, px.RenderOptions{
		Background:   color.RGBA{R: 11, G: 15, B: 25, A: 255},
		Backgrounds:  bgs,
		BorderColors: borders,
		TypesetSlots: typesetSlots,
		Painters:     painters,
	})
	if err != nil {
		return px.Solved{}, nil, err
	}
	return solved, rgba, nil
}

func blitContainRGBA(dst, src *image.RGBA, contentPx, clipPx image.Rectangle) {
	if dst == nil || src == nil || contentPx.Empty() {
		return
	}
	sb := src.Bounds()
	if sb.Empty() {
		return
	}
	cw, ch := contentPx.Dx(), contentPx.Dy()
	sw, sh := sb.Dx(), sb.Dy()
	scale := min(float64(cw)/float64(sw), float64(ch)/float64(sh))
	tw := max(1, int(math.Round(float64(sw)*scale)))
	th := max(1, int(math.Round(float64(sh)*scale)))
	ox := contentPx.Min.X + (cw-tw)/2
	oy := contentPx.Min.Y + (ch-th)/2
	target := image.Rect(ox, oy, ox+tw, oy+th)
	vis := target.Intersect(clipPx).Intersect(dst.Bounds())
	if vis.Empty() {
		return
	}
	for y := vis.Min.Y; y < vis.Max.Y; y++ {
		sy := sb.Min.Y + ((y-oy)*sh)/th
		for x := vis.Min.X; x < vis.Max.X; x++ {
			sx := sb.Min.X + ((x-ox)*sw)/tw
			dst.SetRGBA(x, y, src.RGBAAt(sx, sy))
		}
	}
}

func formatTableForTermSlot(tbl *nebula.Table, maxCols, maxRows int) string {
	if tbl == nil || tbl.NumCols() == 0 {
		return "(empty table)"
	}
	cols := tbl.Columns()
	numRows := min(tbl.NumRows(), max(1, maxRows-2))
	widths := make([]int, len(cols))
	cells := make([][]string, numRows)
	for r := range numRows {
		cells[r] = make([]string, len(cols))
	}

	for c, col := range cols {
		widths[c] = max(3, runewidth.StringWidth(col.Name))
		for r := range numRows {
			s := formatTableCellString(col, r)
			cells[r][c] = s
			if w := runewidth.StringWidth(s); w > widths[c] {
				widths[c] = min(24, w)
			}
		}
	}

	var b strings.Builder
	var hdrParts, sepParts []string
	for c, col := range cols {
		hdrParts = append(hdrParts, padOrTruncateRunes(col.Name, widths[c]))
		sepParts = append(sepParts, strings.Repeat("─", widths[c]))
	}
	hdrLine := ansi.Truncate(strings.Join(hdrParts, " │ "), max(1, maxCols), "…")
	sepLine := ansi.Truncate(strings.Join(sepParts, "─┼─"), max(1, maxCols), "")
	b.WriteString(hdrLine)
	if maxRows >= 2 {
		b.WriteByte('\n')
		b.WriteString(sepLine)
	}
	for r := range numRows {
		if r+2 >= maxRows {
			break
		}
		rowParts := make([]string, len(cols))
		for c := range cols {
			rowParts[c] = padOrTruncateRunes(cells[r][c], widths[c])
		}
		b.WriteByte('\n')
		b.WriteString(ansi.Truncate(strings.Join(rowParts, " │ "), max(1, maxCols), "…"))
	}
	return b.String()
}

func formatTableCellString(col nebula.Column, r int) string {
	if col.IsNull(r) {
		return "—"
	}
	switch col.Kind {
	case nebula.ColumnString:
		return col.Strings[r]
	case nebula.ColumnNumber:
		return strconv.FormatFloat(col.Numbers[r], 'f', -1, 64)
	case nebula.ColumnBool:
		return strconv.FormatBool(col.Bools[r])
	case nebula.ColumnTime:
		return time.UnixMilli(col.Times[r]).UTC().Format(time.RFC3339)
	default:
		return ""
	}
}

func padOrTruncateRunes(s string, width int) string {
	w := runewidth.StringWidth(s)
	if w > width {
		return runewidth.Truncate(s, width, "…")
	}
	if w < width {
		return s + strings.Repeat(" ", width-w)
	}
	return s
}

func formatJSONAnyForSlot(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case map[string]any:
		keys := sortedAnyMapKeys(x)
		lines := make([]string, 0, len(keys))
		for _, k := range keys {
			lines = append(lines, fmt.Sprintf("%s: %s", k, formatJSONScalarCompact(x[k])))
		}
		return strings.Join(lines, "\n")
	case []any:
		lines := make([]string, 0, min(len(x), 64))
		for i := range min(len(x), 64) {
			lines = append(lines, fmt.Sprintf("• %s", formatJSONScalarCompact(x[i])))
		}
		return strings.Join(lines, "\n")
	default:
		return fmt.Sprintf("%v", x)
	}
}

func formatJSONScalarCompact(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return x.String()
	case map[string]any:
		keys := sortedAnyMapKeys(x)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, formatJSONScalarCompact(x[k])))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, 0, len(x))
		for _, elem := range x {
			parts = append(parts, formatJSONScalarCompact(elem))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return fmt.Sprintf("%v", x)
	}
}

func sortedStringMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedAnyMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedStringSliceKeys[T any](m map[string][]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
