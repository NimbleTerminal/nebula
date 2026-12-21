// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"image/color"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/term"
	"nimbleterminal.dev/ntpicture"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func isInteractiveTerminal(stdin io.Reader, stdout io.Writer) bool {
	inFd, okIn := stdin.(interface{ Fd() uintptr })
	outFd, okOut := stdout.(interface{ Fd() uintptr })
	return okIn && okOut && term.IsTerminal(inFd.Fd()) && term.IsTerminal(outFd.Fd())
}

type livePumpTickMsg struct{}
type liveEngineDoneMsg struct{}

type liveEventPump struct {
	mu          sync.Mutex
	latestFrame *nebula.FrameRenderEvent
	latestTTYs  map[string]nebula.FrameRenderEvent
	diags       []string
	logs        bytes.Buffer
	status      string
	notify      chan struct{}
}

func newLiveEventPump() *liveEventPump {
	return &liveEventPump{
		latestTTYs: make(map[string]nebula.FrameRenderEvent),
		notify:     make(chan struct{}, 1),
	}
}

func (p *liveEventPump) signal() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *liveEventPump) pushRender(ev nebula.FrameRenderEvent) {
	p.mu.Lock()
	cp := ev
	if ev.Frame != nil {
		p.latestFrame = &cp
		if ev.Document != nil && ev.TTY != "" {
			p.latestTTYs[ev.NodeID] = ev
		} else {
			delete(p.latestTTYs, ev.NodeID)
		}
	} else if ev.TTY != "" {
		p.latestTTYs[ev.NodeID] = ev
		if p.latestFrame != nil && p.latestFrame.NodeID == ev.NodeID {
			p.latestFrame = nil
		}
	}
	p.mu.Unlock()
	p.signal()
}

func (p *liveEventPump) pushDiag(line string) {
	p.mu.Lock()
	if len(p.diags) >= 16 {
		copy(p.diags, p.diags[1:])
		p.diags[len(p.diags)-1] = line
	} else {
		p.diags = append(p.diags, line)
	}
	p.mu.Unlock()
	p.signal()
}

func (p *liveEventPump) setStatus(msg string) {
	p.mu.Lock()
	p.status = msg
	p.mu.Unlock()
	p.signal()
}

func (p *liveEventPump) writeLog(b []byte) (int, error) {
	p.mu.Lock()
	if p.logs.Len()+len(b) > 32*1024 {
		p.logs.Reset()
	}
	n, err := p.logs.Write(b)
	p.mu.Unlock()
	p.signal()
	return n, err
}

func (p *liveEventPump) drain() (frameEv *nebula.FrameRenderEvent, ttyEvs []nebula.FrameRenderEvent, diags []string, rawLogs, status string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	frameEv = p.latestFrame
	p.latestFrame = nil
	if len(p.latestTTYs) > 0 {
		keys := make([]string, 0, len(p.latestTTYs))
		for k := range p.latestTTYs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		ttyEvs = make([]nebula.FrameRenderEvent, 0, len(keys))
		for _, k := range keys {
			ttyEvs = append(ttyEvs, p.latestTTYs[k])
		}
		clear(p.latestTTYs)
	}
	if len(p.diags) > 0 {
		diags = append([]string(nil), p.diags...)
		p.diags = p.diags[:0]
	}
	if p.logs.Len() > 0 {
		rawLogs = p.logs.String()
		p.logs.Reset()
	}
	status = p.status
	p.status = ""
	return frameEv, ttyEvs, diags, rawLogs, status
}

type liveLogWriter struct {
	pump *liveEventPump
}

func (w *liveLogWriter) Write(p []byte) (int, error) {
	return w.pump.writeLog(p)
}

const (
	liveNormalizeMouseAndFocusCSI = "\x1b[?9l\x1b[?1000l\x1b[?1003l\x1b[?1002h\x1b[?1006h\x1b[?1004h"
	liveSyncMouseAndFocusCSI      = "\x1b[?1002h\x1b[?1006h\x1b[?1004h"
	liveResetMouseAndFocusCSI     = "\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l"
	liveMouseKeepaliveEvery       = time.Second
	liveMouseSettle               = 50 * time.Millisecond
)

func settleLiveMouse() tea.Msg {
	time.Sleep(liveMouseSettle)
	return nil
}

