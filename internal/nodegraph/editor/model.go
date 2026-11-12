// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package editor

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"nimbleterminal.dev/ntpicture"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

const (
	maxUndoHistory     = 128
	inspectorMinCols   = 32
	minCanvasForSplit  = 42
	defaultViewportCol = 96
	defaultViewportRow = 28
)

// CommitFunc is invoked whenever an editor mutation produces a complete,
// validated Spec ready for a host runtime (such as Nebula's live Engine.Reload).
// Returning a non-nil error rejects and rolls back the edit so the editor and
// host never drift out of sync.
type CommitFunc func(next *nodegraph.Spec, diff nodegraph.SpecDiff) error

// EditCommittedMsg is emitted as a tea.Cmd notification whenever the editor
// commits a spec edit.
type EditCommittedMsg struct {
	Spec       *nodegraph.Spec
	Diff       nodegraph.SpecDiff
	LiveSynced bool
}

// Options configures an editor.Model.
type Options struct {
	BackendProfile nodegraph.BackendProfile
	Mode           RenderMode
	Theme          *Theme
	PictureSession *ntpicture.TerminalSession
	Commit         CommitFunc
	Width          int
	Height         int
	ShowInspector  bool
}

type focusArea uint8

const (
	focusCanvas focusArea = iota
	focusPalette
	focusInspector
	focusQuickConnect
	focusHelp
)

type activeDragKind uint8

const (
	dragNone activeDragKind = iota
	dragPan
	dragNodes
	dragGroup
	dragWire
)

type dragState struct {
	kind         activeDragKind
	startWorld   Point
	startScreenX float64
	startScreenY float64
	startPanX    float64
	startPanY    float64
	moved        bool
	nodeOrigins  map[string]Point
	groupID      string
	groupOrigin  Point
	groupSize    Point
	baseSnapshot *nodegraph.Spec
	wire         WireDragPreview
}

// Model is the reusable Bubble Tea v2 ntnodegraph visual editor component.
type Model struct {
	spec          *nodegraph.Spec
	committedSpec *nodegraph.Spec
	registry      *nodegraph.Registry
	profile       nodegraph.BackendProfile
	commitFn      CommitFunc
	theme         Theme
	mode          RenderMode
	cam           Camera
	scene         *Scene

	cols, rows    int
	offsetX       int
	offsetY       int
	showInspector bool
	focus         focusArea
	spaceHeld     bool

	pic            *ntpicture.Picture
	lastCanvasCols int
	lastCanvasRows int
	vectorDirty    bool

	sel  Selection
	drag dragState

	undoStack []*nodegraph.Spec
	redoStack []*nodegraph.Spec

	validationErr error
	lastErr       error
	statusMsg     string

	// Palette state
	paletteQuery  string
	paletteCursor int

	// Inspector state
	inspectorRow   int
	editingField   bool
	fieldBuffer    string
	fieldTargetKey string

	// Quick-connect state
	qcCandidates []quickConnectItem
	qcCursor     int
	qcKindIndex  int
}

type quickConnectItem struct {
	From   nodegraph.PortRef
	To     nodegraph.PortRef
	OutT   nodegraph.DataType
	InT    nodegraph.DataType
	Coerce nodegraph.CoercionKind
}

// New constructs a visual editor Model for spec and reg.
func New(spec *nodegraph.Spec, reg *nodegraph.Registry, opts Options) *Model {
	if spec == nil {
		spec, _ = nodegraph.NewSpec("untitled")
	} else {
		spec = spec.Canonicalize()
	}
	if reg == nil {
		reg = nodegraph.NewRegistry()
	}
	theme := DefaultTheme()
	if opts.Theme != nil {
		theme = *opts.Theme
	}
	cols := opts.Width
	if cols <= 0 {
		cols = defaultViewportCol
	}
	rows := opts.Height
	if rows <= 0 {
		rows = defaultViewportRow
	}

	pic := ntpicture.New(ntpicture.Options{
		Session:  opts.PictureSession,
		AutoMode: true,
		StableID: true,
		Render: ntpicture.Config{
			Fit:        ntpicture.FitContain,
			Background: theme.CanvasBG,
		},
	})

	m := &Model{
		spec:          spec,
		committedSpec: spec.Clone(),
		registry:      reg,
		profile:       opts.BackendProfile,
		commitFn:      opts.Commit,
		theme:         theme,
		mode:          opts.Mode,
		cam:           DefaultCamera(),
		cols:          cols,
		rows:          rows,
		showInspector: opts.ShowInspector,
		pic:           pic,
		vectorDirty:   true,
	}

	// Seed UI coordinates if none of the nodes have explicit coordinates yet.
	if len(m.spec.Nodes) > 0 && allNodesMissingUI(m.spec) {
		if laidOut, err := nodegraph.ApplyEdits(m.spec, AutoLayoutOps(m.spec)...); err == nil {
			m.spec = laidOut
			m.committedSpec = laidOut.Clone()
		}
	}

	if ids := m.spec.SortedNodeIDs(); len(ids) > 0 {
		m.sel = Selection{Nodes: []string{ids[0]}}
	}
	_, m.validationErr = nodegraph.Validate(m.spec, m.registry, m.validateOpts())
	m.rebuildScene()
	m.fitCameraInitial()
	m.syncPictureSize()
	return m
}

func (m *Model) validateOpts() nodegraph.ValidateOptions {
	if m.profile.Name == "" {
		return nodegraph.ValidateOptions{}
	}
	p := m.profile
	return nodegraph.ValidateOptions{Backend: &p}
}

func allNodesMissingUI(spec *nodegraph.Spec) bool {
	for _, n := range spec.Nodes {
		if n.UI != nil {
			return false
		}
	}
	return true
}

// Init initializes terminal capability & cell-pixel probing for Vector mode.
func (m *Model) Init() tea.Cmd {
	var cmds []tea.Cmd
	if m.pic != nil {
		cmds = append(cmds, m.pic.Init())
	}
	if m.mode == RenderVector {
		cmds = append(cmds, m.refreshVectorPicture())
	}
	return tea.Batch(cmds...)
}

// Close releases any terminal image placements owned by the editor.
func (m *Model) Close() tea.Cmd {
	if m.pic == nil {
		return nil
	}
	return m.pic.Close()
}

