// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
	"nimbleterminal.dev/ntnodegraph/ngmcp"
)

// Default and ceiling bounds for MCP runtime execution ("run" tool).
const (
	DefaultRunTimeout      = 10 * time.Second
	MaxAllowedRunDuration  = 30 * time.Second
	MaxManualFrames        = 600
	MaxCapturedLogBytes    = 64 * 1024
	MaxCapturedSurfaceText = 64 * 1024
)

// Config configures a Nebula MCP Server.
type Config struct {
	Version           string
	Catalog           *nebula.Catalog
	LibraryDirs       []string
	PersistLibraryDir string
	Policy            nebula.Policy
	NodeHost          nebula.NodeHost
	WorkspaceRoot     string
	DefaultSpec       string
	Store             ngmcp.DocumentStore
	Studio            *studio.RemoteBridge
	MaxRunDuration    time.Duration
	Limits            ngmcp.Limits
}

// Server wraps an ngmcp.Server with Nebula catalog annotations, Sugiyama
// auto-layout, fail-closed capability checks, reusable subgraph component
// libraries, bounded graph execution ("run"), and optional live Nebula Studio co-editing.
type Server struct {
	core           *ngmcp.Server
	catalog        *nebula.Catalog
	persistLibDir  string
	policy         nebula.Policy
	nodeHost       nebula.NodeHost
	store          ngmcp.DocumentStore
	studioBridge   *studio.RemoteBridge
	maxRunDuration time.Duration
}

