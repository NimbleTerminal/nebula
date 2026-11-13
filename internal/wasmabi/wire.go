// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package wasmabi defines the deterministic binary wire codec and host-module
// contract ("nebula:host/v1") shared between Nebula's WASM NodeHost and
// Go-compiled WASI guest modules.
//
// Wire payloads are copy-serialized across Extism memory handles for
// message-rate values (bytes, string, number, bool, json, table, document, event)
// and handle-only for GPU textures (texture<format>). Raw CPU frames
// (frame<format>) never cross the WASM boundary by copy.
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
	WireVersion       byte = 1
	MaxWireBytes           = 16 << 20 // 16 MiB
	MaxHTTPReqBytes        = 16 << 10 // 16 KiB
	MaxWireTableCols       = 256
	MaxWireTableRows       = 100_000
	MaxWireTableCells      = 1_000_000
	maxEventDepth          = 8
	frameTickByteLen       = 24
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
	TagTable    WireTag = 9
)

// WireColumnKind identifies the column storage type in a WireTable.
type WireColumnKind byte

const (
	WireColumnString WireColumnKind = 1
	WireColumnNumber WireColumnKind = 2
	WireColumnBool   WireColumnKind = 3
	WireColumnTime   WireColumnKind = 4
)

// WireTableColumn holds one typed column in a WireTable.
type WireTableColumn struct {
	Name    string
	Kind    WireColumnKind
	Strings []string
	Numbers []float64
	Bools   []bool
	Times   []int64
	Nulls   []bool
}

// WireTable is the portable binary-serializable representation of a Nebula Table.
type WireTable struct {
	Name     string
	Format   string
	RowCount int
	Columns  []WireTableColumn
}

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

	Table *WireTable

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

	case TagTable:
		return encodeWireTable(v.Table)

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

	case TagTable:
		tbl, err := decodeWireTable(body)
		if err != nil {
			return WireValue{}, err
		}
		return WireValue{Tag: TagTable, Table: tbl}, nil

	default:
		return WireValue{}, fmt.Errorf("%w: unknown wire tag %d", ErrInvalidWire, tag)
	}
}