// Spec returns a defensive copy of the current editor Spec (including draft edits).
func (m *Model) Spec() *nodegraph.Spec {
	return m.spec.Clone()
}

// CommittedSpec returns a defensive copy of the most recent Spec that passed
// full graph validation and host CommitFunc synchronization.
func (m *Model) CommittedSpec() *nodegraph.Spec {
	return m.committedSpec.Clone()
}

// LiveSynced reports whether the current canvas Spec has zero pending required
// inlets/params and matches CommittedSpec.
func (m *Model) LiveSynced() bool {
	return m.validationErr == nil
}

// ValidationError returns any current draft validation diagnostic (such as an
// unconnected required inlet on a newly added node).
func (m *Model) ValidationError() error {
	return m.validationErr
}

// LastError returns the most recent rejected edit or host commit error.
func (m *Model) LastError() error {
	return m.lastErr
}

// StatusMessage returns the latest human-readable status message.
func (m *Model) StatusMessage() string {
	return m.statusMsg
}

// Mode returns the active canvas RenderMode (RenderVector or RenderGrid).
func (m *Model) Mode() RenderMode {
	return m.mode
}

// Picture returns the underlying ntpicture.Picture used in RenderVector mode.
func (m *Model) Picture() *ntpicture.Picture {
	return m.pic
}

// Camera returns the current viewport Camera.
func (m *Model) Camera() Camera {
	return m.cam
}

// Scene returns the latest computed layout Scene.
func (m *Model) Scene() *Scene {
	return m.scene
}

// Selection returns a copy of the active Selection.
func (m *Model) Selection() Selection {
	out := Selection{
		Nodes: append([]string(nil), m.sel.Nodes...),
		Group: m.sel.Group,
	}
	if m.sel.Edge != nil {
		cp := *m.sel.Edge
		out.Edge = &cp
	}
	return out
}

// SetScreenOffset informs the editor of its top-left (col, row) origin inside a
// larger parent layout so mouse hit-testing aligns accurately.
func (m *Model) SetScreenOffset(col, row int) {
	m.offsetX = col
	m.offsetY = row
}

// SetSize resizes the editor viewport in terminal cells.
func (m *Model) SetSize(cols, rows int) tea.Cmd {
	cols = max(20, cols)
	rows = max(8, rows)
	if cols == m.cols && rows == m.rows {
		return nil
	}
	m.cols = cols
	m.rows = rows
	m.vectorDirty = true
	cmd := m.syncPictureSize()
	if m.mode == RenderVector {
		return tea.Batch(cmd, m.refreshVectorPicture())
	}
	return cmd
}

// SetMode switches between RenderVector and RenderGrid.
func (m *Model) SetMode(mode RenderMode) tea.Cmd {
	if m.mode == mode {
		return nil
	}
	m.mode = mode
	m.statusMsg = fmt.Sprintf("Canvas mode: %s", mode)
	if mode == RenderVector {
		m.vectorDirty = true
		return tea.Batch(m.syncPictureSize(), m.refreshVectorPicture())
	}
	if m.pic != nil {
		return m.pic.SetVisible(false)
	}
	return nil
}

// ToggleMode toggles between RenderVector and RenderGrid.
func (m *Model) ToggleMode() tea.Cmd {
	if m.mode == RenderVector {
		return m.SetMode(RenderGrid)
	}
	return m.SetMode(RenderVector)
}

// ToggleKittyMode toggles ntpicture between Kitty graphics and half-block glyph
// rendering while in RenderVector mode.
func (m *Model) ToggleKittyMode() tea.Cmd {
	if m.pic == nil || m.mode != RenderVector {
		return nil
	}
	cmd := m.pic.ToggleMode()
	m.vectorDirty = true
	m.statusMsg = fmt.Sprintf("Vector backend: %v", m.pic.Mode())
	return tea.Batch(cmd, m.refreshVectorPicture())
}

// SetSpec replaces the editor's spec externally (e.g., on disk reload).
func (m *Model) SetSpec(next *nodegraph.Spec) tea.Cmd {
	if next == nil {
		return nil
	}
	m.spec = next.Canonicalize()
	_, m.validationErr = nodegraph.Validate(m.spec, m.registry, m.validateOpts())
	if m.validationErr == nil {
		m.committedSpec = m.spec.Clone()
	}
	m.sanitizeSelection()
	m.rebuildScene()
	m.vectorDirty = true
	if m.mode == RenderVector {
		return m.refreshVectorPicture()
	}
	return nil
}

// SelectNode selects nodeID on the canvas.
func (m *Model) SelectNode(nodeID string) {
	if _, ok := m.spec.Nodes[nodeID]; !ok {
		return
	}
	m.sel = Selection{Nodes: []string{nodeID}}
	m.inspectorRow = 0
	m.editingField = false
	m.rebuildScene()
	m.vectorDirty = true
}

// SelectEdge selects edge on the canvas.
func (m *Model) SelectEdge(edge nodegraph.EdgeSpec) {
	for _, existing := range m.spec.Edges {
		if existing == edge {
			cp := existing
			m.sel = Selection{Edge: &cp}
			m.inspectorRow = 0
			m.editingField = false
			m.rebuildScene()
			m.vectorDirty = true
			return
		}
	}
}

// SelectGroup selects groupID on the canvas.
func (m *Model) SelectGroup(groupID string) {
	if _, ok := m.spec.Groups[groupID]; !ok {
		return
	}
	m.sel = Selection{Group: groupID}
	m.inspectorRow = 0
	m.editingField = false
	m.rebuildScene()
	m.vectorDirty = true
}

// ApplyEdits applies declarative EditOps to the current editor spec, enforcing
// static compatibility/cycle/parameter invariants, recording undo history, and
// invoking Options.Commit when the resulting graph is complete.
func (m *Model) ApplyEdits(ops ...nodegraph.EditOp) (tea.Cmd, error) {
	candidate, err := nodegraph.ApplyEdits(m.spec, ops...)
	if err != nil {
		m.lastErr = err
		m.statusMsg = err.Error()
		return nil, err
	}
	return m.commitCandidate(candidate, true)
}

