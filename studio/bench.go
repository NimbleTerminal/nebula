// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package studio

import (
	"math"
	"time"

	tea "charm.land/bubbletea/v2"
)

// BenchDragConfig configures an automated, event-loop-driven node-drag
// benchmark inside Nebula Studio for reproducible profiling (e.g. with
// --perf-log and ntrecord).
type BenchDragConfig struct {
	Steps    int           // Number of MouseMotionMsg drag steps to execute (> 0 enables automation)
	Interval time.Duration // Delay between consecutive drag motion events (default 8ms = 125 Hz)
	Settle   time.Duration // Initial delay for WindowSizeMsg and Kitty probe before starting drag (default 350ms)
	NodeID   string        // Optional node ID to drag; empty selects a central node automatically
}

type benchDragState struct {
	step     int
	startCol int
	startRow int
	minCol   int
	maxCol   int
	minRow   int
	maxRow   int
}

type benchStartMsg struct{}
type benchStepMsg struct{ step int }
type benchFinishMsg struct{}

func (m *Model) scheduleBenchStart() tea.Cmd {
	if m.cfg.BenchDrag.Steps <= 0 {
		return nil
	}
	settle := m.cfg.BenchDrag.Settle
	if settle <= 0 {
		settle = 350 * time.Millisecond
	}
	return tea.Tick(settle, func(time.Time) tea.Msg {
		return benchStartMsg{}
	})
}

func (m *Model) handleBenchStart() tea.Cmd {
	sc := m.editor.Scene()
	if sc == nil || len(sc.Nodes) == 0 {
		edClose := m.editor.Close()
		surfClose := m.surfacePic.Close()
		m.cancelRun()
		return tea.Sequence(tea.Batch(edClose, surfClose), tea.Quit)
	}

	targetIdx := len(sc.Nodes) / 2
	if m.cfg.BenchDrag.NodeID != "" {
		if idx, ok := sc.NodeByID[m.cfg.BenchDrag.NodeID]; ok {
			targetIdx = idx
		}
	}
	nb := sc.Nodes[targetIdx]
	wx := nb.Bounds.X + nb.Bounds.W*0.5
	wy := nb.Bounds.Y + 14.0

	col, row, ok := m.editor.WorldToTerminalCell(wx, wy)
	leftCols, _ := m.paneWidths()
	if !ok {
		col = max(4, leftCols/3)
		row = max(4, m.rows/2)
	}

	// Reset cumulative perf counters right before mouse-down so startup probing
	// isn't mixed into the drag profile.
	m.editor.ResetPerfStats()

	m.bench = benchDragState{
		step:     0,
		startCol: col,
		startRow: row,
		minCol:   3,
		maxCol:   max(8, leftCols-36),
		minRow:   3,
		maxRow:   max(8, m.rows-3),
	}

	_, clickCmd := m.editor.Update(tea.MouseClickMsg{
		X:      col,
		Y:      row,
		Button: tea.MouseLeft,
	})
	return tea.Batch(clickCmd, m.scheduleNextBenchStep(1))
}

func (m *Model) scheduleNextBenchStep(nextStep int) tea.Cmd {
	iv := m.cfg.BenchDrag.Interval
	if iv <= 0 {
		iv = 8 * time.Millisecond
	}
	return tea.Tick(iv, func(time.Time) tea.Msg {
		return benchStepMsg{step: nextStep}
	})
}

func (m *Model) handleBenchStep(step int) tea.Cmd {
	total := m.cfg.BenchDrag.Steps
	if step > total {
		_, relCmd := m.editor.Update(tea.MouseReleaseMsg{
			X:      m.bench.startCol,
			Y:      m.bench.startRow,
			Button: tea.MouseLeft,
		})
		finishTick := tea.Tick(350*time.Millisecond, func(time.Time) tea.Msg {
			return benchFinishMsg{}
		})
		return tea.Batch(relCmd, finishTick)
	}

	// Trace a smooth Lissajous orbit around (startCol, startRow) so every step
	// moves across cells and exercises live world/pixel drag rendering.
	t := float64(step) / float64(max(1, total)) * 2.0 * math.Pi
	ampX := float64(max(4, (m.bench.maxCol-m.bench.minCol)/4))
	ampY := float64(max(3, (m.bench.maxRow-m.bench.minRow)/4))
	col := int(math.Round(float64(m.bench.startCol) + math.Sin(t)*ampX))
	row := int(math.Round(float64(m.bench.startRow) + math.Sin(2.0*t)*ampY))
	col = min(m.bench.maxCol, max(m.bench.minCol, col))
	row = min(m.bench.maxRow, max(m.bench.minRow, row))

	_, moveCmd := m.editor.Update(tea.MouseMotionMsg{
		X:      col,
		Y:      row,
		Button: tea.MouseLeft,
	})
	return tea.Batch(moveCmd, m.scheduleNextBenchStep(step+1))
}
