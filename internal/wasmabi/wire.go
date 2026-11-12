// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package wasmabi defines the deterministic binary wire codec and host-module
// contract ("nebula:host/v1") shared between Nebula's WASM NodeHost and
// Go-compiled WASI guest modules.
//
// Wire payloads are copy-serialized across Extism memory handles for
// message-rate values (bytes, string, number, bool, json, document, event) and
// handle-only for GPU textures (texture<format>). Raw CPU frames (frame<format>)
// never cross the WASM boundary by copy.
package wasmabi

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
)

// HostNamespace is the WebAssembly import module name providing Nebula's
// node-host functions alongside standard Extism ("extism:host/env") and WASI
// preview 1 ("wasi_snapshot_preview1").
const HostNamespace = "nebula:host/v1"

// Host function names exported in HostNamespace ("nebula:host/v1").
const (
	// HostFuncReadInlet: (namePtr i64) -> (valPtr i64)
	// Reads the latest WireValue stored on a hot or cold inlet, returning 0 if
	// the inlet has no value (or if encoding failed; see call error state).
	HostFuncReadInlet = "read_inlet"

	// HostFuncWriteOutlet: (namePtr i64, valPtr i64) -> (status i32)
	// Decodes WireValue from valPtr, validates it against the declared outlet
	// type, and emits it onto the active Nebula evaluation wave.
	HostFuncWriteOutlet = "write_outlet"

	// HostFuncGetParam: (namePtr i64) -> (jsonPtr i64)
	// Returns the static node parameter (with TypeDef defaults materialized)
	// encoded as canonical UTF-8 JSON bytes, or 0 if absent.
	HostFuncGetParam = "get_param"

	// HostFuncLog: (level i32, msgPtr i64) -> ()
	// Routes a UTF-8 diagnostic message to Nebula's single-threaded logger.
	HostFuncLog = "log"

	// HostFuncFetchHTTP: (reqPtr i64) -> (respPtr i64)
	// Performs a capability-scoped HTTP GET/HEAD request via the node's
	// HostServices.FetchHTTP, enforcing per-node net:<host> declarations, host
	// Policy grants, redirect rules, private-IP SSRF blocking, and byte caps.
	HostFuncFetchHTTP = "fetch_http"
)

// Guest entry-point export names (declared with //go:wasmexport in WASI modules).
const (
	// ExportInit: () -> i32 (optional)
	// Invoked once during node construction to validate static parameters.
	ExportInit = "nebula_init"

	// ExportOnInput: () -> i32
	// Invoked when a hot inlet receives a value; Extism call input holds the
	// UTF-8 name of the triggering hot inlet.
	ExportOnInput = "nebula_on_input"

	// ExportOnFrame: () -> i32 (optional, for FrameBound WASM nodes)
	// Invoked on frame clock ticks when dirty; Extism call input holds 24-byte
	// EncodeFrameTick bytes.
	ExportOnFrame = "nebula_on_frame"
)

// Return and host-call status codes.
//
// Non-zero guest return codes start at 100 so they never collide with Extism's
// synthetic trap code (1) or Go WASI runtime panic proc_exit code (2).
const (
	StatusOK               int32 = 0
	StatusError            int32 = 100
	StatusUnknownPort      int32 = 101
	StatusCapabilityDenied int32 = 102
	StatusFatal            int32 = 109
)

// Guest diagnostic log levels for HostFuncLog.
const (
	LogInfo  int32 = 0
	LogWarn  int32 = 1
	LogError int32 = 2
)

// WireVersion and safety bounds for untrusted WASM linear memory transfers.
const (
	WireVersion      byte = 1
	MaxWireBytes          = 16 << 20 // 16 MiB
	MaxHTTPReqBytes       = 16 << 10 // 16 KiB
	maxEventDepth         = 8
	frameTickByteLen      = 24
)

// WireTag identifies the runtime Value kind encoded in a WireValue envelope.
type WireTag byte