// NewServer constructs a configured Nebula MCP Server exposing "list", "read",
// "validate", "edit", "component", and "run".
func NewServer(cfg Config) (*Server, error) {
	cat := cfg.Catalog
	if cat == nil && cfg.Studio != nil {
		cat = cfg.Studio.Catalog()
	}
	if cat == nil {
		cat = nodes.DefaultCatalog()
	}

	seenLibDirs := make(map[string]bool, len(cfg.LibraryDirs)+1)
	for _, rawDir := range cfg.LibraryDirs {
		trimmed := strings.TrimSpace(rawDir)
		if trimmed == "" {
			continue
		}
		clean := filepath.Clean(trimmed)
		if seenLibDirs[clean] {
			continue
		}
		seenLibDirs[clean] = true
		if _, err := nodes.LoadLibraryDir(cat, clean); err != nil {
			return nil, fmt.Errorf("load library dir %q: %w", rawDir, err)
		}
	}
	if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		wsLib := filepath.Clean(filepath.Join(cfg.WorkspaceRoot, "lib"))
		if !seenLibDirs[wsLib] {
			if fi, err := os.Lstat(wsLib); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
				if _, err := nodes.LoadLibraryDir(cat, wsLib); err != nil {
					return nil, fmt.Errorf("load workspace library %q: %w", wsLib, err)
				}
			}
		}
	}

	persistLibDir := strings.TrimSpace(cfg.PersistLibraryDir)
	if persistLibDir == "" {
		for _, rawDir := range cfg.LibraryDirs {
			if strings.TrimSpace(rawDir) != "" {
				persistLibDir = filepath.Clean(strings.TrimSpace(rawDir))
				break
			}
		}
	}
	if persistLibDir == "" && strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		persistLibDir = filepath.Join(filepath.Clean(cfg.WorkspaceRoot), "lib")
	}

	store := cfg.Store
	if store == nil {
		if cfg.Studio != nil {
			store = NewStudioStore(cfg.Studio)
		} else {
			fsStore, err := NewFileStore(cfg.WorkspaceRoot, cfg.DefaultSpec)
			if err != nil {
				return nil, err
			}
			store = fsStore
		}
	}

	maxRun := cfg.MaxRunDuration
	if maxRun <= 0 {
		maxRun = DefaultRunTimeout
	}
	if maxRun > MaxAllowedRunDuration {
		maxRun = MaxAllowedRunDuration
	}

	ver := cfg.Version
	if ver == "" {
		ver = "1.0.0"
	}

	s := &Server{
		catalog:        cat,
		persistLibDir:  persistLibDir,
		policy:         cfg.Policy,
		nodeHost:       cfg.NodeHost,
		store:          store,
		studioBridge:   cfg.Studio,
		maxRunDuration: maxRun,
	}

	instructions := "Nebula MCP server for authoring, validating, editing, composing, and running declarative ntnodegraph media dataflow graphs. Use 'list' and 'component' to discover or extract reusable graph/* components (with hot/cold inlets and capability roll-ups), 'read' to inspect specs or graph/<name>@<major> components, 'validate' to check static wiring and host capability policy, 'edit' to apply atomic graph patches (including boundary ports/params, splice_node, and auto_layout), and 'run' to execute bounded waves under the host's fail-closed capability policy."
	if cfg.Studio != nil {
		instructions += " Connected live to an active Nebula Studio session: edits hot-reload onto the live canvas and preserve user undo history."
	}

	core := ngmcp.NewServer(ngmcp.Options{
		ServerInfo: ngmcp.ImplementationInfo{
			Name:    "nebula-mcp",
			Version: ver,
		},
		Instructions: instructions,
		Registry:     cat.SharedRegistry(),
		Library:      cat.Library(),
		Backend:      cat.BackendProfile(),
		Store:        store,
		Limits:       cfg.Limits,
		AutoLayout:   nebulaAutoLayout,
		AnnotateType: func(id nodegraph.TypeID) (ngmcp.TypeAnnotation, bool) {
			desc, ok := cat.Lookup(id)
			if !ok {
				return nil, false
			}
			hot := make(map[string]bool, len(desc.TypeDef.Inlets))
			for _, in := range desc.TypeDef.Inlets {
				hot[in.Name] = desc.IsInletHot(in.Name)
			}
			return ngmcp.TypeAnnotation{
				"nimbleterminal.dev/nebula": map[string]any{
					"frame_bound": desc.FrameBound,
					"hot_inlets":  hot,
				},
			}, true
		},
		PolicyCheck: func(spec *nodegraph.Spec) []string {
			return collectPolicyIssues(spec, cat, s.policy)
		},
		RegisterComponent: s.registerComponent,
		ReadMetadata: func(ctx context.Context, _ string) map[string]any {
			if s.studioBridge == nil {
				return nil
			}
			snap, err := s.studioBridge.Snapshot(ctx)
			if err != nil {
				return nil
			}
			tty := snap.LastSurfaceTTY
			if len(tty) > MaxCapturedSurfaceText {
				tty = tty[:MaxCapturedSurfaceText]
			}
			return map[string]any{
				"mode":               "studio_live",
				"dirty_disk":         snap.DirtyDisk,
				"live_synced":        snap.LiveSynced,
				"stats":              snap.Stats,
				"last_reload":        snap.LastReload,
				"last_surface_id":    snap.LastSurfaceID,
				"last_surface_tty":   tty,
				"recent_logs":        snap.RecentLogs,
				"recent_diagnostics": snap.RecentDiagnostics,
			}
		},
	})

	s.core = core
	s.registerRunTool()
	return s, nil
}

// Core returns the underlying *ngmcp.Server.
func (s *Server) Core() *ngmcp.Server {
	return s.core
}

// ServeStdio serves MCP JSON-RPC 2.0 requests from r to w until EOF or ctx cancellation.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	return s.core.ServeStdio(ctx, r, w)
}

// HandleJSON processes a single raw JSON-RPC 2.0 message.
func (s *Server) HandleJSON(ctx context.Context, raw []byte) ([]byte, bool) {
	return s.core.HandleJSON(ctx, raw)
}

func nebulaAutoLayout(spec *nodegraph.Spec, reg *nodegraph.Registry, req ngmcp.LayoutRequest) ([]nodegraph.EditOp, error) {
	opts := editor.DefaultLayoutOptions()
	switch strings.ToLower(strings.TrimSpace(req.Direction)) {
	case "", "lr", "left-to-right", "horizontal":
		opts.Direction = editor.LayoutLeftToRight
	case "tb", "top-to-bottom", "vertical":
		opts.Direction = editor.LayoutTopToBottom
	default:
		return nil, fmt.Errorf("invalid layout direction %q (expected 'lr' or 'tb')", req.Direction)
	}
	if req.ColumnGap > 0 {
		opts.ColumnGap = req.ColumnGap
	}
	if req.RowGap > 0 {
		opts.RowGap = req.RowGap
	}
	return editor.AutoLayoutOpsWith(spec, reg, opts), nil
}

