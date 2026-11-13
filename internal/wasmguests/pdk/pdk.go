// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package pdk provides the pure-Go guest SDK for authoring Nebula WASI nodes
// over Extism memory handles ("extism:host/env") and Nebula's host function
// module ("nebula:host/v1").
package pdk

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"nimbleterminal.dev/nebula/internal/wasmabi"
)

// ErrCapabilityDenied is returned inside a guest when HostFuncFetchHTTP is
// rejected by the host's fail-closed capability policy.
var ErrCapabilityDenied = errors.New("pdk: capability denied by host policy")

// CallInput reads the raw invocation bytes set by the host for the current
// exported entry point.
func CallInput() []byte {
	n := extismInputLength()
	if n == 0 {
		return nil
	}
	out := make([]byte, int(n))
	var off uint64
	for ; off+8 <= n; off += 8 {
		word := extismInputLoadU64(off)
		binary.LittleEndian.PutUint64(out[off:off+8], word)
	}
	for ; off < n; off++ {
		out[off] = byte(extismInputLoadU8(off))
	}
	return out
}

// TriggerInlet returns the hot inlet name that triggered nebula_on_input.
func TriggerInlet() string {
	return string(CallInput())
}

// ReadInlet reads and decodes the current WireValue on a hot or cold inlet.
func ReadInlet(name string) (wasmabi.WireValue, bool, error) {
	if name == "" {
		return wasmabi.WireValue{}, false, errors.New("pdk: empty inlet name")
	}
	namePtr := allocAndWrite([]byte(name))
	valPtr := hostReadInlet(namePtr)
	if valPtr == 0 {
		return wasmabi.WireValue{}, false, nil
	}
	raw := readAndFree(valPtr)
	wv, err := wasmabi.DecodeWireValue(raw)
	if err != nil {
		return wasmabi.WireValue{}, false, err
	}
	return wv, true, nil
}

// WriteOutlet encodes val and emits it onto outlet via HostFuncWriteOutlet.
func WriteOutlet(outlet string, val wasmabi.WireValue) error {
	if outlet == "" {
		return errors.New("pdk: empty outlet name")
	}
	encoded, err := wasmabi.EncodeWireValue(val)
	if err != nil {
		return err
	}
	namePtr := allocAndWrite([]byte(outlet))
	valPtr := allocAndWrite(encoded)
	rc := hostWriteOutlet(namePtr, valPtr)
	if rc != wasmabi.StatusOK {
		return fmt.Errorf("pdk: write_outlet(%q) failed with status %d", outlet, rc)
	}
	return nil
}

// EmitBytes emits a "bytes" value onto outlet.
func EmitBytes(outlet string, b []byte) error {
	return WriteOutlet(outlet, wasmabi.WireValue{Tag: wasmabi.TagBytes, Bytes: b})
}

// EmitString emits a "string" value onto outlet.
func EmitString(outlet, s string) error {
	return WriteOutlet(outlet, wasmabi.WireValue{Tag: wasmabi.TagString, Str: s})
}

// EmitNumber emits a "number" value onto outlet.
func EmitNumber(outlet string, n float64) error {
	return WriteOutlet(outlet, wasmabi.WireValue{Tag: wasmabi.TagNumber, Num: n})
}

// EmitBool emits a "bool" value onto outlet.
func EmitBool(outlet string, b bool) error {
	return WriteOutlet(outlet, wasmabi.WireValue{Tag: wasmabi.TagBool, Bool: b})
}

// EmitJSON emits a validated UTF-8 "json" value onto outlet.
func EmitJSON(outlet string, raw []byte) error {
	return WriteOutlet(outlet, wasmabi.WireValue{Tag: wasmabi.TagJSON, Bytes: raw})
}

// EmitTable emits a typed columnar "table" value onto outlet.
func EmitTable(outlet string, tbl *wasmabi.WireTable) error {
	return WriteOutlet(outlet, wasmabi.WireValue{Tag: wasmabi.TagTable, Table: tbl})
}

// EmitDocument emits a constrained HTML/CSS "document" value onto outlet.
func EmitDocument(outlet, title string, html []byte) error {
	return WriteOutlet(outlet, wasmabi.WireValue{
		Tag:      wasmabi.TagDocument,
		DocTitle: title,
		DocHTML:  html,
	})
}

// EmitTexture emits a GPU texture handle onto outlet without copying pixels.
func EmitTexture(outlet string, id uint64, width, height uint32, format string) error {
	return WriteOutlet(outlet, wasmabi.WireValue{
		Tag:       wasmabi.TagTexture,
		TexID:     id,
		TexWidth:  width,
		TexHeight: height,
		TexFormat: format,
	})
}

// EmitBang emits a payload-free "event" trigger onto outlet.
func EmitBang(outlet string) error {
	return WriteOutlet(outlet, wasmabi.WireValue{Tag: wasmabi.TagEvent})
}

// RawParamJSON returns the JSON-encoded static parameter value for name, if set.
func RawParamJSON(name string) ([]byte, bool) {
	if name == "" {
		return nil, false
	}
	namePtr := allocAndWrite([]byte(name))
	jsonPtr := hostGetParam(namePtr)
	if jsonPtr == 0 {
		return nil, false
	}
	return readAndFree(jsonPtr), true
}