func (m *Model) commitCandidate(candidate *nodegraph.Spec, recordUndo bool) (tea.Cmd, error) {
	_, valErr := nodegraph.Validate(candidate, m.registry, m.validateOpts())
	if valErr != nil && !isPermissibleDraftError(valErr) {
		m.lastErr = valErr
		m.statusMsg = firstLine(valErr.Error())
		return nil, valErr
	}

	var diff nodegraph.SpecDiff
	if valErr == nil {
		diff = nodegraph.Diff(m.committedSpec, candidate)
		if m.commitFn != nil {
			if err := m.commitFn(candidate.Clone(), diff); err != nil {
				m.lastErr = err
				m.statusMsg = "Host rejected edit: " + firstLine(err.Error())
				return nil, err
			}
		}
	} else {
		diff = nodegraph.Diff(m.spec, candidate)
	}

	if recordUndo {
		m.pushUndo(m.spec)
		m.redoStack = nil
	}

	m.spec = candidate
	m.validationErr = valErr
	m.lastErr = nil
	if valErr == nil {
		m.committedSpec = candidate.Clone()
		m.statusMsg = summarizeDiff(diff)
	} else {
		m.statusMsg = "Draft: " + firstLine(valErr.Error())
	}

	m.sanitizeSelection()
	m.rebuildScene()
	m.vectorDirty = true

	notifySpec := m.spec.Clone()
	synced := valErr == nil
	notifyCmd := func() tea.Msg {
		return EditCommittedMsg{
			Spec:       notifySpec,
			Diff:       diff,
			LiveSynced: synced,
		}
	}
	if m.mode == RenderVector {
		return tea.Batch(notifyCmd, m.refreshVectorPicture()), nil
	}
	return notifyCmd, nil
}

func isPermissibleDraftError(err error) bool {
	var verr *nodegraph.ValidationError
	if !errors.As(err, &verr) || len(verr.Issues) == 0 {
		return false
	}
	for _, iss := range verr.Issues {
		switch iss.Code {
		case nodegraph.IssueMissingRequiredInlet:
			// Allowed while wiring a newly added or disconnected node.
		default:
			return false
		}
	}
	return true
}

// Undo reverts the previous spec edit and syncs with the host if valid.
func (m *Model) Undo() (tea.Cmd, error) {
	if len(m.undoStack) == 0 {
		m.statusMsg = "Nothing to undo"
		return nil, nil
	}
	prev := m.undoStack[len(m.undoStack)-1]
	currentSnap := m.spec.Clone()
	m.undoStack = m.undoStack[:len(m.undoStack)-1]
	cmd, err := m.commitCandidate(prev.Clone(), false)
	if err != nil {
		m.undoStack = append(m.undoStack, prev)
		return nil, err
	}
	m.redoStack = append(m.redoStack, currentSnap)
	m.statusMsg = "Undid edit"
	return cmd, nil
}

// Redo re-applies the most recently undone spec edit.
func (m *Model) Redo() (tea.Cmd, error) {
	if len(m.redoStack) == 0 {
		m.statusMsg = "Nothing to redo"
		return nil, nil
	}
	next := m.redoStack[len(m.redoStack)-1]
	currentSnap := m.spec.Clone()
	m.redoStack = m.redoStack[:len(m.redoStack)-1]
	cmd, err := m.commitCandidate(next.Clone(), false)
	if err != nil {
		m.redoStack = append(m.redoStack, next)
		return nil, err
	}
	m.pushUndo(currentSnap)
	m.statusMsg = "Redid edit"
	return cmd, nil
}

// AutoLayout arranges all nodes left-to-right by topological rank.
func (m *Model) AutoLayout() (tea.Cmd, error) {
	ops := AutoLayoutOps(m.spec)
	if len(ops) == 0 {
		return nil, nil
	}
	cmd, err := m.ApplyEdits(ops...)
	if err != nil {
		return nil, err
	}
	m.FitToView()
	if m.mode == RenderVector {
		return tea.Batch(cmd, m.refreshVectorPicture()), nil
	}
	return cmd, nil
}

// FitToView frames all nodes and groups inside the current canvas viewport.
func (m *Model) FitToView() {
	m.fitCameraInitial()
	m.vectorDirty = true
}

// AddNodeFromType instantiates a node of typeID at the center of the current
// viewport, generating a deterministic unique ID and default static parameters.
func (m *Model) AddNodeFromType(typeID nodegraph.TypeID) (string, tea.Cmd, error) {
	def, ok := m.registry.Lookup(typeID)
	if !ok {
		err := fmt.Errorf("%w: %s", nodegraph.ErrUnknownNodeType, typeID)
		m.lastErr = err
		return "", nil, err
	}
	newID := uniqueNodeID(m.spec, typeID.Name)
	center := m.viewportCenterWorld()
	nspec := buildDefaultNodeSpec(def, center.X-DefaultNodeWidth*0.5, center.Y-50)
	cmd, err := m.ApplyEdits(nodegraph.AddNode(newID, nspec))
	if err != nil {
		return "", nil, err
	}
	m.SelectNode(newID)
	m.statusMsg = fmt.Sprintf("Added node %q (%s)", newID, typeID)
	if m.mode == RenderVector {
		cmd = tea.Batch(cmd, m.refreshVectorPicture())
	}
	return newID, cmd, nil
}

