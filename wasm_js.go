// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js

package nebula

import "context"

type unavailableNodeHost struct{}

func (unavailableNodeHost) Compile(_ context.Context, _ WASMModuleConfig) (WASMCompiledModule, error) {
	return nil, ErrWASMHostUnavailable
}

func (unavailableNodeHost) Close(_ context.Context) error { return nil }

// DefaultNodeHost returns the target's default WASM NodeHost.
//
// Under GOOS=js GOARCH=wasm, DefaultNodeHost returns ErrWASMHostUnavailable
// until Milestone 9 wires browser WebAssembly hosting.
func DefaultNodeHost() NodeHost {
	return unavailableNodeHost{}
}
