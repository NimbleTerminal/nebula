// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js && race

package nebula

import "github.com/tetratelabs/wazero"

// Under Go's race detector (-race), wazero's pure-Go SSA AOT compiler incurs
// ~15-35s of ThreadSanitizer instrumentation overhead per process when
// compiling multi-megabyte WASI modules on 3-vCPU CI runners, whereas wazero's
// pure-Go interpreter compiles in milliseconds while remaining 100% race-checked.
func baseWazeroRuntimeConfig() wazero.RuntimeConfig {
	return wazero.NewRuntimeConfigInterpreter()
}
