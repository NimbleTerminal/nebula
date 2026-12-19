// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package studio

import (
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"nimbleterminal.dev/ntimgui"

	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

func newStudioDockTheme() ntimgui.Theme {
	panelBG := ntimgui.RGB(15, 23, 42)  // #0F172A
	widgetBG := ntimgui.RGB(30, 41, 59) // #1E293B
	hoverBG := ntimgui.RGB(51, 65, 85)  // #334155
	activeBG := ntimgui.RGB(3, 105, 161)
	inputBG := ntimgui.RGB(11, 15, 25)

	return ntimgui.Theme{
		Text: ntimgui.WidgetStyle{
			FG: ntimgui.RGB(226, 232, 240),
			BG: panelBG,
		},
		Muted: ntimgui.WidgetStyle{
			FG:  ntimgui.RGB(148, 163, 184),
			BG:  panelBG,
			Dim: true,
		},
		Normal: ntimgui.WidgetStyle{
			FG:     ntimgui.RGB(226, 232, 240),
			BG:     widgetBG,
			Border: ntimgui.RGB(71, 85, 105),
			Accent: ntimgui.RGB(56, 189, 248),
		},
		Hover: ntimgui.WidgetStyle{
			FG:     ntimgui.RGB(248, 250, 252),
			BG:     hoverBG,
			Border: ntimgui.RGB(56, 189, 248),
			Accent: ntimgui.RGB(125, 211, 252),
			Bold:   true,
		},
		Active: ntimgui.WidgetStyle{
			FG:     ntimgui.RGB(255, 255, 255),
			BG:     activeBG,
			Border: ntimgui.RGB(125, 211, 252),
			Accent: ntimgui.RGB(56, 189, 248),
			Bold:   true,
		},
		Focus: ntimgui.WidgetStyle{
			FG:     ntimgui.RGB(248, 250, 252),
			BG:     hoverBG,
			Border: ntimgui.RGB(245, 158, 11),
			Accent: ntimgui.RGB(56, 189, 248),
		},
		Panel: ntimgui.WidgetStyle{
			FG:     ntimgui.RGB(226, 232, 240),
			BG:     panelBG,
			Border: ntimgui.RGB(51, 65, 85),
			Accent: ntimgui.RGB(56, 189, 248),
		},
		PanelTitle: ntimgui.WidgetStyle{
			FG:   ntimgui.RGB(56, 189, 248),
			BG:   ntimgui.RGB(17, 24, 39),
			Bold: true,
		},
		Input: ntimgui.WidgetStyle{
			FG:     ntimgui.RGB(241, 245, 249),
			BG:     inputBG,
			Border: ntimgui.RGB(71, 85, 105),
			Accent: ntimgui.RGB(56, 189, 248),
		},
		InputFocus: ntimgui.WidgetStyle{
			FG:     ntimgui.RGB(255, 255, 255),
			BG:     ntimgui.RGB(15, 23, 42),
			Border: ntimgui.RGB(56, 189, 248),
			Accent: ntimgui.RGB(125, 211, 252),
			Bold:   true,
		},
		Tooltip: ntimgui.WidgetStyle{
			FG:     ntimgui.RGB(248, 250, 252),
			BG:     ntimgui.RGB(30, 41, 59),
			Border: ntimgui.RGB(56, 189, 248),
		},
		Border:         ntimgui.BorderRounded,
		PanelBorder:    ntimgui.BorderRounded,
		CompactButtons: true,
	}
}

func (m *Model) initParamsDock(cols, rows int) {
	w := max(16, cols)
	h := max(6, rows)
	m.dockUI = ntimgui.New(
		ntimgui.WithScreenSize(w, h),
		ntimgui.WithTheme(newStudioDockTheme()),
	)
	m.dockGlyph = ntimgui.NewGlyphBackend(w, h)
	m.dockTextDrafts = make(map[string]string)
	m.dockDirty = true
}

// ParamsDockVisible reports whether Studio's ntimgui Parameter & Tap Dock is visible.
func (m *Model) ParamsDockVisible() bool {
	return m.showParamsDock
}

// ToggleParamsDock shows or hides Studio's right-pane ntimgui Parameter & Tap Dock.
func (m *Model) ToggleParamsDock() tea.Cmd {
	m.showParamsDock = !m.showParamsDock
	if !m.showParamsDock {
		m.blurParamsDock()
	}
	m.dockDirty = true
	if m.showParamsDock {
		m.statusBanner = "Parameter & Tap dock opened"
	} else {
		m.statusBanner = "Parameter & Tap dock hidden"
	}
	return m.applyPaneGeometry()
}

// PinnedParamNode returns the node ID currently pinned in Studio's Parameter Dock (if any).
func (m *Model) PinnedParamNode() string {
	if m.pinnedParamNode != "" && m.editor != nil {
		if _, ok := m.editor.Spec().Nodes[m.pinnedParamNode]; !ok {
			m.pinnedParamNode = ""
		}
	}
	return m.pinnedParamNode
}

// SetPinnedParamNode pins Studio's Parameter Dock to nodeID (or unpins when nodeID == "").
func (m *Model) SetPinnedParamNode(nodeID string) {
	if nodeID != "" && m.editor != nil {
		if _, ok := m.editor.Spec().Nodes[nodeID]; !ok {
			return
		}
	}
	m.pinnedParamNode = nodeID
	m.dockDirty = true
	if nodeID == "" {
		m.statusBanner = "Unpinned Parameter Dock (following canvas selection)"
	} else {
		m.statusBanner = fmt.Sprintf("Pinned Parameter Dock to %q", nodeID)
	}
}

// TogglePinParamNode toggles pinning Studio's Parameter Dock on the current target node.
func (m *Model) TogglePinParamNode() {
	if m.PinnedParamNode() != "" {
		m.SetPinnedParamNode("")
		return
	}
	if id := m.editor.Selection().PrimaryNode(); id != "" {
		m.SetPinnedParamNode(id)
	} else {
		m.statusBanner = "Select a node on canvas to pin in Parameter Dock"
	}
}

// FollowSelectionTap reports whether Studio automatically taps the selected upstream node into the Viewer.
func (m *Model) FollowSelectionTap() bool {
	return m.followSelectionTap
}

// ToggleFollowSelectionTap toggles automatic Follow-Selection Viewer tapping.
func (m *Model) ToggleFollowSelectionTap() tea.Cmd {
	m.followSelectionTap = !m.followSelectionTap
	m.dockDirty = true
	if m.followSelectionTap {
		m.statusBanner = "Follow-Selection Tap ON: clicking upstream nodes routes outlet to Viewer"
	} else {
		m.statusBanner = "Follow-Selection Tap OFF"
	}
	m.syncEngineTap()
	return m.refreshViewerSurface()
}

// ABCompare reports whether split-screen A/B wipe comparison is active between an intermediate tap and the final surface.
func (m *Model) ABCompare() bool {
	return m.abCompare
}

// ToggleABCompare toggles split-screen A/B wipe comparison in the Viewer.
func (m *Model) ToggleABCompare() tea.Cmd {
	m.abCompare = !m.abCompare
	m.dockDirty = true
	if m.abCompare {
		m.statusBanner = "A/B Split Compare ON (left = intermediate tap, right = final surface)"
	} else {
		m.statusBanner = "A/B Split Compare OFF"
	}
	return m.refreshViewerSurface()
}

func (m *Model) paramDockNodeID() string {
	if pinned := m.PinnedParamNode(); pinned != "" {
		return pinned
	}
	if m.editor == nil {
		return ""
	}
	return m.editor.Selection().PrimaryNode()
}

func (m *Model) activeViewerTapNode() string {
	return m.activeViewerTapNodeWithSpec(nil)
}

func (m *Model) activeViewerTapNodeWithSpec(spec *nodegraph.Spec) string {
	if m.editor == nil || m.editor.Depth() > 0 {
		return ""
	}
	if spec == nil {
		spec = m.editor.RootSpec()
	}
	if explicit := m.editor.ViewerNode(); explicit != "" {
		if _, ok := spec.Nodes[explicit]; ok {
			return explicit
		}
	}
	if m.followSelectionTap {
		selID := m.editor.Selection().PrimaryNode()
		if nspec, ok := spec.Nodes[selID]; ok && nspec.Type.Namespace != nodegraph.NamespaceSurface {
			if def, found := m.catalog.SharedRegistry().Lookup(nspec.Type); found && len(def.Outlets) > 0 {
				return selID
			}
		}
	}
	return ""
}

func (m *Model) rightPaneLayout(bodyH int) (headerRows, contentRows, dockRows int) {
	solved := m.ShellLayout()
	vwRect, vwVis := solved.OuterRect(m.shell.viewerID)
	if !vwVis || vwRect.Empty() || bodyH <= 0 {
		return 0, 0, 0
	}
	if bodyH == vwRect.Height {
		hdrRect, _ := solved.OuterRect(m.shell.viewerHeaderID)
		cntRect, _ := solved.OuterRect(m.shell.viewerContentID)
		dkRect, _ := solved.OuterRect(m.shell.viewerDockID)
		return hdrRect.Height, cntRect.Height, dkRect.Height
	}
	headerRows = 1
	if m.showParamsDock {
		minContent := min(3, max(1, bodyH-headerRows))
		dockRows = min(15, max(8, (bodyH*2)/5))
		contentRows = max(minContent, bodyH-headerRows-dockRows)
		dockRows = max(0, bodyH-headerRows-contentRows)
		return headerRows, contentRows, dockRows
	}
	minContent := min(2, max(1, bodyH-headerRows))
	dockRows = min(7, max(4, bodyH/4))
	contentRows = max(minContent, bodyH-headerRows-dockRows)
	dockRows = max(0, bodyH-headerRows-contentRows)
	return headerRows, contentRows, dockRows
}

func (m *Model) dockScreenBounds() (x, y, w, h int, visible bool) {
	if !m.showParamsDock {
		return 0, 0, 0, 0, false
	}
	dkRect, ok := m.ShellLayout().OuterRect(m.shell.viewerDockID)
	if !ok || dkRect.Empty() {
		return 0, 0, 0, 0, false
	}
	return dkRect.X, dkRect.Y, dkRect.Width, dkRect.Height, true
}

func (m *Model) syncDockGeometry() (w, h int, visible bool) {
	dx, dy, dw, dh, ok := m.dockScreenBounds()
	if !ok || m.dockUI == nil || m.dockGlyph == nil {
		m.blurParamsDock()
		return 0, 0, false
	}
	m.dockUI.Input.OffsetX = dx
	m.dockUI.Input.OffsetY = dy
	curW, curH := m.dockUI.ScreenSize()
	if curW != dw || curH != dh {
		m.dockUI.SetScreenSize(dw, dh)
		m.dockGlyph.Resize(dw, dh)
		m.dockDirty = true
	}
	return dw, dh, true
}

// WantCaptureKeyboard reports whether either the Graph Editor or the ntimgui
// Parameter Dock currently captures text keyboard input.
func (m *Model) WantCaptureKeyboard() bool {
	return (m.editor != nil && m.editor.WantCaptureKeyboard()) || m.dockWantKeyboard()
}

func (m *Model) dockWantKeyboard() bool {
	_, _, _, _, ok := m.dockScreenBounds()
	return ok && m.dockUI != nil && m.dockUI.WantCaptureKeyboard()
}

func (m *Model) blurParamsDock() {
	if m.dockUI == nil {
		return
	}
	hadState := m.dockUI.Focus != 0 || m.dockUI.Active != 0 || m.dockUI.WantCaptureKeyboard() || m.dockUI.Input.MouseDown
	m.dockUI.ClearFocus()
	m.dockUI.Active = 0
	m.dockUI.Input.MouseDown = false
	m.dockUI.Input.ResetFrame()
	if m.dockUI.WantCaptureKeyboard() {
		// Clear ctx.editingText synchronously so WantCaptureKeyboard() is false immediately.
		m.dockUI.BeginFrame()
		m.dockUI.EndFrame()
		hadState = true
	}
	m.dockSliderUndoRecorded = false
	if hadState {
		m.dockDirty = true
		m.cachedDockView = ""
	}
}

func (m *Model) stepParamsDock() tea.Cmd {
	dw, dh, ok := m.syncDockGeometry()
	if !ok {
		return nil
	}
	var cmds []tea.Cmd

	m.dockDirty = false
	for range 8 {
		m.dockUI.BeginFrame()
		cmds = append(cmds, m.buildParamsDockWidgets(true)...)
		m.dockUI.EndFrame()

		if m.dockUI.Active == 0 {
			m.dockSliderUndoRecorded = false
		}
		if !m.dockUI.HasPendingInput() {
			break
		}
	}
	if m.dockDirty {
		m.cachedDockView = ""
	} else {
		rendered := m.dockGlyph.RenderToString(m.dockUI.DrawList)
		m.cachedDockView = normalizeBlockLines(rendered, dw, dh)
		m.cachedDockCols = dw
		m.cachedDockRows = dh
	}
	return tea.Batch(cmds...)
}

func (m *Model) renderParamsDock(cols, rows int) string {
	if cols <= 0 || rows <= 0 {
		return ""
	}
	if m.dockUI == nil || m.dockGlyph == nil {
		m.initParamsDock(cols, rows)
	}
	curW, curH := m.dockUI.ScreenSize()
	if curW != cols || curH != rows {
		m.dockUI.SetScreenSize(cols, rows)
		m.dockGlyph.Resize(cols, rows)
		m.dockDirty = true
	}
	if !m.dockDirty && m.cachedDockView != "" && m.cachedDockCols == cols && m.cachedDockRows == rows {
		return m.cachedDockView
	}
	// Pure visual rebuild: clear one-shot input flags and forbid state/engine mutations inside View().
	m.dockUI.Input.ResetFrame()
	m.dockUI.BeginFrame()
	_ = m.buildParamsDockWidgets(false)
	m.dockUI.EndFrame()
	m.dockDirty = false

	rendered := m.dockGlyph.RenderToString(m.dockUI.DrawList)
	m.cachedDockView = normalizeBlockLines(rendered, cols, rows)
	m.cachedDockCols = cols
	m.cachedDockRows = rows
	return m.cachedDockView
}

func (m *Model) buildParamsDockWidgets(allowMutations bool) []tea.Cmd {
	ctx := m.dockUI
	var cmds []tea.Cmd
	w, h := ctx.ScreenSize()
	if w < 10 || h < 4 {
		return nil
	}

	targetID := m.paramDockNodeID()
	selID := ""
	if m.editor != nil {
		selID = m.editor.Selection().PrimaryNode()
	}
	tapCandidate := selID
	if tapCandidate == "" {
		tapCandidate = targetID
	}
	activeTap := m.activeViewerTapNode()

	panelTitle := "INSPECTOR & TAP DOCK###studio_dock"
	if m.PinnedParamNode() != "" {
		panelTitle = fmt.Sprintf("INSPECTOR [PINNED: %s]###studio_dock", m.PinnedParamNode())
	}

	if ctx.BeginPanel(
		panelTitle,
		ntimgui.NewRect(0, 0, w, h),
		ntimgui.WithDraggable(false),
		ntimgui.WithCollapsible(false),
		ntimgui.WithScrollable(true),
		ntimgui.WithPanelPadding(1, 1),
		ntimgui.WithPanelSpacing(0),
	) {
		// 1. Quick Action Toolbar
		ctx.BeginHorizontal()
		pinLabel := "Pin###btn_pin"
		if m.PinnedParamNode() != "" {
			pinLabel = "Pinned###btn_pin"
		}
		if ctx.Button(pinLabel) && allowMutations {
			m.TogglePinParamNode()
		}

		tapLabel := "Tap###btn_tap"
		if activeTap != "" && activeTap == tapCandidate {
			tapLabel = "Tapped###btn_tap"
		}
		if ctx.Button(tapLabel) && allowMutations {
			if tapCandidate != "" && m.editor != nil {
				cmds = append(cmds, m.editor.ToggleViewerNode(tapCandidate), m.refreshViewerSurface())
			} else {
				m.statusBanner = "Select an upstream node to tap into Viewer"
				m.dockDirty = true
			}
		}

		abLabel := "A/B###btn_ab"
		if m.abCompare {
			abLabel = "A/B:ON###btn_ab"
		}
		if ctx.Button(abLabel) && allowMutations {
			cmds = append(cmds, m.ToggleABCompare())
		}

		if ctx.Button("Reset###btn_reset") && allowMutations {
			if cmd := m.resetNodeParams(targetID); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		ctx.EndHorizontal()

		// 2. Collapsible Parameter Controls
		spec := m.editor.Spec()
		nspec, hasNode := spec.Nodes[targetID]
		paramHdr := "Parameters###params_hdr"
		if hasNode {
			paramHdr = fmt.Sprintf("Parameters · %s (%s)###params_hdr", targetID, nspec.Type)
		}
		if ctx.CollapsingHeader(paramHdr, true) {
			if !hasNode {
				ctx.LabelMuted("Select a node on canvas to edit parameters.")
			} else {
				def, hasDef := m.catalog.SharedRegistry().Lookup(nspec.Type)
				if !hasDef || len(def.Params) == 0 {
					ctx.LabelMuted("No configurable parameters on this node.")
				} else {
					ctx.PushID(targetID)
					for _, pdef := range def.Params {
						if cmd := m.renderDockParamWidget(ctx, targetID, nspec, pdef, allowMutations); cmd != nil {
							cmds = append(cmds, cmd)
						}
					}
					ctx.PopID()
				}
			}
		}

		// 3. Collapsible Tap & Runtime Telemetry
		if ctx.CollapsingHeader("Tap & Runtime Telemetry###tap_hdr", true) {
			viewerDesc := "Live Surface"
			if activeTap != "" {
				if m.abCompare {
					viewerDesc = fmt.Sprintf("A/B %s | Surface", activeTap)
				} else if m.followSelectionTap && m.editor.ViewerNode() == "" {
					viewerDesc = fmt.Sprintf("Follow -> %s", activeTap)
				} else {
					viewerDesc = fmt.Sprintf("Tap -> %s", activeTap)
				}
			} else if m.followSelectionTap {
				viewerDesc = "Follow (Surface)"
			}
			ctx.KeyValue("Viewer", viewerDesc)

			if activeTap != "" {
				if ev, ok := m.lastTapEvents[activeTap]; ok {
					ctx.KeyValue("Outlet", fmt.Sprintf("%s.%s #%d", ev.NodeID, ev.Outlet, ev.Seq))
					if ev.Summary != "" {
						ctx.LabelMuted(ev.Summary)
					}
					if samples := m.tapSparklines[activeTap]; len(samples) >= 2 {
						ctx.PlotLines("Signal###tap_spark", samples, max(12, ctx.AvailableWidth()), 2, ev.Summary)
					}
				} else {
					ctx.LabelMuted("Waiting for outlet emission (press [b] to trigger)...")
				}
			}

			if m.engine != nil {
				gs := m.engine.GPUStats()
				if gs.PreviewReads > 0 || gs.ComputePasses > 0 || gs.Uploads > 0 {
					ctx.KeyValue("GPU", fmt.Sprintf("pass:%d dl:%d tap:%d",
						gs.ComputePasses, gs.Downloads, gs.PreviewReads))
				}
			}
			if m.statusBanner != "" {
				ctx.LabelMuted("⟳ " + m.statusBanner)
			}
			if n := len(m.diagHistory); n > 0 {
				ctx.LabelMuted("diag: " + m.diagHistory[n-1])
			}
		}
	}
	ctx.EndPanel()
	return cmds
}

func (m *Model) renderDockParamWidget(
	ctx *ntimgui.Context,
	nodeID string,
	nspec nodegraph.NodeSpec,
	pdef nodegraph.ParamDef,
	allowMutations bool,
) tea.Cmd {
	rawVal, hasExplicit := nspec.Params[pdef.Name]
	if !hasExplicit {
		rawVal = pdef.Default
	}

	if len(pdef.Enum) > 0 {
		curStr := ""
		if rawVal != nil {
			curStr = fmt.Sprintf("%v", rawVal)
		}
		idx := max(0, slices.Index(pdef.Enum, curStr))
		if ctx.Combo(pdef.Name, &idx, pdef.Enum) && allowMutations && idx >= 0 && idx < len(pdef.Enum) {
			cmd, _ := m.editor.ApplyEdits(nodegraph.SetParam(nodeID, pdef.Name, pdef.Enum[idx]))
			return cmd
		}
		return nil
	}

	switch pdef.Type {
	case nodegraph.ParamBool:
		bVal, _ := rawVal.(bool)
		if ctx.Toggle(pdef.Name, &bVal) && allowMutations {
			cmd, _ := m.editor.ApplyEdits(nodegraph.SetParam(nodeID, pdef.Name, bVal))
			return cmd
		}
		return nil

	case nodegraph.ParamNumber:
		curVal := dockAnyToFloat(rawVal)
		fVal := curVal
		lo, hi := editor.ResolveNumericSpan(pdef, fVal, false)
		if ctx.SliderFloat(pdef.Name, &fVal, lo, hi, "%.2f") && allowMutations {
			fVal = math.Round(fVal*1000) / 1000
			if math.Abs(fVal-math.Round(curVal*1000)/1000) < 1e-9 {
				return nil
			}
			recordUndo := !m.dockSliderUndoRecorded
			if ctx.IsItemActive() {
				m.dockSliderUndoRecorded = true
			}
			cmd, _ := m.editor.ApplyEditsWithUndo(recordUndo, nodegraph.SetParam(nodeID, pdef.Name, fVal))
			return cmd
		}
		return nil

	case nodegraph.ParamInt:
		curVal := int(dockAnyToInt(rawVal))
		iVal := curVal
		lo, hi := editor.ResolveNumericSpan(pdef, float64(iVal), true)
		if ctx.SliderInt(pdef.Name, &iVal, int(math.Round(lo)), int(math.Round(hi))) && allowMutations {
			if iVal == curVal {
				return nil
			}
			recordUndo := !m.dockSliderUndoRecorded
			if ctx.IsItemActive() {
				m.dockSliderUndoRecorded = true
			}
			cmd, _ := m.editor.ApplyEditsWithUndo(recordUndo, nodegraph.SetParam(nodeID, pdef.Name, int64(iVal)))
			return cmd
		}
		return nil

	default:
		draftKey := nodeID + "\x00" + pdef.Name
		canonicalStr := formatDockParamText(rawVal)
		draft, hasDraft := m.dockTextDrafts[draftKey]
		if !hasDraft {
			draft = canonicalStr
		}
		labelCols := runewidth.StringWidth(pdef.Name)
		fieldW := max(8, ctx.AvailableWidth()-labelCols-2)
		if !allowMutations {
			draftCopy := draft
			_ = ctx.TextInput(pdef.Name, &draftCopy, fieldW)
			return nil
		}
		changed := ctx.TextInput(pdef.Name, &draft, fieldW)
		focused := ctx.IsItemFocused()
		if !focused && !changed {
			delete(m.dockTextDrafts, draftKey)
			return nil
		}
		m.dockTextDrafts[draftKey] = draft
		if changed {
			parsed, del, err := editor.ParseParamInput(pdef, draft)
			if err != nil {
				m.statusBanner = fmt.Sprintf("%s.%s: %v", nodeID, pdef.Name, err)
				m.dockDirty = true
				return nil
			}
			var op nodegraph.EditOp
			if del {
				op = nodegraph.DeleteParam(nodeID, pdef.Name)
			} else {
				op = nodegraph.SetParam(nodeID, pdef.Name, parsed)
			}
			cmd, applyErr := m.editor.ApplyEdits(op)
			if applyErr == nil && !focused {
				delete(m.dockTextDrafts, draftKey)
			}
			return cmd
		}
		return nil
	}
}

func (m *Model) resetNodeParams(nodeID string) tea.Cmd {
	if nodeID == "" || m.editor == nil {
		return nil
	}
	spec := m.editor.Spec()
	nspec, ok := spec.Nodes[nodeID]
	if !ok {
		return nil
	}
	def, hasDef := m.catalog.SharedRegistry().Lookup(nspec.Type)
	if !hasDef || len(nspec.Params) == 0 {
		m.statusBanner = fmt.Sprintf("No overridden parameters on %q", nodeID)
		return nil
	}

	defByName := make(map[string]nodegraph.ParamDef, len(def.Params))
	for _, p := range def.Params {
		defByName[p.Name] = p
	}
	keys := make([]string, 0, len(nspec.Params))
	for k := range nspec.Params {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var ops []nodegraph.EditOp
	for _, k := range keys {
		pdef, known := defByName[k]
		if known && pdef.Required {
			if pdef.Default != nil {
				ops = append(ops, nodegraph.SetParam(nodeID, k, pdef.Default))
			}
			continue
		}
		ops = append(ops, nodegraph.DeleteParam(nodeID, k))
		delete(m.dockTextDrafts, nodeID+"\x00"+k)
	}
	if len(ops) == 0 {
		m.statusBanner = fmt.Sprintf("Parameters on %q already at defaults", nodeID)
		return nil
	}
	cmd, err := m.editor.ApplyEdits(ops...)
	if err == nil {
		m.statusBanner = fmt.Sprintf("Reset %d parameter(s) on %q to defaults", len(ops), nodeID)
	}
	return cmd
}

func dockAnyToFloat(raw any) float64 {
	switch v := raw.(type) {
	case float64:
		return v
	case int64:
		return float64(v)
	case int:
		return float64(v)
	case string:
		f, _ := strconv.ParseFloat(v, 64)
		return f
	default:
		return 0
	}
}

func dockAnyToInt(raw any) int64 {
	switch v := raw.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(math.Round(v))
	case string:
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	default:
		return 0
	}
}

func formatDockParamText(raw any) string {
	if raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, elem := range v {
			parts = append(parts, fmt.Sprintf("%v", elem))
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		b, _ := json.Marshal(v)
		return string(b)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func normalizeBlockLines(rendered string, cols, rows int) string {
	rawLines := strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
	padStyle := lipgloss.NewStyle().
		Width(cols).
		MaxWidth(cols).
		Background(lipgloss.Color("#0F172A"))
	out := make([]string, rows)
	for i := range rows {
		if i < len(rawLines) && rawLines[i] != "" {
			line := rawLines[i]
			if ansi.StringWidth(line) > cols {
				line = ansi.Truncate(line, cols, "") + "\x1b[0m"
			}
			out[i] = line
		} else {
			out[i] = padStyle.Render("")
		}
	}
	return strings.Join(out, "\n")
}

// composeABFrame composites a split-screen wipe comparison with tapImg on the
// left half ("A: intermediate tap") and surfImg on the right half ("B: final
// surface"), separated by a crisp 2px cyan divider.
func composeABFrame(tapImg, surfImg *image.RGBA) *image.RGBA {
	switch {
	case tapImg == nil:
		return surfImg
	case surfImg == nil:
		return tapImg
	}
	tb := tapImg.Bounds()
	sb := surfImg.Bounds()
	if tb.Empty() {
		return surfImg
	}
	if sb.Empty() {
		return tapImg
	}
	outW := max(16, max(tb.Dx(), sb.Dx()))
	outH := max(16, max(tb.Dy(), sb.Dy()))
	out := image.NewRGBA(image.Rect(0, 0, outW, outH))
	splitX := outW / 2

	tapW, tapH := tb.Dx(), tb.Dy()
	surfW, surfH := sb.Dx(), sb.Dy()

	for y := range outH {
		ty := tb.Min.Y + (y*tapH)/outH
		sy := sb.Min.Y + (y*surfH)/outH
		dstRow := y * out.Stride
		for x := range outW {
			if x == splitX-1 || x == splitX {
				di := dstRow + x*4
				out.Pix[di+0] = 56
				out.Pix[di+1] = 189
				out.Pix[di+2] = 248
				out.Pix[di+3] = 255
				continue
			}
			if x < splitX {
				tx := tb.Min.X + (x*tapW)/outW
				si := (ty-tb.Min.Y)*tapImg.Stride + (tx-tb.Min.X)*4
				di := dstRow + x*4
				copy(out.Pix[di:di+4], tapImg.Pix[si:si+4])
			} else {
				sx := sb.Min.X + (x*surfW)/outW
				si := (sy-sb.Min.Y)*surfImg.Stride + (sx-sb.Min.X)*4
				di := dstRow + x*4
				copy(out.Pix[di:di+4], surfImg.Pix[si:si+4])
			}
		}
	}

	// Subtle top-left amber badge pip (A = Tap) and top-right cyan badge pip (B = Surface).
	pipH := min(6, max(2, outH/18))
	pipW := min(14, max(4, outW/14))
	fillRGBARect(out, 2, 2, pipW, pipH, color.RGBA{R: 245, G: 158, B: 11, A: 255})
	fillRGBARect(out, max(splitX+2, outW-pipW-2), 2, pipW, pipH, color.RGBA{R: 56, G: 189, B: 248, A: 255})
	return out
}

func fillRGBARect(dst *image.RGBA, x0, y0, w, h int, c color.RGBA) {
	b := dst.Bounds()
	x1 := min(b.Max.X, x0+w)
	y1 := min(b.Max.Y, y0+h)
	x0 = max(b.Min.X, x0)
	y0 = max(b.Min.Y, y0)
	for y := y0; y < y1; y++ {
		row := (y - b.Min.Y) * dst.Stride
		for x := x0; x < x1; x++ {
			i := row + (x-b.Min.X)*4
			dst.Pix[i+0] = c.R
			dst.Pix[i+1] = c.G
			dst.Pix[i+2] = c.B
			dst.Pix[i+3] = c.A
		}
	}
}
