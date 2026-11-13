// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// WASMHNTypesetterID is the sandboxed WASI Hacker News typesetter node type
// identifier from the Nebula specification ("wasm/neomantra.hn-typesetter@1").
var WASMHNTypesetterID = nodegraph.MustParseTypeID("wasm/neomantra.hn-typesetter@1")

// WASMHNTypesetterDescriptor returns the NodeDescriptor for
// wasm/neomantra.hn-typesetter@1, backed by a Go-compiled WASI preview 1
// reactor module running under Nebula's NodeHost (Extism/wazero on native
// targets and globalThis.WebAssembly on js/wasm).
func WASMHNTypesetterDescriptor() nebula.NodeDescriptor {
	td := hnTypesetterTypeDef(
		WASMHNTypesetterID,
		"Sandboxed WASI Hacker News typesetter producing a constrained NT HTML document.",
	)
	return nebula.NewWASMNodeDescriptor(td, nebula.WASMModuleConfig{
		Name:   WASMHNTypesetterID.String(),
		Loader: loadEmbeddedHNTypesetterWASM,
	})
}