const (
	TagBytes    WireTag = 1
	TagString   WireTag = 2
	TagNumber   WireTag = 3
	TagBool     WireTag = 4
	TagJSON     WireTag = 5
	TagDocument WireTag = 6
	TagTexture  WireTag = 7
	TagEvent    WireTag = 8
)

// Sentinel errors returned by wasmabi codecs.
var (
	ErrInvalidWire = errors.New("wasmabi: invalid wire payload")
	ErrWireTooBig  = errors.New("wasmabi: wire payload exceeds size limit")
)

// WireValue is the portable, stdlib-only representation of a Nebula Value
// crossing the WASM host/guest boundary.
type WireValue struct {
	Tag WireTag

	Bytes []byte
	Str   string
	Num   float64
	Bool  bool

	DocTitle string
	DocHTML  []byte

	TexID     uint64
	TexWidth  uint32
	TexHeight uint32
	TexFormat string

	EventPayload *WireValue
}

// EncodeWireValue serializes v into a deterministic, bounded binary envelope.
func EncodeWireValue(v WireValue) ([]byte, error) {
	return encodeWireDepth(v, 0)
}

func encodeWireDepth(v WireValue, depth int) ([]byte, error) {
	if depth > maxEventDepth {
		return nil, fmt.Errorf("%w: event nesting depth exceeds %d", ErrInvalidWire, maxEventDepth)
	}

	switch v.Tag {
	case TagBytes:
		if len(v.Bytes) > MaxWireBytes-2 {
			return nil, ErrWireTooBig
		}
		out := make([]byte, 2+len(v.Bytes))
		out[0] = WireVersion
		out[1] = byte(TagBytes)
		copy(out[2:], v.Bytes)
		return out, nil

	case TagString:
		if !utf8.ValidString(v.Str) {
			return nil, fmt.Errorf("%w: string is not valid UTF-8", ErrInvalidWire)
		}
		if len(v.Str) > MaxWireBytes-2 {
			return nil, ErrWireTooBig
		}
		out := make([]byte, 2+len(v.Str))
		out[0] = WireVersion
		out[1] = byte(TagString)
		copy(out[2:], v.Str)
		return out, nil

	case TagNumber:
		if math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
			return nil, fmt.Errorf("%w: non-finite number", ErrInvalidWire)
		}
		num := v.Num
		if num == 0 {
			num = 0
		}
		out := make([]byte, 10)
		out[0] = WireVersion
		out[1] = byte(TagNumber)
		binary.LittleEndian.PutUint64(out[2:], math.Float64bits(num))
		return out, nil

	case TagBool:
		out := []byte{WireVersion, byte(TagBool), 0}
		if v.Bool {
			out[2] = 1
		}
		return out, nil

	case TagJSON:
		if !utf8.Valid(v.Bytes) || !json.Valid(v.Bytes) {
			return nil, fmt.Errorf("%w: payload is not valid UTF-8 JSON", ErrInvalidWire)
		}
		if len(v.Bytes) > MaxWireBytes-2 {
			return nil, ErrWireTooBig
		}
		out := make([]byte, 2+len(v.Bytes))
		out[0] = WireVersion
		out[1] = byte(TagJSON)
		copy(out[2:], v.Bytes)
		return out, nil

	case TagDocument:
		if !utf8.ValidString(v.DocTitle) || !utf8.Valid(v.DocHTML) {
			return nil, fmt.Errorf("%w: document title/HTML must be valid UTF-8", ErrInvalidWire)
		}
		total := 6 + len(v.DocTitle) + len(v.DocHTML)
		if total > MaxWireBytes {
			return nil, ErrWireTooBig
		}
		out := make([]byte, total)
		out[0] = WireVersion
		out[1] = byte(TagDocument)
		binary.LittleEndian.PutUint32(out[2:6], uint32(len(v.DocTitle)))
		copy(out[6:6+len(v.DocTitle)], v.DocTitle)
		copy(out[6+len(v.DocTitle):], v.DocHTML)
		return out, nil

	case TagTexture:
		if v.TexID == 0 || v.TexWidth == 0 || v.TexHeight == 0 {
			return nil, fmt.Errorf("%w: invalid texture handle", ErrInvalidWire)
		}
		if len(v.TexFormat) > 64 || !utf8.ValidString(v.TexFormat) {
			return nil, fmt.Errorf("%w: invalid texture format", ErrInvalidWire)
		}
		out := make([]byte, 2+8+4+4+2+len(v.TexFormat))
		out[0] = WireVersion
		out[1] = byte(TagTexture)
		binary.LittleEndian.PutUint64(out[2:10], v.TexID)
		binary.LittleEndian.PutUint32(out[10:14], v.TexWidth)
		binary.LittleEndian.PutUint32(out[14:18], v.TexHeight)
		binary.LittleEndian.PutUint16(out[18:20], uint16(len(v.TexFormat)))
		copy(out[20:], v.TexFormat)
		return out, nil

	case TagEvent:
		if v.EventPayload == nil {
			return []byte{WireVersion, byte(TagEvent), 0}, nil
		}
		nested, err := encodeWireDepth(*v.EventPayload, depth+1)
		if err != nil {
			return nil, err
		}
		if 3+len(nested) > MaxWireBytes {
			return nil, ErrWireTooBig
		}
		out := make([]byte, 3+len(nested))
		out[0] = WireVersion
		out[1] = byte(TagEvent)
		out[2] = 1
		copy(out[3:], nested)
		return out, nil

	default:
		return nil, fmt.Errorf("%w: unknown wire tag %d", ErrInvalidWire, v.Tag)
	}
}

