// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package studio

import (
	"context"
	"errors"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// ErrStudioClosed is returned when a remote bridge request arrives after Studio shutdown.
var (
	ErrStudioClosed           = errors.New("studio: session is closed")
	ErrStudioRevisionConflict = errors.New("studio: spec revision conflict")
)

// RemoteSnapshot captures a consistent point-in-time snapshot of the live
// Nebula Studio canvas, engine counters, and latest surface outputs.
type RemoteSnapshot struct {
	Spec              *nodegraph.Spec      `json:"-"`
	Revision          uint64               `json:"revision"`
	SpecPath          string               `json:"spec_path,omitempty"`
	DirtyDisk         bool                 `json:"dirty_disk"`
	LiveSynced        bool                 `json:"live_synced"`
	Stats             nebula.Stats         `json:"stats"`
	LastReload        *nebula.ReloadReport `json:"last_reload,omitempty"`
	LastSurfaceID     string               `json:"last_surface_id,omitempty"`
	LastSurfaceTTY    string               `json:"last_surface_tty,omitempty"`
	RecentLogs        []string             `json:"recent_logs,omitempty"`
	RecentDiagnostics []string             `json:"recent_diagnostics,omitempty"`
}

// RemoteCommitResult reports the outcome of applying an external Spec edit to
// a live Nebula Studio session.
type RemoteCommitResult struct {
	Revision uint64               `json:"revision"`
	SpecPath string               `json:"spec_path,omitempty"`
	Saved    bool                 `json:"saved"`
	Reload   *nebula.ReloadReport `json:"reload,omitempty"`
	Stats    nebula.Stats         `json:"stats"`
}

type remoteActionMsg struct {
	fn func(m *Model) tea.Cmd
}

func (m *Model) snapshotNow() RemoteSnapshot {
	return RemoteSnapshot{
		Spec:              m.editor.RootSpec(),
		Revision:          m.specRev,
		SpecPath:          m.cfg.SpecPath,
		DirtyDisk:         m.dirtyDisk,
		LiveSynced:        m.editor.LiveSynced(),
		Stats:             m.engine.Stats(),
		LastReload:        m.LastReloadReport(),
		LastSurfaceID:     m.lastSurfaceID,
		LastSurfaceTTY:    m.lastTTY,
		RecentLogs:        append([]string(nil), m.logHistory...),
		RecentDiagnostics: append([]string(nil), m.diagHistory...),
	}
}

// SetStatusBanner updates the top Studio status banner text.
func (m *Model) SetStatusBanner(msg string) {
	m.statusBanner = msg
}

// SpecPath returns the configured file path of the Studio session, if any.
func (m *Model) SpecPath() string {
	return m.cfg.SpecPath
}

// RemoteBridge serializes external co-editing operations (such as an attached
// MCP server) onto Nebula Studio's Bubble Tea event loop via Program.Send (or
// under a direct mutex in headless tests without a running tea.Program).
type RemoteBridge struct {
	mu     sync.Mutex
	model  *Model
	sendFn func(tea.Msg)
	closed chan struct{}
}

// NewRemoteBridge constructs a concurrency-safe RemoteBridge for m.
// Call BindProgram(prog.Send) before prog.Run() when running inside Bubble Tea.
func NewRemoteBridge(m *Model) *RemoteBridge {
	return &RemoteBridge{
		model:  m,
		closed: make(chan struct{}),
	}
}

// BindProgram binds Bubble Tea's concurrency-safe Program.Send dispatcher so
// all subsequent bridge calls execute on the UI goroutine.
func (b *RemoteBridge) BindProgram(send func(tea.Msg)) {
	b.mu.Lock()
	b.sendFn = send
	b.mu.Unlock()
}

// Close marks the bridge closed so in-flight callers unblock cleanly on exit.
func (b *RemoteBridge) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
}

