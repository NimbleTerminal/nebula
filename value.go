// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"strconv"
	"sync"
	"unicode/utf8"

	nthtmldoc "nimbleterminal.dev/nthtml/document"

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// Sentinel errors for runtime values and boundary coercions.
var (
	ErrInvalidValue   = errors.New("nebula: invalid runtime value")
	ErrCoercionFailed = errors.New("nebula: edge coercion failed")
	ErrGPUUnavailable = errors.New("nebula: GPU texture bridge unavailable")
)

// Document is an immutable constrained UTF-8 HTML/CSS document payload
// matching nodegraph's "document" base type. Parse caches the parsed nthtml
// Document tree on first use.
type Document struct {
	title string
	html  []byte

	mu     sync.Mutex
	parsed *nthtmldoc.Document
}

// NewDocument constructs an immutable Document from constrained HTML/CSS bytes.
func NewDocument(title string, htmlMarkup []byte) (*Document, error) {
	if !utf8.Valid(htmlMarkup) {
		return nil, fmt.Errorf("%w: document HTML must be valid UTF-8", ErrInvalidValue)
	}
	cp := make([]byte, len(htmlMarkup))
	copy(cp, htmlMarkup)
	return &Document{
		title: title,
		html:  cp,
	}, nil
}

// Title returns the document's optional human-readable title.
func (d *Document) Title() string {
	if d == nil {
		return ""
	}
	return d.title
}

// HTMLString returns the constrained HTML/CSS markup as a string.
func (d *Document) HTMLString() string {
	if d == nil {
		return ""
	}
	return string(d.html)
}

// HTMLBytes returns a defensive copy of the constrained HTML/CSS bytes.
func (d *Document) HTMLBytes() []byte {
	if d == nil {
		return nil
	}
	cp := make([]byte, len(d.html))
	copy(cp, d.html)
	return cp
}

// Parse parses (or returns the cached parsed) nthtml Document under default
// resource limits. Context cancellation errors are never cached.
func (d *Document) Parse(ctx context.Context) (*nthtmldoc.Document, error) {
	if d == nil {
		return nil, fmt.Errorf("%w: nil document", ErrInvalidValue)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.parsed != nil {
		return d.parsed, nil
	}
	parsed, err := nthtmldoc.Parse(ctx, bytes.NewReader(d.html), nthtmldoc.Limits{})
	if err != nil {
		return nil, err
	}
	d.parsed = parsed
	return parsed, nil
}

// Frame is an immutable CPU image frame matching nodegraph's "frame" base type.
type Frame struct {
	format string
	width  int
	height int
	pix    []byte
	stride int
}

// NewRGBAFrame constructs an immutable rgba8 Frame by copying img's pixels.
func NewRGBAFrame(img *image.RGBA) (*Frame, error) {
	if img == nil {
		return nil, fmt.Errorf("%w: nil image", ErrInvalidValue)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("%w: non-positive frame dimensions %dx%d", ErrInvalidValue, w, h)
	}
	stride := w * 4
	pix := make([]byte, stride*h)
	for y := range h {
		srcOff := img.PixOffset(b.Min.X, b.Min.Y+y)
		copy(pix[y*stride:(y+1)*stride], img.Pix[srcOff:srcOff+stride])
	}
	return &Frame{
		format: "rgba8",
		width:  w,
		height: h,
		pix:    pix,
		stride: stride,
	}, nil
}

// Format returns the pixel format parameter (e.g. "rgba8").
func (f *Frame) Format() string {
	if f == nil {
		return ""
	}
	return f.format
}

// Width returns the frame width in pixels.
func (f *Frame) Width() int {
	if f == nil {
		return 0
	}
	return f.width
}

// Height returns the frame height in pixels.
func (f *Frame) Height() int {
	if f == nil {
		return 0
	}
	return f.height
}

// RGBA returns a fresh *image.RGBA copy of the frame.
func (f *Frame) RGBA() *image.RGBA {
	if f == nil {
		return nil
	}
	cp := make([]byte, len(f.pix))
	copy(cp, f.pix)
	return &image.RGBA{
		Pix:    cp,
		Stride: f.stride,
		Rect:   image.Rect(0, 0, f.width, f.height),
	}
}

// TextureHandle identifies a GPU-resident texture without copying pixel bytes
// across host or WASM boundaries.
type TextureHandle struct {
	ID     uint64
	Width  int
	Height int
	Format string
}

// Value is an immutable typed payload flowing across Nebula outlets and inlets.
type Value struct {
	typ nodegraph.DataType
	buf []byte
	str string
	num float64
	b   bool
	tbl *Table
	doc *Document
	frm *Frame
	tex TextureHandle
	scn *Scene
	aud *AudioBuffer
	any any
}

// BytesValue wraps a defensive copy of b as a "bytes" Value.
func BytesValue(b []byte) Value {
	cp := make([]byte, len(b))
	copy(cp, b)
	return Value{typ: nodegraph.TypeBytes, buf: cp}
}

// StringValue wraps s as a validated UTF-8 "string" Value.
func StringValue(s string) (Value, error) {
	if !utf8.ValidString(s) {
		return Value{}, fmt.Errorf("%w: string is not valid UTF-8", ErrInvalidValue)
	}
	return Value{typ: nodegraph.TypeString, str: s}, nil
}

// MustStringValue wraps s as a "string" Value, panicking if s is invalid UTF-8.
func MustStringValue(s string) Value {
	v, err := StringValue(s)
	if err != nil {
		panic(err)
	}
	return v
}

// NumberValue wraps a finite float64 as a "number" Value.
func NumberValue(n float64) (Value, error) {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return Value{}, fmt.Errorf("%w: non-finite number %v", ErrInvalidValue, n)
	}
	if n == 0 {
		n = 0 // canonicalize -0.0
	}
	return Value{typ: nodegraph.TypeNumber, num: n}, nil
}

