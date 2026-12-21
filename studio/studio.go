// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package studio implements the interactive Split-Pane Nebula Studio TUI,
// connecting the MIT-licensed ntnodegraph visual editor (nimbleterminal.dev/ntnodegraph/editor)
// to a live running Nebula Engine so declarative graph edits hot-reload in real
// time alongside live surface output and runtime telemetry.
package studio

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"nimbleterminal.dev/ntimgui"
	"nimbleterminal.dev/ntpicture"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

// LayoutMode controls how the Graph Editor and Live Surface Output panes share
// the terminal window.
type LayoutMode uint8

const (
	// LayoutSplit places the visual Node Editor on the left and the Live
	// Surface Output + Telemetry dock on the right.
	LayoutSplit LayoutMode = iota
	// LayoutGraphFull dedicates the full terminal window to the Node Editor.
	LayoutGraphFull
	// LayoutOutputFull dedicates the full terminal window to Live Surface Output.
	LayoutOutputFull
)

// String returns a display name for the layout mode.
func (l LayoutMode) String() string {
	switch l {
	case LayoutGraphFull:
		return "GRAPH FULL"
	case LayoutOutputFull:
		return "OUTPUT FULL"
	default:
		return "SPLIT"
	}
}

// Config configures a live Nebula Studio session.
type Config struct {
	InitialSpec         *nodegraph.Spec
	SpecPath            string
	OnSave              func(spec *nodegraph.Spec, canonicalYAML []byte) (string, error)
	Catalog             *nebula.Catalog
	LibraryDirs         []string
	PersistLibraryDir   string
	Policy              nebula.Policy
	Clock               nebula.Clock
	NodeHost            nebula.NodeHost
	Mode                editor.RenderMode
	Layout              LayoutMode
	GraphLayout         editor.LayoutOptions
	OnPerfEvent         func(editor.PerfEvent)
	ShowPerfHUD         bool
	BenchDrag           BenchDragConfig
	Width               int
	Height              int
	ShowInspector       bool
	HideParamsDock      bool
	AutoTriggerOnReload bool
}

// RenderUpdateMsg notifies the Bubble Tea loop that the running Nebula Engine
// rendered a new surface frame or emitted log lines.
type RenderUpdateMsg struct {
	Event nebula.FrameRenderEvent
}

// DiagnosticUpdateMsg notifies the Bubble Tea loop of a runtime diagnostic.
type DiagnosticUpdateMsg struct {
	Diag nebula.Diagnostic
}

type engineEventPump struct {
	mu      sync.Mutex
	renders []nebula.FrameRenderEvent
	taps    []nebula.OutletTapEvent
	diags   []nebula.Diagnostic
	logBuf  bytes.Buffer
	notify  chan struct{}
}

func newEngineEventPump() *engineEventPump {
	return &engineEventPump{
		notify: make(chan struct{}, 1),
	}
}

func (p *engineEventPump) pushRender(ev nebula.FrameRenderEvent) {
	p.mu.Lock()
	replaced := false
	for i := len(p.renders) - 1; i >= 0; i-- {
		if p.renders[i].NodeID == ev.NodeID {
			p.renders[i] = ev
			replaced = true
			break
		}
	}
	if !replaced {
		if len(p.renders) >= 32 {
			p.renders = p.renders[len(p.renders)-31:]
		}
		p.renders = append(p.renders, ev)
	}
	p.mu.Unlock()
	p.ping()
}

func (p *engineEventPump) pushTap(ev nebula.OutletTapEvent) {
	p.mu.Lock()
	replaced := false
	if len(p.taps) >= 24 {
		for i := len(p.taps) - 1; i >= 0; i-- {
			if p.taps[i].NodeID == ev.NodeID && p.taps[i].Outlet == ev.Outlet {
				p.taps[i] = ev
				replaced = true
				break
			}
		}
		if !replaced && len(p.taps) >= 64 {
			p.taps = p.taps[len(p.taps)-63:]
		}
	}
	if !replaced {
		p.taps = append(p.taps, ev)
	}
	p.mu.Unlock()
	p.ping()
}

func (p *engineEventPump) pushDiag(d nebula.Diagnostic) {
	p.mu.Lock()
	if len(p.diags) >= 32 {
		p.diags = p.diags[len(p.diags)-31:]
	}
	p.diags = append(p.diags, d)
	p.mu.Unlock()
	p.ping()
}

func (p *engineEventPump) Write(b []byte) (int, error) {
	p.mu.Lock()
	if p.logBuf.Len()+len(b) > 64*1024 {
		// Keep tail of log buffer bounded.
		cur := p.logBuf.Bytes()
		keep := min(len(cur), 32*1024)
		tail := append([]byte(nil), cur[len(cur)-keep:]...)
		p.logBuf.Reset()
		_, _ = p.logBuf.Write(tail)
	}
	n, err := p.logBuf.Write(b)
	p.mu.Unlock()
	p.ping()
	return n, err
}

func (p *engineEventPump) ping() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *engineEventPump) drain() ([]nebula.FrameRenderEvent, []nebula.OutletTapEvent, []nebula.Diagnostic, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := append([]nebula.FrameRenderEvent(nil), p.renders...)
	p.renders = p.renders[:0]
	t := append([]nebula.OutletTapEvent(nil), p.taps...)
	p.taps = p.taps[:0]
	d := append([]nebula.Diagnostic(nil), p.diags...)
	p.diags = p.diags[:0]
	logs := p.logBuf.String()
	return r, t, d, logs
}

type pumpTickMsg struct{}

const (
	// normalizeMouseAndFocusCSI clears any stale competing DEC mouse modes
	// (X10=9, normal=1000, all-motion=1003) left enabled by an earlier program
	// in the same terminal block, then enables cell-motion mouse tracking
	// (1002), SGR extended coordinates (1006), and focus reporting (1004).
	normalizeMouseAndFocusCSI = "\x1b[?9l\x1b[?1000l\x1b[?1003l\x1b[?1002h\x1b[?1006h\x1b[?1004h"

	// syncMouseAndFocusCSI idempotently re-asserts cell-motion mouse tracking
	// (1002), SGR extended coordinates (1006), and focus reporting (1004).
	// Bubble Tea v2 only emits DEC mouse mode sequences when View().MouseMode
	// changes from its cached lastView.MouseMode, so rehydrating, splitting, or
	// remounting an existing terminal block (such as in Rex) without DEC mode
	// state would otherwise leave frontend mouse tracking disabled and cause
	// drags to select underlying terminal cells behind the canvas.
	syncMouseAndFocusCSI = "\x1b[?1002h\x1b[?1006h\x1b[?1004h"

	// resetMouseAndFocusCSI disables all DEC mouse and focus tracking modes
	// before Studio exits the alternate screen.
	resetMouseAndFocusCSI = "\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l"

	mouseKeepaliveEvery = time.Second

	// mouseSettle is how long quitting waits with mouse reporting turned off
	// before returning the terminal to the shell, so any trailing mouse release
	// or motion bytes already in flight are drained rather than echoed at the
	// prompt.
	mouseSettle = 50 * time.Millisecond
)

func settleMouse() tea.Msg {
	time.Sleep(mouseSettle)
	return nil
}

func studioEditorTheme() editor.Theme {
	th := editor.DefaultTheme()
	if th.TypeColors != nil {
		th.TypeColors[nebula.BaseAudioPCM] = color.NRGBA{R: 34, G: 211, B: 238, A: 255}
	}
	return th
}

type topBarButton struct {
	id       string
	startCol int
	endCol   int
}

