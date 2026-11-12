// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command hn-typesetter compiles to a WASI preview 1 reactor module
// implementing Nebula's wasm/neomantra.hn-typesetter@1 node.
package main

import (
	"fmt"
	"math"

	"nimbleterminal.dev/nebula/internal/hntypeset"
	"nimbleterminal.dev/nebula/internal/wasmabi"
	"nimbleterminal.dev/nebula/internal/wasmguests/pdk"
)

var (
	defaultLimit = 30
	docTitle     = hntypeset.DefaultTitle
)

func guestInit() int32 {
	limit64, err := pdk.ParamInt("limit", 30)
	if err != nil {
		return pdk.SetError(err)
	}
	if limit64 < 1 || limit64 > 500 {
		return pdk.SetError(fmt.Errorf("limit %d outside 1..500", limit64))
	}
	title, err := pdk.ParamString("title", hntypeset.DefaultTitle)
	if err != nil {
		return pdk.SetError(err)
	}
	defaultLimit = int(limit64)
	docTitle = hntypeset.NormalizeTitle(title)
	return wasmabi.StatusOK
}

func guestOnInput() int32 {
	if pdk.TriggerInlet() != "json" {
		return wasmabi.StatusOK
	}
	inVal, ok, err := pdk.ReadInlet("json")
	if err != nil {
		return pdk.SetError(err)
	}
	if !ok || inVal.Tag != wasmabi.TagJSON {
		return pdk.SetError(fmt.Errorf("expected json value on inlet \"json\""))
	}

	limit := defaultLimit
	if coldVal, hasCold, coldErr := pdk.ReadInlet("limit"); coldErr != nil {
		return pdk.SetError(coldErr)
	} else if hasCold && coldVal.Tag == wasmabi.TagNumber && !math.IsNaN(coldVal.Num) {
		clamped := int(math.Round(coldVal.Num))
		clamped = max(1, min(500, clamped))
		limit = clamped
	}

	stories, err := hntypeset.ParsePayload(inVal.Bytes, limit)
	if err != nil {
		return pdk.SetError(err)
	}
	markup := hntypeset.RenderHTML(docTitle, stories)

	if err := pdk.EmitNumber("count", float64(len(stories))); err != nil {
		return pdk.SetError(err)
	}
	if err := pdk.EmitDocument("document", docTitle, markup); err != nil {
		return pdk.SetError(err)
	}
	return wasmabi.StatusOK
}

func main() {
	// Retain entry points for non-WASI static analysis builds.
	if false {
		_ = guestInit()
		_ = guestOnInput()
	}
}
