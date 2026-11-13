// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command testprobe compiles to a WASI preview 1 reactor module exercising
// Nebula's host function ABI, capability gates, WASI sandbox isolation, memory
// ceilings, context cancellation, and fault recovery in unit tests.
package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"nimbleterminal.dev/nebula/internal/wasmabi"
	"nimbleterminal.dev/nebula/internal/wasmguests/pdk"
)

var (
	probeAction string
	probeURL    string
	sink        []byte
)

func probeInit() int32 {
	act, err := pdk.ParamString("action", "echo")
	if err != nil {
		return pdk.SetError(err)
	}
	urlParam, err := pdk.ParamString("url", "")
	if err != nil {
		return pdk.SetError(err)
	}
	if act == "init_fail" {
		return pdk.SetError(errors.New("deliberate nebula_init parameter error"))
	}
	probeAction = act
	probeURL = urlParam
	return wasmabi.StatusOK
}

func probeOnInput() int32 {
	inlet := pdk.TriggerInlet()
	switch probeAction {
	case "echo":
		v, ok, err := pdk.ReadInlet(inlet)
		if err != nil {
			return pdk.SetError(err)
		}
		if !ok {
			return pdk.SetError(fmt.Errorf("missing inlet %q", inlet))
		}
		prefix, _ := pdk.ParamString("prefix", "")
		if cold, hasCold, coldErr := pdk.ReadInlet("tag"); coldErr != nil {
			return pdk.SetError(coldErr)
		} else if hasCold && cold.Tag == wasmabi.TagString {
			prefix += cold.Str + ":"
		}
		pdk.LogInfo("echoing from wasm guest")
		return pdk.SetError(pdk.EmitString("out", prefix+v.Str))

	case "fetch_http":
		target := probeURL
		if v, ok, err := pdk.ReadInlet(inlet); err == nil && ok && v.Tag == wasmabi.TagString && v.Str != "" {
			target = v.Str
		}
		resp, err := pdk.FetchHTTP("GET", target)
		if err != nil {
			return pdk.SetError(err)
		}
		return pdk.SetError(pdk.EmitBytes("body", resp.Body))

	case "extism_http_bypass":
		// Attempt to bypass Nebula's capability policy via Extism's raw http_request.
		_ = pdk.TryDirectExtismHTTP(probeURL)
		return pdk.SetError(errors.New("unexpectedly survived extism http_request"))

	case "fs_escape":
		data, err := os.ReadFile("/etc/hosts")
		if err == nil {
			return pdk.SetError(fmt.Errorf("sandbox breach: read %d bytes from /etc/hosts", len(data)))
		}
		return pdk.SetError(pdk.EmitString("out", "fs_blocked"))

	case "env_leak":
		val := os.Getenv("HOME")
		if val != "" || len(os.Environ()) != 0 {
			return pdk.SetError(fmt.Errorf("sandbox breach: host env visible (%d vars)", len(os.Environ())))
		}
		return pdk.SetError(pdk.EmitString("out", "env_clean"))

	case "texture_passthrough":
		v, ok, err := pdk.ReadInlet(inlet)
		if err != nil {
			return pdk.SetError(err)
		}
		if !ok || v.Tag != wasmabi.TagTexture {
			return pdk.SetError(errors.New("expected texture handle"))
		}
		return pdk.SetError(pdk.EmitTexture("tex", v.TexID, v.TexWidth, v.TexHeight, v.TexFormat))

	case "table_passthrough":
		v, ok, err := pdk.ReadInlet(inlet)
		if err != nil {
			return pdk.SetError(err)
		}
		if !ok || v.Tag != wasmabi.TagTable || v.Table == nil {
			return pdk.SetError(errors.New("expected table payload"))
		}
		return pdk.SetError(pdk.EmitTable("tbl", v.Table))

	case "panic":
		panic("simulated wasm guest panic")

	case "fatal_status":
		return pdk.SetFatalError(errors.New("explicit fatal guest status"))

	case "oom":
		// Allocate 96 MiB to exceed DefaultWASMMaxMemoryPages (64 MiB).
		buf := make([]byte, 96<<20)
		buf[0] = 1
		buf[len(buf)-1] = 2
		sink = buf
		runtime.KeepAlive(sink)
		return wasmabi.StatusOK

	case "spin":
		var x uint64 = 1
		for x != 0 {
			x += 2 // odd sequence never wraps to 0
		}
		return wasmabi.StatusOK

	default:
		return pdk.SetError(fmt.Errorf("unknown probe action %q", probeAction))
	}
}

func probeOnFrame() int32 {
	seq, _, _, err := wasmabi.DecodeFrameTick(pdk.CallInput())
	if err != nil {
		return pdk.SetError(err)
	}
	return pdk.SetError(pdk.EmitNumber("seq", float64(seq)))
}

func main() {
	if false {
		_ = probeInit()
		_ = probeOnInput()
		_ = probeOnFrame()
	}
}
