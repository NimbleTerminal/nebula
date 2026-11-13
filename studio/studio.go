// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package studio implements the interactive Split-Pane Nebula Studio TUI,
// connecting the MIT-licensed ntnodegraph visual editor (internal/nodegraph/editor)
// to a live running Nebula Engine so declarative graph edits hot-reload in real
// time alongside live surface output and runtime telemetry.
package studio

import (
	"bytes"
	"context"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"nimbleterminal.dev/ntpicture"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/nodegraph/editor"
	"nimbleterminal.dev/nebula/nodes"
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
	if len(p.renders) >= 16 {
		p.renders = p.renders[len(p.renders)-15:]
	}
	p.renders = append(p.renders, ev)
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

func (p *engineEventPump) drain() ([]nebula.FrameRenderEvent, []nebula.Diagnostic, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := append([]nebula.FrameRenderEvent(nil), p.renders...)
	p.renders = p.renders[:0]
	d := append([]nebula.Diagnostic(nil), p.diags...)
	p.diags = p.diags[:0]
	logs := p.logBuf.String()
	return r, d, logs
}

type pumpTickMsg struct{}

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

	cols, rows       int
	layout           LayoutMode
	customRightCols  int
	draggingDivider  bool
	lastDividerClick time.Time
	topButtons       []topBarButton
	focusRightPane   bool
	scrollY          int

	lastTTY           string
	lastTTYFromRaster bool
	lastTTYNodeID     string
	lastRasterNodeID  string
	lastSurfaceID     string
	hasRasterFrame    bool
	logHistory        []string
	diagHistory       []string
	lastReport        *nebula.ReloadReport
	statusBanner      string
	dirtyDisk         bool
	bench             benchDragState
	closed            bool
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
	cols := cfg.Width
	if cols <= 0 {
		cols = 128
	}
	rows := cfg.Height
	if rows <= 0 {
		rows = 34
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
		cfg:        cfg,
		catalog:    cat,
		engine:     eng,
		runCtx:     runCtx,
		cancelRun:  cancelRun,
		runDone:    runDone,
		pump:       pump,
		session:    picSession,
		surfacePic: surfPic,
		cols:       cols,
		rows:       rows,
		layout:     cfg.Layout,
	}

	ed := editor.New(eng.Spec(), cat.Registry(), editor.Options{
		BackendProfile: *nebula.BackendProfile(),
		Mode:           cfg.Mode,
		Layout:         cfg.GraphLayout,
		PictureSession: picSession,
		OnPerfEvent:    cfg.OnPerfEvent,
		ShowPerfHUD:    cfg.ShowPerfHUD,
		Width:          cols / 2,
		Height:         rows - 1,
		ShowInspector:  cfg.ShowInspector,
		Commit: func(next *nodegraph.Spec, _ nodegraph.SpecDiff) error {
			rep, reloadErr := eng.Reload(runCtx, next)
			if reloadErr != nil {
				return reloadErr
			}
			m.lastReport = &rep
			m.dirtyDisk = true
			m.statusBanner = formatReloadSummary(rep)
			if cfg.AutoTriggerOnReload && rep.RuntimeChanged {
				m.TriggerSources()
			}
			return nil
		},
	})
	m.editor = ed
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

// DrainEngineEvents immediately pulls any queued surface renders, logs, and
// diagnostics from the running Engine into the Studio model (useful for
// deterministic tests as well as the Bubble Tea event pump).
func (m *Model) DrainEngineEvents() tea.Cmd {
	renders, diags, rawLogs := m.pump.drain()
	var cmds []tea.Cmd

	prevRaster := m.hasRasterFrame
	prevRasterOnly := m.lastTTYFromRaster
	for _, ev := range renders {
		m.lastSurfaceID = ev.NodeID
		if ev.Frame != nil {
			m.hasRasterFrame = true
			m.lastRasterNodeID = ev.NodeID
			dedicatedOtherTTY := m.lastTTY != "" && !m.lastTTYFromRaster && m.lastTTYNodeID != "" && m.lastTTYNodeID != ev.NodeID
			if ev.TTY != "" && !strings.Contains(ev.TTY, "\x1b_G") && !dedicatedOtherTTY {
				m.lastTTY = ev.TTY
				m.lastTTYNodeID = ev.NodeID
				m.lastTTYFromRaster = ev.Document == nil
			} else if ev.TTY == "" && !dedicatedOtherTTY {
				m.lastTTYFromRaster = ev.Document == nil
			}
			if !prevRaster || prevRasterOnly != m.lastTTYFromRaster {
				cmds = append(cmds, m.applyPaneGeometry())
				prevRaster = m.hasRasterFrame
				prevRasterOnly = m.lastTTYFromRaster
			}
			rgba := ev.Frame.RGBA()
			if m.surfacePic != nil {
				cmds = append(cmds, m.surfacePic.SetImageImmutable(rgba))
			}
			continue
		}
		if ev.TTY != "" {
			if ev.NodeID == m.lastRasterNodeID {
				m.hasRasterFrame = false
				m.lastRasterNodeID = ""
			}
			if !strings.Contains(ev.TTY, "\x1b_G") {
				m.lastTTY = ev.TTY
				m.lastTTYNodeID = ev.NodeID
				m.lastTTYFromRaster = false
			}
			if prevRaster != m.hasRasterFrame || prevRasterOnly != m.lastTTYFromRaster {
				cmds = append(cmds, m.applyPaneGeometry())
				prevRaster = m.hasRasterFrame
				prevRasterOnly = m.lastTTYFromRaster
			}
		}
	}
	if m.lastRasterNodeID != "" && m.engine != nil {
		if spec := m.engine.Spec(); spec != nil {
			if _, ok := spec.Nodes[m.lastRasterNodeID]; !ok {
				m.hasRasterFrame = false
				m.lastRasterNodeID = ""
				cmds = append(cmds, m.applyPaneGeometry())
			}
		}
	}

	for _, d := range diags {
		entry := fmt.Sprintf("[%s] %s: %s", d.Level, d.NodeID, d.Message)
		if d.Err != nil {
			entry += ": " + d.Err.Error()
		}
		m.diagHistory = appendBounded(m.diagHistory, entry, 24)
	}

	if rawLogs != "" {
		// Split last few non-empty lines from surface/log or TTY output when no NTHTML TTY is set.
		lines := strings.Split(strings.TrimRight(rawLogs, "\n"), "\n")
		if len(lines) > 12 {
			lines = lines[len(lines)-12:]
		}
		m.logHistory = lines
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
	reg := m.catalog.Registry()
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
	data, err := nodegraph.MarshalYAML(m.editor.Spec())
	if err != nil {
		return err
	}
	if m.cfg.OnSave != nil {
		banner, saveErr := m.cfg.OnSave(m.editor.Spec(), data)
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

// Init implements tea.Model.
func (m *Model) Init() tea.Cmd {
	var cmds []tea.Cmd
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
	var cmds []tea.Cmd

	// Forward terminal capability & image preparation events to shared session + surfacePic.
	if m.surfacePic != nil {
		if cmd := m.surfacePic.Update(msg); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	switch ev := msg.(type) {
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
		edClose := m.editor.Close()
		surfClose := m.surfacePic.Close()
		m.cancelRun()
		return m, tea.Sequence(tea.Batch(edClose, surfClose), tea.Quit)

	case pumpTickMsg:
		cmds = append(cmds, m.DrainEngineEvents(), m.waitNextEngineEvent())
		return m, tea.Batch(cmds...)

	case tea.WindowSizeMsg:
		m.cols = max(40, ev.Width)
		m.rows = max(12, ev.Height)
		cmds = append(cmds, m.applyPaneGeometry())
		return m, tea.Batch(cmds...)

	case tea.KeyPressMsg:
		key := ev.String()
		if key == "ctrl+c" || (key == "q" && !m.editor.WantCaptureKeyboard()) {
			edClose := m.editor.Close()
			surfClose := m.surfacePic.Close()
			m.cancelRun()
			return m, tea.Sequence(tea.Batch(edClose, surfClose), tea.Quit)
		}
		if key == "ctrl+s" && !m.editor.WantCaptureKeyboard() {
			if err := m.SaveSpec(); err != nil {
				m.statusBanner = "Save failed: " + err.Error()
			}
			return m, nil
		}
		if !m.editor.WantCaptureKeyboard() {
			switch key {
			case "\\", "F":
				m.layout = (m.layout + 1) % 3
				cmds = append(cmds, m.applyPaneGeometry())
				return m, tea.Batch(cmds...)
			case "tab":
				if m.layout == LayoutSplit {
					m.focusRightPane = !m.focusRightPane
					return m, nil
				}
			case "b":
				m.TriggerSources()
				m.statusBanner = "Triggered live event sources"
				return m, nil
			}
			if m.layout == LayoutOutputFull {
				switch key {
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
		// 1. Studio top bar button clicks (row 0).
		if my == 0 && mev.Button == tea.MouseLeft {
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
		leftW, _ := m.paneWidths()
		if m.layout == LayoutSplit {
			// 2. Draggable vertical divider (or double-click divider to reset split ratio).
			if absInt(mx-leftW) <= 1 && my >= 1 && mev.Button == tea.MouseLeft {
				// Only intercept exact divider column so canvas edges stay clickable.
				if mx == leftW {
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
			if mx > leftW {
				m.focusRightPane = true
				return m, nil
			}
			m.focusRightPane = false
		}

	case tea.MouseMotionMsg:
		mev := ev.Mouse()
		mx := mev.X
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

	case tea.MouseReleaseMsg:
		if m.draggingDivider {
			m.draggingDivider = false
			return m, nil
		}

	case tea.MouseWheelMsg:
		mev := ev.Mouse()
		leftW, _ := m.paneWidths()
		if m.layout == LayoutOutputFull || (m.layout == LayoutSplit && mev.X > leftW) {
			switch mev.Button {
			case tea.MouseWheelUp:
				m.scrollY = max(0, m.scrollY-3)
			case tea.MouseWheelDown:
				m.scrollY += 3
			}
			return m, nil
		}
		if m.layout == LayoutSplit && mev.X < leftW {
			m.focusRightPane = false
		}
	}

	// Forward input & resize events to the Graph Editor when visible.
	if m.layout != LayoutOutputFull && m.editor != nil {
		if _, isWinSize := msg.(tea.WindowSizeMsg); !isWinSize {
			_, cmd := m.editor.Update(msg)
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
	}

	return m, tea.Batch(cmds...)
}

func (m *Model) executeStudioButton(id string) tea.Cmd {
	switch id {
	case "save":
		if err := m.SaveSpec(); err != nil {
			m.statusBanner = "Save failed: " + err.Error()
		}
		return nil
	case "bang":
		m.TriggerSources()
		m.statusBanner = "Triggered live event sources"
		return nil
	case "split":
		m.layout = LayoutSplit
		return m.applyPaneGeometry()
	case "graph":
		m.layout = LayoutGraphFull
		return m.applyPaneGeometry()
	case "output":
		m.layout = LayoutOutputFull
		return m.applyPaneGeometry()
	}
	return nil
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func (m *Model) paneWidths() (leftCols, rightCols int) {
	switch m.layout {
	case LayoutGraphFull:
		return m.cols, 0
	case LayoutOutputFull:
		return 0, m.cols
	default:
		if m.cols < 76 {
			return m.cols, 0
		}
		rightW := max(32, min(58, (m.cols*2)/5))
		if m.customRightCols > 0 {
			rightW = max(28, min(m.cols-44, m.customRightCols))
		}
		return m.cols - rightW - 1, rightW
	}
}

func (m *Model) applyPaneGeometry() tea.Cmd {
	leftW, rightW := m.paneWidths()
	bodyH := max(6, m.rows-1) // 1 top studio bar
	var cmds []tea.Cmd

	if m.editor != nil {
		m.editor.SetScreenOffset(0, 1)
		if leftW > 0 {
			cmds = append(cmds, m.editor.SetSize(leftW, bodyH))
		} else if m.editor.Picture() != nil {
			cmds = append(cmds, m.editor.Picture().SetVisible(false))
		}
	}

	if m.surfacePic != nil {
		if rightW > 0 && m.hasRasterFrame {
			previewRows := max(4, bodyH/2-2)
			if m.lastTTYFromRaster || m.lastTTY == "" {
				telemRows := min(7, max(4, bodyH/4))
				previewRows = max(6, bodyH-1-telemRows-1)
			}
			cmds = append(cmds, m.surfacePic.SetVisible(true), m.surfacePic.SetSize(max(8, rightW-2), previewRows))
		} else {
			cmds = append(cmds, m.surfacePic.SetVisible(false))
		}
	}
	return tea.Batch(cmds...)
}

// View implements tea.Model.
func (m *Model) View() tea.View {
	topBar := m.renderStudioBar(m.cols)
	bodyH := max(6, m.rows-1)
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
	v.MouseMode = tea.MouseModeCellMotion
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
		{id: "bang", label: "⚡Bang"},
		{id: "save", label: "Save" + dirtyMark},
	}

	curCol := lipgloss.Width(left)
	m.topButtons = m.topButtons[:0]
	parts := []string{left}
	for _, p := range pills {
		txt := " " + p.label + " "
		pw := len([]rune(txt))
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

	fileLabel := m.cfg.SpecPath
	if fileLabel == "" {
		fileLabel = m.editor.Spec().Name + ".yaml"
	}
	telemetry := fmt.Sprintf("  %s%s │ frames:%d reloads:%d renders:%d faults:%d",
		filepath.Base(fileLabel), dirtyMark, stats.Frames, stats.Reloads, stats.SurfaceRenders, stats.FaultedNodes)

	right := lipgloss.NewStyle().
		Foreground(lipgloss.Color("#94A3B8")).
		Render(telemetry)
	parts = append(parts, right)

	row := lipgloss.JoinHorizontal(lipgloss.Center, parts...)
	return lipgloss.NewStyle().
		Width(width).
		MaxWidth(width).
		Background(lipgloss.Color("#020617")).
		Render(row)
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
	hdrBG := "#1E293B"
	if m.focusRightPane {
		hdrBG = "#0369A1"
	}
	surfTitle := "LIVE NEBULA SURFACE"
	if m.lastSurfaceID != "" {
		surfTitle = fmt.Sprintf("LIVE SURFACE · %s", m.lastSurfaceID)
	}
	hdr := lipgloss.NewStyle().
		Width(cols).
		MaxWidth(cols).
		Bold(true).
		Foreground(lipgloss.Color("#F8FAFC")).
		Background(lipgloss.Color(hdrBG)).
		Padding(0, 1).
		Render(surfTitle)

	telemRows := min(7, max(4, rows/4))
	contentRows := max(2, rows-1-telemRows)

	var surfaceLines []string
	renderedPic := false
	if m.hasRasterFrame && m.surfacePic != nil && m.surfacePic.View() != "" {
		picLines := strings.Split(m.surfacePic.View(), "\n")
		surfaceLines = append(surfaceLines, picLines...)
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

	renderedContent := make([]string, 0, contentRows)
	for i := 0; i < contentRows; i++ {
		raw := ""
		if i < len(visible) {
			raw = ansi.Truncate(visible[i], max(1, cols-2), "…")
		}
		renderedContent = append(renderedContent, lineStyle.Render(raw))
	}

	telem := m.renderTelemetryBlock(cols, telemRows)
	return hdr + "\n" + strings.Join(renderedContent, "\n") + "\n" + telem
}

func (m *Model) renderTelemetryBlock(cols, rows int) string {
	hdr := lipgloss.NewStyle().
		Width(cols).
		MaxWidth(cols).
		Bold(true).
		Foreground(lipgloss.Color("#94A3B8")).
		Background(lipgloss.Color("#111827")).
		Padding(0, 1).
		Render("HOT-RELOAD & DIAGNOSTICS")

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
		out = append(out, rowStyle.Render(txt))
	}
	return strings.Join(out, "\n")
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
