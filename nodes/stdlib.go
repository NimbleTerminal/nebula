// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

//go:embed stdlib/*.yaml
var stdlibFS embed.FS

// StdlibOrigin is the origin tag assigned to embedded standard library components.
const StdlibOrigin = "stdlib"

// RegisterStdlib loads Nebula's embedded standard reusable graph/* components
// into cat. Call RegisterCore(cat) before RegisterStdlib(cat) so all primitive
// node types referenced by stdlib components are registered.
func RegisterStdlib(cat *nebula.Catalog) error {
	if cat == nil {
		return fmt.Errorf("%w: nil Catalog", nodegraph.ErrInvalidSpec)
	}
	entries, err := fs.ReadDir(stdlibFS, "stdlib")
	if err != nil {
		return fmt.Errorf("read embedded stdlib: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(path.Ext(entry.Name()))
		if ext == ".yaml" || ext == ".yml" || ext == ".json" {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)

	batch := make([]nebula.SubgraphSource, 0, len(names))
	for _, name := range names {
		p := path.Join("stdlib", name)
		raw, err := stdlibFS.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read embedded stdlib %q: %w", p, err)
		}
		spec, err := parseComponentBytes(name, raw)
		if err != nil {
			return fmt.Errorf("embedded stdlib %q: %w", p, err)
		}
		batch = append(batch, nebula.SubgraphSource{
			Spec:   spec,
			Origin: StdlibOrigin,
		})
	}
	_, err = cat.RegisterSubgraphs(batch)
	return err
}

func parseComponentBytes(filename string, raw []byte) (*nodegraph.Spec, error) {
	if strings.EqualFold(path.Ext(filename), ".json") {
		return nodegraph.ParseJSON(raw)
	}
	return nodegraph.ParseYAML(raw)
}