func (s *Server) registerComponent(ctx context.Context, spec *nodegraph.Spec, persist bool) (nodegraph.TypeDef, string, error) {
	origin := "memory"
	if persist && s.persistLibDir != "" {
		// Validate against the catalog before touching the filesystem.
		tid, err := spec.ComponentTypeID()
		if err != nil {
			return nodegraph.TypeDef{}, "", err
		}
		prevEntry, hadPrev := s.catalog.Library().Get(tid)
		def, err := s.catalog.RegisterSubgraph(spec, s.persistLibDir)
		if err != nil {
			return nodegraph.TypeDef{}, "", err
		}
		savedPath, saveErr := nodes.SaveComponentToDir(s.persistLibDir, spec)
		if saveErr != nil {
			if hadPrev {
				_, _ = s.catalog.RegisterSubgraph(prevEntry.Spec, prevEntry.Origin)
			} else {
				_ = s.catalog.DeleteSubgraph(tid)
			}
			return nodegraph.TypeDef{}, "", saveErr
		}
		def, err = s.catalog.RegisterSubgraph(spec, savedPath)
		if err != nil {
			return nodegraph.TypeDef{}, "", err
		}
		if s.studioBridge != nil {
			if nErr := s.studioBridge.NotifyComponentRegistered(ctx, def.ID); nErr != nil {
				return nodegraph.TypeDef{}, "", nErr
			}
		}
		return def, savedPath, nil
	}

	def, err := s.catalog.RegisterSubgraph(spec, origin)
	if err != nil {
		return nodegraph.TypeDef{}, "", err
	}
	if s.studioBridge != nil {
		if nErr := s.studioBridge.NotifyComponentRegistered(ctx, def.ID); nErr != nil {
			return nodegraph.TypeDef{}, "", nErr
		}
	}
	return def, origin, nil
}

func collectPolicyIssues(spec *nodegraph.Spec, cat *nebula.Catalog, policy nebula.Policy) []string {
	if spec == nil {
		return nil
	}
	seen := make(map[string]bool)
	var issues []string
	addIssuesFrom := func(sp *nodegraph.Spec) {
		for _, id := range slices.Sorted(maps.Keys(sp.Nodes)) {
			node := sp.Nodes[id]
			for _, c := range node.Capabilities {
				if !policy.Allows(c) {
					msg := fmt.Sprintf("node %q capability %q is not granted by host policy", id, c)
					if !seen[msg] {
						seen[msg] = true
						issues = append(issues, msg)
					}
				}
			}
		}
	}
	addIssuesFrom(spec)
	if cat != nil {
		if flat, _, err := nodegraph.Flatten(spec, cat.BaseRegistry(), cat.Library(), nodegraph.FlattenOptions{Backend: cat.BackendProfile()}); err == nil && flat != nil {
			addIssuesFrom(flat)
		}
	}
	return issues
}

type injectInput struct {
	Node   string          `json:"node"`
	Outlet string          `json:"outlet,omitempty"`
	Inlet  string          `json:"inlet,omitempty"`
	Type   string          `json:"type,omitempty"`
	Value  json.RawMessage `json:"value,omitempty"`
}

type runArgs struct {
	Target    string        `json:"target,omitempty"`
	Spec      string        `json:"spec,omitempty"`
	Live      *bool         `json:"live,omitempty"`
	TimeoutMS int           `json:"timeout_ms,omitempty"`
	MaxFrames int           `json:"max_frames,omitempty"`
	StopOnce  *bool         `json:"once,omitempty"`
	Inject    []injectInput `json:"inject,omitempty"`
}

type surfaceCapture struct {
	NodeID      string `json:"node_id"`
	Renders     int    `json:"renders"`
	TTY         string `json:"tty,omitempty"`
	HasFrame    bool   `json:"has_frame,omitempty"`
	FrameFormat string `json:"frame_format,omitempty"`
	FrameWidth  int    `json:"frame_width,omitempty"`
	FrameHeight int    `json:"frame_height,omitempty"`
}

