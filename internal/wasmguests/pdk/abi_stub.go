// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !(wasip1 && wasm)

package pdk

func extismAlloc(uint64) uint64               { return 0 }
func extismFree(uint64)                       {}
func extismLength(uint64) uint64              { return 0 }
func extismLoadU64(uint64) uint64             { return 0 }
func extismLoadU8(uint64) uint32              { return 0 }
func extismStoreU64(uint64, uint64)           {}
func extismStoreU8(uint64, uint32)            {}
func extismInputLength() uint64               { return 0 }
func extismInputLoadU64(uint64) uint64        { return 0 }
func extismInputLoadU8(uint64) uint32         { return 0 }
func extismErrorSet(uint64)                   {}
func extismHTTPRequest(uint64, uint64) uint64 { return 0 }

func hostReadInlet(uint64) uint64          { return 0 }
func hostWriteOutlet(uint64, uint64) int32 { return 0 }
func hostGetParam(uint64) uint64           { return 0 }
func hostLog(int32, uint64)                {}
func hostFetchHTTP(uint64) uint64          { return 0 }