// SpliceNodeOnSelectedEdge inserts a new node of typeID directly into the
// currently selected edge when typeID has a compatible inlet and outlet.
func (m *Model) SpliceNodeOnSelectedEdge(typeID nodegraph.TypeID) (string, tea.Cmd, error) {
	if m.sel.Edge == nil {
		return m.AddNodeFromType(typeID)
	}
	edge := *m.sel.Edge
	def, ok := m.registry.Lookup(typeID)
	if !ok {
		return "", nil, fmt.Errorf("%w: %s", nodegraph.ErrUnknownNodeType, typeID)
	}
	srcAnchor, okSrc := m.scene.findPort(edge.From.Node, edge.From.Port, true)
	dstAnchor, okDst := m.scene.findPort(edge.To.Node, edge.To.Port, false)
	if !okSrc || !okDst {
		return m.AddNodeFromType(typeID)
	}

	inPort := ""
	for _, in := range def.Inlets {
		if c, _, err := nodegraph.CheckCompatibility(srcAnchor.Type, in.Type); err == nil && c != nodegraph.CompatIncompatible {
			inPort = in.Name
			break
		}
	}
	outPort := ""
	for _, out := range def.Outlets {
		if c, _, err := nodegraph.CheckCompatibility(out.Type, dstAnchor.Type); err == nil && c != nodegraph.CompatIncompatible {
			outPort = out.Name
			break
		}
	}
	if inPort == "" || outPort == "" {
		err := fmt.Errorf("%w: %s has no compatible ports to splice into %s -> %s", nodegraph.ErrTypeMismatch, typeID, edge.From, edge.To)
		m.lastErr = err
		m.statusMsg = err.Error()
		return "", nil, err
	}

	newID := uniqueNodeID(m.spec, typeID.Name)
	midX := (srcAnchor.Center.X+dstAnchor.Center.X)*0.5 - DefaultNodeWidth*0.5
	midY := (srcAnchor.Center.Y+dstAnchor.Center.Y)*0.5 - 48
	nspec := buildDefaultNodeSpec(def, midX, midY)

	cmd, err := m.ApplyEdits(
		nodegraph.AddNode(newID, nspec),
		nodegraph.Disconnect(edge.From, edge.To, edge.Kind),
		nodegraph.Connect(edge.From, nodegraph.PortRef{Node: newID, Port: inPort}, ""),
		nodegraph.Connect(nodegraph.PortRef{Node: newID, Port: outPort}, edge.To, edge.Kind),
	)
	if err != nil {
		return "", nil, err
	}
	m.SelectNode(newID)
	m.statusMsg = fmt.Sprintf("Spliced %q into %s -> %s", newID, edge.From, edge.To)
	if m.mode == RenderVector {
		cmd = tea.Batch(cmd, m.refreshVectorPicture())
	}
	return newID, cmd, nil
}

// GroupSelectedNodes wraps the currently selected nodes in a visual GroupSpec.
func (m *Model) GroupSelectedNodes(label string) (string, tea.Cmd, error) {
	if len(m.sel.Nodes) == 0 {
		return "", nil, nil
	}
	gid := uniqueGroupID(m.spec, "group")
	if label == "" {
		label = "Group " + strings.TrimPrefix(gid, "group_")
		if gid == "group" {
			label = "Group 1"
		}
	}
	members := append([]string(nil), m.sel.Nodes...)
	slices.Sort(members)
	cmd, err := m.ApplyEdits(nodegraph.PutGroup(gid, nodegraph.GroupSpec{
		Label: label,
		Nodes: members,
	}))
	if err != nil {
		return "", nil, err
	}
	m.SelectGroup(gid)
	m.statusMsg = fmt.Sprintf("Created group %q (%d nodes)", label, len(members))
	if m.mode == RenderVector {
		cmd = tea.Batch(cmd, m.refreshVectorPicture())
	}
	return gid, cmd, nil
}

// DeleteSelected removes the currently selected node(s), edge, or group.
func (m *Model) DeleteSelected() (tea.Cmd, error) {
	switch {
	case m.sel.Edge != nil:
		e := *m.sel.Edge
		m.sel.Edge = nil
		return m.ApplyEdits(nodegraph.Disconnect(e.From, e.To, e.Kind))
	case m.sel.Group != "":
		gid := m.sel.Group
		m.sel.Group = ""
		return m.ApplyEdits(nodegraph.RemoveGroup(gid))
	case len(m.sel.Nodes) > 0:
		ops := make([]nodegraph.EditOp, 0, len(m.sel.Nodes))
		for _, id := range m.sel.Nodes {
			ops = append(ops, nodegraph.RemoveNode(id))
		}
		m.sel.Nodes = nil
		return m.ApplyEdits(ops...)
	default:
		return nil, nil
	}
}

// WantCaptureKeyboard reports whether an active modal or text field inside the
// editor currently consumes printable keys so parent hosts don't trigger global
// single-letter shortcuts.
func (m *Model) WantCaptureKeyboard() bool {
	return m.focus == focusPalette || m.focus == focusQuickConnect || m.focus == focusHelp || m.editingField
}