func (b *RemoteBridge) do(ctx context.Context, fn func(m *Model) tea.Cmd) error {
	b.mu.Lock()
	select {
	case <-b.closed:
		b.mu.Unlock()
		return ErrStudioClosed
	default:
	}
	send := b.sendFn
	model := b.model
	if send == nil {
		// Headless synchronous mode (no running tea.Program loop): execute under b.mu.
		defer b.mu.Unlock()
		if model.closed {
			return ErrStudioClosed
		}
		_, _ = model.Update(remoteActionMsg{fn: fn})
		return nil
	}
	b.mu.Unlock()

	done := make(chan struct{})
	send(remoteActionMsg{
		fn: func(m *Model) tea.Cmd {
			defer close(done)
			return fn(m)
		},
	})

	select {
	case <-done:
		return nil
	case <-b.closed:
		return ErrStudioClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Model returns the underlying Studio Model metadata (Catalog & SpecPath are immutable).
func (b *RemoteBridge) Catalog() *nebula.Catalog {
	return b.model.catalog
}

// DefaultTarget returns the Studio session's spec path (or "studio" if unsaved).
func (b *RemoteBridge) DefaultTarget() string {
	if p := b.model.cfg.SpecPath; p != "" {
		return p
	}
	return "studio"
}

// Snapshot drains queued engine events and returns a thread-safe RemoteSnapshot.
func (b *RemoteBridge) Snapshot(ctx context.Context) (RemoteSnapshot, error) {
	var snap RemoteSnapshot
	err := b.do(ctx, func(m *Model) tea.Cmd {
		cmd := m.DrainEngineEvents()
		snap = m.snapshotNow()
		return cmd
	})
	return snap, err
}

// ApplySpec commits next into Studio's visual editor (recording undo history,
// hot-reloading the live Nebula Engine under the host's Policy, refreshing the
// canvas, and optionally saving canonical YAML to SpecPath).
func (b *RemoteBridge) ApplySpec(ctx context.Context, next *nodegraph.Spec, save bool) (RemoteCommitResult, error) {
	return b.applySpecInternal(ctx, next, 0, false, save)
}

// ApplySpecCAS atomically commits next only if Studio's current spec revision
// matches expectedRevision, returning ErrStudioRevisionConflict on stale writes.
func (b *RemoteBridge) ApplySpecCAS(ctx context.Context, next *nodegraph.Spec, expectedRevision uint64, save bool) (RemoteCommitResult, error) {
	return b.applySpecInternal(ctx, next, expectedRevision, true, save)
}

func (b *RemoteBridge) applySpecInternal(
	ctx context.Context,
	next *nodegraph.Spec,
	expectedRevision uint64,
	checkRev bool,
	save bool,
) (RemoteCommitResult, error) {
	var (
		res    RemoteCommitResult
		appErr error
	)
	err := b.do(ctx, func(m *Model) tea.Cmd {
		if checkRev && m.specRev != expectedRevision {
			appErr = ErrStudioRevisionConflict
			return nil
		}
		prevRev := m.specRev
		prevReport := m.lastReport
		cmd, cErr := m.editor.ReplaceRootSpec(next)
		if cErr != nil {
			appErr = cErr
			return nil
		}
		if m.specRev == prevRev {
			m.specRev++
		}
		saved := false
		if save && m.cfg.SpecPath != "" {
			if sErr := m.SaveSpec(); sErr != nil {
				appErr = sErr
				return cmd
			}
			saved = true
		}
		if m.lastReport != prevReport && m.lastReport != nil {
			cp := *m.lastReport
			res.Reload = &cp
			m.statusBanner = "MCP " + formatReloadSummary(cp)
		} else {
			m.statusBanner = "MCP updated graph layout"
		}
		res.Revision = m.specRev
		res.SpecPath = m.cfg.SpecPath
		res.Saved = saved
		res.Stats = m.engine.Stats()
		return tea.Batch(cmd, m.DrainEngineEvents())
	})
	if err != nil {
		return RemoteCommitResult{}, err
	}
	if appErr != nil {
		return RemoteCommitResult{}, appErr
	}
	return res, nil
}

// NotifyComponentRegistered refreshes the Studio canvas and hot-reloads the
// live Engine when a registered/updated graph/* component is active in the session.
func (b *RemoteBridge) NotifyComponentRegistered(ctx context.Context, id nodegraph.TypeID) error {
	var reloadErr error
	err := b.do(ctx, func(m *Model) tea.Cmd {
		rootSpec := m.editor.RootSpec()
		usesGraph := false
		for _, ns := range rootSpec.Nodes {
			if ns.Type.Namespace == nodegraph.NamespaceGraph {
				usesGraph = true
				break
			}
		}
		if usesGraph {
			rep, rErr := m.engine.Reload(m.runCtx, rootSpec)
			if rErr != nil {
				reloadErr = rErr
				return nil
			}
			m.lastReport = &rep
			m.syncEngineTapWithSpec(rootSpec)
			if m.cfg.AutoTriggerOnReload && rep.RuntimeChanged {
				m.TriggerSources()
			}
		}
		edCmd := m.editor.SetSpec(m.editor.Spec())
		m.dockDirty = true
		m.statusBanner = "MCP registered component " + id.String()
		return tea.Batch(edCmd, m.DrainEngineEvents())
	})
	if err != nil {
		return err
	}
	return reloadErr
}

// TriggerAndSnapshot triggers live source nodes, waits up to settle for frames
// to propagate, drains engine events on the Studio loop, and returns a snapshot.
func (b *RemoteBridge) TriggerAndSnapshot(ctx context.Context, settle time.Duration) (RemoteSnapshot, error) {
	err := b.do(ctx, func(m *Model) tea.Cmd {
		m.TriggerSources()
		m.statusBanner = "MCP triggered live event sources"
		return m.DrainEngineEvents()
	})
	if err != nil {
		return RemoteSnapshot{}, err
	}
	if settle > 0 {
		timer := time.NewTimer(settle)
		select {
		case <-ctx.Done():
			timer.Stop()
			return RemoteSnapshot{}, ctx.Err()
		case <-b.closed:
			timer.Stop()
			return RemoteSnapshot{}, ErrStudioClosed
		case <-timer.C:
		}
	}
	return b.Snapshot(ctx)
}
