// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"math"
	"strings"
	"sync"
	"unicode"

	"charm.land/lipgloss/v2"
	fx "github.com/Gaurav-Gosain/tuiffects"
	"github.com/charmbracelet/x/ansi"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// TuiffectsID is the node type identifier for the PTS-locked tuiffects terminal caption animator.
var TuiffectsID = nodegraph.MustParseTypeID("transform/tuiffects@1")

// TuiffectsPresets lists the supported tuiffects preset selections.
var TuiffectsPresets = []string{
	"cycle_ntrick",
	"scattered",
	"spray",
	"slide",
	"middle_out",
	"decrypt",
	"pour",
	"wipe",
	"waves",
}

// TuiffectsPalettes lists the supported horizontal gradient palettes.
var TuiffectsPalettes = []string{
	"alternate_ntrick",
	"cyan_magenta",
	"gold_mint",
	"neon_fire",
	"mono_ice",
}

// TuiffectsDescriptor returns the NodeDescriptor for transform/tuiffects@1.
func TuiffectsDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          TuiffectsID,
			Description: "Animates active subtitle cues from transform/cue-sync@1 using deterministic PTS-locked tuiffects entrance effects and post-settlement sinusoidal cell drift.",
			Inlets: []nodegraph.PortDef{
				{Name: "cue", Type: nodegraph.TypeJSON, Required: true, Description: "Active cue state JSON from transform/cue-sync@1 (hot)."},
				{Name: "columns", Type: nodegraph.TypeNumber, Description: "Optional caption box width override 16..240 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "overlay", Type: nodegraph.TypeJSON, Description: "Viewport-independent CellOverlay JSON consumed by surface/video@1."},
				{Name: "tty", Type: nodegraph.TypeString, Description: "Styled truecolor ANSI preview of the animated caption band."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "preset",
					Type:        nodegraph.ParamString,
					Default:     "cycle_ntrick",
					Enum:        append([]string(nil), TuiffectsPresets...),
					Description: "Entrance animation preset: cycle_ntrick (scattered -> spray -> slide -> middle_out per cue) or a specific tuiffects effect.",
				},
				{
					Name:        "palette",
					Type:        nodegraph.ParamString,
					Default:     "alternate_ntrick",
					Enum:        append([]string(nil), TuiffectsPalettes...),
					Description: "Horizontal final gradient palette: alternate_ntrick (cyan/magenta <-> gold/mint per cue) or a fixed palette.",
				},
				{
					Name:        "box_width",
					Type:        nodegraph.ParamInt,
					Default:     64,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(240),
					Description: "Caption animation canvas width in terminal cells.",
				},
				{
					Name:        "box_height",
					Type:        nodegraph.ParamInt,
					Default:     8,
					Min:         nodegraph.FloatBound(3),
					Max:         nodegraph.FloatBound(24),
					Description: "Caption animation band height in terminal rows.",
				},
				{
					Name:        "float_cols",
					Type:        nodegraph.ParamInt,
					Default:     2,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(12),
					Description: "Post-entrance horizontal drift amplitude in terminal cells (±2 in ntrick).",
				},
				{
					Name:        "float_rows",
					Type:        nodegraph.ParamInt,
					Default:     2,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(6),
					Description: "Post-entrance vertical drift amplitude in terminal rows (2 in ntrick).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"cue":     true,
			"columns": false,
		},
		Factory: newTuiffectsNode,
	}
}

type tuiffectsCueState struct {
	cueID       string
	serial      int
	text        string
	boxWidth    int
	boxHeight   int
	effectName  string
	engine      *fx.Engine
	settled     *fx.Engine
	effect      fx.Effect
	steppedTick int
	maxTicks    int
	floatX      int
	floatY      int
	done        bool
}

// TuiffectsNode is the runtime instance for transform/tuiffects@1.
type TuiffectsNode struct {
	preset    string
	palette   string
	boxWidth  int
	boxHeight int
	floatCols int
	floatRows int

	mu     sync.Mutex
	active *tuiffectsCueState
}

