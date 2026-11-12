// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package mcp implements the Nebula Model Context Protocol (MCP) server,
// composing internal/nodegraph/ngmcp's pure authoring tools ("list", "read",
// "validate", "edit") with confined workspace file persistence, fail-closed
// Nebula runtime execution ("run"), and live Nebula Studio co-editing.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/nodegraph/ngmcp"
)

// ErrPathEscapesWorkspace is returned when an MCP target path attempts to
// traverse or symlink outside the configured WorkspaceRoot.
var ErrPathEscapesWorkspace = errors.New("nebula/mcp: target path escapes workspace root")

const (
	maxListedFiles = 256
	maxWalkDepth   = 5
)

// FileStore persists ntnodegraph specifications as canonical YAML or JSON files
// strictly confined inside a configured workspace root directory.
type FileStore struct {
	mu            sync.RWMutex
	root          string
	realRoot      string
	defaultTarget string
}

// NewFileStore constructs a confined FileStore rooted at rootDir (defaulting to ".").
func NewFileStore(rootDir, defaultTarget string) (*FileStore, error) {
	if strings.TrimSpace(rootDir) == "" {
		rootDir = "."
	}
	absRoot, err := filepath.Abs(filepath.Clean(rootDir))
	if err != nil {
		return nil, fmt.Errorf("nebula/mcp: resolve workspace root: %w", err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("nebula/mcp: stat workspace root %q: %w", absRoot, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("nebula/mcp: workspace root %q is not a directory", absRoot)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = absRoot
	}

	fsStore := &FileStore{
		root:     absRoot,
		realRoot: realRoot,
	}
	if strings.TrimSpace(defaultTarget) != "" {
		rel, _, err := fsStore.resolveConfined(defaultTarget)
		if err != nil {
			return nil, err
		}
		fsStore.defaultTarget = rel
	}
	return fsStore, nil
}

// Root returns the canonical absolute workspace directory path.
func (f *FileStore) Root() string {
	return f.root
}

// DefaultTarget implements ngmcp.DocumentStore.
func (f *FileStore) DefaultTarget() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.defaultTarget
}

// ListTargets implements ngmcp.DocumentStore by scanning up to maxListedFiles
// .yaml/.yml/.json files within WorkspaceRoot in deterministic sorted order.
func (f *FileStore) ListTargets(_ context.Context) ([]string, error) {
	var targets []string
	_ = filepath.WalkDir(f.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, relErr := filepath.Rel(f.root, p)
		if relErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "vendor" || d.Name() == "node_modules" || d.Name() == "bin" || d.Name() == "dist") {
				return filepath.SkipDir
			}
			if strings.Count(relSlash, "/") >= maxWalkDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if len(targets) >= maxListedFiles {
			return filepath.SkipAll
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext == ".yaml" || ext == ".yml" {
			targets = append(targets, relSlash)
		}
		return nil
	})
	slices.Sort(targets)
	return targets, nil
}

// Get implements ngmcp.DocumentStore.
func (f *FileStore) Get(_ context.Context, target string) (*nodegraph.Spec, error) {
	f.mu.RLock()
	if strings.TrimSpace(target) == "" {
		target = f.defaultTarget
	}
	f.mu.RUnlock()
	if strings.TrimSpace(target) == "" {
		return nil, ngmcp.ErrTargetRequired
	}

	_, fullPath, err := f.resolveConfined(target)
	if err != nil {
		return nil, err
	}
	info, statErr := os.Stat(fullPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return nil, fmt.Errorf("%w: %q", ngmcp.ErrGraphNotFound, target)
		}
		return nil, statErr
	}
	if info.Size() > int64(nodegraph.DefaultMaxSpecBytes) {
		return nil, fmt.Errorf("%w: %d bytes > %d max", nodegraph.ErrSpecTooLarge, info.Size(), nodegraph.DefaultMaxSpecBytes)
	}
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		return nil, err
	}
	return nodegraph.Parse(raw)
}

