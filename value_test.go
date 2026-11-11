// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"errors"
	"image"
	"image/color"
	"math"
	"testing"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

type stubTextureBridge struct{}

func (stubTextureBridge) UploadFrame(frm *Frame, targetFormat string) (TextureHandle, error) {
	fmtName := targetFormat
	if fmtName == "" {
		fmtName = frm.Format()
	}
	return TextureHandle{ID: 7, Width: frm.Width(), Height: frm.Height(), Format: fmtName}, nil
}

func (stubTextureBridge) DownloadTexture(tex TextureHandle, _ string) (*Frame, error) {
	img := image.NewRGBA(image.Rect(0, 0, tex.Width, tex.Height))
	img.SetRGBA(0, 0, color.RGBA{R: 255, G: 102, B: 0, A: 255})
	return NewRGBAFrame(img)
}

func TestValueImmutabilityAndValidation(t *testing.T) {
	src := []byte(`{"ok":true}`)
	jv, err := JSONValue(src)
	if err != nil {
		t.Fatalf("JSONValue: %v", err)
	}
	src[0] = 'X'
	got, ok := jv.JSON()
	if !ok || string(got) != `{"ok":true}` {
		t.Fatalf("JSONValue mutated via caller slice: %q", got)
	}
	got[0] = 'Y'
	got2, _ := jv.JSON()
	if string(got2) != `{"ok":true}` {
		t.Fatalf("JSONValue mutated via returned slice: %q", got2)
	}

	if _, err := NumberValue(math.NaN()); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("NaN NumberValue = %v, want ErrInvalidValue", err)
	}
	if _, err := NumberValue(math.Inf(1)); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("+Inf NumberValue = %v, want ErrInvalidValue", err)
	}
	if _, err := StringValue(string([]byte{0xff, 0xfe})); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("invalid UTF-8 StringValue = %v, want ErrInvalidValue", err)
	}
	if _, err := JSONValue([]byte(`{not json`)); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("invalid JSONValue = %v, want ErrInvalidValue", err)
	}

	doc, err := NewDocument("Test", []byte("<h1>Hello</h1>"))
	if err != nil {
		t.Fatalf("NewDocument: %v", err)
	}
	if _, err := doc.Parse(context.Background()); err != nil {
		t.Fatalf("Document.Parse: %v", err)
	}
}

func TestCoerceValueAllPaths(t *testing.T) {
	// bytes -> json (valid vs malformed)
	goodJSONBytes := BytesValue([]byte(`[1,2,3]`))
	coerced, err := CoerceValue(
		goodJSONBytes,
		nodegraph.TypeBytes,
		nodegraph.TypeJSON,
		nodegraph.CompatCoerce,
		nodegraph.CoerceJSONParse,
		nil,
	)
	if err != nil || coerced.Type() != nodegraph.TypeJSON {
		t.Fatalf("CoerceJSONParse valid failed: %v (%v)", err, coerced.Type())
	}

	badJSONBytes := BytesValue([]byte(`<html>not json</html>`))
	if _, err := CoerceValue(
		badJSONBytes,
		nodegraph.TypeBytes,
		nodegraph.TypeJSON,
		nodegraph.CompatCoerce,
		nodegraph.CoerceJSONParse,
		nil,
	); !errors.Is(err, ErrCoercionFailed) {
		t.Fatalf("CoerceJSONParse invalid = %v, want ErrCoercionFailed", err)
	}

	// bytes -> string (invalid UTF-8 rejected)
	if _, err := CoerceValue(
		BytesValue([]byte{0xff}),
		nodegraph.TypeBytes,
		nodegraph.TypeString,
		nodegraph.CompatCoerce,
		nodegraph.CoerceBytesUTF8,
		nil,
	); !errors.Is(err, ErrCoercionFailed) {
		t.Fatalf("CoerceBytesUTF8 invalid = %v, want ErrCoercionFailed", err)
	}

	// scalar -> json
	numVal, _ := NumberValue(42.5)
	numJSON, err := CoerceValue(
		numVal,
		nodegraph.TypeNumber,
		nodegraph.TypeJSON,
		nodegraph.CompatCoerce,
		nodegraph.CoerceJSONEncode,
		nil,
	)
	if err != nil {
		t.Fatalf("CoerceJSONEncode(number): %v", err)
	}
	raw, _ := numJSON.JSON()
	if string(raw) != "42.5" {
		t.Fatalf("CoerceJSONEncode(number) = %q, want 42.5", raw)
	}

	// value -> event trigger
	evVal, err := CoerceValue(
		MustStringValue("ping"),
		nodegraph.TypeString,
		nodegraph.TypeEvent,
		nodegraph.CompatCoerce,
		nodegraph.CoerceEventTrigger,
		nil,
	)
	if err != nil || evVal.Type() != nodegraph.TypeEvent {
		t.Fatalf("CoerceEventTrigger: %v (%v)", err, evVal.Type())
	}

	// frame <-> texture without and with TextureBridge
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	frm, err := NewRGBAFrame(img)
	if err != nil {
		t.Fatalf("NewRGBAFrame: %v", err)
	}
	frmVal, _ := FrameValue(frm)
	rgba8Frame := nodegraph.MustParseDataType("frame<rgba8>")
	rgba8Tex := nodegraph.MustParseDataType("texture<rgba8>")

	if _, err := CoerceValue(
		frmVal,
		rgba8Frame,
		rgba8Tex,
		nodegraph.CompatCoerce,
		nodegraph.CoerceFrameUpload,
		nil,
	); !errors.Is(err, ErrGPUUnavailable) {
		t.Fatalf("expected ErrGPUUnavailable without bridge, got %v", err)
	}

	texVal, err := CoerceValue(
		frmVal,
		rgba8Frame,
		rgba8Tex,
		nodegraph.CompatCoerce,
		nodegraph.CoerceFrameUpload,
		stubTextureBridge{},
	)
	if err != nil || texVal.Type() != rgba8Tex {
		t.Fatalf("CoerceFrameUpload with bridge: %v (%v)", err, texVal.Type())
	}

	backFrm, err := CoerceValue(
		texVal,
		rgba8Tex,
		rgba8Frame,
		nodegraph.CompatCoerce,
		nodegraph.CoerceTextureDownload,
		stubTextureBridge{},
	)
	if err != nil || backFrm.Type() != rgba8Frame {
		t.Fatalf("CoerceTextureDownload with bridge: %v (%v)", err, backFrm.Type())
	}
}