func newTuiffectsNode(init nebula.NodeInit) (nebula.Node, error) {
	preset := init.Params.String("preset", "cycle_ntrick")
	validPreset := false
	for _, p := range TuiffectsPresets {
		if preset == p {
			validPreset = true
			break
		}
	}
	if !validPreset {
		return nil, fmt.Errorf("%w: unsupported tuiffects preset %q", nodegraph.ErrInvalidParam, preset)
	}

	palette := init.Params.String("palette", "alternate_ntrick")
	validPalette := false
	for _, p := range TuiffectsPalettes {
		if palette == p {
			validPalette = true
			break
		}
	}
	if !validPalette {
		return nil, fmt.Errorf("%w: unsupported tuiffects palette %q", nodegraph.ErrInvalidParam, palette)
	}

	boxW := int(init.Params.Int("box_width", 64))
	if boxW < 16 || boxW > 240 {
		return nil, fmt.Errorf("%w: box_width %d outside 16..240", nodegraph.ErrInvalidParam, boxW)
	}
	boxH := int(init.Params.Int("box_height", 8))
	if boxH < 3 || boxH > 24 {
		return nil, fmt.Errorf("%w: box_height %d outside 3..24", nodegraph.ErrInvalidParam, boxH)
	}
	floatCols := int(init.Params.Int("float_cols", 2))
	if floatCols < 0 || floatCols > 12 {
		return nil, fmt.Errorf("%w: float_cols %d outside 0..12", nodegraph.ErrInvalidParam, floatCols)
	}
	floatRows := int(init.Params.Int("float_rows", 2))
	if floatRows < 0 || floatRows > 6 {
		return nil, fmt.Errorf("%w: float_rows %d outside 0..6", nodegraph.ErrInvalidParam, floatRows)
	}

	return &TuiffectsNode{
		preset:    preset,
		palette:   palette,
		boxWidth:  boxW,
		boxHeight: boxH,
		floatCols: floatCols,
		floatRows: floatRows,
	}, nil
}

func resolveTuiffectsPalette(mode string, serial int) []fx.Color {
	switch mode {
	case "cyan_magenta":
		return []fx.Color{fx.RGB(70, 180, 210), fx.RGB(200, 90, 160)}
	case "gold_mint":
		return []fx.Color{fx.RGB(210, 160, 60), fx.RGB(70, 190, 160)}
	case "neon_fire":
		return []fx.Color{fx.RGB(255, 95, 65), fx.RGB(250, 210, 65)}
	case "mono_ice":
		return []fx.Color{fx.RGB(185, 230, 255), fx.RGB(255, 255, 255)}
	default:
		if serial%2 == 0 {
			return []fx.Color{fx.RGB(210, 160, 60), fx.RGB(70, 190, 160)}
		}
		return []fx.Color{fx.RGB(70, 180, 210), fx.RGB(200, 90, 160)}
	}
}

func resolveTuiffectsEffect(preset string, serial, width int, stops []fx.Color) (fx.Effect, string) {
	chosen := preset
	if chosen == "cycle_ntrick" {
		// serial starts at 1 on the first cue; (serial-1)%4 matches ntrick's 0,1,2,3 rotation.
		idx := 0
		if serial > 0 {
			idx = (serial - 1) % 4
		}
		switch idx {
		case 0:
			chosen = "scattered"
		case 1:
			chosen = "spray"
		case 2:
			chosen = "slide"
		default:
			chosen = "middle_out"
		}
	}

	speed := math.Max(1.5, float64(width)/60.0)
	switch chosen {
	case "spray":
		c := fx.DefaultSprayConfig()
		c.SprayVolume = 0.2
		c.MovementSpeedLow = speed
		c.MovementSpeedHigh = speed * 2
		c.SprayPosition = fx.SprayNorthWest
		c.FinalGradientStops = stops
		c.FinalGradientDirection = fx.Horizontal
		return fx.NewSpray(c), "spray"
	case "slide":
		c := fx.DefaultSlideConfig()
		c.MovementSpeed = speed * 2
		c.Gap = 0
		c.Merge = true
		c.FinalGradientStops = stops
		c.FinalGradientDirection = fx.Horizontal
		return fx.NewSlide(c), "slide"
	case "middle_out":
		c := fx.DefaultMiddleoutConfig()
		c.CenterMovementSpeed = speed
		c.FullMovementSpeed = speed
		c.FinalGradientStops = stops
		c.FinalGradientDirection = fx.Horizontal
		return fx.NewMiddleout(c), "middle-out"
	case "decrypt":
		c := fx.DefaultDecryptConfig()
		c.TypingSpeed = 3
		c.FinalGradientStops = stops
		c.FinalGradientDirection = fx.Horizontal
		return fx.NewDecrypt(c), "decrypt"
	case "pour":
		c := fx.DefaultPourConfig()
		c.PourSpeed = 3
		c.MovementSpeedLow = 0.6
		c.MovementSpeedHigh = 1.1
		c.FinalGradientStops = stops
		c.FinalGradientDirection = fx.Horizontal
		return fx.NewPour(c), "pour"
	case "wipe":
		c := fx.DefaultWipeConfig()
		c.FinalGradientStops = stops
		c.FinalGradientDirection = fx.Horizontal
		return fx.NewWipe(c), "wipe"
	case "waves":
		c := fx.DefaultWavesConfig()
		c.WaveCount = 2
		c.FinalGradientStops = stops
		c.FinalGradientDirection = fx.Horizontal
		return fx.NewWaves(c), "waves"
	default:
		c := fx.DefaultScatteredConfig()
		c.MovementSpeed = speed
		c.FinalGradientStops = stops
		c.FinalGradientDirection = fx.Horizontal
		return fx.NewScattered(c), "scattered"
	}
}