func isValidWireTypeParam(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLowerNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 || i == len(s)-1 {
			if !isLowerNum {
				return false
			}
			continue
		}
		if !isLowerNum && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func encodeWireTable(tbl *WireTable) ([]byte, error) {
	if tbl == nil {
		return nil, fmt.Errorf("%w: nil table", ErrInvalidWire)
	}
	if len(tbl.Name) > 256 || !utf8.ValidString(tbl.Name) {
		return nil, fmt.Errorf("%w: invalid table name", ErrInvalidWire)
	}
	if tbl.Format != "" && !isValidWireTypeParam(tbl.Format) {
		return nil, fmt.Errorf("%w: invalid table format %q", ErrInvalidWire, tbl.Format)
	}
	if tbl.RowCount < 0 || tbl.RowCount > MaxWireTableRows {
		return nil, fmt.Errorf("%w: table row count %d out of bounds", ErrInvalidWire, tbl.RowCount)
	}
	if len(tbl.Columns) == 0 || len(tbl.Columns) > MaxWireTableCols {
		return nil, fmt.Errorf("%w: table column count %d out of bounds", ErrInvalidWire, len(tbl.Columns))
	}
	if int64(tbl.RowCount)*int64(len(tbl.Columns)) > MaxWireTableCells {
		return nil, fmt.Errorf("%w: table cell count exceeds %d", ErrInvalidWire, MaxWireTableCells)
	}

	out := make([]byte, 0, 16+len(tbl.Name)+len(tbl.Format)+len(tbl.Columns)*16)
	out = append(out, WireVersion, byte(TagTable))
	out = binary.LittleEndian.AppendUint16(out, uint16(len(tbl.Name)))
	out = append(out, tbl.Name...)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(tbl.Format)))
	out = append(out, tbl.Format...)
	out = binary.LittleEndian.AppendUint32(out, uint32(tbl.RowCount))
	out = binary.LittleEndian.AppendUint16(out, uint16(len(tbl.Columns)))

	seenCols := make(map[string]struct{}, len(tbl.Columns))
	for _, col := range tbl.Columns {
		if col.Name == "" || len(col.Name) > 256 || !utf8.ValidString(col.Name) {
			return nil, fmt.Errorf("%w: invalid table column name %q", ErrInvalidWire, col.Name)
		}
		if _, dup := seenCols[col.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate table column name %q", ErrInvalidWire, col.Name)
		}
		seenCols[col.Name] = struct{}{}

		if len(col.Nulls) != 0 && len(col.Nulls) != tbl.RowCount {
			return nil, fmt.Errorf("%w: column %q nulls length mismatch", ErrInvalidWire, col.Name)
		}

		switch col.Kind {
		case WireColumnString:
			if len(col.Strings) != tbl.RowCount {
				return nil, fmt.Errorf("%w: column %q string length mismatch", ErrInvalidWire, col.Name)
			}
		case WireColumnNumber:
			if len(col.Numbers) != tbl.RowCount {
				return nil, fmt.Errorf("%w: column %q number length mismatch", ErrInvalidWire, col.Name)
			}
		case WireColumnBool:
			if len(col.Bools) != tbl.RowCount {
				return nil, fmt.Errorf("%w: column %q bool length mismatch", ErrInvalidWire, col.Name)
			}
		case WireColumnTime:
			if len(col.Times) != tbl.RowCount {
				return nil, fmt.Errorf("%w: column %q time length mismatch", ErrInvalidWire, col.Name)
			}
		default:
			return nil, fmt.Errorf("%w: column %q unknown kind %d", ErrInvalidWire, col.Name, col.Kind)
		}

		out = binary.LittleEndian.AppendUint16(out, uint16(len(col.Name)))
		out = append(out, col.Name...)
		out = append(out, byte(col.Kind))

		nullCount := 0
		for r := range tbl.RowCount {
			if r < len(col.Nulls) && col.Nulls[r] {
				nullCount++
			}
		}
		if nullCount > 0 {
			out = append(out, 1)
			bmapLen := (tbl.RowCount + 7) / 8
			start := len(out)
			out = append(out, make([]byte, bmapLen)...)
			for r := range tbl.RowCount {
				if col.Nulls[r] {
					out[start+r/8] |= 1 << (uint(r) % 8)
				}
			}
		} else {
			out = append(out, 0)
		}

		nonNullCount := tbl.RowCount - nullCount
		switch col.Kind {
		case WireColumnString:
			for r := range tbl.RowCount {
				if nullCount > 0 && col.Nulls[r] {
					continue
				}
				s := col.Strings[r]
				if !utf8.ValidString(s) {
					return nil, fmt.Errorf("%w: column %q invalid UTF-8 string", ErrInvalidWire, col.Name)
				}
				out = binary.LittleEndian.AppendUint32(out, uint32(len(s)))
				out = append(out, s...)
				if len(out) > MaxWireBytes {
					return nil, ErrWireTooBig
				}
			}

		case WireColumnNumber:
			for r := range tbl.RowCount {
				if nullCount > 0 && col.Nulls[r] {
					continue
				}
				n := col.Numbers[r]
				if math.IsNaN(n) || math.IsInf(n, 0) {
					return nil, fmt.Errorf("%w: column %q non-finite number", ErrInvalidWire, col.Name)
				}
				if n == 0 {
					n = 0
				}
				out = binary.LittleEndian.AppendUint64(out, math.Float64bits(n))
			}

		case WireColumnBool:
			bLen := (nonNullCount + 7) / 8
			start := len(out)
			out = append(out, make([]byte, bLen)...)
			idx := 0
			for r := range tbl.RowCount {
				if nullCount > 0 && col.Nulls[r] {
					continue
				}
				if col.Bools[r] {
					out[start+idx/8] |= 1 << (uint(idx) % 8)
				}
				idx++
			}

		case WireColumnTime:
			for r := range tbl.RowCount {
				if nullCount > 0 && col.Nulls[r] {
					continue
				}
				out = binary.LittleEndian.AppendUint64(out, uint64(col.Times[r]))
			}
		}

		if len(out) > MaxWireBytes {
			return nil, ErrWireTooBig
		}
	}

	return out, nil
}

