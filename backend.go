// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import nodegraph "nimbleterminal.dev/ntnodegraph"

// Edge delivery kinds supported by the Nebula runtime.
const (
	EdgeKindSignal = "signal"
	EdgeKindFrame  = "frame"
	EdgeKindEvent  = "event"
)

// BackendName identifies the Nebula runtime in nodegraph TypeDef.Backends and BackendProfile.
const BackendName = "nebula"

// BackendProfile returns the nodegraph.BackendProfile describing the namespaces,
// edge kinds, cycle rules, and capability kinds supported by Nebula's native
// runtime.
//
// Synchronous signal/event cycles are rejected statically, whereas feedback
// loops routed across at least one "frame" edge break synchronous recursion by
// coalescing delivery onto the next frame tick.
func BackendProfile() *nodegraph.BackendProfile {
	return &nodegraph.BackendProfile{
		Name:                   BackendName,
		EdgeKinds:              []string{EdgeKindSignal, EdgeKindFrame, EdgeKindEvent},
		DefaultEdgeKind:        EdgeKindSignal,
		AllowCycles:            false,
		CycleBreakingEdgeKinds: []string{EdgeKindFrame},
		Namespaces: []string{
			nodegraph.NamespaceSource,
			nodegraph.NamespaceTransform,
			nodegraph.NamespaceSurface,
			nodegraph.NamespaceWASM,
			nodegraph.NamespaceGPU,
			nodegraph.NamespaceGraph,
			nodegraph.NamespaceAgent,
		},
		Capabilities: []string{
			"net",
			"fs",
			"gpu",
			"storage",
			"tty",
			"camera",
			"audio",
		},
	}
}