// DecodeWireValue parses and validates a binary WireValue envelope.
func DecodeWireValue(raw []byte) (WireValue, error) {
	return decodeWireDepth(raw, 0)
}

func decodeWireDepth(raw []byte, depth int) (WireValue, error) {
	if depth > maxEventDepth {
		return WireValue{}, fmt.Errorf("%w: event nesting depth exceeds %d", ErrInvalidWire, maxEventDepth)
	}
	if len(raw) > MaxWireBytes {
		return WireValue{}, ErrWireTooBig
	}
	if len(raw) < 2 {
		return WireValue{}, fmt.Errorf("%w: truncated header", ErrInvalidWire)
	}
	if raw[0] != WireVersion {
		return WireValue{}, fmt.Errorf("%w: unsupported wire version %d", ErrInvalidWire, raw[0])
	}

	tag := WireTag(raw[1])
	body := raw[2:]

	switch tag {
	case TagBytes:
		cp := make([]byte, len(body))
		copy(cp, body)
		return WireValue{Tag: TagBytes, Bytes: cp}, nil

	case TagString:
		if !utf8.Valid(body) {
			return WireValue{}, fmt.Errorf("%w: invalid UTF-8 string", ErrInvalidWire)
		}
		return WireValue{Tag: TagString, Str: string(body)}, nil

	case TagNumber:
		if len(body) != 8 {
			return WireValue{}, fmt.Errorf("%w: number payload length %d != 8", ErrInvalidWire, len(body))
		}
		n := math.Float64frombits(binary.LittleEndian.Uint64(body))
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return WireValue{}, fmt.Errorf("%w: non-finite number", ErrInvalidWire)
		}
		if n == 0 {
			n = 0
		}
		return WireValue{Tag: TagNumber, Num: n}, nil

	case TagBool:
		if len(body) != 1 || (body[0] != 0 && body[0] != 1) {
			return WireValue{}, fmt.Errorf("%w: invalid bool payload", ErrInvalidWire)
		}
		return WireValue{Tag: TagBool, Bool: body[0] == 1}, nil

	case TagJSON:
		if !utf8.Valid(body) || !json.Valid(body) {
			return WireValue{}, fmt.Errorf("%w: invalid UTF-8 JSON", ErrInvalidWire)
		}
		cp := make([]byte, len(body))
		copy(cp, body)
		return WireValue{Tag: TagJSON, Bytes: cp}, nil

	case TagDocument:
		if len(body) < 4 {
			return WireValue{}, fmt.Errorf("%w: truncated document header", ErrInvalidWire)
		}
		titleLen := int(binary.LittleEndian.Uint32(body[:4]))
		rest := body[4:]
		if titleLen < 0 || titleLen > len(rest) {
			return WireValue{}, fmt.Errorf("%w: document title length out of bounds", ErrInvalidWire)
		}
		titleBytes := rest[:titleLen]
		htmlBytes := rest[titleLen:]
		if !utf8.Valid(titleBytes) || !utf8.Valid(htmlBytes) {
			return WireValue{}, fmt.Errorf("%w: invalid UTF-8 in document", ErrInvalidWire)
		}
		cpHTML := make([]byte, len(htmlBytes))
		copy(cpHTML, htmlBytes)
		return WireValue{
			Tag:      TagDocument,
			DocTitle: string(titleBytes),
			DocHTML:  cpHTML,
		}, nil

	case TagTexture:
		if len(body) < 18 {
			return WireValue{}, fmt.Errorf("%w: truncated texture handle", ErrInvalidWire)
		}
		id := binary.LittleEndian.Uint64(body[0:8])
		w := binary.LittleEndian.Uint32(body[8:12])
		h := binary.LittleEndian.Uint32(body[12:16])
		fmtLen := int(binary.LittleEndian.Uint16(body[16:18]))
		if id == 0 || w == 0 || h == 0 || fmtLen > 64 || 18+fmtLen != len(body) {
			return WireValue{}, fmt.Errorf("%w: invalid texture handle fields", ErrInvalidWire)
		}
		fmtBytes := body[18:]
		if !utf8.Valid(fmtBytes) {
			return WireValue{}, fmt.Errorf("%w: invalid UTF-8 texture format", ErrInvalidWire)
		}
		return WireValue{
			Tag:       TagTexture,
			TexID:     id,
			TexWidth:  w,
			TexHeight: h,
			TexFormat: string(fmtBytes),
		}, nil

	case TagEvent:
		if len(body) < 1 {
			return WireValue{}, fmt.Errorf("%w: truncated event payload", ErrInvalidWire)
		}
		switch body[0] {
		case 0:
			if len(body) != 1 {
				return WireValue{}, fmt.Errorf("%w: trailing bytes on bang event", ErrInvalidWire)
			}
			return WireValue{Tag: TagEvent}, nil
		case 1:
			nested, err := decodeWireDepth(body[1:], depth+1)
			if err != nil {
				return WireValue{}, err
			}
			return WireValue{Tag: TagEvent, EventPayload: &nested}, nil
		default:
			return WireValue{}, fmt.Errorf("%w: invalid event presence flag %d", ErrInvalidWire, body[0])
		}

	default:
		return WireValue{}, fmt.Errorf("%w: unknown wire tag %d", ErrInvalidWire, tag)
	}
}