// Update processes Bubble Tea v2 messages (keyboard, mouse, window size, and
// ntpicture async preparation/kitty events).
func (m *Model) Update(msg tea.Msg) (*Model, tea.Cmd) {
	var cmds []tea.Cmd

	// Always forward messages to ntpicture so Kitty probing, cell pixel reports,
	// and prepared frames complete cleanly.
	if m.pic != nil {
		cwBefore, chBefore := m.pic.CellPixelSize()
		kittyBefore := m.pic.KittySupported()
		if cmd := m.pic.Update(msg); cmd != nil {
			cmds = append(cmds, cmd)
		}
		cwAfter, chAfter := m.pic.CellPixelSize()
		if (cwAfter != cwBefore || chAfter != chBefore || m.pic.KittySupported() != kittyBefore) && m.mode == RenderVector {
			m.vectorDirty = true
		}
	}

	switch ev := msg.(type) {
	case tea.WindowSizeMsg:
		cmds = append(cmds, m.SetSize(ev.Width, ev.Height))

	case tea.KeyPressMsg:
		if cmd := m.handleKeyPress(ev); cmd != nil {
			cmds = append(cmds, cmd)
		}

	case tea.KeyReleaseMsg:
		if ev.Code == tea.KeySpace {
			m.spaceHeld = false
		}

	case tea.MouseClickMsg:
		if cmd := m.handleMouseClick(ev.Mouse()); cmd != nil {
			cmds = append(cmds, cmd)
		}

	case tea.MouseMotionMsg:
		if cmd := m.handleMouseMotion(ev.Mouse()); cmd != nil {
			cmds = append(cmds, cmd)
		}

	case tea.MouseReleaseMsg:
		if cmd := m.handleMouseRelease(ev.Mouse()); cmd != nil {
			cmds = append(cmds, cmd)
		}

	case tea.MouseWheelMsg:
		if cmd := m.handleMouseWheel(ev.Mouse()); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	if m.mode == RenderVector && m.vectorDirty {
		cmds = append(cmds, m.refreshVectorPicture())
	}

	return m, tea.Batch(cmds...)
}

// View renders the complete editor surface (canvas + optional docked inspector
// or active modal overlay + status footer) to an exact (cols x rows) string.
func (m *Model) View() string {
	headerLines := 1
	footerLines := 1
	bodyRows := max(4, m.rows-headerLines-footerLines)
	canvasCols, inspectorCols := m.splitColumns()

	header := m.renderHeaderBar(m.cols)
	canvasStr := m.renderCanvasArea(canvasCols, bodyRows)

	var body string
	if inspectorCols > 0 {
		inspStr := m.renderSidePanel(inspectorCols, bodyRows)
		body = lipgloss.JoinHorizontal(lipgloss.Top, canvasStr, inspStr)
	} else {
		body = canvasStr
	}

	footer := m.renderFooterBar(m.cols)
	return header + "\n" + body + "\n" + footer
}

func (m *Model) splitColumns() (canvasCols, inspectorCols int) {
	needSide := m.showInspector || m.focus == focusPalette || m.focus == focusInspector || m.focus == focusQuickConnect || m.focus == focusHelp
	if !needSide || m.cols < minCanvasForSplit+inspectorMinCols {
		if m.focus == focusPalette || m.focus == focusQuickConnect || m.focus == focusHelp {
			// Narrow terminal: dedicate view to active overlay.
			return 0, m.cols
		}
		return m.cols, 0
	}
	inspW := min(42, max(inspectorMinCols, m.cols/3))
	return m.cols - inspW, inspW
}

func (m *Model) syncPictureSize() tea.Cmd {
	if m.pic == nil {
		return nil
	}
	canvasCols, _ := m.splitColumns()
	bodyRows := max(4, m.rows-2)
	if canvasCols <= 0 {
		return m.pic.SetVisible(false)
	}
	m.lastCanvasCols = canvasCols
	m.lastCanvasRows = bodyRows
	visCmd := m.pic.SetVisible(m.mode == RenderVector)
	szCmd := m.pic.SetSize(canvasCols, bodyRows)
	return tea.Batch(visCmd, szCmd)
}

func (m *Model) refreshVectorPicture() tea.Cmd {
	m.vectorDirty = false
	if m.pic == nil || m.mode != RenderVector {
		return nil
	}
	canvasCols, _ := m.splitColumns()
	bodyRows := max(4, m.rows-2)
	if canvasCols <= 0 || bodyRows <= 0 {
		return m.pic.SetVisible(false)
	}
	var szCmd tea.Cmd
	if canvasCols != m.lastCanvasCols || bodyRows != m.lastCanvasRows || !m.pic.Visible() {
		szCmd = m.syncPictureSize()
	}

	cw, ch := m.pic.CellPixelSize()
	if cw <= 0 {
		cw = 10
	}
	if ch <= 0 {
		ch = 20
	}
	pxW := min(MaxVectorEdgePx, max(64, canvasCols*cw))
	pxH := min(MaxVectorEdgePx, max(64, bodyRows*ch))

	backendTag := "GLYPH"
	if m.pic.Mode() == ntpicture.PictureKitty {
		backendTag = "KITTY"
	}
	hud := fmt.Sprintf("VECTOR·%s  %d%%  (%d,%d)  %dn %de",
		backendTag,
		int(math.Round(m.cam.Zoom*100)),
		int(math.Round(m.cam.PanX)),
		int(math.Round(m.cam.PanY)),
		len(m.spec.Nodes),
		len(m.spec.Edges),
	)
	img := RenderSceneVector(m.scene, m.cam, pxW, pxH, m.theme, hud)
	return tea.Batch(szCmd, m.pic.SetImageImmutable(img))
}

func (m *Model) renderCanvasArea(cols, rows int) string {
	if cols <= 0 || rows <= 0 {
		return ""
	}
	if m.mode == RenderVector && m.pic != nil {
		if view := m.pic.View(); view != "" {
			return padBlockExact(view, cols, rows)
		}
	}
	hud := fmt.Sprintf("GRID  %d%%  (%d,%d)  %dn %de",
		int(math.Round(m.cam.Zoom*100)),
		int(math.Round(m.cam.PanX)),
		int(math.Round(m.cam.PanY)),
		len(m.spec.Nodes),
		len(m.spec.Edges),
	)
	grid := RenderSceneGrid(m.scene, m.cam, cols, rows, m.theme, hud)
	return grid.Render(image.Rect(0, 0, cols, rows))
}

func (m *Model) rebuildScene() {
	var preview *WireDragPreview
	if m.drag.kind == dragWire && m.drag.wire.Active {
		preview = &m.drag.wire
	}
	m.scene = BuildScene(m.spec, m.registry, m.sel, preview)
}

func (m *Model) fitCameraInitial() {
	canvasCols, _ := m.splitColumns()
	if canvasCols <= 0 {
		canvasCols = m.cols
	}
	bodyRows := max(4, m.rows-2)
	cw, ch := 10, 20
	if m.pic != nil {
		if pw, ph := m.pic.CellPixelSize(); pw > 0 && ph > 0 {
			cw, ch = pw, ph
		}
	}
	if m.scene != nil && m.scene.WorldBounds.W > 0 {
		m.cam.FitBounds(m.scene.WorldBounds, canvasCols*cw, bodyRows*ch)
	} else {
		m.cam = DefaultCamera()
	}
}

func (m *Model) viewportCenterWorld() Point {
	canvasCols, _ := m.splitColumns()
	if canvasCols <= 0 {
		canvasCols = m.cols
	}
	bodyRows := max(4, m.rows-2)
	if m.mode == RenderGrid {
		return m.cam.GridToWorld(float64(canvasCols)*0.5, float64(bodyRows)*0.5)
	}
	cw, ch := 10, 20
	if m.pic != nil {
		if pw, ph := m.pic.CellPixelSize(); pw > 0 && ph > 0 {
			cw, ch = pw, ph
		}
	}
	return m.cam.CellToWorld(float64(canvasCols)*0.5, float64(bodyRows)*0.5, cw, ch)
}

func (m *Model) pushUndo(snap *nodegraph.Spec) {
	if snap == nil {
		return
	}
	m.undoStack = append(m.undoStack, snap.Clone())
	if len(m.undoStack) > maxUndoHistory {
		m.undoStack = m.undoStack[len(m.undoStack)-maxUndoHistory:]
	}
}

func (m *Model) sanitizeSelection() {
	kept := m.sel.Nodes[:0]
	for _, id := range m.sel.Nodes {
		if _, ok := m.spec.Nodes[id]; ok {
			kept = append(kept, id)
		}
	}
	m.sel.Nodes = kept
	if m.sel.Edge != nil {
		found := false
		for _, e := range m.spec.Edges {
			if e == *m.sel.Edge {
				found = true
				break
			}
		}
		if !found {
			m.sel.Edge = nil
		}
	}
	if m.sel.Group != "" {
		if _, ok := m.spec.Groups[m.sel.Group]; !ok {
			m.sel.Group = ""
		}
	}
}

// Mouse handling

func (m *Model) mouseToCanvasWorld(ev tea.Mouse) (Point, Point, bool) {
	localCol := ev.X - m.offsetX
	localRow := ev.Y - m.offsetY - 1 // subtract 1-row header bar
	canvasCols, _ := m.splitColumns()
	bodyRows := max(4, m.rows-2)
	if localCol < 0 || localCol >= canvasCols || localRow < 0 || localRow >= bodyRows {
		return Point{}, Point{}, false
	}
	if m.mode == RenderGrid {
		screenPt := Point{X: float64(localCol) * GridCellWorldW, Y: float64(localRow) * GridCellWorldH}
		worldPt := m.cam.GridToWorld(float64(localCol), float64(localRow))
		return worldPt, screenPt, true
	}
	cw, ch := 10, 20
	if m.pic != nil {
		if pw, ph := m.pic.CellPixelSize(); pw > 0 && ph > 0 {
			cw, ch = pw, ph
		}
	}
	sx := (float64(localCol) + 0.5) * float64(cw)
	sy := (float64(localRow) + 0.5) * float64(ch)
	return m.cam.ScreenToWorld(sx, sy), Point{X: sx, Y: sy}, true
}

func (m *Model) hitTestAt(worldPt Point) HitResult {
	z := m.cam.normalized().Zoom
	portR := max(PortHitRadius, PortHitRadius/z)
	wireR := max(WireHitThreshold, WireHitThreshold/z)
	if m.mode == RenderGrid {
		portR = max(portR, GridCellWorldH*0.65/z)
		wireR = max(wireR, GridCellWorldH*0.55/z)
	}
	return m.scene.HitTestScaled(worldPt.X, worldPt.Y, portR, wireR)
}

func (m *Model) handleMouseClick(ev tea.Mouse) tea.Cmd {
	worldPt, screenPt, inCanvas := m.mouseToCanvasWorld(ev)
	if !inCanvas {
		// Click landed in side inspector panel if open.
		_, inspCols := m.splitColumns()
		localCol := ev.X - m.offsetX
		if inspCols > 0 && localCol >= m.cols-inspCols && m.showInspector {
			m.focus = focusInspector
			m.editingField = false
		}
		return nil
	}

	m.focus = focusCanvas
	m.editingField = false

	// Middle mouse, right mouse, or Space+left mouse pans the camera.
	if ev.Button == tea.MouseMiddle || ev.Button == tea.MouseRight || (ev.Button == tea.MouseLeft && m.spaceHeld) {
		m.drag = dragState{
			kind:         dragPan,
			startScreenX: screenPt.X,
			startScreenY: screenPt.Y,
			startPanX:    m.cam.PanX,
			startPanY:    m.cam.PanY,
		}
		return nil
	}
	if ev.Button != tea.MouseLeft {
		return nil
	}

	hit := m.hitTestAt(worldPt)
	switch hit.Kind {
	case HitPort:
		m.drag = dragState{
			kind: dragWire,
			wire: WireDragPreview{
				Active:     true,
				FromOutlet: hit.Port.IsOutlet,
				Anchor:     nodegraph.PortRef{Node: hit.Port.NodeID, Port: hit.Port.Name},
				AnchorType: hit.Port.Type,
				AnchorPos:  hit.Port.Center,
				CursorPos:  worldPt,
			},
		}
		m.rebuildScene()
		m.vectorDirty = true
		m.statusMsg = fmt.Sprintf("Drag wire from %s.%s (%s)...", hit.Port.NodeID, hit.Port.Name, hit.Port.Type)
		return nil

	case HitNode:
		if hit.ToggleCollapse {
			cur := false
			if n := m.spec.Nodes[hit.NodeID]; n.UI != nil {
				cur = n.UI.Collapsed
			}
			cmd, _ := m.ApplyEdits(nodegraph.SetNodeCollapsed(hit.NodeID, !cur))
			return cmd
		}
		if ev.Mod&tea.ModShift != 0 {
			if m.sel.HasNode(hit.NodeID) {
				m.sel.Nodes = slices.DeleteFunc(m.sel.Nodes, func(id string) bool { return id == hit.NodeID })
			} else {
				m.sel.Nodes = append(m.sel.Nodes, hit.NodeID)
			}
			m.sel.Edge = nil
			m.sel.Group = ""
		} else if !m.sel.HasNode(hit.NodeID) {
			m.sel = Selection{Nodes: []string{hit.NodeID}}
		}
		origins := make(map[string]Point, len(m.sel.Nodes))
		for _, id := range m.sel.Nodes {
			if idx, ok := m.scene.NodeByID[id]; ok {
				b := m.scene.Nodes[idx].Bounds
				origins[id] = Point{X: b.X, Y: b.Y}
			}
		}
		m.drag = dragState{
			kind:         dragNodes,
			startWorld:   worldPt,
			nodeOrigins:  origins,
			baseSnapshot: m.spec.Clone(),
		}
		m.inspectorRow = 0
		m.rebuildScene()
		m.vectorDirty = true
		return nil

	case HitWire:
		cp := hit.Edge
		m.sel = Selection{Edge: &cp}
		m.inspectorRow = 0
		m.rebuildScene()
		m.vectorDirty = true
		m.statusMsg = fmt.Sprintf("Selected edge %s -> %s", cp.From, cp.To)
		return nil

	case HitGroup:
		g, ok := m.spec.Groups[hit.GroupID]
		if !ok {
			return nil
		}
		if hit.ToggleCollapse {
			g.Collapsed = !g.Collapsed
			cmd, _ := m.ApplyEdits(nodegraph.PutGroup(hit.GroupID, g))
			return cmd
		}
		m.sel = Selection{Group: hit.GroupID}
		origins := make(map[string]Point, len(g.Nodes))
		for _, id := range g.Nodes {
			if idx, ok := m.scene.NodeByID[id]; ok {
				b := m.scene.Nodes[idx].Bounds
				origins[id] = Point{X: b.X, Y: b.Y}
			}
		}
		var gOrigin, gSize Point
		for _, gb := range m.scene.Groups {
			if gb.ID == hit.GroupID {
				gOrigin = Point{X: gb.Bounds.X, Y: gb.Bounds.Y}
				gSize = Point{X: gb.Bounds.W, Y: gb.Bounds.H}
				break
			}
		}
		m.drag = dragState{
			kind:         dragGroup,
			startWorld:   worldPt,
			groupID:      hit.GroupID,
			groupOrigin:  gOrigin,
			groupSize:    gSize,
			nodeOrigins:  origins,
			baseSnapshot: m.spec.Clone(),
		}
		m.inspectorRow = 0
		m.rebuildScene()
		m.vectorDirty = true
		return nil

	default:
		// Clicked empty canvas: clear selection and allow background pan drag!
		m.sel = Selection{}
		m.drag = dragState{
			kind:         dragPan,
			startScreenX: screenPt.X,
			startScreenY: screenPt.Y,
			startPanX:    m.cam.PanX,
			startPanY:    m.cam.PanY,
		}
		m.rebuildScene()
		m.vectorDirty = true
		return nil
	}
}

func (m *Model) handleMouseMotion(ev tea.Mouse) tea.Cmd {
	if m.drag.kind == dragNone {
		return nil
	}
	worldPt, screenPt, inCanvas := m.mouseToCanvasWorld(ev)
	if !inCanvas && m.drag.kind != dragPan {
		return nil
	}

	switch m.drag.kind {
	case dragPan:
		dx := (screenPt.X - m.drag.startScreenX) / m.cam.normalized().Zoom
		dy := (screenPt.Y - m.drag.startScreenY) / m.cam.normalized().Zoom
		m.cam.PanX = m.drag.startPanX - dx
		m.cam.PanY = m.drag.startPanY - dy
		m.vectorDirty = true

	case dragNodes:
		dx := math.Round(worldPt.X - m.drag.startWorld.X)
		dy := math.Round(worldPt.Y - m.drag.startWorld.Y)
		if math.Abs(dx) < 1 && math.Abs(dy) < 1 && !m.drag.moved {
			return nil
		}
		m.drag.moved = true
		var ops []nodegraph.EditOp
		ids := make([]string, 0, len(m.drag.nodeOrigins))
		for id := range m.drag.nodeOrigins {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			orig := m.drag.nodeOrigins[id]
			ops = append(ops, nodegraph.MoveNode(id, orig.X+dx, orig.Y+dy))
		}
		if preview, err := nodegraph.ApplyEdits(m.drag.baseSnapshot, ops...); err == nil {
			m.spec = preview
			m.rebuildScene()
			m.vectorDirty = true
		}

	case dragGroup:
		dx := math.Round(worldPt.X - m.drag.startWorld.X)
		dy := math.Round(worldPt.Y - m.drag.startWorld.Y)
		if math.Abs(dx) < 1 && math.Abs(dy) < 1 && !m.drag.moved {
			return nil
		}
		m.drag.moved = true
		var ops []nodegraph.EditOp
		ids := make([]string, 0, len(m.drag.nodeOrigins))
		for id := range m.drag.nodeOrigins {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			orig := m.drag.nodeOrigins[id]
			ops = append(ops, nodegraph.MoveNode(id, orig.X+dx, orig.Y+dy))
		}
		if g, ok := m.drag.baseSnapshot.Groups[m.drag.groupID]; ok && g.UI != nil {
			gCopy := g
			uiCopy := *g.UI
			uiCopy.X = m.drag.groupOrigin.X + dx
			uiCopy.Y = m.drag.groupOrigin.Y + dy
			gCopy.UI = &uiCopy
			ops = append(ops, nodegraph.PutGroup(m.drag.groupID, gCopy))
		}
		if preview, err := nodegraph.ApplyEdits(m.drag.baseSnapshot, ops...); err == nil {
			m.spec = preview
			m.rebuildScene()
			m.vectorDirty = true
		}

	case dragWire:
		m.drag.wire.CursorPos = worldPt
		m.rebuildScene()
		m.vectorDirty = true
	}
	return nil
}

func (m *Model) handleMouseRelease(ev tea.Mouse) tea.Cmd {
	if m.drag.kind == dragNone {
		return nil
	}
	defer func() {
		m.drag = dragState{}
		m.rebuildScene()
		m.vectorDirty = true
	}()

	switch m.drag.kind {
	case dragNodes, dragGroup:
		if !m.drag.moved || m.drag.baseSnapshot == nil {
			return nil
		}
		finalSpec := m.spec
		m.spec = m.drag.baseSnapshot
		cmd, _ := m.commitCandidate(finalSpec, true)
		return cmd

	case dragWire:
		worldPt, _, inCanvas := m.mouseToCanvasWorld(ev)
		if inCanvas {
			m.drag.wire.CursorPos = worldPt
			m.rebuildScene()
		}
		var target *PortAnchor
		if m.scene.DragPreview != nil && m.scene.DragPreview.SnapTarget != nil {
			target = m.scene.DragPreview.SnapTarget
		} else if inCanvas {
			hit := m.hitTestAt(worldPt)
			if hit.Kind == HitPort && hit.Port.IsOutlet != m.drag.wire.FromOutlet && hit.Port.NodeID != m.drag.wire.Anchor.Node {
				cp := hit.Port
				target = &cp
			}
		}
		if target == nil {
			m.statusMsg = "Wire cancelled"
			return nil
		}
		var from, to nodegraph.PortRef
		if m.drag.wire.FromOutlet {
			from = m.drag.wire.Anchor
			to = nodegraph.PortRef{Node: target.NodeID, Port: target.Name}
		} else {
			from = nodegraph.PortRef{Node: target.NodeID, Port: target.Name}
			to = m.drag.wire.Anchor
		}
		kind := m.drag.wire.Kind
		m.drag = dragState{}
		cmd, err := m.ApplyEdits(nodegraph.Connect(from, to, kind))
		if err == nil {
			m.SelectEdge(nodegraph.EdgeSpec{From: from, To: to, Kind: kind})
		}
		return cmd
	}
	return nil
}

func (m *Model) handleMouseWheel(ev tea.Mouse) tea.Cmd {
	_, screenPt, inCanvas := m.mouseToCanvasWorld(ev)
	if !inCanvas {
		return nil
	}
	switch ev.Button {
	case tea.MouseWheelUp:
		m.cam.ZoomAt(1.14, screenPt.X, screenPt.Y)
		m.vectorDirty = true
	case tea.MouseWheelDown:
		m.cam.ZoomAt(1.0/1.14, screenPt.X, screenPt.Y)
		m.vectorDirty = true
	case tea.MouseWheelLeft:
		m.cam.PanX -= 32 / m.cam.normalized().Zoom
		m.vectorDirty = true
	case tea.MouseWheelRight:
		m.cam.PanX += 32 / m.cam.normalized().Zoom
		m.vectorDirty = true
	}
	return nil
}

// Helpers

func uniqueNodeID(spec *nodegraph.Spec, rawBase string) string {
	var b strings.Builder
	for i := 0; i < len(rawBase); i++ {
		c := rawBase[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else if c == '.' {
			b.WriteByte('_')
		}
	}
	base := strings.Trim(b.String(), "_-")
	if base == "" || !nodegraph.IsValidID(base) {
		base = "node"
	}
	if _, exists := spec.Nodes[base]; !exists {
		return base
	}
	for i := 2; i < 10000; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if _, exists := spec.Nodes[cand]; !exists {
			return cand
		}
	}
	return fmt.Sprintf("node_%d", time.Now().UnixNano()%100000)
}

func uniqueGroupID(spec *nodegraph.Spec, base string) string {
	if _, exists := spec.Groups[base]; !exists {
		return base
	}
	for i := 2; i < 10000; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if _, exists := spec.Groups[cand]; !exists {
			return cand
		}
	}
	return "group_x"
}

