// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package nodes

import (
	_ "embed"
	"sync"

	"nimbleterminal.dev/nebula"
)

//go:embed wasmdata/hn_typesetter.wasm.gz
var embeddedHNTypesetterWASMGZ []byte

var (
	hnWASMOnce  sync.Once
	hnWASMBytes []byte
	hnWASMErr   error
)

func loadEmbeddedHNTypesetterWASM() ([]byte, error) {
	hnWASMOnce.Do(func() {
		hnWASMBytes, hnWASMErr = nebula.DecompressGzipWASM(embeddedHNTypesetterWASMGZ)
	})
	return hnWASMBytes, hnWASMErr
}