type diagCapture struct {
	Level   string `json:"level"`
	NodeID  string `json:"node_id"`
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

func (s *Server) registerRunTool() {
	s.core.RegisterTool(ngmcp.ToolDef{
		Name:        "run",
		Description: "Validate, verify against the host's fail-closed capability policy, and execute a bounded wave on the Nebula runtime (or trigger and sample the live Studio engine), returning surface outputs, logs, diagnostics, and frame statistics.",
		Annotations: &ngmcp.ToolAnnotations{Title: "Run Graph Wave"},
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"target": map[string]any{
					"type":        "string",
					"description": "Target graph file path or 'studio' (defaults to the active graph when omitted).",
				},
				"spec": map[string]any{
					"type":        "string",
					"description": "Optional inline YAML or JSON spec string to run in an isolated Engine without modifying stored files.",
				},
				"live": map[string]any{
					"type":        "boolean",
					"description": "When connected to Nebula Studio and no inline spec/inject is passed, trigger live Studio sources and return the live surface snapshot (defaults to true in Studio mode).",
				},
				"once": map[string]any{
					"type":        "boolean",
					"description": "Stop cleanly once reachable frame-bound surfaces complete their first render (defaults to true).",
				},
				"timeout_ms": map[string]any{
					"type":        "integer",
					"description": "Maximum execution duration in milliseconds (bounded by host MaxRunDuration, max 30000).",
				},
				"max_frames": map[string]any{
					"type":        "integer",
					"description": "Number of deterministic ManualClock frames to step when 'inject' inputs are supplied (default 3, max 600).",
				},
				"inject": map[string]any{
					"type":        "array",
					"description": "Optional synthetic values injected onto node outlets or inlets on a deterministic ManualClock for hermetic testing.",
					"items": map[string]any{
						"type":     "object",
						"required": []string{"node"},
						"properties": map[string]any{
							"node":   map[string]any{"type": "string"},
							"outlet": map[string]any{"type": "string", "description": "Emit synthetic value from '<node>.<outlet>'."},
							"inlet":  map[string]any{"type": "string", "description": "Deliver synthetic value to '<node>.<inlet>'."},
							"type":   map[string]any{"type": "string", "description": "Optional explicit value kind: event, json, bytes, string, number, bool."},
							"value":  map[string]any{"description": "JSON payload to wrap into a Nebula Value."},
						},
					},
				},
			},
		},
	}, s.handleRun)
}

