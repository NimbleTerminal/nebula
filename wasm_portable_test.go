// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"context"
	"errors"
	"image"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/wasmabi"
)

func TestValueWireBridgeAndFrameCopyProhibition(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	frm, err := NewRGBAFrame(img)
	if err != nil {
		t.Fatal(err)
	}
	frmVal, err := FrameValue(frm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValueToWire(frmVal); !errors.Is(err, ErrFrameCopyForbidden) {
		t.Fatalf("expected ErrFrameCopyForbidden for CPU frame, got %v", err)
	}

	texVal, err := TextureValue(TextureHandle{ID: 99, Width: 1280, Height: 720, Format: "rgba8"})
	if err != nil {
		t.Fatal(err)
	}
	wv, err := ValueToWire(texVal)
	if err != nil {
		t.Fatalf("ValueToWire(texture): %v", err)
	}
	back, err := WireToValue(wv)
	if err != nil {
		t.Fatalf("WireToValue(texture): %v", err)
	}
	gotTex, ok := back.Texture()
	if !ok || gotTex.ID != 99 || gotTex.Width != 1280 || gotTex.Height != 720 || gotTex.Format != "rgba8" {
		t.Fatalf("unexpected texture round-trip: %+v (ok=%v)", gotTex, ok)
	}

	doc, err := NewDocument("HN", []byte("<html><body>hello</body></html>"))
	if err != nil {
		t.Fatal(err)
	}
	docVal, _ := DocumentValue(doc)
	docWV, err := ValueToWire(docVal)
	if err != nil {
		t.Fatal(err)
	}
	docBack, err := WireToValue(docWV)
	if err != nil {
		t.Fatal(err)
	}
	gotDoc, ok := docBack.Document()
	if !ok || gotDoc.Title() != "HN" || gotDoc.HTMLString() != "<html><body>hello</body></html>" {
		t.Fatalf("unexpected document round-trip: %+v", gotDoc)
	}
}

type fakeNodeHost struct {
	invokeFn func(ctx context.Context, export string, trigger []byte, env WASMCallEnv) error
}

func (f *fakeNodeHost) Compile(_ context.Context, _ WASMModuleConfig) (WASMCompiledModule, error) {
	return &fakeCompiledModule{invokeFn: f.invokeFn}, nil
}

func (f *fakeNodeHost) Close(_ context.Context) error { return nil }

type fakeCompiledModule struct {
	invokeFn func(ctx context.Context, export string, trigger []byte, env WASMCallEnv) error
}

func (m *fakeCompiledModule) Instantiate(_ context.Context, _ NodeInit) (WASMInstance, error) {
	return &fakeWASMInstance{invokeFn: m.invokeFn}, nil
}

func (m *fakeCompiledModule) Close(_ context.Context) error { return nil }

type fakeWASMInstance struct {
	invokeFn func(ctx context.Context, export string, trigger []byte, env WASMCallEnv) error
}

func (i *fakeWASMInstance) HasExport(name string) bool {
	return name == wasmabi.ExportOnInput
}

func (i *fakeWASMInstance) Invoke(ctx context.Context, export string, trigger []byte, env WASMCallEnv) error {
	return i.invokeFn(ctx, export, trigger, env)
}

func (i *fakeWASMInstance) Close(_ context.Context) error { return nil }

func TestCustomNodeHostSeamWithoutExtism(t *testing.T) {
	cat := NewCatalog()
	srcID := nodegraph.MustParseTypeID("source/mock@1")
	wasmID := nodegraph.MustParseTypeID("wasm/mock.upper@1")
	sinkID := nodegraph.MustParseTypeID("surface/capture-str@1")

	var got string
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       srcID,
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeString}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) { return noopNode{}, nil },
	})
	cat.MustRegister(NewWASMNodeDescriptor(
		nodegraph.TypeDef{
			ID:       wasmID,
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeString, Required: true}},
			Outlets:  []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeString}},
			Backends: []string{BackendName},
		},
		WASMModuleConfig{WASMBytes: []byte{0x00, 0x61, 0x73, 0x6d}},
	))
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       sinkID,
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeString, Required: true}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return inputFuncNode(func(_ context.Context, _ string, v Value, _ InletState, _ Emitter) error {
				s, _ := v.StringVal()
				got = s
				return nil
			}), nil
		},
	})

	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: custom-host-seam
nodes:
  s:
    type: source/mock@1
  w:
    type: wasm/mock.upper@1
  k:
    type: surface/capture-str@1
edges:
  - from: s.out
    to: w.in
  - from: w.out
    to: k.in
`))
	if err != nil {
		t.Fatal(err)
	}

	host := &fakeNodeHost{
		invokeFn: func(ctx context.Context, _ string, trigger []byte, env WASMCallEnv) error {
			inVal, ok := env.ReadInlet(string(trigger))
			if !ok {
				return ErrInvalidValue
			}
			s, _ := inVal.StringVal()
			outVal, err := StringValue(strings.ToUpper(s))
			if err != nil {
				return err
			}
			return env.WriteOutlet(ctx, "out", outVal)
		},
	}

	eng, err := NewEngine(spec, cat, EngineOptions{
		Clock:    NewManualClock(time.Unix(0, 0)),
		NodeHost: host,
		Output:   &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	if err := eng.Inject(ctx, "s", "out", MustStringValue("nebula wasm")); err != nil {
		t.Fatalf("Inject: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got != "NEBULA WASM" {
		t.Fatalf("got %q, want %q", got, "NEBULA WASM")
	}
}

type inputFuncNode func(context.Context, string, Value, InletState, Emitter) error

func (f inputFuncNode) OnInput(ctx context.Context, inlet string, val Value, state InletState, out Emitter) error {
	return f(ctx, inlet, val, state, out)
}

func (inputFuncNode) Close() error { return nil }
