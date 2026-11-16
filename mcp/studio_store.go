// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/ngmcp"
)

// StudioStore adapts a live Nebula Studio RemoteBridge to ngmcp.DocumentStore
// so MCP agents can inspect and co-edit the active graph in real time while
// preserving the human user's undo history and fail-closed capability policy.
type StudioStore struct {
	bridge *studio.RemoteBridge
}

// NewStudioStore constructs a live StudioStore backed by bridge.
func NewStudioStore(bridge *studio.RemoteBridge) *StudioStore {
	return &StudioStore{bridge: bridge}
}

// DefaultTarget implements ngmcp.DocumentStore.
func (s *StudioStore) DefaultTarget() string {
	return s.bridge.DefaultTarget()
}

// ListTargets implements ngmcp.DocumentStore.
func (s *StudioStore) ListTargets(_ context.Context) ([]string, error) {
	def := s.bridge.DefaultTarget()
	if def == "studio" {
		return []string{"studio"}, nil
	}
	return []string{def, "studio"}, nil
}

func (s *StudioStore) matchesStudioTarget(target string) bool {
	t := strings.TrimSpace(target)
	if t == "" || t == "studio" {
		return true
	}
	def := s.bridge.DefaultTarget()
	if t == def || filepath.Clean(t) == filepath.Clean(def) {
		return true
	}
	if def != "" && filepath.Base(t) == filepath.Base(def) {
		return true
	}
	return false
}

// Get implements ngmcp.DocumentStore.
func (s *StudioStore) Get(ctx context.Context, target string) (*nodegraph.Spec, uint64, error) {
	if !s.matchesStudioTarget(target) {
		return nil, 0, fmt.Errorf("%w: live Studio session only serves active graph %q (or \"studio\")", ngmcp.ErrGraphNotFound, s.bridge.DefaultTarget())
	}
	snap, err := s.bridge.Snapshot(ctx)
	if err != nil {
		return nil, 0, err
	}
	return snap.Spec, snap.Revision, nil
}

// Put implements ngmcp.DocumentStore by routing next through Studio's visual
// editor and live Nebula Engine hot-reload pipeline with atomic revision CAS.
func (s *StudioStore) Put(ctx context.Context, target string, next *nodegraph.Spec, _ nodegraph.SpecDiff, opts ngmcp.PutOptions) (ngmcp.PutResult, error) {
	if !s.matchesStudioTarget(target) {
		return ngmcp.PutResult{}, fmt.Errorf("%w: live Studio session only edits active graph %q (or \"studio\")", ngmcp.ErrGraphNotFound, s.bridge.DefaultTarget())
	}
	commitRes, err := s.bridge.ApplySpecCAS(ctx, next, opts.ExpectedRevision, opts.Save)
	if err != nil {
		if errors.Is(err, studio.ErrStudioRevisionConflict) {
			return ngmcp.PutResult{}, ngmcp.ErrConflict
		}
		return ngmcp.PutResult{}, err
	}
	meta := map[string]any{
		"mode":  "studio_live",
		"stats": commitRes.Stats,
	}
	if commitRes.Reload != nil {
		meta["live_reload"] = commitRes.Reload
	}
	effTarget := commitRes.SpecPath
	if effTarget == "" {
		effTarget = s.bridge.DefaultTarget()
	}
	return ngmcp.PutResult{
		Revision: commitRes.Revision,
		Target:   effTarget,
		Saved:    commitRes.Saved,
		Metadata: meta,
	}, nil
}