func buildDefaultNodeSpec(def nodegraph.TypeDef, x, y float64) nodegraph.NodeSpec {
	params := make(map[string]any)
	for _, p := range def.Params {
		if p.Default != nil {
			params[p.Name] = p.Default
		} else if p.Required {
			switch p.Type {
			case nodegraph.ParamString:
				if p.Name == "url" {
					params[p.Name] = "https://example.com"
				} else if len(p.Enum) > 0 {
					params[p.Name] = p.Enum[0]
				} else {
					params[p.Name] = "value"
				}
			case nodegraph.ParamDuration:
				params[p.Name] = "1s"
			case nodegraph.ParamInt:
				params[p.Name] = int64(1)
			case nodegraph.ParamNumber:
				params[p.Name] = 1.0
			case nodegraph.ParamBool:
				params[p.Name] = false
			}
		}
	}
	if len(params) == 0 {
		params = nil
	}

	var caps []nodegraph.Capability
	for _, rule := range def.Capabilities {
		if rule.HostFromURLParam != "" {
			if rawURL, ok := params[rule.HostFromURLParam].(string); ok && rawURL != "" {
				if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
					if c, err := nodegraph.ParseCapability(rule.Kind + ":" + u.Hostname()); err == nil {
						caps = append(caps, c)
					}
				}
			}
		} else if !rule.RequireScope {
			if c, err := nodegraph.ParseCapability(rule.Kind); err == nil {
				caps = append(caps, c)
			}
		} else if rule.Scope != "" {
			if c, err := nodegraph.ParseCapability(rule.Kind + ":" + rule.Scope); err == nil {
				caps = append(caps, c)
			}
		}
	}

	return nodegraph.NodeSpec{
		Type:         def.ID,
		Capabilities: caps,
		Params:       params,
		UI: &nodegraph.NodeUI{
			X: math.Round(x),
			Y: math.Round(y),
		},
	}
}