// HTTPRequestWire is the JSON request payload passed to HostFuncFetchHTTP.
type HTTPRequestWire struct {
	Method string `json:"method"`
	URL    string `json:"url"`
}

// HTTPResponseWire is the decoded response returned from HostFuncFetchHTTP.
type HTTPResponseWire struct {
	StatusCode  int
	ContentType string
	FinalURL    string
	Body        []byte
}

// EncodeHTTPSuccess encodes a successful capability-scoped HTTP response.
func EncodeHTTPSuccess(resp HTTPResponseWire) ([]byte, error) {
	if resp.StatusCode < 0 || resp.StatusCode > 65535 {
		return nil, fmt.Errorf("%w: invalid HTTP status %d", ErrInvalidWire, resp.StatusCode)
	}
	total := 2 + 2 + 4 + 4 + len(resp.ContentType) + len(resp.FinalURL) + len(resp.Body)
	if total > MaxWireBytes {
		return nil, ErrWireTooBig
	}
	out := make([]byte, total)
	out[0] = WireVersion
	out[1] = 1
	binary.LittleEndian.PutUint16(out[2:4], uint16(resp.StatusCode))
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(resp.ContentType)))
	binary.LittleEndian.PutUint32(out[8:12], uint32(len(resp.FinalURL)))
	off := 12
	off += copy(out[off:], resp.ContentType)
	off += copy(out[off:], resp.FinalURL)
	copy(out[off:], resp.Body)
	return out, nil
}

