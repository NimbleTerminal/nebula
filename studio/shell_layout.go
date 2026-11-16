// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package studio

import (
	_ "embed"
	"fmt"

	"nimbleterminal.dev/ntlayout"
	"nimbleterminal.dev/ntlayout/spec"
	"nimbleterminal.dev/ntlayout/term"
)

//go:embed shell.ntlayout.json
var studioShellSpecJSON []byte

type shellSolveKey struct {
	cols            int
	rows            int
	layout          LayoutMode
	customRightCols int
	showParamsDock  bool
}

type studioShell struct {
	tree            *ntlayout.ArenaTree
	root            ntlayout.NodeID
	topbarID        ntlayout.NodeID
	workspaceID     ntlayout.NodeID
	editorID        ntlayout.NodeID
	splitterID      ntlayout.NodeID
	viewerID        ntlayout.NodeID
	viewerHeaderID  ntlayout.NodeID
	viewerContentID ntlayout.NodeID
	viewerDockID    ntlayout.NodeID

	splitWorkspaceCols ntlayout.GridTemplate
	fullWorkspaceCols  ntlayout.GridTemplate
	viewerBreakpoints  []ntlayout.Breakpoint

	hasCached bool
	lastKey   shellSolveKey
	solved    term.Solved
}

func newStudioShell() (*studioShell, error) {
	doc, err := spec.ParseJSON(studioShellSpecJSON)
	if err != nil {
		return nil, fmt.Errorf("studio shell spec parse: %w", err)
	}
	tree, root, _, err := spec.BuildTree(doc)
	if err != nil {
		return nil, fmt.Errorf("studio shell build tree: %w", err)
	}
	if err := term.ValidateAndScaleTree(tree, root, term.DefaultUnitPolicy()); err != nil {
		return nil, fmt.Errorf("studio shell validate units: %w", err)
	}

	fullCols, err := ntlayout.ParseGridTemplate("1fr", nil)
	if err != nil {
		return nil, err
	}

	sh := &studioShell{
		tree:              tree,
		root:              root,
		fullWorkspaceCols: fullCols,
	}
	for i := range tree.Len() {
		id := ntlayout.NodeID(i)
		switch tree.Meta(id).ID {
		case "topbar":
			sh.topbarID = id
		case "workspace":
			sh.workspaceID = id
			sh.splitWorkspaceCols = tree.BaseStyle(id).GridTemplateColumns
		case "editor":
			sh.editorID = id
		case "splitter":
			sh.splitterID = id
		case "viewer":
			sh.viewerID = id
			sh.viewerBreakpoints = append([]ntlayout.Breakpoint(nil), tree.Meta(id).Breakpoints...)
		case "viewer-header":
			sh.viewerHeaderID = id
		case "viewer-content":
			sh.viewerContentID = id
		case "viewer-dock":
			sh.viewerDockID = id
		}
	}
	return sh, nil
}

func (sh *studioShell) solve(cols, rows int, mode LayoutMode, customRightCols int, showParamsDock bool) term.Solved {
	effCols := max(1, cols)
	effRows := max(4, rows)
	key := shellSolveKey{
		cols:            effCols,
		rows:            effRows,
		layout:          mode,
		customRightCols: customRightCols,
		showParamsDock:  showParamsDock,
	}
	if sh.hasCached && sh.lastKey == key {
		return sh.solved
	}

	rightCols := max(32, min(58, (effCols*2)/5))
	if customRightCols > 0 && effCols >= 76 {
		rightCols = max(28, min(effCols-44, customRightCols))
	}
	sh.tree.SetVar("$right-pane", fmt.Sprintf("%dch", rightCols))

	bodyH := max(3, effRows-1)
	var minContentRows, dockRows int
	if showParamsDock {
		minContentRows = min(3, max(1, bodyH-1))
		dockRows = min(15, max(8, (bodyH*2)/5))
		contentRows := max(minContentRows, bodyH-1-dockRows)
		dockRows = max(0, bodyH-1-contentRows)
	} else {
		minContentRows = min(2, max(1, bodyH-1))
		dockRows = min(7, max(4, bodyH/4))
		contentRows := max(minContentRows, bodyH-1-dockRows)
		dockRows = max(0, bodyH-1-contentRows)
	}
	sh.tree.SetVar("$min-content-rows", fmt.Sprintf("%drow", minContentRows))
	sh.tree.SetVar("$dock-rows", fmt.Sprintf("%drow", dockRows))

	wsBase := sh.tree.BaseStyle(sh.workspaceID)
	edBase := sh.tree.BaseStyle(sh.editorID)
	spBase := sh.tree.BaseStyle(sh.splitterID)
	vwBase := sh.tree.BaseStyle(sh.viewerID)

	switch mode {
	case LayoutGraphFull:
		wsBase.GridTemplateColumns = sh.fullWorkspaceCols
		edBase.Display = ntlayout.DisplayBlock
		spBase.Display = ntlayout.DisplayNone
		vwBase.Display = ntlayout.DisplayNone
		sh.tree.Meta(sh.viewerID).Breakpoints = sh.viewerBreakpoints

	case LayoutOutputFull:
		wsBase.GridTemplateColumns = sh.fullWorkspaceCols
		edBase.Display = ntlayout.DisplayNone
		spBase.Display = ntlayout.DisplayNone
		vwBase.Display = ntlayout.DisplayFlex
		// Keep viewer visible at all widths when explicitly in LayoutOutputFull.
		sh.tree.Meta(sh.viewerID).Breakpoints = nil

	default: // LayoutSplit
		wsBase.GridTemplateColumns = sh.splitWorkspaceCols
		edBase.Display = ntlayout.DisplayBlock
		spBase.Display = ntlayout.DisplayBlock
		vwBase.Display = ntlayout.DisplayFlex
		sh.tree.Meta(sh.viewerID).Breakpoints = sh.viewerBreakpoints
	}

	sh.tree.SetBaseStyle(sh.workspaceID, wsBase)
	sh.tree.SetBaseStyle(sh.editorID, edBase)
	sh.tree.SetBaseStyle(sh.splitterID, spBase)
	sh.tree.SetBaseStyle(sh.viewerID, vwBase)

	_ = spec.EvaluateBreakpoints(sh.tree, sh.root, ntlayout.NewSize(float32(effCols), float32(effRows)))
	sh.solved = term.Solve(sh.tree, sh.root, effCols, effRows)
	sh.lastKey = key
	sh.hasCached = true
	return sh.solved
}

// ShellLayout returns Studio's current solved ntlayout terminal shell geometry.
func (m *Model) ShellLayout() term.Solved {
	return m.shell.solve(m.cols, m.rows, m.layout, m.customRightCols, m.showParamsDock)
}

// ViewerRect returns the solved outer terminal cell rectangle of Studio's
// right-pane Viewer when visible.
func (m *Model) ViewerRect() (term.CellRect, bool) {
	return m.ShellLayout().OuterRect(m.shell.viewerID)
}
