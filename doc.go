// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package nebula implements the push-based, frame-synchronous dataflow runtime
// for ntnodegraph specifications.
//
// Nebula loads a declarative nodegraph.Spec, validates it against a native (and
// later WASM/GPU) node Catalog and BackendProfile, enforces fail-closed host
// capability grants before starting any node, and executes the graph using
// Max/MSP-style hot and cold inlets, signal/frame/event edge delivery policies,
// and a configurable frame clock (60 Hz by default).
package nebula