// EncodeHTTPError encodes a failed capability-scoped HTTP response with status code.
func EncodeHTTPError(status int32, message string) []byte {
	if len(message) > 4096 {
		message = message[:4096]
	}
	out := make([]byte, 2+4+len(message))
	out[0] = WireVersion
	out[1] = 0
	binary.LittleEndian.PutUint32(out[2:6], uint32(status))
	copy(out[6:], message)
	return out
}

// DecodeHTTPResponse decodes an HTTP response envelope written by HostFuncFetchHTTP.
func DecodeHTTPResponse(raw []byte) (resp HTTPResponseWire, errStatus int32, errMsg string, ok bool, err error) {
	if len(raw) > MaxWireBytes {
		return HTTPResponseWire{}, 0, "", false, ErrWireTooBig
	}
	if len(raw) < 6 || raw[0] != WireVersion {
		return HTTPResponseWire{}, 0, "", false, fmt.Errorf("%w: malformed HTTP response header", ErrInvalidWire)
	}
	switch raw[1] {
	case 0:
		code := int32(binary.LittleEndian.Uint32(raw[2:6]))
		return HTTPResponseWire{}, code, string(raw[6:]), false, nil
	case 1:
		if len(raw) < 12 {
			return HTTPResponseWire{}, 0, "", false, fmt.Errorf("%w: truncated HTTP success header", ErrInvalidWire)
		}
		statusCode := int(binary.LittleEndian.Uint16(raw[2:4]))
		ctLen := int(binary.LittleEndian.Uint32(raw[4:8]))
		urlLen := int(binary.LittleEndian.Uint32(raw[8:12]))
		rest := raw[12:]
		if ctLen < 0 || urlLen < 0 || ctLen > len(rest) || urlLen > len(rest)-ctLen {
			return HTTPResponseWire{}, 0, "", false, fmt.Errorf("%w: HTTP header lengths out of bounds", ErrInvalidWire)
		}
		ct := string(rest[:ctLen])
		finalURL := string(rest[ctLen : ctLen+urlLen])
		body := make([]byte, len(rest)-ctLen-urlLen)
		copy(body, rest[ctLen+urlLen:])
		return HTTPResponseWire{
			StatusCode:  statusCode,
			ContentType: ct,
			FinalURL:    finalURL,
			Body:        body,
		}, StatusOK, "", true, nil
	default:
		return HTTPResponseWire{}, 0, "", false, fmt.Errorf("%w: unknown HTTP status flag %d", ErrInvalidWire, raw[1])
	}
}

// EncodeFrameTick packs FrameTick metadata into 24 little-endian bytes.
func EncodeFrameTick(seq uint64, nowUnixNano, deltaNano int64) []byte {
	out := make([]byte, frameTickByteLen)
	binary.LittleEndian.PutUint64(out[0:8], seq)
	binary.LittleEndian.PutUint64(out[8:16], uint64(nowUnixNano))
	binary.LittleEndian.PutUint64(out[16:24], uint64(deltaNano))
	return out
}

// DecodeFrameTick unpacks 24-byte FrameTick metadata.
func DecodeFrameTick(raw []byte) (seq uint64, nowUnixNano, deltaNano int64, err error) {
	if len(raw) != frameTickByteLen {
		return 0, 0, 0, fmt.Errorf("%w: expected %d-byte frame tick, got %d", ErrInvalidWire, frameTickByteLen, len(raw))
	}
	seq = binary.LittleEndian.Uint64(raw[0:8])
	nowUnixNano = int64(binary.LittleEndian.Uint64(raw[8:16]))
	deltaNano = int64(binary.LittleEndian.Uint64(raw[16:24]))
	return seq, nowUnixNano, deltaNano, nil
}