type liveRunModel struct {
	eng              *nebula.Engine
	catalog          *nebula.Catalog
	runCtx           context.Context
	cancelRun        context.CancelFunc
	runDone          <-chan struct{}
	pump             *liveEventPump
	session          *ntpicture.TerminalSession
	pic              *ntpicture.Picture
	cols             int
	rows             int
	scrollY          int
	surfaceID        string
	rasterNodeID     string
	rasterCaptionTTY string
	dedicatedTTYs    map[string]string
	surfaceMode      string
	surfaceFit       string
	lastOverlay      *nebula.CellOverlay
	hasRaster        bool
	lastTTY          string
	ttyIsRaster      bool
	logLines         []string
	diagLines        []string
	statusMsg        string
	lastMouseSync    time.Time
	exiting          bool
}

func runGraphAltScreen(
	ctx context.Context,
	spec *nodegraph.Spec,
	specPath string,
	rawInitial []byte,
	cat *nebula.Catalog,
	policy nebula.Policy,
	clk nebula.Clock,
	duration time.Duration,
	watch bool,
	watchInterval time.Duration,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	pump := newLiveEventPump()

	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy: policy,
		Clock:  clk,
		Output: &liveLogWriter{pump: pump},
		OnRender: func(ev nebula.FrameRenderEvent) {
			pump.pushRender(ev)
		},
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				pump.pushDiag(fmt.Sprintf("[%s] %s: %s: %v", d.Level, d.NodeID, d.Message, d.Err))
			} else {
				pump.pushDiag(fmt.Sprintf("[%s] %s: %s", d.Level, d.NodeID, d.Message))
			}
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", err)
		return 1
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	if duration > 0 {
		var cancelDur context.CancelFunc
		runCtx, cancelDur = context.WithTimeout(runCtx, duration)
		defer cancelDur()
	}

	var watchWG sync.WaitGroup
	if watch {
		watchWG.Add(1)
		go func() {
			defer watchWG.Done()
			_ = nebula.WatchSpecFile(runCtx, eng, specPath, nebula.WatchOptions{
				Interval:     watchInterval,
				InitialBytes: rawInitial,
				OnReload: func(rep nebula.ReloadReport) {
					pump.setStatus(fmt.Sprintf("reloaded (kept=%d added=%d restarted=%d)",
						len(rep.KeptNodes), len(rep.AddedNodes), len(rep.RestartedNodes)))
				},
				OnError: func(wErr error) {
					pump.setStatus("reload error: " + wErr.Error())
				},
			})
		}()
	}

	var engErr error
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		engErr = eng.Run(runCtx)
	}()

	initCols, initRows := 100, 32
	if outFd, ok := stdout.(interface{ Fd() uintptr }); ok {
		if w, h, szErr := term.GetSize(outFd.Fd()); szErr == nil && w > 0 && h > 0 {
			initCols, initRows = w, h
		}
	}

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

	model := &liveRunModel{
		eng:           eng,
		catalog:       cat,
		runCtx:        runCtx,
		cancelRun:     cancelRun,
		runDone:       runDone,
		pump:          pump,
		session:       picSession,
		pic:           surfPic,
		cols:          max(40, initCols),
		rows:          max(10, initRows),
		dedicatedTTYs: make(map[string]string),
	}

	prog := tea.NewProgram(
		model,
		teaProgramOptions(ctx, stdin, stdout)...,
	)

	_, progErr := prog.Run()
	cancelRun()
	<-runDone
	watchWG.Wait()
	picSession.Close()

	if engErr != nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", engErr)
		return 1
	}
	if progErr != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", progErr)
		return 1
	}
	return 0
}

func (m *liveRunModel) syncMouseCmd(normalize bool) tea.Cmd {
	if m.exiting {
		return nil
	}
	m.lastMouseSync = time.Now()
	if normalize {
		return tea.Raw(liveNormalizeMouseAndFocusCSI)
	}
	return tea.Raw(liveSyncMouseAndFocusCSI)
}

func (m *liveRunModel) quit(cancelEngine bool) tea.Cmd {
	if m.exiting {
		return nil
	}
	m.exiting = true
	var picClose tea.Cmd
	if m.pic != nil {
		picClose = m.pic.Close()
	}
	if cancelEngine {
		m.cancelRun()
	}
	return tea.Sequence(
		tea.Batch(picClose, tea.Raw(liveResetMouseAndFocusCSI)),
		settleLiveMouse,
		tea.Quit,
	)
}