// Put implements ngmcp.DocumentStore via atomic temp-file rename inside the
// confined workspace directory.
func (f *FileStore) Put(_ context.Context, target string, next *nodegraph.Spec, _ nodegraph.SpecDiff, opts ngmcp.PutOptions) (ngmcp.PutResult, error) {
	if next == nil {
		return ngmcp.PutResult{}, fmt.Errorf("%w: nil spec", nodegraph.ErrInvalidSpec)
	}
	f.mu.RLock()
	if strings.TrimSpace(target) == "" {
		target = f.defaultTarget
	}
	f.mu.RUnlock()
	if strings.TrimSpace(target) == "" {
		return ngmcp.PutResult{}, ngmcp.ErrTargetRequired
	}

	relSlash, fullPath, err := f.resolveConfined(target)
	if err != nil {
		return ngmcp.PutResult{}, err
	}

	perm := fs.FileMode(0o644)
	if info, statErr := os.Stat(fullPath); statErr != nil {
		if !os.IsNotExist(statErr) {
			return ngmcp.PutResult{}, statErr
		}
		if !opts.Create {
			return ngmcp.PutResult{}, fmt.Errorf("%w: %q (pass create=true to create a new file)", ngmcp.ErrGraphNotFound, relSlash)
		}
	} else {
		perm = info.Mode().Perm()
	}

	var encoded []byte
	if strings.EqualFold(filepath.Ext(fullPath), ".json") {
		encoded, err = nodegraph.MarshalJSON(next)
	} else {
		encoded, err = nodegraph.MarshalYAML(next)
	}
	if err != nil {
		return ngmcp.PutResult{}, err
	}

	parentDir := filepath.Dir(fullPath)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return ngmcp.PutResult{}, err
	}
	// Re-verify parent directory symlinks after MkdirAll so no symlink escape is possible.
	if err := f.verifyRealAncestor(parentDir); err != nil {
		return ngmcp.PutResult{}, err
	}

	tmp, err := os.CreateTemp(parentDir, ".nebula-mcp-*")
	if err != nil {
		return ngmcp.PutResult{}, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return ngmcp.PutResult{}, err
	}
	if _, err := tmp.Write(encoded); err != nil {
		cleanup()
		return ngmcp.PutResult{}, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return ngmcp.PutResult{}, err
	}
	if err := os.Rename(tmpName, fullPath); err != nil {
		_ = os.Remove(tmpName)
		return ngmcp.PutResult{}, err
	}

	f.mu.Lock()
	if f.defaultTarget == "" {
		f.defaultTarget = relSlash
	}
	f.mu.Unlock()

	return ngmcp.PutResult{
		Target: relSlash,
		Saved:  true,
	}, nil
}

func (f *FileStore) resolveConfined(target string) (relSlash, fullPath string, err error) {
	cleaned := filepath.Clean(target)
	var candidate string
	if filepath.IsAbs(cleaned) {
		candidate = cleaned
	} else {
		candidate = filepath.Join(f.root, cleaned)
	}
	rel, err := filepath.Rel(f.root, candidate)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrPathEscapesWorkspace, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", fmt.Errorf("%w: %q", ErrPathEscapesWorkspace, target)
	}
	if err := f.verifyRealAncestor(candidate); err != nil {
		return "", "", err
	}
	return filepath.ToSlash(rel), candidate, nil
}

func (f *FileStore) verifyRealAncestor(targetPath string) error {
	probe := targetPath
	for {
		realPath, err := filepath.EvalSymlinks(probe)
		if err == nil {
			rel, relErr := filepath.Rel(f.realRoot, realPath)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("%w: symlink resolves outside workspace root", ErrPathEscapesWorkspace)
			}
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return fmt.Errorf("%w: %q", ErrPathEscapesWorkspace, targetPath)
		}
		probe = parent
	}
}