func parseParamInput(def nodegraph.ParamDef, raw string) (any, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" && !def.Required {
		return nil, true, nil // delete param -> revert to default
	}
	switch def.Type {
	case nodegraph.ParamString:
		return raw, false, nil
	case nodegraph.ParamDuration:
		if _, err := time.ParseDuration(trimmed); err != nil {
			return nil, false, fmt.Errorf("%w: invalid duration %q", nodegraph.ErrInvalidParam, trimmed)
		}
		return trimmed, false, nil
	case nodegraph.ParamBool:
		b, err := strconv.ParseBool(trimmed)
		if err != nil {
			return nil, false, fmt.Errorf("%w: expected true or false", nodegraph.ErrInvalidParam)
		}
		return b, false, nil
	case nodegraph.ParamInt:
		v, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return nil, false, fmt.Errorf("%w: expected integer", nodegraph.ErrInvalidParam)
		}
		return v, false, nil
	case nodegraph.ParamNumber:
		v, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, false, fmt.Errorf("%w: expected finite number", nodegraph.ErrInvalidParam)
		}
		return v, false, nil
	case nodegraph.ParamStrings:
		parts := strings.Split(trimmed, ",")
		out := make([]any, 0, len(parts))
		for _, p := range parts {
			s := strings.TrimSpace(p)
			if s != "" {
				out = append(out, s)
			}
		}
		return out, false, nil
	case nodegraph.ParamJSON:
		var val any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		if err := dec.Decode(&val); err != nil {
			return nil, false, fmt.Errorf("%w: invalid JSON: %v", nodegraph.ErrInvalidParam, err)
		}
		return val, false, nil
	default:
		return raw, false, nil
	}
}

