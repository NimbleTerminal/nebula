// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package wasmabi

import (
	"bytes"
	"errors"
	"math"
	"testing"
)

func TestWireValueRoundTripAndRejections(t *testing.T) {
	cases := []struct {
		name string
		val  WireValue
	}{
		{name: "empty_bytes", val: WireValue{Tag: TagBytes, Bytes: []byte{}}},
		{name: "bytes", val: WireValue{Tag: TagBytes, Bytes: []byte{0x00, 0xff, 0x42}}},
		{name: "string", val: WireValue{Tag: TagString, Str: "NimbleTerminal WASM"}},
		{name: "number", val: WireValue{Tag: TagNumber, Num: 42.5}},
		{name: "neg_zero", val: WireValue{Tag: TagNumber, Num: math.Copysign(0, -1)}},
		{name: "bool_true", val: WireValue{Tag: TagBool, Bool: true}},
		{name: "bool_false", val: WireValue{Tag: TagBool, Bool: false}},
		{name: "json", val: WireValue{Tag: TagJSON, Bytes: []byte(`{"id":9007199254740993}`)}},
		{name: "document", val: WireValue{Tag: TagDocument, DocTitle: "HN", DocHTML: []byte("<html><body>ok</body></html>")}},
		{name: "texture", val: WireValue{Tag: TagTexture, TexID: 77, TexWidth: 640, TexHeight: 480, TexFormat: "rgba8"}},
		{name: "event_bang", val: WireValue{Tag: TagEvent}},
		{
			name: "event_payload",
			val: WireValue{
				Tag:          TagEvent,
				EventPayload: &WireValue{Tag: TagString, Str: "trigger"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc1, err := EncodeWireValue(tc.val)
			if err != nil {
				t.Fatalf("EncodeWireValue: %v", err)
			}
			dec, err := DecodeWireValue(enc1)
			if err != nil {
				t.Fatalf("DecodeWireValue: %v", err)
			}
			enc2, err := EncodeWireValue(dec)
			if err != nil {
				t.Fatalf("re-encode: %v", err)
			}
			if !bytes.Equal(enc1, enc2) {
				t.Fatalf("wire encoding not canonical:\n1: %x\n2: %x", enc1, enc2)
			}
		})
	}

	// Reject NaN/Inf, invalid JSON, zero texture ID, and invalid UTF-8.
	for _, bad := range []WireValue{
		{Tag: TagNumber, Num: math.NaN()},
		{Tag: TagNumber, Num: math.Inf(1)},
		{Tag: TagJSON, Bytes: []byte("{bad")},
		{Tag: TagString, Str: string([]byte{0xff, 0xfe})},
		{Tag: TagTexture, TexID: 0, TexWidth: 10, TexHeight: 10},
	} {
		if _, err := EncodeWireValue(bad); !errors.Is(err, ErrInvalidWire) {
			t.Fatalf("expected ErrInvalidWire for %+v, got %v", bad, err)
		}
	}
}

func TestHTTPResponseAndFrameTickWireRoundTrip(t *testing.T) {
	okWire, err := EncodeHTTPSuccess(HTTPResponseWire{
		StatusCode:  200,
		ContentType: "application/json",
		FinalURL:    "https://hacker-news.firebaseio.com/v0/topstories.json",
		Body:        []byte(`[1,2,3]`),
	})
	if err != nil {
		t.Fatalf("EncodeHTTPSuccess: %v", err)
	}
	resp, status, msg, ok, err := DecodeHTTPResponse(okWire)
	if err != nil || !ok || status != StatusOK || msg != "" || resp.StatusCode != 200 || string(resp.Body) != `[1,2,3]` {
		t.Fatalf("unexpected decoded HTTP success: resp=%+v status=%d ok=%v err=%v", resp, status, ok, err)
	}

	errWire := EncodeHTTPError(StatusCapabilityDenied, "capability denied")
	_, status, msg, ok, err = DecodeHTTPResponse(errWire)
	if err != nil || ok || status != StatusCapabilityDenied || msg != "capability denied" {
		t.Fatalf("unexpected decoded HTTP error: status=%d msg=%q ok=%v err=%v", status, msg, ok, err)
	}

	tickBytes := EncodeFrameTick(9, 123456789, 16666667)
	seq, now, delta, err := DecodeFrameTick(tickBytes)
	if err != nil || seq != 9 || now != 123456789 || delta != 16666667 {
		t.Fatalf("unexpected frame tick decode: seq=%d now=%d delta=%d err=%v", seq, now, delta, err)
	}
}

func FuzzDecodeWireValue(f *testing.F) {
	for _, seed := range []WireValue{
		{Tag: TagBytes, Bytes: []byte("abc")},
		{Tag: TagString, Str: "hello"},
		{Tag: TagNumber, Num: 3.14},
		{Tag: TagBool, Bool: true},
		{Tag: TagJSON, Bytes: []byte(`{"a":1}`)},
		{Tag: TagDocument, DocTitle: "Title", DocHTML: []byte("<p>hi</p>")},
		{Tag: TagTexture, TexID: 1, TexWidth: 16, TexHeight: 16, TexFormat: "rgba8"},
		{Tag: TagEvent, EventPayload: &WireValue{Tag: TagBool, Bool: false}},
	} {
		if raw, err := EncodeWireValue(seed); err == nil {
			f.Add(raw)
		}
	}
	f.Add(EncodeHTTPError(StatusCapabilityDenied, "denied"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 128<<10 {
			return
		}
		v, err := DecodeWireValue(data)
		if err == nil {
			enc1, err := EncodeWireValue(v)
			if err != nil {
				t.Fatalf("EncodeWireValue failed after DecodeWireValue succeeded: %v", err)
			}
			v2, err := DecodeWireValue(enc1)
			if err != nil {
				t.Fatalf("second DecodeWireValue failed: %v", err)
			}
			enc2, err := EncodeWireValue(v2)
			if err != nil {
				t.Fatalf("second EncodeWireValue failed: %v", err)
			}
			if !bytes.Equal(enc1, enc2) {
				t.Fatalf("non-canonical WireValue round-trip:\n1: %x\n2: %x", enc1, enc2)
			}
		}
		_, _, _, _, _ = DecodeHTTPResponse(data)
		_, _, _, _ = DecodeFrameTick(data)
	})
}