func sanitizeCaptionText(raw string) string {
	cleaned := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\u061c' || r == '\u200e' || r == '\u200f' || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069') {
			return -1
		}
		if r != '\n' && unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(raw)))
	runes := []rune(cleaned)
	if len(runes) > 1024 {
		cleaned = string(runes[:1024])
	}
	return strings.TrimSpace(cleaned)
}

func newTuiffectsCueState(
	cueID string,
	serial int,
	text string,
	boxW, boxH int,
	floatCols, floatRows int,
	entranceSec float64,
	preset, paletteMode string,
) *tuiffectsCueState {
	text = sanitizeCaptionText(text)
	if text == "" || boxW < 6 || boxH < 2 {
		return nil
	}
	innerW := max(4, boxW-2)
	lines := strings.Split(ansi.Hardwrap(text, innerW, true), "\n")
	maxTextRows := min(3, max(1, boxH-1))
	if len(lines) > maxTextRows {
		lines = lines[:maxTextRows]
	}
	cols := 1
	for _, line := range lines {
		cols = max(cols, ansi.StringWidth(strings.TrimSpace(line)))
	}
	for i, line := range lines {
		line = strings.TrimSpace(line)
		lines[i] = strings.Repeat(" ", max(0, (cols-ansi.StringWidth(line))/2)) + line
	}
	formatted := strings.Join(lines, "\n")

	termCfg := fx.TerminalConfig{
		Width:      innerW,
		Height:     max(len(lines), boxH-1),
		AnchorText: fx.AnchorS,
	}
	seed := uint64(max(1, serial))
	makeEngine := func() *fx.Engine {
		return fx.NewEngine(fx.NewTerminalFromText(formatted, termCfg), fx.NewRng(seed))
	}

	stops := resolveTuiffectsPalette(paletteMode, max(1, serial))
	settled := makeEngine()
	finalCfg := fx.DefaultHighlightConfig()
	finalCfg.FinalGradientStops = stops
	finalCfg.FinalGradientDirection = fx.Horizontal
	if fx.NewHighlight(finalCfg).Build(settled) != nil {
		return nil
	}

	eff, effName := resolveTuiffectsEffect(preset, max(1, serial), boxW, stops)
	eng := makeEngine()
	done := false
	if eff.Build(eng) != nil {
		eng = settled
		done = true
	} else if effName == "scattered" {
		for range 25 {
			eff.Advance(eng)
		}
	}

	maxTicks := max(1, min(45, int(math.Round(entranceSec*30.0))))
	return &tuiffectsCueState{
		cueID:      cueID,
		serial:     serial,
		text:       text,
		boxWidth:   boxW,
		boxHeight:  boxH,
		effectName: effName,
		engine:     eng,
		settled:    settled,
		effect:     eff,
		maxTicks:   maxTicks,
		floatX:     min(floatCols, max(0, (innerW-cols)/2)),
		floatY:     min(floatRows, max(0, boxH-1-len(lines))),
		done:       done,
	}
}

func (st *tuiffectsCueState) stepTo(targetTick int) {
	if st == nil || st.done {
		return
	}
	for st.steppedTick < targetTick && !st.done {
		st.steppedTick++
		for range 3 {
			if !st.effect.Advance(st.engine) {
				st.done = true
				break
			}
		}
		if st.steppedTick >= st.maxTicks {
			st.done = true
		}
		if st.done {
			st.engine = st.settled
		}
	}
}