func summarizeDiff(d nodegraph.SpecDiff) string {
	if d.IsEmpty() {
		return "No changes"
	}
	if !d.HasRuntimeChanges() {
		return "Layout/UI updated (0 node restarts)"
	}
	var parts []string
	if len(d.AddedNodes) > 0 {
		parts = append(parts, fmt.Sprintf("+%d node", len(d.AddedNodes)))
	}
	if len(d.RemovedNodes) > 0 {
		parts = append(parts, fmt.Sprintf("-%d node", len(d.RemovedNodes)))
	}
	if len(d.ModifiedNodes) > 0 {
		parts = append(parts, fmt.Sprintf("~%d node", len(d.ModifiedNodes)))
	}
	if len(d.AddedEdges) > 0 {
		parts = append(parts, fmt.Sprintf("+%d edge", len(d.AddedEdges)))
	}
	if len(d.RemovedEdges) > 0 {
		parts = append(parts, fmt.Sprintf("-%d edge", len(d.RemovedEdges)))
	}
	if len(parts) == 0 {
		return "Spec updated"
	}
	return "Applied: " + strings.Join(parts, ", ")
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}

func padBlockExact(content string, cols, rows int) string {
	lines := strings.Split(content, "\n")
	if len(lines) > rows {
		lines = lines[:rows]
	}
	for len(lines) < rows {
		lines = append(lines, strings.Repeat(" ", cols))
	}
	return strings.Join(lines, "\n")
}