// Model is the Bubble Tea v2 root model for Nebula Studio.
type Model struct {
	cfg       Config
	catalog   *nebula.Catalog
	engine    *nebula.Engine
	runCtx    context.Context
	cancelRun context.CancelFunc
	runDone   chan error
	pump      *engineEventPump

	session    *ntpicture.TerminalSession
	editor     *editor.Model
	surfacePic *ntpicture.Picture
	shell      *studioShell

	cols, rows       int
	layout           LayoutMode
	customRightCols  int
	draggingDivider  bool
	lastDividerClick time.Time
	topButtons       []topBarButton
	focusRightPane   bool
	scrollY          int

	lastTTY              string
	lastTTYFromRaster    bool
	lastTTYNodeID        string
	dedicatedTTYs        map[string]string
	rasterCaptionTTY     string
	lastRasterNodeID     string
	lastSurfaceID        string
	lastSurfaceRGBA      *image.RGBA
	lastSurfaceMode      string
	lastSurfaceFit       string
	lastSurfaceOverlay   *nebula.CellOverlay
	appliedPicMode       string
	appliedPicFit        string
	hasRasterFrame       bool
	surfaceDirty         bool
	surfacePresentedOnce bool
	lastSurfVisible      bool
	lastSurfCols         int
	lastSurfRows         int

	dockUI                 *ntimgui.Context
	dockGlyph              *ntimgui.GlyphBackend
	showParamsDock         bool
	pinnedParamNode        string
	followSelectionTap     bool
	abCompare              bool
	dockTextDrafts         map[string]string
	dockSliderUndoRecorded bool
	dockDirty              bool
	cachedDockView         string
	cachedDockCols         int
	cachedDockRows         int
	lastTapEvents          map[string]nebula.OutletTapEvent
	tapSparklines          map[string][]float64
	viewerCam              viewerCameraState

	logHistory    []string
	diagHistory   []string
	lastReport    *nebula.ReloadReport
	statusBanner  string
	dirtyDisk     bool
	specRev       uint64
	bench         benchDragState
	lastMouseSync time.Time
	exiting       bool
	closed        bool
}

// New creates and starts a live Nebula Studio Model (starting Engine.Run in a
// supervised background goroutine; call Shutdown when finished).
func New(parentCtx context.Context, cfg Config) (*Model, error) {
	if cfg.InitialSpec == nil {
		var err error
		cfg.InitialSpec, err = nodegraph.NewSpec("studio")
		if err != nil {
			return nil, err
		}
	}
	cat := cfg.Catalog
	if cat == nil {
		cat = nodes.DefaultCatalog()
	}
	for _, dir := range cfg.LibraryDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if _, err := nodes.LoadLibraryDir(cat, dir); err != nil {
			return nil, err
		}
	}
	cols := cfg.Width
	if cols <= 0 {
		cols = 128
	}
	rows := cfg.Height
	if rows <= 0 {
		rows = 34
	}

	sh, err := newStudioShell()
	if err != nil {
		return nil, err
	}

	pump := newEngineEventPump()
	eng, err := nebula.NewEngine(cfg.InitialSpec, cat, nebula.EngineOptions{
		Policy:   cfg.Policy,
		Clock:    cfg.Clock,
		NodeHost: cfg.NodeHost,
		Output:   pump,
		OnRender: func(ev nebula.FrameRenderEvent) {
			pump.pushRender(ev)
		},
		OnDiagnostic: func(d nebula.Diagnostic) {
			pump.pushDiag(d)
		},
	})
	if err != nil {
		return nil, err
	}

	runCtx, cancelRun := context.WithCancel(parentCtx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- eng.Run(runCtx)
	}()

	picSession := ntpicture.NewTerminalSession(ntpicture.TerminalOptions{})
	surfPic := ntpicture.New(ntpicture.Options{
		Session:     picSession,
		AutoMode:    true,
		StableID:    true,
		RetireDelay: -1,
		Render: ntpicture.Config{
			Transient:   true,
			Fit:         ntpicture.FitContain,
			Background:  color.NRGBA{R: 11, G: 15, B: 25, A: 255},
			KittyFormat: ntpicture.KittyFormatZlib,
		},
	})

	m := &Model{
		cfg:            cfg,
		catalog:        cat,
		engine:         eng,
		runCtx:         runCtx,
		cancelRun:      cancelRun,
		runDone:        runDone,
		pump:           pump,
		session:        picSession,
		surfacePic:     surfPic,
		shell:          sh,
		cols:           cols,
		rows:           rows,
		layout:         cfg.Layout,
		showParamsDock: !cfg.HideParamsDock,
		specRev:        1,
		dedicatedTTYs:  make(map[string]string),
		lastTapEvents:  make(map[string]nebula.OutletTapEvent),
		tapSparklines:  make(map[string][]float64),
	}
	m.initParamsDock(max(28, cols/3), 12)

	edTheme := studioEditorTheme()
	ed := editor.New(eng.Spec(), cat.SharedRegistry(), editor.Options{
		BackendProfile: *cat.BackendProfile(),
		Library:        cat.Library(),
		Mode:           cfg.Mode,
		Theme:          &edTheme,
		Layout:         cfg.GraphLayout,
		PictureSession: picSession,
		OnPerfEvent:    cfg.OnPerfEvent,
		ShowPerfHUD:    cfg.ShowPerfHUD,
		Width:          cols / 2,
		Height:         rows - 1,
		ShowInspector:  cfg.ShowInspector,
		OnWatchChange: func(_ []string, _ string) {
			m.dockDirty = true
			m.syncEngineTap()
		},
		OnSelectionChange: func(_ editor.Selection) {
			m.dockDirty = true
			m.syncEngineTap()
		},
		OnRegisterComponent: func(comp *nodegraph.Spec) (nodegraph.TypeDef, error) {
			tid, tidErr := comp.ComponentTypeID()
			if tidErr != nil {
				return nodegraph.TypeDef{}, tidErr
			}
			var prevComp *nodegraph.Spec
			var prevOrigin string
			if existing, ok := cat.Library().Get(tid); ok {
				prevComp = existing.Spec
				prevOrigin = existing.Origin
			}
			td, regErr := cat.RegisterSubgraph(comp, prevOrigin)
			if regErr != nil {
				return nodegraph.TypeDef{}, regErr
			}
			if m.editor != nil && m.editor.Depth() > 0 {
				rootSpec := m.editor.RootSpec()
				rep, reloadErr := eng.Reload(runCtx, rootSpec)
				if reloadErr != nil {
					if prevComp != nil {
						_, _ = cat.RegisterSubgraph(prevComp, prevOrigin)
					}
					return nodegraph.TypeDef{}, reloadErr
				}
				m.lastReport = &rep
				m.dockDirty = true
				m.statusBanner = formatReloadSummary(rep)
				m.pruneRemovedSurfaceState()
				m.syncEngineTapWithSpec(rootSpec)
				if cfg.AutoTriggerOnReload && rep.RuntimeChanged {
					m.TriggerSources()
				}
			}
			if strings.TrimSpace(cfg.PersistLibraryDir) != "" {
				savedPath, saveErr := nodes.SaveComponentToDir(cfg.PersistLibraryDir, comp)
				if saveErr != nil {
					return nodegraph.TypeDef{}, saveErr
				}
				td, _ = cat.RegisterSubgraph(comp, savedPath)
			} else if m.editor != nil && m.editor.Depth() > 0 {
				m.dirtyDisk = true
			}
			return td, nil
		},
		Commit: func(next *nodegraph.Spec, _ nodegraph.SpecDiff) error {
			rep, reloadErr := eng.Reload(runCtx, next)
			if reloadErr != nil {
				return reloadErr
			}
			m.specRev++
			m.lastReport = &rep
			m.dirtyDisk = true
			m.dockDirty = true
			m.statusBanner = formatReloadSummary(rep)
			m.pruneRemovedSurfaceState()
			m.syncEngineTapWithSpec(next)
			if cfg.AutoTriggerOnReload && rep.RuntimeChanged {
				m.TriggerSources()
			}
			return nil
		},
	})
	m.editor = ed
	m.syncEngineTap()
	m.applyPaneGeometry()
	return m, nil
}

// Engine returns the underlying live *nebula.Engine.
func (m *Model) Engine() *nebula.Engine {
	return m.engine
}

// Editor returns the embedded *editor.Model.
func (m *Model) Editor() *editor.Model {
	return m.editor
}

// LastReloadReport returns the most recent live hot-reload report, if any.
func (m *Model) LastReloadReport() *nebula.ReloadReport {
	if m.lastReport == nil {
		return nil
	}
	cp := *m.lastReport
	return &cp
}