func (m *liveRunModel) Init() tea.Cmd {
	return tea.Batch(
		m.syncMouseCmd(true),
		m.session.Init(),
		m.pic.Init(),
		m.applyGeometry(),
		m.waitEngineEvent(),
		m.waitEngineDone(),
	)
}

func (m *liveRunModel) waitEngineEvent() tea.Cmd {
	runCtx := m.runCtx
	notify := m.pump.notify
	return func() tea.Msg {
		select {
		case <-runCtx.Done():
			return nil
		case <-notify:
			return livePumpTickMsg{}
		case <-time.After(120 * time.Millisecond):
			return livePumpTickMsg{}
		}
	}
}

func (m *liveRunModel) waitEngineDone() tea.Cmd {
	runDone := m.runDone
	return func() tea.Msg {
		<-runDone
		return liveEngineDoneMsg{}
	}
}

func (m *liveRunModel) applyGeometry() tea.Cmd {
	if m.pic == nil {
		return nil
	}
	if !m.hasRaster {
		return m.pic.SetVisible(false)
	}
	bodyRows := max(4, m.rows-1)
	if len(m.dedicatedTTYs) > 0 {
		bodyRows = max(4, bodyRows/2)
	}
	return tea.Batch(
		m.pic.SetVisible(true),
		m.pic.SetSize(max(8, m.cols), bodyRows),
	)
}

func (m *liveRunModel) syncSurfaceMode(ev *nebula.FrameRenderEvent) tea.Cmd {
	mode := "auto"
	fit := "contain"
	if ev != nil {
		if ev.RenderMode != "" {
			mode = ev.RenderMode
		} else if sp := m.eng.Spec(); sp != nil {
			if nspec, ok := sp.Nodes[ev.NodeID]; ok && nspec.Params != nil {
				if raw, ok := nspec.Params["mode"].(string); ok && raw != "" {
					mode = raw
				}
			}
		}
		if ev.Fit != "" {
			fit = ev.Fit
		}
	}
	var cmds []tea.Cmd
	if mode != m.surfaceMode {
		m.surfaceMode = mode
		switch mode {
		case "glyph", "halfblock":
			cmds = append(cmds, m.pic.SetMode(ntpicture.PictureGlyph))
		case "kitty":
			cmds = append(cmds, m.pic.SetMode(ntpicture.PictureKitty))
		default:
			cmds = append(cmds, m.pic.SetMode(ntpicture.PictureAuto))
		}
	}
	if fit != m.surfaceFit {
		m.surfaceFit = fit
		switch fit {
		case "cover":
			cmds = append(cmds, m.pic.SetFit(ntpicture.FitCover))
		case "fill":
			cmds = append(cmds, m.pic.SetFit(ntpicture.FitFill))
		default:
			cmds = append(cmds, m.pic.SetFit(ntpicture.FitContain))
		}
	}
	return tea.Batch(cmds...)
}

func (m *liveRunModel) drainEvents() tea.Cmd {
	frameEv, ttyEvs, diags, rawLogs, status := m.pump.drain()
	var cmds []tea.Cmd

	if status != "" {
		m.statusMsg = status
	}
	for _, d := range diags {
		if len(m.diagLines) >= 8 {
			copy(m.diagLines, m.diagLines[1:])
			m.diagLines[len(m.diagLines)-1] = d
		} else {
			m.diagLines = append(m.diagLines, d)
		}
	}
	if rawLogs != "" {
		lines := strings.Split(strings.TrimRight(rawLogs, "\n"), "\n")
		if len(lines) > 24 {
			lines = lines[len(lines)-24:]
		}
		m.logLines = lines
	}

	hadDedicated := len(m.dedicatedTTYs) > 0
	for _, ttyEv := range ttyEvs {
		if ttyEv.NodeID == m.rasterNodeID && ttyEv.Frame == nil {
			m.hasRaster = false
			m.rasterNodeID = ""
			m.rasterCaptionTTY = ""
			m.lastOverlay = nil
			cmds = append(cmds, m.applyGeometry())
		}
		if !strings.Contains(ttyEv.TTY, "\x1b_G") {
			m.dedicatedTTYs[ttyEv.NodeID] = ttyEv.TTY
		}
	}

	if frameEv != nil && frameEv.Frame != nil {
		m.rasterNodeID = frameEv.NodeID
		m.lastOverlay = frameEv.Overlay
		cmds = append(cmds, m.syncSurfaceMode(frameEv))
		wasRaster := m.hasRaster
		m.hasRaster = true
		if frameEv.Document != nil {
			if frameEv.TTY != "" && !strings.Contains(frameEv.TTY, "\x1b_G") {
				m.dedicatedTTYs[frameEv.NodeID] = frameEv.TTY
			}
		} else {
			delete(m.dedicatedTTYs, frameEv.NodeID)
			if frameEv.TTY != "" && !strings.Contains(frameEv.TTY, "\x1b_G") {
				m.rasterCaptionTTY = frameEv.TTY
			} else {
				m.rasterCaptionTTY = ""
			}
		}
		if !wasRaster {
			cmds = append(cmds, m.applyGeometry())
		}
		cmds = append(cmds, m.pic.SetImageImmutable(frameEv.Frame.RGBA()))
	}

	m.refreshLiveTTY()
	if hadDedicated != (len(m.dedicatedTTYs) > 0) && m.hasRaster {
		cmds = append(cmds, m.applyGeometry())
	}

	return tea.Batch(cmds...)
}