// ParamInt reads an integer parameter, returning fallback when unset.
func ParamInt(name string, fallback int64) (int64, error) {
	raw, ok := RawParamJSON(name)
	if !ok {
		return fallback, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var num json.Number
	if err := dec.Decode(&num); err != nil {
		return 0, fmt.Errorf("param %q: expected integer: %w", name, err)
	}
	if i, err := num.Int64(); err == nil {
		return i, nil
	}
	f, err := num.Float64()
	if err != nil || math.Trunc(f) != f || f < math.MinInt64 || f >= 9223372036854775808.0 {
		return 0, fmt.Errorf("param %q: out-of-range integer %q", name, num)
	}
	return int64(f), nil
}

// ParamString reads a string parameter, returning fallback when unset.
func ParamString(name, fallback string) (string, error) {
	raw, ok := RawParamJSON(name)
	if !ok {
		return fallback, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("param %q: expected string: %w", name, err)
	}
	return s, nil
}

// ParamBool reads a boolean parameter, returning fallback when unset.
func ParamBool(name string, fallback bool) (bool, error) {
	raw, ok := RawParamJSON(name)
	if !ok {
		return fallback, nil
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, fmt.Errorf("param %q: expected bool: %w", name, err)
	}
	return b, nil
}

// LogInfo sends an info-level diagnostic to Nebula's host logger.
func LogInfo(msg string) { logAt(wasmabi.LogInfo, msg) }

// LogWarn sends a warning-level diagnostic to Nebula's host logger.
func LogWarn(msg string) { logAt(wasmabi.LogWarn, msg) }

// LogError sends an error-level diagnostic to Nebula's host logger.
func LogError(msg string) { logAt(wasmabi.LogError, msg) }

func logAt(level int32, msg string) {
	if msg == "" {
		msg = " "
	}
	ptr := allocAndWrite([]byte(msg))
	hostLog(level, ptr)
}

// FetchHTTP performs a capability-scoped HTTP GET/HEAD request through the host.
func FetchHTTP(method, rawURL string) (wasmabi.HTTPResponseWire, error) {
	reqJSON, err := json.Marshal(wasmabi.HTTPRequestWire{
		Method: method,
		URL:    rawURL,
	})
	if err != nil {
		return wasmabi.HTTPResponseWire{}, err
	}
	reqPtr := allocAndWrite(reqJSON)
	respPtr := hostFetchHTTP(reqPtr)
	if respPtr == 0 {
		return wasmabi.HTTPResponseWire{}, errors.New("pdk: empty HTTP response from host")
	}
	rawResp := readAndFree(respPtr)
	resp, code, errMsg, ok, err := wasmabi.DecodeHTTPResponse(rawResp)
	if err != nil {
		return wasmabi.HTTPResponseWire{}, err
	}
	if !ok {
		if code == wasmabi.StatusCapabilityDenied {
			return wasmabi.HTTPResponseWire{}, fmt.Errorf("%w: %s", ErrCapabilityDenied, errMsg)
		}
		return wasmabi.HTTPResponseWire{}, errors.New(errMsg)
	}
	return resp, nil
}

// TryDirectExtismHTTP attempts to call Extism's built-in extism:host/env
// http_request import directly; used by security tests to verify that Nebula's
// Extism host blocks direct network bypasses.
func TryDirectExtismHTTP(rawURL string) uint64 {
	reqJSON, _ := json.Marshal(map[string]any{
		"url":    rawURL,
		"method": "GET",
	})
	ptr := allocAndWrite(reqJSON)
	return extismHTTPRequest(ptr, 0)
}

// SetError records err's message via Extism error_set and returns the matching
// non-zero status code (StatusCapabilityDenied when errors.Is(err, ErrCapabilityDenied),
// otherwise StatusError).
func SetError(err error) int32 {
	if err == nil {
		return wasmabi.StatusOK
	}
	msg := err.Error()
	if msg == "" {
		msg = "wasm guest error"
	}
	extismErrorSet(allocAndWrite([]byte(msg)))
	if errors.Is(err, ErrCapabilityDenied) {
		return wasmabi.StatusCapabilityDenied
	}
	return wasmabi.StatusError
}

// SetFatalError records err's message and returns StatusFatal (-1) so the host
// isolates and tears down this WASM node instance.
func SetFatalError(err error) int32 {
	msg := "wasm fatal error"
	if err != nil && err.Error() != "" {
		msg = err.Error()
	}
	extismErrorSet(allocAndWrite([]byte(msg)))
	return wasmabi.StatusFatal
}

func allocAndWrite(b []byte) uint64 {
	if len(b) == 0 {
		return 0
	}
	n := uint64(len(b))
	ptr := extismAlloc(n)
	if ptr == 0 {
		panic("pdk: extism alloc returned null handle")
	}
	var off uint64
	for ; off+8 <= n; off += 8 {
		word := binary.LittleEndian.Uint64(b[off : off+8])
		extismStoreU64(ptr+off, word)
	}
	for ; off < n; off++ {
		extismStoreU8(ptr+off, uint32(b[off]))
	}
	return ptr
}

func readAndFree(ptr uint64) []byte {
	if ptr == 0 {
		return nil
	}
	n := extismLength(ptr)
	out := make([]byte, int(n))
	var off uint64
	for ; off+8 <= n; off += 8 {
		word := extismLoadU64(ptr + off)
		binary.LittleEndian.PutUint64(out[off:off+8], word)
	}
	for ; off < n; off++ {
		out[off] = byte(extismLoadU8(ptr + off))
	}
	extismFree(ptr)
	return out
}