func (st *tuiffectsCueState) render(elapsedSec, entranceSec float64) (nebula.CellOverlay, string) {
	var dx, dy int
	activeEng := st.engine
	settled := st.done || elapsedSec >= entranceSec
	if settled {
		activeEng = st.settled
		floatSec := math.Max(0.0, elapsedSec-entranceSec)
		dx = int(math.Round(float64(st.floatX) * math.Sin(floatSec*2.0*math.Pi/8.0)))
		dy = -int(math.Round(float64(st.floatY) * (1.0 - math.Cos(floatSec*2.0*math.Pi/10.0)) / 2.0))
	}

	rows := activeEng.FrameRows()
	cells := make([]nebula.OverlayCellSpec, 0, 128)
	ttyRows := make([]string, 0, len(rows))

	for rIdx, row := range rows {
		boxY := st.boxHeight - len(rows) + rIdx + dy
		if boxY < 0 || boxY >= st.boxHeight {
			continue
		}
		first, last := len(row), -1
		if settled {
			for col, cell := range row {
				if cell != nil && strings.TrimSpace(cell.Symbol) != "" {
					first = min(first, col)
					last = col
				}
			}
		}

		var lineBuilder strings.Builder
		for col, cell := range row {
			if cell == nil || strings.TrimSpace(cell.Symbol) == "" {
				if !settled || col < first || col > last {
					lineBuilder.WriteByte(' ')
					continue
				}
				cell = &fx.CharacterVisual{Symbol: " "}
			}
			w := ansi.StringWidth(cell.Symbol)
			boxX := col + 1 + dx
			if w < 1 || boxX < 0 || boxX+w > st.boxWidth {
				continue
			}
			fg := cell.Colors.Fg
			if !cell.Colors.HasFg {
				fg = fx.RGB(255, 255, 255)
			}
			cells = append(cells, nebula.OverlayCellSpec{
				X:      boxX,
				Y:      boxY,
				Symbol: cell.Symbol,
				Fg:     [4]uint8{fg.R, fg.G, fg.B, 255},
				HasFg:  true,
				Bg:     [4]uint8{0, 0, 0, 255},
				HasBg:  true,
				Bold:   true,
			})
			lineBuilder.WriteString(
				lipgloss.NewStyle().
					Foreground(color.RGBA{R: fg.R, G: fg.G, B: fg.B, A: 255}).
					Background(color.Black).
					Bold(true).
					Render(cell.Symbol),
			)
		}
		trimmed := strings.TrimRight(lineBuilder.String(), " ")
		if trimmed != "" {
			ttyRows = append(ttyRows, trimmed)
		}
	}

	ov := nebula.CellOverlay{
		Version:   1,
		Active:    len(cells) > 0,
		CueID:     st.cueID,
		Effect:    st.effectName,
		Anchor:    "bottom",
		BoxWidth:  st.boxWidth,
		BoxHeight: st.boxHeight,
		Cells:     cells,
	}
	return ov, strings.Join(ttyRows, "\n")
}

// OnInput implements nebula.InputNode.
func (n *TuiffectsNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if inlet != "cue" {
		return nil
	}

	raw, ok := val.JSON()
	if !ok || len(raw) == 0 || len(raw) > 32768 {
		return fmt.Errorf("%w: transform/tuiffects cue inlet expected bounded json", nebula.ErrInvalidValue)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("%w: decode cue JSON: %v", nebula.ErrInvalidValue, err)
	}

	active, _ := m["active"].(bool)
	text, _ := m["text"].(string)
	cueID, _ := m["cue_id"].(string)
	serialF, _ := jsonFloat(m["serial"])
	serial := max(1, int(math.Round(serialF)))
	elapsedSec, _ := jsonFloat(m["elapsed_sec"])
	entranceSec, okEnt := jsonFloat(m["entrance_sec"])
	if !okEnt || entranceSec <= 0 {
		entranceSec = 1.0
	}

	boxW := n.boxWidth
	if cv, ok := state.Get("columns"); ok {
		if num, ok := cv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			boxW = int(max(16.0, min(240.0, math.Round(num))))
		}
	}

	n.mu.Lock()
	var (
		ov  nebula.CellOverlay
		tty string
	)
	if !active || strings.TrimSpace(text) == "" {
		n.active = nil
		ov = nebula.CellOverlay{Version: 1, Active: false, CueID: cueID}
	} else {
		targetTick := max(0, int(math.Floor(math.Max(0, elapsedSec)*30.0)))
		needRebuild := n.active == nil ||
			n.active.cueID != cueID ||
			n.active.serial != serial ||
			n.active.text != sanitizeCaptionText(text) ||
			n.active.boxWidth != boxW ||
			n.active.boxHeight != n.boxHeight ||
			targetTick < n.active.steppedTick
		if needRebuild {
			n.active = newTuiffectsCueState(
				cueID,
				serial,
				text,
				boxW,
				n.boxHeight,
				n.floatCols,
				n.floatRows,
				entranceSec,
				n.preset,
				n.palette,
			)
		}
		if n.active == nil {
			ov = nebula.CellOverlay{Version: 1, Active: false, CueID: cueID}
		} else {
			n.active.stepTo(targetTick)
			ov, tty = n.active.render(math.Max(0, elapsedSec), entranceSec)
		}
	}
	n.mu.Unlock()

	ovBytes, err := nebula.EncodeCellOverlayJSON(ov)
	if err != nil {
		return err
	}
	ovVal, err := nebula.JSONValue(ovBytes)
	if err != nil {
		return err
	}
	ttyVal, err := nebula.StringValue(tty)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "tty", ttyVal); err != nil {
		return err
	}
	return out.Emit(ctx, "overlay", ovVal)
}

// Close implements nebula.Node.
func (n *TuiffectsNode) Close() error { return nil }