// LastSurfaceTTY returns the latest rendered TTY surface snapshot.
func (m *Model) LastSurfaceTTY() string {
	return m.lastTTY
}

func (m *Model) activeRuntimeSpec() *nodegraph.Spec {
	if m.engine == nil {
		return nil
	}
	if sp := m.engine.FlatSpec(); sp != nil {
		return sp
	}
	return m.engine.Spec()
}

func (m *Model) sortedDedicatedTTYIDs(spec *nodegraph.Spec) []string {
	if len(m.dedicatedTTYs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(m.dedicatedTTYs))
	for id, tty := range m.dedicatedTTYs {
		if strings.TrimSpace(tty) != "" {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		var ay, ax, by, bx float64
		if spec != nil {
			if na, ok := spec.Nodes[a]; ok && na.UI != nil {
				ax, ay = na.UI.X, na.UI.Y
			}
			if nb, ok := spec.Nodes[b]; ok && nb.UI != nil {
				bx, by = nb.UI.X, nb.UI.Y
			}
		}
		if c := cmp.Compare(ay, by); c != 0 {
			return c
		}
		if c := cmp.Compare(ax, bx); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return ids
}

func (m *Model) activeSurfaceSummary() string {
	var parts []string
	if m.lastRasterNodeID != "" {
		parts = append(parts, m.lastRasterNodeID)
	}
	for _, id := range m.sortedDedicatedTTYIDs(m.activeRuntimeSpec()) {
		if !slices.Contains(parts, id) {
			parts = append(parts, id)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, " + ")
	}
	return m.lastSurfaceID
}

func (m *Model) pruneRemovedSurfaceState() bool {
	spec := m.activeRuntimeSpec()
	changed := false
	if spec != nil {
		if m.lastRasterNodeID != "" {
			if _, ok := spec.Nodes[m.lastRasterNodeID]; !ok {
				m.hasRasterFrame = false
				m.lastRasterNodeID = ""
				m.lastSurfaceRGBA = nil
				m.lastSurfaceOverlay = nil
				m.rasterCaptionTTY = ""
				changed = true
			}
		}
		for id := range m.dedicatedTTYs {
			if _, ok := spec.Nodes[id]; !ok {
				delete(m.dedicatedTTYs, id)
				changed = true
			}
		}
	}
	if changed {
		m.refreshComposedTTY(spec)
	}
	return changed
}

func (m *Model) refreshComposedTTY(spec *nodegraph.Spec) {
	ids := m.sortedDedicatedTTYIDs(spec)
	if len(ids) > 0 {
		blocks := make([]string, 0, len(ids))
		for _, id := range ids {
			blocks = append(blocks, strings.TrimRight(m.dedicatedTTYs[id], "\n"))
		}
		m.lastTTY = strings.Join(blocks, "\n\n")
		m.lastTTYFromRaster = false
		m.lastTTYNodeID = ids[0]
		if m.lastRasterNodeID != "" {
			m.lastSurfaceID = m.lastRasterNodeID
		} else {
			m.lastSurfaceID = ids[0]
		}
		return
	}
	m.lastTTY = m.rasterCaptionTTY
	m.lastTTYFromRaster = m.rasterCaptionTTY != ""
	m.lastTTYNodeID = m.lastRasterNodeID
	m.lastSurfaceID = m.lastRasterNodeID
}

// LastSurfaceMode returns the latest dynamic presentation mode reported by a raster surface.
func (m *Model) LastSurfaceMode() string {
	return m.lastSurfaceMode
}

// LastSurfaceOverlay returns the latest CellOverlay reported by a raster surface.
func (m *Model) LastSurfaceOverlay() *nebula.CellOverlay {
	return m.lastSurfaceOverlay
}

// ActiveViewerTap returns the node ID currently routed to Studio's right-pane Viewer (or "" when showing the final surface).
func (m *Model) ActiveViewerTap() string {
	return m.activeViewerTapNode()
}

// LastTappedEvent returns the most recent OutletTapEvent captured for nodeID.
func (m *Model) LastTappedEvent(nodeID string) (nebula.OutletTapEvent, bool) {
	ev, ok := m.lastTapEvents[nodeID]
	return ev, ok
}

func (m *Model) syncEngineTap() {
	m.syncEngineTapWithSpec(nil)
}

func (m *Model) syncEngineTapWithSpec(spec *nodegraph.Spec) {
	if m.engine == nil || m.editor == nil {
		return
	}
	if m.editor.Depth() > 0 {
		m.engine.ClearTap()
		return
	}
	if spec == nil {
		spec = m.editor.RootSpec()
	}
	watched := make(map[string]string)
	fullRes := make(map[string]bool)

	for _, id := range m.editor.PreviewExpandedNodes() {
		if _, ok := spec.Nodes[id]; ok {
			watched[id] = "*"
		}
	}
	if activeTap := m.activeViewerTapNodeWithSpec(spec); activeTap != "" {
		watched[activeTap] = "*"
		fullRes[activeTap] = true
	}

	if len(watched) == 0 {
		m.engine.ClearTap()
		return
	}
	_, rightW := m.paneWidths()
	ttyCols := max(52, rightW-2)
	m.engine.SetTap(nebula.TapConfig{
		WatchedNodes:     watched,
		FullResNodes:     fullRes,
		MaxPreviewWidth:  256,
		MaxPreviewHeight: 144,
		MaxTTYCols:       ttyCols,
		MaxTTYRows:       24,
		MinInterval:      33 * time.Millisecond,
		ReplayCached:     true,
	}, func(ev nebula.OutletTapEvent) {
		m.pump.pushTap(ev)
	})
}

func (m *Model) viewerHasRaster() bool {
	if tapID := m.activeViewerTapNode(); tapID != "" {
		ev, ok := m.lastTapEvents[tapID]
		return ok && ev.Frame != nil
	}
	return m.hasRasterFrame && m.lastSurfaceRGBA != nil
}

func (m *Model) currentViewerImage() *image.RGBA {
	if tapID := m.activeViewerTapNode(); tapID != "" {
		if ev, ok := m.lastTapEvents[tapID]; ok && ev.Frame != nil {
			img := ev.Frame.RGBA()
			if m.abCompare && m.lastSurfaceRGBA != nil {
				img = composeABFrame(img, m.lastSurfaceRGBA)
			}
			return img
		}
		return nil
	}
	if m.hasRasterFrame && m.lastSurfaceRGBA != nil {
		return m.lastSurfaceRGBA
	}
	return nil
}

func (m *Model) refreshViewerSurface() tea.Cmd {
	var cmds []tea.Cmd
	if geomCmd := m.syncSurfacePicGeometry(); geomCmd != nil {
		cmds = append(cmds, geomCmd)
	}
	if m.surfacePic == nil || !m.lastSurfVisible {
		m.surfaceDirty = false
		return tea.Batch(cmds...)
	}
	if m.surfacePic.Status().Busy && m.surfacePresentedOnce {
		// Backpressure: never cancel an in-flight Kitty/glyph prepare job;
		// ntpicture.PresentedMsg / ErrorMsg will flush the latest frame immediately.
		m.surfaceDirty = true
		return tea.Batch(cmds...)
	}
	img := m.currentViewerImage()
	if img == nil {
		m.surfaceDirty = false
		return tea.Batch(cmds...)
	}
	m.surfaceDirty = false
	cmds = append(cmds, m.surfacePic.SetImageImmutable(img))
	return tea.Batch(cmds...)
}

// DrainEngineEvents immediately pulls any queued surface renders, outlet taps,
// logs, and diagnostics from the running Engine into the Studio model (useful
// for deterministic tests as well as the Bubble Tea event pump).
func (m *Model) DrainEngineEvents() tea.Cmd {
	renders, taps, diags, rawLogs := m.pump.drain()
	var cmds []tea.Cmd

	viewerNeedsRefresh := false
	prevDedicated := !m.lastTTYFromRaster && m.lastTTY != ""
	for _, ev := range renders {
		if ev.Frame != nil {
			m.hasRasterFrame = true
			m.lastRasterNodeID = ev.NodeID
			m.lastSurfaceRGBA = ev.Frame.RGBA()
			m.lastSurfaceMode = ev.RenderMode
			m.lastSurfaceFit = ev.Fit
			m.lastSurfaceOverlay = ev.Overlay
			if ev.Document != nil {
				if ev.TTY != "" && !strings.Contains(ev.TTY, "\x1b_G") {
					m.dedicatedTTYs[ev.NodeID] = ev.TTY
				}
			} else {
				delete(m.dedicatedTTYs, ev.NodeID)
				if ev.TTY != "" && !strings.Contains(ev.TTY, "\x1b_G") {
					m.rasterCaptionTTY = ev.TTY
				} else {
					m.rasterCaptionTTY = ""
				}
			}
			viewerNeedsRefresh = true
			continue
		}
		if ev.TTY != "" {
			if ev.NodeID == m.lastRasterNodeID {
				m.hasRasterFrame = false
				m.lastRasterNodeID = ""
				m.lastSurfaceRGBA = nil
				m.lastSurfaceOverlay = nil
				m.rasterCaptionTTY = ""
			}
			if !strings.Contains(ev.TTY, "\x1b_G") {
				m.dedicatedTTYs[ev.NodeID] = ev.TTY
			}
			viewerNeedsRefresh = true
		}
	}
	if m.pruneRemovedSurfaceState() {
		viewerNeedsRefresh = true
	} else if len(renders) > 0 {
		m.refreshComposedTTY(m.activeRuntimeSpec())
	}
	nowDedicated := !m.lastTTYFromRaster && m.lastTTY != ""
	if prevDedicated != nowDedicated {
		viewerNeedsRefresh = true
	}

	activeTap := m.activeViewerTapNode()
	var touchedTapNodes []string
	for _, ev := range taps {
		if _, seen := m.lastTapEvents[ev.NodeID]; !seen || !slices.Contains(touchedTapNodes, ev.NodeID) {
			touchedTapNodes = append(touchedTapNodes, ev.NodeID)
		}
		m.lastTapEvents[ev.NodeID] = ev
		if ev.HasNumeric {
			ring := append(m.tapSparklines[ev.NodeID], ev.Numeric)
			if len(ring) > 48 {
				ring = ring[len(ring)-48:]
			}
			m.tapSparklines[ev.NodeID] = ring
		}
		if ev.NodeID == activeTap {
			viewerNeedsRefresh = true
		}
		m.dockDirty = true
	}
	slices.Sort(touchedTapNodes)
	for _, nodeID := range touchedTapNodes {
		ev := m.lastTapEvents[nodeID]
		if m.editor != nil && m.editor.IsNodePreviewExpanded(nodeID) {
			var thumb *image.RGBA
			if ev.Frame != nil {
				thumb = nebula.DownscaleRGBA(ev.Frame.RGBA(), 128, 72)
			}
			cmds = append(cmds, m.editor.SetNodePreview(nodeID, editor.NodePreview{
				Image:   thumb,
				Lines:   ev.Lines,
				Summary: ev.Summary,
				Outlet:  ev.Outlet,
				Active:  true,
			}))
		}
	}

	if viewerNeedsRefresh {
		cmds = append(cmds, m.refreshViewerSurface())
	}

	for _, d := range diags {
		entry := fmt.Sprintf("[%s] %s: %s", d.Level, d.NodeID, d.Message)
		if d.Err != nil {
			entry += ": " + d.Err.Error()
		}
		m.diagHistory = appendBounded(m.diagHistory, entry, 24)
		m.dockDirty = true
	}

	if rawLogs != "" {
		// Split last few non-empty lines from surface/log or TTY output when no NTHTML TTY is set.
		lines := strings.Split(strings.TrimRight(rawLogs, "\n"), "\n")
		if len(lines) > 12 {
			lines = lines[len(lines)-12:]
		}
		m.logHistory = lines
		m.dockDirty = true
	}

	return tea.Batch(cmds...)
}

// TriggerSources injects an immediate bang event into any source node exposing
// a "trigger" event inlet (such as source/http@1) or a "tick" event outlet
// (such as source/timer@1) so live edits reflect on surfaces immediately.
func (m *Model) TriggerSources() {
	spec := m.engine.Spec()
	if spec == nil {
		return
	}
	reg := m.catalog.SharedRegistry()
	for _, id := range spec.SortedNodeIDs() {
		nspec := spec.Nodes[id]
		def, ok := reg.Lookup(nspec.Type)
		if !ok {
			continue
		}
		if in, hasTrigger := def.Inlet("trigger"); hasTrigger && in.Type.Base == nodegraph.BaseEvent {
			_ = m.engine.SendInput(m.runCtx, id, "trigger", nebula.BangValue())
			continue
		}
		for _, out := range def.Outlets {
			if out.Type.Base == nodegraph.BaseEvent && nspec.Type.Namespace == nodegraph.NamespaceSource {
				_ = m.engine.Inject(m.runCtx, id, out.Name, nebula.BangValue())
			}
		}
	}
}

// SaveSpec writes the canonical diff-stable YAML representation of the current
// editor Spec to SpecPath via atomic temp-file rename.
func (m *Model) SaveSpec() error {
	if m.cfg.OnSave == nil && m.cfg.SpecPath == "" {
		return fmt.Errorf("studio: no spec file path configured")
	}
	if m.editor.Depth() > 0 && strings.TrimSpace(m.cfg.PersistLibraryDir) != "" {
		if _, err := nodes.SaveComponentToDir(m.cfg.PersistLibraryDir, m.editor.Spec()); err != nil {
			return err
		}
	}
	rootSpec := m.editor.RootSpec()
	data, err := nodegraph.MarshalYAML(rootSpec)
	if err != nil {
		return err
	}
	if m.cfg.OnSave != nil {
		banner, saveErr := m.cfg.OnSave(rootSpec, data)
		if saveErr != nil {
			return saveErr
		}
		m.dirtyDisk = false
		if banner != "" {
			m.statusBanner = banner
		} else {
			m.statusBanner = "Saved canonical YAML"
		}
		return nil
	}
	dir := filepath.Dir(m.cfg.SpecPath)
	tmp := filepath.Join(dir, "."+filepath.Base(m.cfg.SpecPath)+".nebula.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, m.cfg.SpecPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	m.dirtyDisk = false
	m.statusBanner = "Saved canonical YAML -> " + m.cfg.SpecPath
	return nil
}

// Shutdown stops the running Nebula Engine and closes terminal image sessions.
func (m *Model) Shutdown() error {
	if m.closed {
		return nil
	}
	m.closed = true
	m.cancelRun()
	err := <-m.runDone
	if m.editor != nil {
		if cmd := m.editor.Close(); cmd != nil {
			_ = cmd()
		}
	}
	if m.surfacePic != nil {
		if cmd := m.surfacePic.Close(); cmd != nil {
			_ = cmd()
		}
	}
	if m.session != nil {
		m.session.Close()
	}
	return err
}

func (m *Model) waitNextEngineEvent() tea.Cmd {
	runCtx := m.runCtx
	notify := m.pump.notify
	return func() tea.Msg {
		if runtime.GOOS == "js" {
			// Coalesce burst emissions (~60 Hz ceiling) via a host JS macrotask so Go's
			// js/wasm scheduler always yields back to browser/Node I/O between redraws.
			if err := nebula.SleepYield(runCtx, 16*time.Millisecond); err != nil {
				return nil
			}
			select {
			case <-runCtx.Done():
				return nil
			case <-notify:
				return pumpTickMsg{}
			default:
			}
			if err := nebula.SleepYield(runCtx, 100*time.Millisecond); err != nil {
				return nil
			}
			return pumpTickMsg{}
		}
		select {
		case <-runCtx.Done():
			return nil
		case <-notify:
			return pumpTickMsg{}
		case <-time.After(120 * time.Millisecond):
			return pumpTickMsg{}
		}
	}
}

func (m *Model) syncMouseCmd(normalize bool) tea.Cmd {
	if m.exiting {
		return nil
	}
	m.lastMouseSync = time.Now()
	if normalize {
		return tea.Raw(normalizeMouseAndFocusCSI)
	}
	return tea.Raw(syncMouseAndFocusCSI)
}

func (m *Model) quit() tea.Cmd {
	if m.exiting {
		return nil
	}
	m.exiting = true
	m.draggingDivider = false
	var edClose, surfClose tea.Cmd
	if m.editor != nil {
		edClose = m.editor.Close()
	}
	if m.surfacePic != nil {
		surfClose = m.surfacePic.Close()
	}
	m.cancelRun()
	return tea.Sequence(
		tea.Batch(edClose, surfClose, tea.Raw(resetMouseAndFocusCSI)),
		settleMouse,
		tea.Quit,
	)
}

// Init implements tea.Model.
func (m *Model) Init() tea.Cmd {
	var cmds []tea.Cmd
	cmds = append(cmds, m.syncMouseCmd(true))
	if m.session != nil {
		cmds = append(cmds, m.session.Init())
	}
	if m.editor != nil {
		cmds = append(cmds, m.editor.Init())
	}
	if m.surfacePic != nil {
		cmds = append(cmds, m.surfacePic.Init())
	}
	if benchCmd := m.scheduleBenchStart(); benchCmd != nil {
		cmds = append(cmds, benchCmd)
	}
	cmds = append(cmds, m.waitNextEngineEvent())
	return tea.Batch(cmds...)
}

// Update implements tea.Model.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.exiting {
		switch msg.(type) {
		case pumpTickMsg,
			tea.WindowSizeMsg,
			tea.FocusMsg,
			tea.BlurMsg,
			tea.ResumeMsg,
			tea.KeyPressMsg,
			tea.KeyReleaseMsg,
			tea.MouseClickMsg,
			tea.MouseMotionMsg,
			tea.MouseReleaseMsg,
			tea.MouseWheelMsg:
			return m, nil
		}
	}

	var cmds []tea.Cmd

	// Forward terminal capability & image preparation events to shared session + surfacePic.
	if m.surfacePic != nil {
		if cmd := m.surfacePic.Update(msg); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	switch ev := msg.(type) {
	case ntpicture.PresentedMsg:
		if m.surfacePic != nil && ev.Owner == m.surfacePic {
			m.surfacePresentedOnce = true
			if m.surfaceDirty && !m.surfacePic.Status().Busy {
				cmds = append(cmds, m.refreshViewerSurface())
			}
			return m, tea.Batch(cmds...)
		}

	case ntpicture.ErrorMsg:
		if m.surfacePic != nil && ev.Owner == m.surfacePic {
			if m.surfaceDirty && !m.surfacePic.Status().Busy {
				cmds = append(cmds, m.refreshViewerSurface())
			}
			return m, tea.Batch(cmds...)
		}

	case remoteActionMsg:
		if ev.fn != nil {
			cmds = append(cmds, ev.fn(m))
		}
		return m, tea.Batch(cmds...)

	case benchStartMsg:
		cmds = append(cmds, m.handleBenchStart())
		return m, tea.Batch(cmds...)

	case benchStepMsg:
		cmds = append(cmds, m.handleBenchStep(ev.step))
		return m, tea.Batch(cmds...)

	case benchFinishMsg:
		return m, m.quit()

	case pumpTickMsg:
		cmds = append(cmds, m.DrainEngineEvents(), m.waitNextEngineEvent())
		if time.Since(m.lastMouseSync) >= mouseKeepaliveEvery {
			cmds = append(cmds, m.syncMouseCmd(false))
		}
		return m, tea.Batch(cmds...)

	case viewerCamSettleMsg:
		cmds = append(cmds, m.handleViewerCamSettle(ev))
		return m, tea.Batch(cmds...)

	case tea.FocusMsg, tea.ResumeMsg:
		cmds = append(cmds, m.syncMouseCmd(false))
		return m, tea.Batch(cmds...)

	case tea.WindowSizeMsg:
		m.cols = max(20, ev.Width)
		m.rows = max(4, ev.Height)
		m.draggingDivider = false
		cmds = append(cmds, m.applyPaneGeometry(), m.syncMouseCmd(false))
		if m.session != nil {
			cmds = append(cmds, tea.Raw("\x1b[16t"))
		}
		return m, tea.Batch(cmds...)

	case tea.KeyPressMsg:
		key := ev.String()
		if key == "ctrl+c" || (key == "q" && !m.editor.WantCaptureKeyboard() && !m.dockWantKeyboard()) {
			return m, m.quit()
		}
		if key == "ctrl+s" && !m.editor.WantCaptureKeyboard() {
			if err := m.SaveSpec(); err != nil {
				m.statusBanner = "Save failed: " + err.Error()
			}
			return m, nil
		}
		if m.dockWantKeyboard() {
			m.dockUI.ProcessInput(ev)
			cmds = append(cmds, m.stepParamsDock())
			if key == "esc" {
				m.blurParamsDock()
			}
			return m, tea.Batch(cmds...)
		}
		if !m.editor.WantCaptureKeyboard() {
			if m.focusRightPane && m.showParamsDock && m.dockUI != nil && m.dockUI.Focus != 0 {
				switch key {
				case "left", "right", "enter", " ", "esc":
					m.dockUI.ProcessInput(ev)
					cmds = append(cmds, m.stepParamsDock())
					if key == "esc" {
						m.blurParamsDock()
					}
					return m, tea.Batch(cmds...)
				}
			}
			switch key {
			case "\\", "F":
				m.draggingDivider = false
				m.layout = (m.layout + 1) % 3
				cmds = append(cmds, m.applyPaneGeometry())
				return m, tea.Batch(cmds...)
			case "tab":
				if m.layout == LayoutSplit {
					m.focusRightPane = !m.focusRightPane
					m.dockDirty = true
					return m, nil
				}
			case "b":
				m.TriggerSources()
				m.statusBanner = "Triggered live event sources"
				m.dockDirty = true
				return m, nil
			case "ctrl+p":
				m.TogglePinParamNode()
				return m, nil
			case "p":
				if m.focusRightPane || m.layout == LayoutOutputFull {
					m.TogglePinParamNode()
					return m, nil
				}
			case "T":
				cmds = append(cmds, m.ToggleFollowSelectionTap())
				return m, tea.Batch(cmds...)
			case "m":
				cmds = append(cmds, m.ToggleABCompare())
				return m, tea.Batch(cmds...)
			case "D":
				cmds = append(cmds, m.ToggleParamsDock())
				return m, tea.Batch(cmds...)
			}
			if m.layout == LayoutOutputFull {
				switch key {
				case "t":
					if id := m.paramDockNodeID(); id != "" && m.editor != nil {
						cmds = append(cmds, m.editor.ToggleViewerNode(id), m.refreshViewerSurface())
						return m, tea.Batch(cmds...)
					}
				case "j", "down":
					m.scrollY++
					return m, nil
				case "k", "up":
					m.scrollY = max(0, m.scrollY-1)
					return m, nil
				case "0", "home":
					m.scrollY = 0
					return m, nil
				}
			} else if m.focusRightPane {
				switch key {
				case "j", "down":
					m.scrollY++
					return m, nil
				case "k", "up":
					m.scrollY = max(0, m.scrollY-1)
					return m, nil
				case "home":
					m.scrollY = 0
					return m, nil
				}
			}
		}

	case tea.MouseClickMsg:
		mev := ev.Mouse()
		mx, my := mev.X, mev.Y
		solved := m.ShellLayout()
		// 1. Studio top bar button clicks (row 0).
		if tbRect, ok := solved.OuterRect(m.shell.topbarID); ok && tbRect.Contains(mx, my) && mev.Button == tea.MouseLeft {
			m.blurParamsDock()
			if len(m.topButtons) == 0 {
				_ = m.renderStudioBar(m.cols)
			}
			for _, btn := range m.topButtons {
				if mx >= btn.startCol && mx < btn.endCol {
					return m, m.executeStudioButton(btn.id)
				}
			}
			return m, nil
		}
		if dx, dy, dw, dh, ok := m.dockScreenBounds(); ok && mx >= dx && mx < dx+dw && my >= dy && my < dy+dh {
			m.focusRightPane = true
			m.syncDockGeometry()
			m.dockUI.ProcessInput(ev)
			cmds = append(cmds, m.stepParamsDock())
			return m, tea.Batch(cmds...)
		}
		m.blurParamsDock()
		if m.layout == LayoutSplit {
			// 2. Draggable vertical divider (or double-click divider to reset split ratio).
			if spRect, ok := solved.OuterRect(m.shell.splitterID); ok && spRect.Contains(mx, my) && mev.Button == tea.MouseLeft {
				now := time.Now()
				if !m.lastDividerClick.IsZero() && now.Sub(m.lastDividerClick) <= 420*time.Millisecond {
					m.lastDividerClick = time.Time{}
					m.customRightCols = 0
					m.draggingDivider = false
					return m, m.applyPaneGeometry()
				}
				m.lastDividerClick = now
				m.draggingDivider = true
				return m, nil
			}
		}
		if handled, vcmd := m.handleViewerMouseClick(mev); handled {
			cmds = append(cmds, vcmd)
			return m, tea.Batch(cmds...)
		}
		if m.layout == LayoutSplit {
			if vwRect, ok := solved.OuterRect(m.shell.viewerID); ok && vwRect.Contains(mx, my) {
				m.focusRightPane = true
				return m, nil
			}
			m.focusRightPane = false
		}

	case tea.MouseMotionMsg:
		mev := ev.Mouse()
		mx, my := mev.X, mev.Y
		if m.draggingDivider {
			if m.layout == LayoutSplit && m.cols >= 76 {
				newRight := m.cols - mx - 1
				newRight = max(28, min(m.cols-44, newRight))
				if newRight != m.customRightCols {
					m.customRightCols = newRight
					return m, m.applyPaneGeometry()
				}
			}
			return m, nil
		}
		if handled, vcmd := m.handleViewerMouseMotion(mev); handled {
			cmds = append(cmds, vcmd)
			return m, tea.Batch(cmds...)
		}
		if m.editor != nil && m.editor.IsDragging() {
			// Let active canvas drag complete uninterrupted even if cursor crosses into dock.
		} else if m.dockUI != nil && (m.dockUI.Active != 0 || m.dockUI.Input.MouseDown) {
			if _, _, ok := m.syncDockGeometry(); ok {
				m.dockUI.ProcessInput(ev)
				cmds = append(cmds, m.stepParamsDock())
			} else {
				m.blurParamsDock()
			}
			return m, tea.Batch(cmds...)
		} else if dx, dy, dw, dh, ok := m.dockScreenBounds(); ok && mx >= dx && mx < dx+dw && my >= dy && my < dy+dh {
			m.syncDockGeometry()
			m.dockUI.ProcessInput(ev)
			cmds = append(cmds, m.stepParamsDock())
			return m, tea.Batch(cmds...)
		}

	case tea.MouseReleaseMsg:
		mev := ev.Mouse()
		mx, my := mev.X, mev.Y
		if m.draggingDivider {
			m.draggingDivider = false
			return m, nil
		}
		if handled, vcmd := m.handleViewerMouseRelease(); handled {
			cmds = append(cmds, vcmd)
			return m, tea.Batch(cmds...)
		}
		if m.editor != nil && m.editor.IsDragging() {
			// Always deliver MouseReleaseMsg to editor to finish its active canvas drag.
		} else if m.dockUI != nil && (m.dockUI.Active != 0 || m.dockUI.Input.MouseDown) {
			if _, _, ok := m.syncDockGeometry(); ok {
				m.dockUI.ProcessInput(ev)
				cmds = append(cmds, m.stepParamsDock())
			} else {
				m.blurParamsDock()
			}
			m.dockSliderUndoRecorded = false
			return m, tea.Batch(cmds...)
		} else if dx, dy, dw, dh, ok := m.dockScreenBounds(); ok && mx >= dx && mx < dx+dw && my >= dy && my < dy+dh {
			m.syncDockGeometry()
			m.dockUI.ProcessInput(ev)
			cmds = append(cmds, m.stepParamsDock())
			m.dockSliderUndoRecorded = false
			return m, tea.Batch(cmds...)
		}

	case tea.MouseWheelMsg:
		mev := ev.Mouse()
		if dx, dy, dw, dh, ok := m.dockScreenBounds(); ok && mev.X >= dx && mev.X < dx+dw && mev.Y >= dy && mev.Y < dy+dh {
			m.syncDockGeometry()
			m.dockUI.ProcessInput(ev)
			cmds = append(cmds, m.stepParamsDock())
			return m, tea.Batch(cmds...)
		}
		if handled, vcmd := m.handleViewerMouseWheel(mev); handled {
			cmds = append(cmds, vcmd)
			return m, tea.Batch(cmds...)
		}
		solved := m.ShellLayout()
		if vwRect, ok := solved.OuterRect(m.shell.viewerID); ok && vwRect.Contains(mev.X, mev.Y) {
			switch mev.Button {
			case tea.MouseWheelUp:
				m.scrollY = max(0, m.scrollY-3)
			case tea.MouseWheelDown:
				m.scrollY += 3
			}
			return m, nil
		}
		if edRect, ok := solved.OuterRect(m.shell.editorID); ok && edRect.Contains(mev.X, mev.Y) && m.layout == LayoutSplit {
			m.focusRightPane = false
		}
	}

	// Forward user input events to the Graph Editor when visible, and ALWAYS
	// forward async ntpicture / terminal session events even while in
	// LayoutOutputFull so in-flight canvas jobs never orphan or deadlock Busy.
	if m.editor != nil {
		isInput := isStudioInputOrResizeMsg(msg)
		if !isInput || (m.layout != LayoutOutputFull && !isWindowSizeMsg(msg)) {
			prevTap := m.activeViewerTapNode()
			_, cmd := m.editor.Update(msg)
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
			if m.activeViewerTapNode() != prevTap {
				cmds = append(cmds, m.refreshViewerSurface())
			}
		}
	}

	return m, tea.Batch(cmds...)
}

func isWindowSizeMsg(msg tea.Msg) bool {
	_, ok := msg.(tea.WindowSizeMsg)
	return ok
}

func isStudioInputOrResizeMsg(msg tea.Msg) bool {
	switch msg.(type) {
	case tea.WindowSizeMsg,
		tea.KeyPressMsg,
		tea.KeyReleaseMsg,
		tea.MouseClickMsg,
		tea.MouseMotionMsg,
		tea.MouseReleaseMsg,
		tea.MouseWheelMsg:
		return true
	default:
		return false
	}
}

func (m *Model) executeStudioButton(id string) tea.Cmd {
	switch id {
	case "save":
		if err := m.SaveSpec(); err != nil {
			m.statusBanner = "Save failed: " + err.Error()
		}
		m.dockDirty = true
		return nil
	case "bang":
		m.TriggerSources()
		m.statusBanner = "Triggered live event sources"
		m.dockDirty = true
		return nil
	case "follow":
		return m.ToggleFollowSelectionTap()
	case "ab":
		return m.ToggleABCompare()
	case "dock":
		return m.ToggleParamsDock()
	case "split":
		m.draggingDivider = false
		m.layout = LayoutSplit
		return m.applyPaneGeometry()
	case "graph":
		m.draggingDivider = false
		m.layout = LayoutGraphFull
		return m.applyPaneGeometry()
	case "output":
		m.draggingDivider = false
		m.layout = LayoutOutputFull
		return m.applyPaneGeometry()
	}
	return nil
}

func (m *Model) bodyHeight() int {
	if wsRect, ok := m.ShellLayout().OuterRect(m.shell.workspaceID); ok && wsRect.Height > 0 {
		return wsRect.Height
	}
	return max(3, m.rows-1)
}

func (m *Model) paneWidths() (leftCols, rightCols int) {
	solved := m.ShellLayout()
	if edRect, ok := solved.ContentRect(m.shell.editorID); ok {
		leftCols = edRect.Width
	}
	if vwRect, ok := solved.OuterRect(m.shell.viewerID); ok {
		rightCols = vwRect.Width
	}
	return leftCols, rightCols
}

func (m *Model) applyPaneGeometry() tea.Cmd {
	solved := m.ShellLayout()
	var cmds []tea.Cmd

	if m.editor != nil {
		if edRect, ok := solved.ContentRect(m.shell.editorID); ok && !edRect.Empty() {
			m.editor.SetScreenOffset(edRect.X, edRect.Y)
			cmds = append(cmds, m.editor.SetSize(edRect.Width, edRect.Height))
		} else if m.editor.Picture() != nil {
			cmds = append(cmds, m.editor.Picture().SetVisible(false))
		}
	}

	m.syncDockGeometry()
	if surfCmd := m.syncSurfacePicGeometry(); surfCmd != nil {
		cmds = append(cmds, surfCmd)
	}
	return tea.Batch(cmds...)
}

func (m *Model) syncSurfacePicGeometry() tea.Cmd {
	if m.surfacePic == nil {
		return nil
	}
	solved := m.ShellLayout()
	cntRect, cntVis := solved.ContentRect(m.shell.viewerContentID)
	wantVis := cntVis && !cntRect.Empty() && m.viewerHasRaster()
	if !wantVis {
		if !m.lastSurfVisible {
			return nil
		}
		m.lastSurfVisible = false
		m.lastSurfCols = 0
		m.lastSurfRows = 0
		return m.surfacePic.SetVisible(false)
	}

	contentRows := cntRect.Height
	previewCols := max(8, cntRect.Width-2)
	previewRows := max(3, contentRows)
	if m.activeViewerTapNode() == "" && !m.lastTTYFromRaster && m.lastTTY != "" {
		previewRows = max(3, contentRows/2)
	}

	var cmds []tea.Cmd
	if !m.lastSurfVisible {
		m.lastSurfVisible = true
		cmds = append(cmds, m.surfacePic.SetVisible(true))
	}

	wantMode := "auto"
	wantFit := "contain"
	if m.activeViewerTapNode() == "" && !m.abCompare {
		if m.lastSurfaceMode != "" {
			wantMode = m.lastSurfaceMode
		}
		if m.lastSurfaceFit != "" {
			wantFit = m.lastSurfaceFit
		}
	}
	oversized := previewCols > 297 || previewRows > 297
	if oversized {
		wantMode = "glyph"
	}
	applyMode := func() {
		if wantMode != m.appliedPicMode {
			m.appliedPicMode = wantMode
			switch wantMode {
			case "glyph", "halfblock":
				cmds = append(cmds, m.surfacePic.SetMode(ntpicture.PictureGlyph))
			case "kitty":
				cmds = append(cmds, m.surfacePic.SetMode(ntpicture.PictureKitty))
			default:
				cmds = append(cmds, m.surfacePic.SetMode(ntpicture.PictureAuto))
			}
		}
	}
	if oversized {
		// Switch out of Kitty before growing past the 297-cell placeholder grid.
		applyMode()
	}
	if previewCols != m.lastSurfCols || previewRows != m.lastSurfRows {
		m.lastSurfCols = previewCols
		m.lastSurfRows = previewRows
		cmds = append(cmds, m.surfacePic.SetSize(previewCols, previewRows))
	}
	if !oversized {
		// Shrink cell dimensions first so restoring Kitty passes geometry validation.
		applyMode()
	}
	if wantFit != m.appliedPicFit {
		m.appliedPicFit = wantFit
		switch wantFit {
		case "cover":
			cmds = append(cmds, m.surfacePic.SetFit(ntpicture.FitCover))
		case "fill":
			cmds = append(cmds, m.surfacePic.SetFit(ntpicture.FitFill))
		default:
			cmds = append(cmds, m.surfacePic.SetFit(ntpicture.FitContain))
		}
	}
	return tea.Batch(cmds...)
}

// View implements tea.Model.
func (m *Model) View() tea.View {
	topBar := m.renderStudioBar(m.cols)
	bodyH := m.bodyHeight()
	leftW, rightW := m.paneWidths()

	var body string
	switch {
	case leftW > 0 && rightW > 0:
		leftView := m.editor.View()
		divider := renderVerticalDivider(bodyH, m.focusRightPane || m.draggingDivider)
		rightView := m.renderOutputPane(rightW, bodyH)
		body = lipgloss.JoinHorizontal(lipgloss.Top, leftView, divider, rightView)
	case leftW > 0:
		body = m.editor.View()
	default:
		body = m.renderOutputPane(rightW, bodyH)
	}

	v := tea.NewView(topBar + "\n" + body)
	v.AltScreen = true
	if m.exiting {
		v.MouseMode = tea.MouseModeNone
		v.ReportFocus = false
	} else {
		v.MouseMode = tea.MouseModeCellMotion
		v.ReportFocus = true
	}
	return v
}

func (m *Model) renderStudioBar(width int) string {
	stats := m.engine.Stats()
	dirtyMark := ""
	if m.dirtyDisk {
		dirtyMark = "*"
	}
	left := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("#020617")).
		Background(lipgloss.Color("#38BDF8")).
		Padding(0, 1).
		Render("NEBULA STUDIO")

	type pillDef struct {
		id     string
		label  string
		active bool
	}
	pills := []pillDef{
		{id: "split", label: "Split", active: m.layout == LayoutSplit},
		{id: "graph", label: "Graph", active: m.layout == LayoutGraphFull},
		{id: "output", label: "Output", active: m.layout == LayoutOutputFull},
		{id: "follow", label: "Follow", active: m.followSelectionTap},
		{id: "ab", label: "A/B", active: m.abCompare},
		{id: "dock", label: "Dock", active: m.showParamsDock},
		{id: "bang", label: "⚡Bang"},
		{id: "save", label: "Save" + dirtyMark},
	}

	curCol := ansi.StringWidth(left)
	m.topButtons = m.topButtons[:0]
	parts := []string{left}
	for _, p := range pills {
		txt := " " + p.label + " "
		pw := ansi.StringWidth(txt)
		if curCol+pw+1 > width {
			break
		}
		bg := "#1E293B"
		fg := "#CBD5E1"
		bold := false
		if p.active {
			bg = "#334155"
			fg = "#38BDF8"
			bold = true
		}
		spacer := lipgloss.NewStyle().Background(lipgloss.Color("#020617")).Render(" ")
		pill := lipgloss.NewStyle().Bold(bold).Foreground(lipgloss.Color(fg)).Background(lipgloss.Color(bg)).Render(txt)
		parts = append(parts, spacer, pill)
		curCol += 1
		m.topButtons = append(m.topButtons, topBarButton{
			id:       p.id,
			startCol: curCol,
			endCol:   curCol + pw,
		})
		curCol += pw
	}

	if rem := width - curCol; rem > 4 {
		fileLabel := m.cfg.SpecPath
		if fileLabel == "" {
			fileLabel = m.editor.RootSpec().Name + ".yaml"
		}
		telemetry := fmt.Sprintf("  %s%s │ frames:%d reloads:%d renders:%d faults:%d",
			filepath.Base(fileLabel), dirtyMark, stats.Frames, stats.Reloads, stats.SurfaceRenders, stats.FaultedNodes)
		telemetry = ansi.Truncate(telemetry, rem, "…")
		right := lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8")).
			Background(lipgloss.Color("#020617")).
			Render(telemetry)
		parts = append(parts, right)
	}

	row := lipgloss.JoinHorizontal(lipgloss.Center, parts...)
	if ansi.StringWidth(row) > width {
		row = ansi.Truncate(row, width, "")
	}
	return clampSingleLine(lipgloss.NewStyle().
		Width(width).
		MaxWidth(width).
		Background(lipgloss.Color("#020617")).
		Render(row))
}

func renderVerticalDivider(height int, rightFocused bool) string {
	col := "#1E293B"
	if rightFocused {
		col = "#38BDF8"
	}
	s := lipgloss.NewStyle().Foreground(lipgloss.Color(col)).Background(lipgloss.Color("#0B0F19"))
	rows := make([]string, height)
	for i := range rows {
		rows[i] = s.Render("│")
	}
	return strings.Join(rows, "\n")
}

func (m *Model) renderOutputPane(cols, rows int) string {
	if cols <= 0 || rows <= 0 {
		return ""
	}
	activeTap := m.activeViewerTapNode()

	hdrBG := "#1E293B"
	if m.focusRightPane {
		hdrBG = "#0369A1"
	}
	surfTitle := "LIVE NEBULA SURFACE"
	if summary := m.activeSurfaceSummary(); summary != "" {
		surfTitle = fmt.Sprintf("LIVE SURFACE · %s", summary)
	}
	if activeTap != "" {
		hdrBG = "#B45309"
		outletTag := activeTap
		if tapEv, ok := m.lastTapEvents[activeTap]; ok && tapEv.Outlet != "" {
			outletTag = tapEv.NodeID + "." + tapEv.Outlet
		}
		if m.abCompare && m.lastSurfaceRGBA != nil {
			hdrBG = "#0E7490"
			surfName := m.lastRasterNodeID
			if surfName == "" {
				surfName = m.lastSurfaceID
			}
			if surfName == "" {
				surfName = "Surface"
			}
			surfTitle = fmt.Sprintf("A/B COMPARE · %s ⇄ %s", outletTag, surfName)
		} else {
			surfTitle = fmt.Sprintf("TAP VIEWER · %s", outletTag)
		}
	}

	hdr := clampSingleLine(lipgloss.NewStyle().
		Width(cols).
		MaxWidth(cols).
		Bold(true).
		Foreground(lipgloss.Color("#F8FAFC")).
		Background(lipgloss.Color(hdrBG)).
		Padding(0, 1).
		Render(ansi.Truncate(surfTitle, max(1, cols-2), "…")))

	_, contentRows, dockRows := m.rightPaneLayout(rows)

	var surfaceLines []string
	picLineCount := 0
	renderedPic := false
	if activeTap != "" {
		if tapEv, ok := m.lastTapEvents[activeTap]; ok {
			if tapEv.Frame != nil && m.surfacePic != nil && m.surfacePic.View() != "" {
				picLines := strings.Split(m.surfacePic.View(), "\n")
				surfaceLines = append(surfaceLines, picLines...)
				picLineCount = len(picLines)
				renderedPic = true
			}
			if !renderedPic && tapEv.TTY != "" {
				ttyLines := strings.Split(strings.TrimRight(tapEv.TTY, "\n"), "\n")
				surfaceLines = append(surfaceLines, ttyLines...)
			}
		} else {
			surfaceLines = []string{
				fmt.Sprintf("Tapped %q · waiting for outlet emission...", activeTap),
				"Press [b] to trigger event sources or [t] to return to Live Surface.",
			}
		}
	} else {
		if m.hasRasterFrame && m.surfacePic != nil && m.surfacePic.View() != "" {
			picView := m.surfacePic.View()
			if m.lastSurfaceOverlay != nil && m.lastSurfaceOverlay.Active {
				picRows := strings.Count(picView, "\n") + 1
				picView = nebula.CompositeCellOverlay(picView, max(8, cols-2), picRows, m.lastSurfaceOverlay)
			}
			picLines := strings.Split(picView, "\n")
			surfaceLines = append(surfaceLines, picLines...)
			picLineCount = len(picLines)
			renderedPic = true
		}
		if m.lastTTY != "" && (!renderedPic || !m.lastTTYFromRaster) {
			ttyLines := strings.Split(strings.TrimRight(m.lastTTY, "\n"), "\n")
			surfaceLines = append(surfaceLines, ttyLines...)
		} else if !renderedPic && len(m.logHistory) > 0 {
			surfaceLines = append(surfaceLines, m.logHistory...)
		}
		if len(surfaceLines) == 0 {
			surfaceLines = []string{
				"Waiting for first surface render...",
				"Press [b] to trigger event sources.",
			}
		}
	}

	start := min(max(0, len(surfaceLines)-1), max(0, m.scrollY))
	if len(surfaceLines) <= contentRows {
		start = 0
	}
	visible := surfaceLines[start:min(len(surfaceLines), start+contentRows)]

	lineStyle := lipgloss.NewStyle().
		Width(cols).
		MaxWidth(cols).
		Foreground(lipgloss.Color("#E2E8F0")).
		Background(lipgloss.Color("#0B0F19")).
		Padding(0, 1)

	innerW := max(1, cols-2)
	renderedContent := make([]string, 0, contentRows)
	for i := 0; i < contentRows; i++ {
		raw := ""
		if i < len(visible) {
			raw = visible[i]
			// Preserve Kitty graphics APC/Unicode placeholder lines verbatim when they fit!
			isPicLine := start+i < picLineCount
			if !isPicLine && ansi.StringWidth(raw) > innerW {
				raw = ansi.Truncate(raw, innerW, "…")
			} else if isPicLine && ansi.StringWidth(raw) > innerW {
				raw = ansi.Truncate(raw, innerW, "")
			}
		}
		renderedContent = append(renderedContent, clampSingleLine(lineStyle.Render(raw)))
	}

	if dockRows <= 0 {
		return hdr + "\n" + strings.Join(renderedContent, "\n")
	}
	var dockView string
	if m.showParamsDock {
		dockView = m.renderParamsDock(cols, dockRows)
	} else {
		dockView = m.renderTelemetryBlock(cols, dockRows)
	}
	return hdr + "\n" + strings.Join(renderedContent, "\n") + "\n" + dockView
}

func (m *Model) renderTelemetryBlock(cols, rows int) string {
	hdr := clampSingleLine(lipgloss.NewStyle().
		Width(cols).
		MaxWidth(cols).
		Bold(true).
		Foreground(lipgloss.Color("#94A3B8")).
		Background(lipgloss.Color("#111827")).
		Padding(0, 1).
		Render(ansi.Truncate("HOT-RELOAD & DIAGNOSTICS", max(1, cols-2), "…")))

	var lines []string
	if m.statusBanner != "" {
		lines = append(lines, "⟳ "+m.statusBanner)
	}
	if m.lastReport != nil {
		r := m.lastReport
		lines = append(lines, fmt.Sprintf("kept=%v +added=%v ↻restart=%v -rem=%v",
			r.KeptNodes, r.AddedNodes, r.RestartedNodes, r.RemovedNodes))
	}
	for i := max(0, len(m.logHistory)-2); i < len(m.logHistory); i++ {
		lines = append(lines, "log: "+ansi.Strip(m.logHistory[i]))
	}
	for i := max(0, len(m.diagHistory)-2); i < len(m.diagHistory); i++ {
		lines = append(lines, "diag: "+m.diagHistory[i])
	}
	if len(lines) == 0 {
		lines = append(lines, "Engine running · 0 reloads · 0 diagnostics")
	}

	rowStyle := lipgloss.NewStyle().
		Width(cols).
		MaxWidth(cols).
		Foreground(lipgloss.Color("#94A3B8")).
		Background(lipgloss.Color("#0F172A")).
		Padding(0, 1)

	out := make([]string, 0, rows)
	out = append(out, hdr)
	for i := 0; i < rows-1; i++ {
		txt := ""
		if i < len(lines) {
			txt = ansi.Truncate(lines[i], max(1, cols-2), "…")
		}
		out = append(out, clampSingleLine(rowStyle.Render(txt)))
	}
	return strings.Join(out, "\n")
}

func clampSingleLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx] + "\x1b[0m"
	}
	return s
}

func formatReloadSummary(rep nebula.ReloadReport) string {
	if !rep.RuntimeChanged {
		return fmt.Sprintf("UI/group layout synced (kept %d nodes, 0 restarts)", len(rep.KeptNodes))
	}
	return fmt.Sprintf("Hot-reloaded: kept=%d added=%d restarted=%d removed=%d",
		len(rep.KeptNodes), len(rep.AddedNodes), len(rep.RestartedNodes), len(rep.RemovedNodes))
}

func appendBounded(slice []string, item string, capLimit int) []string {
	slice = append(slice, item)
	if len(slice) > capLimit {
		slice = slice[len(slice)-capLimit:]
	}
	return slice
}