// BoolValue wraps b as a "bool" Value.
func BoolValue(b bool) Value {
	return Value{typ: nodegraph.TypeBool, b: b}
}

// JSONValue validates raw UTF-8 JSON bytes and wraps a defensive copy as a "json" Value.
func JSONValue(raw []byte) (Value, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return Value{}, fmt.Errorf("%w: payload is not valid UTF-8 JSON", ErrInvalidValue)
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return Value{typ: nodegraph.TypeJSON, buf: cp}, nil
}

// TableValue wraps a non-nil *Table as a "table" (or parameterized "table<format>") Value.
func TableValue(tbl *Table) (Value, error) {
	if tbl == nil {
		return Value{}, fmt.Errorf("%w: nil table", ErrInvalidValue)
	}
	dt := nodegraph.TypeTable
	if tbl.format != "" {
		parsed, err := nodegraph.ParseDataType("table<" + tbl.format + ">")
		if err != nil {
			return Value{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		dt = parsed
	}
	return Value{typ: dt, tbl: tbl}, nil
}

// DocumentValue wraps a non-nil *Document as a "document" Value.
func DocumentValue(doc *Document) (Value, error) {
	if doc == nil {
		return Value{}, fmt.Errorf("%w: nil document", ErrInvalidValue)
	}
	return Value{typ: nodegraph.TypeDocument, doc: doc}, nil
}

// FrameValue wraps a non-nil *Frame as a parameterized "frame<format>" Value.
func FrameValue(frm *Frame) (Value, error) {
	if frm == nil {
		return Value{}, fmt.Errorf("%w: nil frame", ErrInvalidValue)
	}
	dt := nodegraph.TypeFrame
	if frm.format != "" {
		parsed, err := nodegraph.ParseDataType("frame<" + frm.format + ">")
		if err != nil {
			return Value{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		dt = parsed
	}
	return Value{typ: dt, frm: frm}, nil
}

// TextureValue wraps a GPU TextureHandle as a "texture" (or "texture<format>") Value.
func TextureValue(tex TextureHandle) (Value, error) {
	if tex.ID == 0 || tex.Width <= 0 || tex.Height <= 0 {
		return Value{}, fmt.Errorf("%w: invalid texture handle %+v", ErrInvalidValue, tex)
	}
	dt := nodegraph.TypeTexture
	if tex.Format != "" {
		parsed, err := nodegraph.ParseDataType("texture<" + tex.Format + ">")
		if err != nil {
			return Value{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		dt = parsed
	}
	return Value{typ: dt, tex: tex}, nil
}

// SceneValue wraps a non-nil *Scene as a "scene" (or parameterized "scene<format>") Value.
func SceneValue(scn *Scene) (Value, error) {
	if scn == nil {
		return Value{}, fmt.Errorf("%w: nil scene", ErrInvalidValue)
	}
	dt := nodegraph.TypeScene
	if scn.format != "" {
		parsed, err := nodegraph.ParseDataType("scene<" + scn.format + ">")
		if err != nil {
			return Value{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		dt = parsed
	}
	return Value{typ: dt, scn: scn}, nil
}

// AudioValue wraps a non-nil *AudioBuffer as an "audio/pcm" Value.
func AudioValue(aud *AudioBuffer) (Value, error) {
	if aud == nil || aud.NumFrames() <= 0 {
		return Value{}, fmt.Errorf("%w: nil or empty audio buffer", ErrInvalidValue)
	}
	return Value{typ: TypeAudioPCM, aud: aud}, nil
}

// BangValue constructs a payload-free trigger "event" Value.
func BangValue() Value {
	return Value{typ: nodegraph.TypeEvent}
}

// EventValue wraps an optional payload into an "event" Value.
func EventValue(payload any) Value {
	return Value{typ: nodegraph.TypeEvent, any: payload}
}

// Type returns v's runtime DataType.
func (v Value) Type() nodegraph.DataType { return v.typ }

// IsZero reports whether v is uninitialized.
func (v Value) IsZero() bool { return v.typ == (nodegraph.DataType{}) }

// Valid reports whether v holds a well-formed runtime value.
func (v Value) Valid() bool {
	if !v.typ.Valid() || v.typ.Base == nodegraph.BaseAny {
		return false
	}
	switch v.typ.Base {
	case nodegraph.BaseNumber:
		return !math.IsNaN(v.num) && !math.IsInf(v.num, 0)
	case nodegraph.BaseTable:
		return v.tbl != nil
	case nodegraph.BaseDocument:
		return v.doc != nil
	case nodegraph.BaseFrame:
		return v.frm != nil
	case nodegraph.BaseTexture:
		return v.tex.ID != 0 && v.tex.Width > 0 && v.tex.Height > 0
	case nodegraph.BaseScene:
		return v.scn != nil
	case BaseAudioPCM:
		return v.aud != nil && v.aud.NumFrames() > 0
	default:
		return true
	}
}

// Bytes returns a defensive copy of v's byte slice (valid for "bytes" and "json").
func (v Value) Bytes() ([]byte, bool) {
	if v.typ.Base != nodegraph.BaseBytes && v.typ.Base != nodegraph.BaseJSON {
		return nil, false
	}
	cp := make([]byte, len(v.buf))
	copy(cp, v.buf)
	return cp, true
}

// StringVal returns v's string payload (for "string") or false.
func (v Value) StringVal() (string, bool) {
	if v.typ.Base != nodegraph.BaseString {
		return "", false
	}
	return v.str, true
}

// Number returns v's float64 payload (for "number") or false.
func (v Value) Number() (float64, bool) {
	if v.typ.Base != nodegraph.BaseNumber {
		return 0, false
	}
	return v.num, true
}

// Bool returns v's bool payload (for "bool") or false.
func (v Value) Bool() (bool, bool) {
	if v.typ.Base != nodegraph.BaseBool {
		return false, false
	}
	return v.b, true
}

// JSON returns a defensive copy of v's raw UTF-8 JSON bytes (for "json") or false.
func (v Value) JSON() ([]byte, bool) {
	if v.typ.Base != nodegraph.BaseJSON {
		return nil, false
	}
	cp := make([]byte, len(v.buf))
	copy(cp, v.buf)
	return cp, true
}

// Table returns v's *Table (for "table") or false.
func (v Value) Table() (*Table, bool) {
	if v.typ.Base != nodegraph.BaseTable || v.tbl == nil {
		return nil, false
	}
	return v.tbl, true
}

// Document returns v's *Document (for "document") or false.
func (v Value) Document() (*Document, bool) {
	if v.typ.Base != nodegraph.BaseDocument || v.doc == nil {
		return nil, false
	}
	return v.doc, true
}

// Frame returns v's *Frame (for "frame") or false.
func (v Value) Frame() (*Frame, bool) {
	if v.typ.Base != nodegraph.BaseFrame || v.frm == nil {
		return nil, false
	}
	return v.frm, true
}

// Texture returns v's TextureHandle (for "texture") or false.
func (v Value) Texture() (TextureHandle, bool) {
	if v.typ.Base != nodegraph.BaseTexture || v.tex.ID == 0 {
		return TextureHandle{}, false
	}
	return v.tex, true
}

// Scene returns v's *Scene (for "scene") or false.
func (v Value) Scene() (*Scene, bool) {
	if v.typ.Base != nodegraph.BaseScene || v.scn == nil {
		return nil, false
	}
	return v.scn, true
}

// Audio returns v's *AudioBuffer (for "audio/pcm") or false.
func (v Value) Audio() (*AudioBuffer, bool) {
	if v.typ.Base != BaseAudioPCM || v.aud == nil {
		return nil, false
	}
	return v.aud, true
}

// EventPayload returns the optional payload attached to an "event" Value.
func (v Value) EventPayload() (any, bool) {
	if v.typ.Base != nodegraph.BaseEvent {
		return nil, false
	}
	return v.any, true
}

// Summary formats a concise, deterministic single-line description of v for logs.
func (v Value) Summary() string {
	switch v.typ.Base {
	case nodegraph.BaseBytes:
		return fmt.Sprintf("bytes(%dB)", len(v.buf))
	case nodegraph.BaseString:
		return fmt.Sprintf("string(%q)", v.str)
	case nodegraph.BaseNumber:
		return fmt.Sprintf("number(%s)", strconv.FormatFloat(v.num, 'g', -1, 64))
	case nodegraph.BaseBool:
		return fmt.Sprintf("bool(%t)", v.b)
	case nodegraph.BaseJSON:
		return fmt.Sprintf("json(%dB)", len(v.buf))
	case nodegraph.BaseTable:
		if v.tbl == nil {
			return "table(nil)"
		}
		if v.tbl.name != "" {
			return fmt.Sprintf("%s(name=%q, %dcx%dr)", v.typ, v.tbl.name, v.tbl.NumCols(), v.tbl.NumRows())
		}
		return fmt.Sprintf("%s(%dcx%dr)", v.typ, v.tbl.NumCols(), v.tbl.NumRows())
	case nodegraph.BaseDocument:
		if v.doc == nil {
			return "document(nil)"
		}
		return fmt.Sprintf("document(title=%q, %dB)", v.doc.title, len(v.doc.html))
	case nodegraph.BaseFrame:
		if v.frm == nil {
			return "frame(nil)"
		}
		return fmt.Sprintf("frame<%s>(%dx%d)", v.frm.format, v.frm.width, v.frm.height)
	case nodegraph.BaseTexture:
		return fmt.Sprintf("texture<%s>#%d(%dx%d)", v.tex.Format, v.tex.ID, v.tex.Width, v.tex.Height)
	case nodegraph.BaseScene:
		if v.scn == nil {
			return "scene(nil)"
		}
		if v.scn.name != "" {
			return fmt.Sprintf("%s(name=%q, %d objs)", v.typ, v.scn.name, v.scn.ObjectCountHint())
		}
		return fmt.Sprintf("%s(%d objs)", v.typ, v.scn.ObjectCountHint())
	case BaseAudioPCM:
		if v.aud == nil {
			return "audio/pcm(nil)"
		}
		return fmt.Sprintf("audio/pcm(%dHz, %dch, %df, rms=%.3f)",
			v.aud.SampleRate(), v.aud.Channels(), v.aud.NumFrames(), v.aud.CombinedRMS())
	case nodegraph.BaseEvent:
		if v.any == nil {
			return "event(bang)"
		}
		if inner, ok := v.any.(Value); ok {
			return fmt.Sprintf("event(%s)", inner.Summary())
		}
		return "event(payload)"
	default:
		return v.typ.String()
	}
}

// TextureBridge optionally uploads CPU frames to GPU textures and downloads GPU
// textures to CPU frames when GPU execution is enabled.
type TextureBridge interface {
	UploadFrame(frm *Frame, targetFormat string) (TextureHandle, error)
	DownloadTexture(tex TextureHandle, targetFormat string) (*Frame, error)
}

// CoerceValue validates that val conforms to the outlet's declared outType and
// applies the edge's resolved boundary conversion to satisfy inType.
func CoerceValue(
	val Value,
	outType, inType nodegraph.DataType,
	compat nodegraph.Compatibility,
	coercion nodegraph.CoercionKind,
	bridge TextureBridge,
) (Value, error) {
	if !val.Valid() {
		return Value{}, fmt.Errorf("%w: uninitialized or invalid value of type %q", ErrInvalidValue, val.typ)
	}
	if !matchesDeclaredOutlet(val.typ, outType) {
		return Value{}, fmt.Errorf("%w: emitted %q does not match outlet type %q", ErrInvalidValue, val.typ, outType)
	}

	switch compat {
	case nodegraph.CompatExact, nodegraph.CompatWildcard:
		return val, nil

	case nodegraph.CompatCoerce:
		switch coercion {
		case nodegraph.CoerceUTF8Bytes:
			return BytesValue([]byte(val.str)), nil

		case nodegraph.CoerceBytesUTF8:
			if !utf8.Valid(val.buf) {
				return Value{}, fmt.Errorf("%w: bytes->string payload is not valid UTF-8", ErrCoercionFailed)
			}
			return Value{typ: nodegraph.TypeString, str: string(val.buf)}, nil

		case nodegraph.CoerceJSONBytes:
			return BytesValue(val.buf), nil

		case nodegraph.CoerceJSONString:
			return Value{typ: nodegraph.TypeString, str: string(val.buf)}, nil

		case nodegraph.CoerceJSONEncode:
			raw, err := encodeScalarJSON(val)
			if err != nil {
				return Value{}, err
			}
			return Value{typ: nodegraph.TypeJSON, buf: raw}, nil

		case nodegraph.CoerceJSONParse:
			if !utf8.Valid(val.buf) || !json.Valid(val.buf) {
				return Value{}, fmt.Errorf("%w: bytes->json payload is not valid UTF-8 JSON", ErrCoercionFailed)
			}
			return BytesToJSONValue(val.buf), nil

		case nodegraph.CoerceEventTrigger:
			return EventValue(val), nil

		case nodegraph.CoerceFrameUpload:
			if bridge == nil {
				return Value{}, ErrGPUUnavailable
			}
			tex, err := bridge.UploadFrame(val.frm, inType.Param)
			if err != nil {
				return Value{}, fmt.Errorf("%w: frame->texture: %w", ErrCoercionFailed, err)
			}
			return TextureValue(tex)

		case nodegraph.CoerceTextureDownload:
			if bridge == nil {
				return Value{}, ErrGPUUnavailable
			}
			frm, err := bridge.DownloadTexture(val.tex, inType.Param)
			if err != nil {
				return Value{}, fmt.Errorf("%w: texture->frame: %w", ErrCoercionFailed, err)
			}
			return FrameValue(frm)

		default:
			return Value{}, fmt.Errorf("%w: unsupported coercion %q", ErrCoercionFailed, coercion)
		}

	default:
		return Value{}, fmt.Errorf("%w: incompatible types %s -> %s", ErrCoercionFailed, outType, inType)
	}
}

func matchesDeclaredOutlet(actual, declared nodegraph.DataType) bool {
	if declared.Base == nodegraph.BaseAny {
		return actual.Valid()
	}
	if actual == declared {
		return true
	}
	// A specialized value (e.g. frame<rgba8>) satisfies an unparameterized
	// outlet (e.g. frame).
	return actual.Base == declared.Base && declared.Param == "" && actual.Param != ""
}

// BytesToJSONValue assumes raw has already been checked for UTF-8 and JSON syntax.
func BytesToJSONValue(raw []byte) Value {
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return Value{typ: nodegraph.TypeJSON, buf: cp}
}

func encodeScalarJSON(val Value) ([]byte, error) {
	switch val.typ.Base {
	case nodegraph.BaseNumber:
		return strconv.AppendFloat(nil, val.num, 'g', -1, 64), nil
	case nodegraph.BaseBool:
		if val.b {
			return []byte("true"), nil
		}
		return []byte("false"), nil
	case nodegraph.BaseString:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(val.str); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCoercionFailed, err)
		}
		return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
	default:
		return nil, fmt.Errorf("%w: cannot JSON-encode %s", ErrCoercionFailed, val.typ)
	}
}