func (m *liveRunModel) refreshLiveTTY() {
	sp := m.eng.FlatSpec()
	if sp == nil {
		sp = m.eng.Spec()
	}
	if sp != nil {
		if m.rasterNodeID != "" {
			if _, ok := sp.Nodes[m.rasterNodeID]; !ok {
				m.hasRaster = false
				m.rasterNodeID = ""
				m.rasterCaptionTTY = ""
				m.lastOverlay = nil
			}
		}
		for id := range m.dedicatedTTYs {
			if _, ok := sp.Nodes[id]; !ok {
				delete(m.dedicatedTTYs, id)
			}
		}
	}

	ids := make([]string, 0, len(m.dedicatedTTYs))
	for id, tty := range m.dedicatedTTYs {
		if strings.TrimSpace(tty) != "" {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		var ay, ax, by, bx float64
		if sp != nil {
			if na, ok := sp.Nodes[a]; ok && na.UI != nil {
				ax, ay = na.UI.X, na.UI.Y
			}
			if nb, ok := sp.Nodes[b]; ok && nb.UI != nil {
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

	var active []string
	if m.rasterNodeID != "" {
		active = append(active, m.rasterNodeID)
	}
	for _, id := range ids {
		if !slices.Contains(active, id) {
			active = append(active, id)
		}
	}
	m.surfaceID = strings.Join(active, " + ")

	if len(ids) > 0 {
		blocks := make([]string, 0, len(ids))
		for _, id := range ids {
			blocks = append(blocks, strings.TrimRight(m.dedicatedTTYs[id], "\n"))
		}
		m.lastTTY = strings.Join(blocks, "\n\n")
		m.ttyIsRaster = false
		return
	}
	m.lastTTY = m.rasterCaptionTTY
	m.ttyIsRaster = m.rasterCaptionTTY != ""
}

func (m *liveRunModel) triggerSources() {
	sp := m.eng.Spec()
	if sp == nil {
		return
	}
	reg := m.catalog.Registry()
	for _, id := range sp.SortedNodeIDs() {
		nspec := sp.Nodes[id]
		def, ok := reg.Lookup(nspec.Type)
		if !ok {
			continue
		}
		if in, hasTrigger := def.Inlet("trigger"); hasTrigger && in.Type.Base == nodegraph.BaseEvent {
			_ = m.eng.SendInput(m.runCtx, id, "trigger", nebula.BangValue())
			continue
		}
		for _, out := range def.Outlets {
			if out.Type.Base == nodegraph.BaseEvent && nspec.Type.Namespace == nodegraph.NamespaceSource {
				_ = m.eng.Inject(m.runCtx, id, out.Name, nebula.BangValue())
			}
		}
	}
}

func (m *liveRunModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.exiting {
		switch msg.(type) {
		case livePumpTickMsg,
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

	if m.session != nil {
		if cmd := m.session.Update(msg); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if m.pic != nil {
		if cmd := m.pic.Update(msg); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	switch ev := msg.(type) {
	case liveEngineDoneMsg:
		return m, m.quit(false)

	case livePumpTickMsg:
		cmds = append(cmds, m.drainEvents(), m.waitEngineEvent())
		if time.Since(m.lastMouseSync) >= liveMouseKeepaliveEvery {
			cmds = append(cmds, m.syncMouseCmd(false))
		}
		return m, tea.Batch(cmds...)

	case tea.FocusMsg, tea.ResumeMsg:
		cmds = append(cmds, m.syncMouseCmd(false))
		return m, tea.Batch(cmds...)

	case tea.WindowSizeMsg:
		m.cols = max(40, ev.Width)
		m.rows = max(10, ev.Height)
		cmds = append(cmds, m.applyGeometry(), m.syncMouseCmd(false))
		return m, tea.Batch(cmds...)

	case tea.KeyPressMsg:
		switch ev.String() {
		case "q", "esc", "ctrl+c":
			return m, m.quit(true)
		case "r", "space":
			m.triggerSources()
			m.statusMsg = "triggered sources"
			return m, tea.Batch(cmds...)
		case "j", "down":
			m.scrollY++
			return m, tea.Batch(cmds...)
		case "k", "up":
			m.scrollY = max(0, m.scrollY-1)
			return m, tea.Batch(cmds...)
		case "g", "home":
			m.scrollY = 0
			return m, tea.Batch(cmds...)
		}

	case tea.MouseWheelMsg:
		switch ev.Mouse().Button {
		case tea.MouseWheelDown:
			m.scrollY += 3
		case tea.MouseWheelUp:
			m.scrollY = max(0, m.scrollY-3)
		}
		return m, tea.Batch(cmds...)
	}

	return m, tea.Batch(cmds...)
}

func (m *liveRunModel) View() tea.View {
	bar := m.renderHeaderBar()
	bodyRows := max(4, m.rows-1)

	var lines []string
	renderedPic := false
	if m.hasRaster && m.pic != nil && m.pic.View() != "" {
		picView := m.pic.View()
		if m.lastOverlay != nil && m.lastOverlay.Active {
			picRows := strings.Count(picView, "\n") + 1
			picView = nebula.CompositeCellOverlay(picView, max(8, m.cols), picRows, m.lastOverlay)
		}
		lines = append(lines, strings.Split(picView, "\n")...)
		renderedPic = true
	}
	if m.lastTTY != "" && (!renderedPic || !m.ttyIsRaster) {
		lines = append(lines, strings.Split(strings.TrimRight(m.lastTTY, "\n"), "\n")...)
	} else if !renderedPic && len(m.logLines) > 0 {
		lines = append(lines, m.logLines...)
	}
	if len(m.diagLines) > 0 && !renderedPic {
		lines = append(lines, m.diagLines...)
	}
	if len(lines) == 0 {
		lines = []string{
			lipgloss.NewStyle().Foreground(lipgloss.Color("#64748B")).Render("  Waiting for first surface frame... (press r to trigger, q to quit)"),
		}
	}

	if !renderedPic {
		maxScroll := max(0, len(lines)-bodyRows)
		if m.scrollY > maxScroll {
			m.scrollY = maxScroll
		}
		lines = lines[m.scrollY:]
	}
	if len(lines) > bodyRows {
		lines = lines[:bodyRows]
	}
	for len(lines) < bodyRows {
		lines = append(lines, "")
	}

	v := tea.NewView(bar + "\n" + strings.Join(lines, "\n"))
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

func (m *liveRunModel) renderHeaderBar() string {
	badge := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("#020617")).
		Background(lipgloss.Color("#38BDF8")).
		Padding(0, 1).
		Render("NEBULA RUN")

	specName := "graph"
	if sp := m.eng.Spec(); sp != nil && sp.Name != "" {
		specName = sp.Name
	}
	meta := []string{specName}
	if m.surfaceID != "" {
		meta = append(meta, m.surfaceID)
	}
	gs := m.eng.GPUStats()
	if gs.Backend != "" {
		if gs.AdapterName != "" {
			meta = append(meta, fmt.Sprintf("%s (%s)", gs.Backend, gs.AdapterName))
		} else {
			meta = append(meta, string(gs.Backend))
		}
	}
	st := m.eng.Stats()
	meta = append(meta, fmt.Sprintf("frames=%d", st.Frames))
	if st.Errors > 0 {
		meta = append(meta, fmt.Sprintf("errors=%d", st.Errors))
	}
	if m.statusMsg != "" {
		meta = append(meta, m.statusMsg)
	}
	meta = append(meta, "r trigger · q quit")

	info := lipgloss.NewStyle().
		Foreground(lipgloss.Color("#94A3B8")).
		Padding(0, 1).
		Render(strings.Join(meta, " · "))

	row := lipgloss.JoinHorizontal(lipgloss.Center, badge, info)
	return lipgloss.NewStyle().
		Width(m.cols).
		MaxWidth(m.cols).
		Background(lipgloss.Color("#020617")).
		Render(row)
}