func (s *Server) handleRun(ctx context.Context, rawArgs json.RawMessage) (ngmcp.CallToolResult, error) {
	var args runArgs
	if err := decodeStrictRunJSON(rawArgs, &args); err != nil {
		return ngmcp.ErrorResult(err, nil), nil
	}

	timeout := s.maxRunDuration
	if args.TimeoutMS > 0 {
		reqDur := time.Duration(args.TimeoutMS) * time.Millisecond
		if reqDur < timeout {
			timeout = reqDur
		} else if reqDur <= MaxAllowedRunDuration && reqDur <= s.maxRunDuration {
			timeout = reqDur
		}
	}

	useLiveStudio := s.studioBridge != nil && strings.TrimSpace(args.Spec) == "" && len(args.Inject) == 0
	if args.Live != nil {
		useLiveStudio = *args.Live && s.studioBridge != nil && strings.TrimSpace(args.Spec) == "" && len(args.Inject) == 0
	}
	if useLiveStudio {
		settle := min(timeout, 250*time.Millisecond)
		snap, err := s.studioBridge.TriggerAndSnapshot(ctx, settle)
		if err != nil {
			return ngmcp.ErrorResult(err, nil), nil
		}
		tty := snap.LastSurfaceTTY
		if len(tty) > MaxCapturedSurfaceText {
			tty = tty[:MaxCapturedSurfaceText]
		}
		var surfaces []surfaceCapture
		if snap.LastSurfaceID != "" || tty != "" {
			surfaces = append(surfaces, surfaceCapture{
				NodeID:  snap.LastSurfaceID,
				Renders: int(snap.Stats.SurfaceRenders),
				TTY:     tty,
			})
		}
		return ngmcp.TextResult(map[string]any{
			"mode":        "studio_live",
			"target":      s.studioBridge.DefaultTarget(),
			"stats":       snap.Stats,
			"surfaces":    surfaces,
			"logs":        snap.RecentLogs,
			"diagnostics": snap.RecentDiagnostics,
		})
	}

	// Resolve Spec from inline string or DocumentStore.
	var (
		spec      *nodegraph.Spec
		effTarget string
		err       error
	)
	if strings.TrimSpace(args.Spec) != "" {
		effTarget = "inline"
		spec, err = nodegraph.Parse([]byte(args.Spec))
	} else {
		effTarget = strings.TrimSpace(args.Target)
		if effTarget == "" {
			effTarget = s.store.DefaultTarget()
		}
		spec, _, err = s.store.Get(ctx, effTarget)
	}
	if err != nil {
		return ngmcp.ErrorResult(err, nil), nil
	}

	// Fail-closed static + capability verification BEFORE instantiating Engine.
	if _, valErr := nodegraph.Validate(spec, s.catalog.Registry(), nodegraph.ValidateOptions{
		Backend: s.catalog.BackendProfile(),
	}); valErr != nil {
		return ngmcp.ErrorResult(valErr, map[string]any{
			"target": effTarget,
			"error":  valErr.Error(),
		}), nil
	}
	if capErr := nebula.VerifySpecCapabilities(spec, s.policy); capErr != nil {
		return ngmcp.ErrorResult(capErr, map[string]any{
			"target":            effTarget,
			"capability_denied": true,
			"error":             capErr.Error(),
		}), nil
	}

	// Execute isolated bounded Engine run.
	var (
		capMu   sync.Mutex
		surfMap = make(map[string]*surfaceCapture)
		diags   []diagCapture
		logBuf  boundedBuffer
	)
	logBuf.limit = MaxCapturedLogBytes

	stopOnce := true
	if args.StopOnce != nil {
		stopOnce = *args.StopOnce
	}

	manualMode := len(args.Inject) > 0
	runCatalog := s.catalog
	var (
		clk       nebula.Clock
		manualClk *nebula.ManualClock
	)
	if manualMode {
		manualClk = nebula.NewManualClock(time.Time{})
		clk = manualClk
		stopOnce = false
		var catErr error
		runCatalog, catErr = quiescentSourcesCatalog(s.catalog)
		if catErr != nil {
			return ngmcp.ErrorResult(catErr, nil), nil
		}
	}

	eng, err := nebula.NewEngine(spec, runCatalog, nebula.EngineOptions{
		Policy:               s.policy,
		Clock:                clk,
		NodeHost:             s.nodeHost,
		Output:               &logBuf,
		StopAfterFirstRender: stopOnce,
		OnRender: func(ev nebula.FrameRenderEvent) {
			capMu.Lock()
			defer capMu.Unlock()
			sc, ok := surfMap[ev.NodeID]
			if !ok {
				sc = &surfaceCapture{NodeID: ev.NodeID}
				surfMap[ev.NodeID] = sc
			}
			sc.Renders++
			if ev.TTY != "" && !strings.Contains(ev.TTY, "\x1b_G") {
				txt := ev.TTY
				if len(txt) > MaxCapturedSurfaceText {
					txt = txt[:MaxCapturedSurfaceText]
				}
				sc.TTY = txt
			}
			if ev.Frame != nil {
				sc.HasFrame = true
				sc.FrameFormat = ev.Frame.Format()
				sc.FrameWidth = ev.Frame.Width()
				sc.FrameHeight = ev.Frame.Height()
			}
		},
		OnDiagnostic: func(d nebula.Diagnostic) {
			capMu.Lock()
			defer capMu.Unlock()
			if len(diags) >= 64 {
				return
			}
			errStr := ""
			if d.Err != nil {
				errStr = d.Err.Error()
			}
			diags = append(diags, diagCapture{
				Level:   string(d.Level),
				NodeID:  d.NodeID,
				Message: d.Message,
				Error:   errStr,
			})
		},
	})
	if err != nil {
		return ngmcp.ErrorResult(err, nil), nil
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if manualMode {
		if err := driveManualRun(runCtx, eng, manualClk, spec, s.catalog.Registry(), args.Inject, args.MaxFrames); err != nil {
			return ngmcp.ErrorResult(err, nil), nil
		}
	} else {
		runErr := eng.Run(runCtx)
		if runErr != nil && !errors.Is(runErr, context.DeadlineExceeded) && !errors.Is(runErr, context.Canceled) {
			return ngmcp.ErrorResult(runErr, nil), nil
		}
	}

	// Collect surface outputs in deterministic node ID order.
	capMu.Lock()
	surfIDs := slices.Sorted(maps.Keys(surfMap))
	surfaces := make([]surfaceCapture, 0, len(surfIDs))
	for _, id := range surfIDs {
		surfaces = append(surfaces, *surfMap[id])
	}
	diagsOut := append([]diagCapture(nil), diags...)
	capMu.Unlock()

	var logLines []string
	if rawLog := strings.TrimRight(logBuf.String(), "\n"); rawLog != "" {
		logLines = strings.Split(rawLog, "\n")
	}

	modeLabel := "oneshot"
	if manualMode {
		modeLabel = "manual_inject"
	}
	return ngmcp.TextResult(map[string]any{
		"mode":        modeLabel,
		"target":      effTarget,
		"stats":       eng.Stats(),
		"surfaces":    surfaces,
		"logs":        logLines,
		"diagnostics": diagsOut,
	})
}

func driveManualRun(
	ctx context.Context,
	eng *nebula.Engine,
	clk *nebula.ManualClock,
	spec *nodegraph.Spec,
	reg *nodegraph.Registry,
	injects []injectInput,
	maxFrames int,
) error {
	frames := maxFrames
	if frames <= 0 {
		frames = 3
	}
	if frames > MaxManualFrames {
		frames = MaxManualFrames
	}

	runDone := make(chan struct{})
	runCtx, cancelRun := context.WithCancel(ctx)
	go func() {
		defer close(runDone)
		_ = eng.Run(runCtx)
	}()
	defer func() {
		cancelRun()
		<-runDone
	}()

	// Synchronize coordinator loop startup before injecting.
	if err := eng.Barrier(runCtx); err != nil {
		return err
	}

	for idx, item := range injects {
		if (item.Outlet == "") == (item.Inlet == "") {
			return fmt.Errorf("inject[%d]: specify exactly one of 'outlet' or 'inlet'", idx)
		}
		portType := inferPortType(spec, reg, item.Node, item.Outlet, item.Inlet)
		val, err := buildInjectedValue(item.Type, portType, item.Value)
		if err != nil {
			return fmt.Errorf("inject[%d] (%s): %w", idx, item.Node, err)
		}
		if item.Outlet != "" {
			if err := eng.Inject(runCtx, item.Node, item.Outlet, val); err != nil {
				return fmt.Errorf("inject[%d]: %w", idx, err)
			}
		} else {
			if err := eng.SendInput(runCtx, item.Node, item.Inlet, val); err != nil {
				return fmt.Errorf("inject[%d]: %w", idx, err)
			}
		}
	}

	if err := eng.Barrier(runCtx); err != nil {
		return err
	}
	for range frames {
		if _, err := clk.Advance(runCtx, time.Second/60); err != nil {
			return err
		}
		if err := eng.Barrier(runCtx); err != nil {
			return err
		}
	}
	return nil
}

func inferPortType(spec *nodegraph.Spec, reg *nodegraph.Registry, nodeID, outlet, inlet string) nodegraph.DataType {
	nspec, ok := spec.Nodes[nodeID]
	if !ok || reg == nil {
		return nodegraph.DataType{}
	}
	def, ok := reg.Lookup(nspec.Type)
	if !ok {
		return nodegraph.DataType{}
	}
	if outlet != "" {
		if p, okP := def.Outlet(outlet); okP {
			return p.Type
		}
	}
	if inlet != "" {
		if p, okP := def.Inlet(inlet); okP {
			return p.Type
		}
	}
	return nodegraph.DataType{}
}

func buildInjectedValue(explicitKind string, declared nodegraph.DataType, raw json.RawMessage) (nebula.Value, error) {
	kind := strings.ToLower(strings.TrimSpace(explicitKind))
	if kind == "" && declared.Valid() {
		kind = string(declared.Base)
	}
	trimmed := bytes.TrimSpace(raw)

	switch kind {
	case "event":
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return nebula.BangValue(), nil
		}
		var payload any
		if err := json.Unmarshal(trimmed, &payload); err != nil {
			return nebula.Value{}, err
		}
		return nebula.EventValue(payload), nil

	case "bytes":
		if len(trimmed) > 0 && trimmed[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return nebula.Value{}, err
			}
			return nebula.BytesValue([]byte(s)), nil
		}
		return nebula.BytesValue(trimmed), nil

	case "string":
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nebula.Value{}, fmt.Errorf("expected JSON string for string port: %w", err)
		}
		return nebula.StringValue(s)

	case "number":
		var n float64
		if err := json.Unmarshal(trimmed, &n); err != nil {
			return nebula.Value{}, fmt.Errorf("expected JSON number: %w", err)
		}
		return nebula.NumberValue(n)

	case "bool":
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return nebula.Value{}, fmt.Errorf("expected JSON boolean: %w", err)
		}
		return nebula.BoolValue(b), nil

	case "json":
		if len(trimmed) == 0 {
			trimmed = []byte("null")
		}
		return nebula.JSONValue(trimmed)

	case "table":
		if len(trimmed) == 0 {
			return nebula.Value{}, errors.New("expected CSV string or JSON array/object for table port")
		}
		if trimmed[0] == '"' {
			var csvStr string
			if err := json.Unmarshal(trimmed, &csvStr); err != nil {
				return nebula.Value{}, err
			}
			tbl, err := nebula.ParseTableCSV("", []byte(csvStr), ',')
			if err != nil {
				return nebula.Value{}, err
			}
			return nebula.TableValue(tbl)
		}
		tbl, err := nebula.ParseTableJSON("", trimmed, "")
		if err != nil {
			return nebula.Value{}, err
		}
		return nebula.TableValue(tbl)

	default:
		// Fallback inference from JSON token shape (e.g. BaseAny inlet on surface/log@1).
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return nebula.BangValue(), nil
		}
		switch trimmed[0] {
		case '"':
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return nebula.Value{}, err
			}
			return nebula.StringValue(s)
		case 't', 'f':
			var b bool
			if err := json.Unmarshal(trimmed, &b); err != nil {
				return nebula.Value{}, err
			}
			return nebula.BoolValue(b), nil
		case '{', '[':
			return nebula.JSONValue(trimmed)
		default:
			var n float64
			if err := json.Unmarshal(trimmed, &n); err == nil {
				return nebula.NumberValue(n)
			}
			return nebula.JSONValue(trimmed)
		}
	}
}

