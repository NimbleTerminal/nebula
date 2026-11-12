// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build wasip1 && wasm

package main

//go:wasmexport nebula_init
func nebulaInit() int32 {
	return probeInit()
}

//go:wasmexport nebula_on_input
func nebulaOnInput() int32 {
	return probeOnInput()
}

//go:wasmexport nebula_on_frame
func nebulaOnFrame() int32 {
	return probeOnFrame()
}
