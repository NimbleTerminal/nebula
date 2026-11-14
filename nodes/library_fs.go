// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// MaxLibraryFiles caps the number of component spec files loaded from a single
// workspace library directory.
const MaxLibraryFiles = 256

// LoadLibraryDir loads all *.yaml, *.yml, and *.json reusable component specs
// from dir into cat with bounded file counts, bounded byte reads, and strict
// symlink confinement inside dir. Cross-file nested subgraphs within dir are
// resolved regardless of filename order.
func LoadLibraryDir(cat *nebula.Catalog, dir string) ([]nodegraph.TypeDef, error) {
	if cat == nil {
		return nil, fmt.Errorf("%w: nil Catalog", nodegraph.ErrInvalidSpec)
	}
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || cleanDir == "." && strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: empty library directory path", nodegraph.ErrInvalidSpec)
	}
	rootReal, err := filepath.EvalSymlinks(cleanDir)
	if err != nil {
		return nil, fmt.Errorf("resolve library dir %q: %w", dir, err)
	}
	rootInfo, err := os.Stat(rootReal)
	if err != nil {
		return nil, fmt.Errorf("stat library dir %q: %w", dir, err)
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("library path %q is not a directory", dir)
	}

	entries, err := os.ReadDir(rootReal)
	if err != nil {
		return nil, fmt.Errorf("read library dir %q: %w", dir, err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		if ext == ".yaml" || ext == ".yml" || ext == ".json" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if len(names) > MaxLibraryFiles {
		return nil, fmt.Errorf("%w: library dir %q contains %d component files (max %d)", nodegraph.ErrSpecTooLarge, dir, len(names), MaxLibraryFiles)
	}
	if len(names) == 0 {
		return nil, nil
	}

	batch := make([]nebula.SubgraphSource, 0, len(names))
	for _, name := range names {
		candidate := filepath.Join(rootReal, name)
		fileReal, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			return nil, fmt.Errorf("resolve component file %q: %w", candidate, err)
		}
		if !isWithinRealDir(rootReal, fileReal) {
			return nil, fmt.Errorf("%w: component file %q escapes library directory %q", nebula.ErrPathBlocked, name, dir)
		}
		raw, err := readBoundedRegularFile(fileReal, nodegraph.DefaultMaxSpecBytes)
		if err != nil {
			return nil, fmt.Errorf("read component file %q: %w", name, err)
		}
		spec, err := parseComponentBytes(name, raw)
		if err != nil {
			return nil, fmt.Errorf("parse component file %q: %w", name, err)
		}
		batch = append(batch, nebula.SubgraphSource{
			Spec:   spec,
			Origin: fileReal,
		})
	}
	return cat.RegisterSubgraphs(batch)
}

// SaveComponentToDir writes spec as canonical YAML (<name>.yaml or
// <name>@v<major>.yaml when component_version > 1) inside dir using atomic
// temp-file + rename and symlink-escape protection.
func SaveComponentToDir(dir string, spec *nodegraph.Spec) (string, error) {
	if spec == nil {
		return "", fmt.Errorf("%w: nil component spec", nodegraph.ErrInvalidSpec)
	}
	tid, err := spec.ComponentTypeID()
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty library directory path", nodegraph.ErrInvalidSpec)
	}
	if err := os.MkdirAll(trimmed, 0o755); err != nil {
		return "", fmt.Errorf("create library dir %q: %w", dir, err)
	}
	rootReal, err := filepath.EvalSymlinks(trimmed)
	if err != nil {
		return "", fmt.Errorf("resolve library dir %q: %w", dir, err)
	}

	filename := tid.Name + ".yaml"
	if tid.Major > 1 {
		filename = fmt.Sprintf("%s@%d.yaml", tid.Name, tid.Major)
	}
	dest := filepath.Join(rootReal, filename)
	if !isWithinRealDir(rootReal, dest) {
		return "", fmt.Errorf("%w: target path %q escapes library directory %q", nebula.ErrPathBlocked, filename, dir)
	}
	if fi, lerr := os.Lstat(dest); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: refusing to overwrite symlink %q", nebula.ErrPathBlocked, dest)
		}
		if fi.IsDir() {
			return "", fmt.Errorf("target path %q is a directory", dest)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", fmt.Errorf("stat target %q: %w", dest, lerr)
	}

	yamlBytes, err := nodegraph.MarshalYAML(spec)
	if err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(rootReal, ".nebula-comp-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp component file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(yamlBytes); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp component file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp component file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return "", fmt.Errorf("chmod temp component file: %w", err)
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return "", fmt.Errorf("commit component file %q: %w", dest, err)
	}
	cleanup = false
	return dest, nil
}

func isWithinRealDir(rootReal, candidateReal string) bool {
	rel, err := filepath.Rel(rootReal, candidateReal)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func readBoundedRegularFile(path string, maxBytes int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if fi.Size() > int64(maxBytes) {
		return nil, fmt.Errorf("%w: file exceeds %d bytes", nodegraph.ErrSpecTooLarge, maxBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxBytes {
		return nil, fmt.Errorf("%w: file exceeds %d bytes", nodegraph.ErrSpecTooLarge, maxBytes)
	}
	return raw, nil
}