func decodeWireTable(body []byte) (*WireTable, error) {
	off := 0
	readU16 := func() (int, bool) {
		if off+2 > len(body) {
			return 0, false
		}
		v := int(binary.LittleEndian.Uint16(body[off : off+2]))
		off += 2
		return v, true
	}
	readU32 := func() (uint32, bool) {
		if off+4 > len(body) {
			return 0, false
		}
		v := binary.LittleEndian.Uint32(body[off : off+4])
		off += 4
		return v, true
	}
	readBytes := func(n int) ([]byte, bool) {
		if n < 0 || off+n > len(body) {
			return nil, false
		}
		b := body[off : off+n]
		off += n
		return b, true
	}

	nameLen, ok := readU16()
	if !ok || nameLen > 256 {
		return nil, fmt.Errorf("%w: invalid table name length", ErrInvalidWire)
	}
	nameBytes, ok := readBytes(nameLen)
	if !ok || !utf8.Valid(nameBytes) {
		return nil, fmt.Errorf("%w: invalid table name UTF-8", ErrInvalidWire)
	}

	fmtLen, ok := readU16()
	if !ok || fmtLen > 64 {
		return nil, fmt.Errorf("%w: invalid table format length", ErrInvalidWire)
	}
	fmtBytes, ok := readBytes(fmtLen)
	if !ok || !utf8.Valid(fmtBytes) {
		return nil, fmt.Errorf("%w: invalid table format UTF-8", ErrInvalidWire)
	}
	fmtStr := string(fmtBytes)
	if fmtStr != "" && !isValidWireTypeParam(fmtStr) {
		return nil, fmt.Errorf("%w: invalid table format %q", ErrInvalidWire, fmtStr)
	}

	rowCountU32, ok := readU32()
	if !ok || rowCountU32 > MaxWireTableRows {
		return nil, fmt.Errorf("%w: table row count out of bounds", ErrInvalidWire)
	}
	rowCount := int(rowCountU32)

	colCount, ok := readU16()
	if !ok || colCount == 0 || colCount > MaxWireTableCols {
		return nil, fmt.Errorf("%w: table column count out of bounds", ErrInvalidWire)
	}
	if int64(rowCount)*int64(colCount) > MaxWireTableCells {
		return nil, fmt.Errorf("%w: table cell count exceeds %d", ErrInvalidWire, MaxWireTableCells)
	}

	approxMem := int64(nameLen + fmtLen)
	cols := make([]WireTableColumn, colCount)
	seenCols := make(map[string]struct{}, colCount)

	for c := range colCount {
		cNameLen, ok := readU16()
		if !ok || cNameLen == 0 || cNameLen > 256 {
			return nil, fmt.Errorf("%w: invalid column name length", ErrInvalidWire)
		}
		cNameBytes, ok := readBytes(cNameLen)
		if !ok || !utf8.Valid(cNameBytes) {
			return nil, fmt.Errorf("%w: invalid column name UTF-8", ErrInvalidWire)
		}
		cName := string(cNameBytes)
		if _, dup := seenCols[cName]; dup {
			return nil, fmt.Errorf("%w: duplicate column name %q", ErrInvalidWire, cName)
		}
		seenCols[cName] = struct{}{}

		hdr, ok := readBytes(2)
		if !ok {
			return nil, fmt.Errorf("%w: truncated column header", ErrInvalidWire)
		}
		kind := WireColumnKind(hdr[0])
		hasNulls := hdr[1]
		if hasNulls != 0 && hasNulls != 1 {
			return nil, fmt.Errorf("%w: invalid column null flag %d", ErrInvalidWire, hasNulls)
		}
		if hasNulls == 1 && rowCount == 0 {
			return nil, fmt.Errorf("%w: non-canonical null bitmap on 0-row table", ErrInvalidWire)
		}

		var nulls []bool
		nullCount := 0
		if hasNulls == 1 {
			bmapLen := (rowCount + 7) / 8
			bmap, ok := readBytes(bmapLen)
			if !ok {
				return nil, fmt.Errorf("%w: truncated column null bitmap", ErrInvalidWire)
			}
			if rem := rowCount % 8; rem != 0 && (bmap[bmapLen-1]>>uint(rem)) != 0 {
				return nil, fmt.Errorf("%w: non-zero padding bits in null bitmap", ErrInvalidWire)
			}
			nulls = make([]bool, rowCount)
			for r := range rowCount {
				if (bmap[r/8] & (1 << (uint(r) % 8))) != 0 {
					nulls[r] = true
					nullCount++
				}
			}
			if nullCount == 0 {
				return nil, fmt.Errorf("%w: non-canonical empty null bitmap", ErrInvalidWire)
			}
			approxMem += int64(rowCount)
		}

		nonNullCount := rowCount - nullCount
		col := WireTableColumn{
			Name:  cName,
			Kind:  kind,
			Nulls: nulls,
		}

		switch kind {
		case WireColumnString:
			approxMem += int64(rowCount * 16)
			if approxMem > MaxWireBytes {
				return nil, ErrWireTooBig
			}
			col.Strings = make([]string, rowCount)
			for r := range rowCount {
				if nullCount > 0 && nulls[r] {
					continue
				}
				sLenU32, ok := readU32()
				if !ok || int64(sLenU32) > int64(len(body)-off) {
					return nil, fmt.Errorf("%w: truncated string cell", ErrInvalidWire)
				}
				sb, ok := readBytes(int(sLenU32))
				if !ok || !utf8.Valid(sb) {
					return nil, fmt.Errorf("%w: invalid UTF-8 string cell", ErrInvalidWire)
				}
				approxMem += int64(len(sb))
				if approxMem > MaxWireBytes {
					return nil, ErrWireTooBig
				}
				col.Strings[r] = string(sb)
			}

		case WireColumnNumber:
			approxMem += int64(rowCount * 8)
			if approxMem > MaxWireBytes {
				return nil, ErrWireTooBig
			}
			rawNums, ok := readBytes(nonNullCount * 8)
			if !ok {
				return nil, fmt.Errorf("%w: truncated number column", ErrInvalidWire)
			}
			col.Numbers = make([]float64, rowCount)
			idx := 0
			for r := range rowCount {
				if nullCount > 0 && nulls[r] {
					continue
				}
				n := math.Float64frombits(binary.LittleEndian.Uint64(rawNums[idx*8 : (idx+1)*8]))
				if math.IsNaN(n) || math.IsInf(n, 0) {
					return nil, fmt.Errorf("%w: non-finite number in table column", ErrInvalidWire)
				}
				if n == 0 {
					n = 0
				}
				col.Numbers[r] = n
				idx++
			}

		case WireColumnBool:
			approxMem += int64(rowCount)
			if approxMem > MaxWireBytes {
				return nil, ErrWireTooBig
			}
			bLen := (nonNullCount + 7) / 8
			rawBools, ok := readBytes(bLen)
			if !ok {
				return nil, fmt.Errorf("%w: truncated bool column", ErrInvalidWire)
			}
			if rem := nonNullCount % 8; rem != 0 && (rawBools[bLen-1]>>uint(rem)) != 0 {
				return nil, fmt.Errorf("%w: non-zero padding bits in bool column", ErrInvalidWire)
			}
			col.Bools = make([]bool, rowCount)
			idx := 0
			for r := range rowCount {
				if nullCount > 0 && nulls[r] {
					continue
				}
				col.Bools[r] = (rawBools[idx/8] & (1 << (uint(idx) % 8))) != 0
				idx++
			}

		case WireColumnTime:
			approxMem += int64(rowCount * 8)
			if approxMem > MaxWireBytes {
				return nil, ErrWireTooBig
			}
			rawTimes, ok := readBytes(nonNullCount * 8)
			if !ok {
				return nil, fmt.Errorf("%w: truncated time column", ErrInvalidWire)
			}
			col.Times = make([]int64, rowCount)
			idx := 0
			for r := range rowCount {
				if nullCount > 0 && nulls[r] {
					continue
				}
				col.Times[r] = int64(binary.LittleEndian.Uint64(rawTimes[idx*8 : (idx+1)*8]))
				idx++
			}

		default:
			return nil, fmt.Errorf("%w: unknown table column kind %d", ErrInvalidWire, kind)
		}

		cols[c] = col
	}

	if off != len(body) {
		return nil, fmt.Errorf("%w: %d trailing bytes after table payload", ErrInvalidWire, len(body)-off)
	}

	return &WireTable{
		Name:     string(nameBytes),
		Format:   fmtStr,
		RowCount: rowCount,
		Columns:  cols,
	}, nil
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
