// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build wasip1 && wasm

package pdk

// Standard Extism kernel host functions ("extism:host/env").

//go:wasmimport extism:host/env alloc
func extismAlloc(length uint64) uint64

//go:wasmimport extism:host/env free
func extismFree(offset uint64)

//go:wasmimport extism:host/env length
func extismLength(offset uint64) uint64

//go:wasmimport extism:host/env load_u64
func extismLoadU64(offset uint64) uint64

//go:wasmimport extism:host/env load_u8
func extismLoadU8(offset uint64) uint32

//go:wasmimport extism:host/env store_u64
func extismStoreU64(offset uint64, val uint64)

//go:wasmimport extism:host/env store_u8
func extismStoreU8(offset uint64, val uint32)

//go:wasmimport extism:host/env input_length
func extismInputLength() uint64

//go:wasmimport extism:host/env input_load_u64
func extismInputLoadU64(offset uint64) uint64

//go:wasmimport extism:host/env input_load_u8
func extismInputLoadU8(offset uint64) uint32

//go:wasmimport extism:host/env error_set
func extismErrorSet(offset uint64)

//go:wasmimport extism:host/env http_request
func extismHTTPRequest(reqOffset uint64, bodyOffset uint64) uint64

// Nebula node-host ABI v1 ("nebula:host/v1").

//go:wasmimport nebula:host/v1 read_inlet
func hostReadInlet(namePtr uint64) uint64

//go:wasmimport nebula:host/v1 write_outlet
func hostWriteOutlet(namePtr uint64, valPtr uint64) int32

//go:wasmimport nebula:host/v1 get_param
func hostGetParam(namePtr uint64) uint64

//go:wasmimport nebula:host/v1 log
func hostLog(level int32, msgPtr uint64)

//go:wasmimport nebula:host/v1 fetch_http
func hostFetchHTTP(reqPtr uint64) uint64
