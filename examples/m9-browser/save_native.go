// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package main

import (
	"fmt"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func exportCanonicalYAML(spec *nodegraph.Spec, data []byte) (string, error) {
	name := "graph.yaml"
	if spec != nil && spec.Name != "" {
		name = spec.Name + ".yaml"
	}
	return fmt.Sprintf("Canonical YAML validated in memory (%s, %d B)", name, len(data)), nil
}