func decodeStrictRunJSON(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON arguments: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON arguments: unexpected trailing data")
	}
	return nil
}

type passiveSourceNode struct{}

func (passiveSourceNode) Close() error { return nil }

// quiescentSourcesCatalog returns a derived Catalog with identical TypeDefs,
// inlet hotness, capability rules, and graph/* components, while replacing
// autonomous source/* background loops with passive placeholders so synthetic
// ManualClock "inject" runs execute 100% deterministically without background
// polling races.
func quiescentSourcesCatalog(base *nebula.Catalog) (*nebula.Catalog, error) {
	derived := nebula.NewCatalog()
	for _, desc := range base.Descriptors() {
		switch desc.TypeDef.ID.Namespace {
		case nodegraph.NamespaceGraph:
			continue // Registered from the component Library below.
		case nodegraph.NamespaceSource:
			desc.Factory = func(_ nebula.NodeInit) (nebula.Node, error) {
				return passiveSourceNode{}, nil
			}
		}
		if err := derived.Register(desc); err != nil {
			return nil, err
		}
	}
	entries := base.Library().List()
	components := make([]nebula.SubgraphSource, 0, len(entries))
	for _, entry := range entries {
		components = append(components, nebula.SubgraphSource{Spec: entry.Spec, Origin: entry.Origin})
	}
	if _, err := derived.RegisterSubgraphs(components); err != nil {
		return nil, err
	}
	return derived, nil
}

type boundedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	origLen := len(p)
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = b.buf.Write(p)
	}
	return origLen, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
