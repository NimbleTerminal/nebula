// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js

package nebula

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

//go:embed testdata/testprobe.wasm.gz
var jsTestProbeWASMGZ []byte

var (
	jsProbeOnce  sync.Once
	jsProbeBytes []byte
	jsProbeErr   error
)

func loadJSTestProbeWASM() ([]byte, error) {
	jsProbeOnce.Do(func() {
		jsProbeBytes, jsProbeErr = DecompressGzipWASM(jsTestProbeWASMGZ)
	})
	return jsProbeBytes, jsProbeErr
}

func newJSProbeCatalog(t *testing.T, probeCfg WASMModuleConfig, caps []nodegraph.CapabilityRule) (*Catalog, *[]Value, *sync.Mutex) {
	t.Helper()
	if probeCfg.Loader == nil && len(probeCfg.WASMBytes) == 0 {
		probeCfg.Loader = loadJSTestProbeWASM
	}

	cat := NewCatalog()
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("source/emit@1"),
			Outlets: []nodegraph.PortDef{
				{Name: "str", Type: nodegraph.TypeString},
				{Name: "tag", Type: nodegraph.TypeString},
				{Name: "any", Type: nodegraph.TypeAny},
				{Name: "tex", Type: nodegraph.MustParseDataType("texture<rgba8>")},
			},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) { return noopNode{}, nil },
	})

	cat.MustRegister(NewWASMNodeDescriptor(
		nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("wasm/test.probe@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeAny, Required: true},
				{Name: "tag", Type: nodegraph.TypeString},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "out", Type: nodegraph.TypeString},
				{Name: "body", Type: nodegraph.TypeBytes},
				{Name: "tex", Type: nodegraph.MustParseDataType("texture<rgba8>")},
			},
			Params: []nodegraph.ParamDef{
				{Name: "action", Type: nodegraph.ParamString, Default: "echo"},
				{Name: "prefix", Type: nodegraph.ParamString, Default: ""},
				{Name: "url", Type: nodegraph.ParamString, Default: ""},
			},
			Capabilities: caps,
			Backends:     []string{BackendName},
		},
		probeCfg,
	))

	cat.MustRegister(NewWASMNodeDescriptor(
		nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("wasm/test.frameprobe@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeString, Required: true},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "seq", Type: nodegraph.TypeNumber},
			},
			Params: []nodegraph.ParamDef{
				{Name: "action", Type: nodegraph.ParamString, Default: "echo"},
			},
			Backends: []string{BackendName},
		},
		probeCfg,
		WithWASMFrameBound(true),
	))

	var (
		mu       sync.Mutex
		captured []Value
	)
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:       nodegraph.MustParseTypeID("surface/sink@1"),
			Inlets:   []nodegraph.PortDef{{Name: "in", Type: nodegraph.TypeAny, Required: true}},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return inputFuncNode(func(_ context.Context, _ string, v Value, _ InletState, _ Emitter) error {
				mu.Lock()
				captured = append(captured, v)
				mu.Unlock()
				return nil
			}), nil
		},
	})
	return cat, &captured, &mu
}

func TestJSWASMHostABIHotColdParamsLogsFrameAndSandbox(t *testing.T) {
	freshHost := NewJSNodeHost()
	minWASM := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	if _, err := freshHost.Compile(context.Background(), WASMModuleConfig{Name: "min", WASMBytes: minWASM}); err != nil {
		t.Fatalf("Compile minimal WASM: %v", err)
	}
	if err := freshHost.Close(context.Background()); err != nil {
		t.Fatalf("Close freshHost: %v", err)
	}
	if _, err := freshHost.Compile(context.Background(), WASMModuleConfig{Name: "min", WASMBytes: minWASM}); err == nil {
		t.Fatal("expected error compiling on closed JSNodeHost")
	}

	host := DefaultNodeHost()
	cat, captured, mu := newJSProbeCatalog(t, WASMModuleConfig{}, nil)

	// 1. Verify nebula_init failure rejects invalid parameters at NewEngine time.
	badSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: js-bad-init
nodes:
  s:
    type: source/emit@1
  p:
    type: wasm/test.probe@1
    params:
      action: init_fail
edges:
  - from: s.str
    to: p.in
`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewEngine(badSpec, cat, EngineOptions{NodeHost: host}); !errors.Is(err, nodegraph.ErrInvalidParam) {
		t.Fatalf("expected ErrInvalidParam from nebula_init failure, got %v", err)
	}

	// 2. Verify hot/cold read_inlet, get_param, write_outlet, log, FrameBound, and WASI FS/env confinement.
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: js-wasm-abi-and-sandbox
nodes:
  s:
    type: source/emit@1
  echo:
    type: wasm/test.probe@1
    params:
      action: echo
      prefix: "p="
  fs_check:
    type: wasm/test.probe@1
    params:
      action: fs_escape
  env_check:
    type: wasm/test.probe@1
    params:
      action: env_leak
  frame_p:
    type: wasm/test.frameprobe@1
  sink:
    type: surface/sink@1
edges:
  - from: s.tag
    to: echo.tag
  - from: s.str
    to: echo.in
  - from: s.str
    to: fs_check.in
  - from: s.str
    to: env_check.in
  - from: s.str
    to: frame_p.in
  - from: echo.out
    to: sink.in
  - from: fs_check.out
    to: sink.in
  - from: env_check.out
    to: sink.in
  - from: frame_p.seq
    to: sink.in
`))
	if err != nil {
		t.Fatal(err)
	}

	var diags []Diagnostic
	clk := NewManualClock(time.Unix(0, 0))
	eng, err := NewEngine(spec, cat, EngineOptions{
		Clock:    clk,
		NodeHost: host,
		OnDiagnostic: func(d Diagnostic) {
			diags = append(diags, d)
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	if err := eng.Inject(ctx, "s", "tag", MustStringValue("cold")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(*captured) != 0 {
		t.Fatalf("cold inlet unexpectedly fired WASM node: %v", *captured)
	}
	mu.Unlock()

	// Include multi-byte UTF-8 ("—") to verify signed/unsigned i64 BigInt round-trip!
	if err := eng.Inject(ctx, "s", "str", MustStringValue("msg—utf8")); err != nil {
		t.Fatal(err)
	}
	if _, err := clk.Advance(ctx, 16*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatal(err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	var summaries []string
	for _, v := range *captured {
		summaries = append(summaries, v.Summary())
	}
	mu.Unlock()
	joined := strings.Join(summaries, " | ")
	for _, want := range []string{
		`string("p=cold:msg—utf8")`,
		`string("fs_blocked")`,
		`string("env_clean")`,
		`number(1)`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s in captured WASM outputs: %s", want, joined)
		}
	}

	foundGuestLog := false
	for _, d := range diags {
		if d.NodeID == "echo" && d.Level == DiagInfo && strings.Contains(d.Message, "echoing from wasm guest") {
			foundGuestLog = true
		}
	}
	if !foundGuestLog {
		t.Errorf("expected guest DiagInfo log from echo node, got %+v", diags)
	}
}

func TestJSWASMCapabilityIsolationAndBypassBlocked(t *testing.T) {
	host := DefaultNodeHost()
	baseURL := "https://api.example.test"

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/redirect-evil" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://evil.example.com/pwn"}},
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(bytes.NewReader([]byte("js-scoped-ok"))),
			Request:    req,
		}, nil
	})

	cat, captured, mu := newJSProbeCatalog(t, WASMModuleConfig{}, nil)
	spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: js-wasm-cap-runtime
nodes:
  s:
    type: source/emit@1
    capabilities: [net:api.example.test]
  w_allowed:
    type: wasm/test.probe@1
    capabilities: [net:api.example.test]
    params:
      action: fetch_http
  w_undeclared:
    type: wasm/test.probe@1
    params:
      action: fetch_http
  w_bypass:
    type: wasm/test.probe@1
    capabilities: [net:api.example.test]
    params:
      action: extism_http_bypass
      url: %q
  sink:
    type: surface/sink@1
edges:
  - from: s.str
    to: w_allowed.in
  - from: s.str
    to: w_undeclared.in
  - from: s.str
    to: w_bypass.in
  - from: w_allowed.body
    to: sink.in
  - from: w_undeclared.body
    to: sink.in
`, baseURL+"/ok")))
	if err != nil {
		t.Fatal(err)
	}

	var diags []Diagnostic
	eng, err := NewEngine(spec, cat, EngineOptions{
		Clock:    NewManualClock(time.Unix(0, 0)),
		NodeHost: host,
		Policy: Policy{
			Grants:        []nodegraph.Capability{nodegraph.MustParseCapability("net:api.example.test")},
			HTTPTransport: transport,
		},
		OnDiagnostic: func(d Diagnostic) {
			diags = append(diags, d)
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	if err := eng.Inject(ctx, "s", "str", MustStringValue(baseURL+"/ok")); err != nil {
		t.Fatal(err)
	}
	if err := eng.Inject(ctx, "s", "str", MustStringValue(baseURL+"/redirect-evil")); err != nil {
		t.Fatal(err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	if len(*captured) != 1 {
		t.Fatalf("expected 1 allowed HTTP body, got %d: %v", len(*captured), *captured)
	}
	gotBody, _ := (*captured)[0].Bytes()
	mu.Unlock()
	if string(gotBody) != "js-scoped-ok" {
		t.Fatalf("got body %q, want %q", gotBody, "js-scoped-ok")
	}
	if eng.Stats().FaultedNodes != 1 {
		t.Fatalf("expected w_bypass FaultedNodes=1, got %d", eng.Stats().FaultedNodes)
	}

	var sawUndeclaredDenied, sawRedirectDenied, sawBypassFault bool
	for _, d := range diags {
		if d.NodeID == "w_undeclared" && errors.Is(d.Err, ErrCapabilityDenied) {
			sawUndeclaredDenied = true
		}
		if d.NodeID == "w_allowed" && errors.Is(d.Err, ErrCapabilityDenied) {
			sawRedirectDenied = true
		}
		if d.NodeID == "w_bypass" && d.Level == DiagFault && errors.Is(d.Err, ErrFatalNode) {
			sawBypassFault = true
		}
	}
	if !sawUndeclaredDenied || !sawRedirectDenied || !sawBypassFault {
		t.Fatalf("missing expected diagnostics (undeclared=%v redirect=%v bypass=%v): %+v",
			sawUndeclaredDenied, sawRedirectDenied, sawBypassFault, diags)
	}
}

func TestJSWASMFaultOOMTextureAndHotReload(t *testing.T) {
	host := DefaultNodeHost()

	for _, faultAction := range []string{"panic", "fatal_status", "oom"} {
		t.Run("fault_"+faultAction, func(t *testing.T) {
			cat, captured, mu := newJSProbeCatalog(t, WASMModuleConfig{}, nil)
			spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: js-wasm-isolation-%s
nodes:
  s:
    type: source/emit@1
  bad:
    type: wasm/test.probe@1
    params:
      action: %s
  good:
    type: wasm/test.probe@1
    params:
      action: echo
      prefix: "ok:"
  sink:
    type: surface/sink@1
edges:
  - from: s.str
    to: bad.in
  - from: s.str
    to: good.in
  - from: bad.out
    to: sink.in
  - from: good.out
    to: sink.in
`, faultAction, faultAction)))
			if err != nil {
				t.Fatal(err)
			}

			eng, err := NewEngine(spec, cat, EngineOptions{
				Clock:    NewManualClock(time.Unix(0, 0)),
				NodeHost: host,
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- eng.Run(ctx) }()

			if err := eng.Inject(ctx, "s", "str", MustStringValue("first")); err != nil {
				t.Fatalf("Inject 1: %v", err)
			}
			if eng.Stats().FaultedNodes != 1 {
				t.Fatalf("FaultedNodes after %s = %d, want 1", faultAction, eng.Stats().FaultedNodes)
			}
			if err := eng.Inject(ctx, "s", "str", MustStringValue("second")); err != nil {
				t.Fatalf("Inject 2: %v", err)
			}

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run: %v", err)
			}

			mu.Lock()
			gotLen := len(*captured)
			mu.Unlock()
			if gotLen != 2 {
				t.Fatalf("healthy sibling delivered %d messages, want 2", gotLen)
			}
		})
	}

	// Texture passthrough vs raw CPU frame copy prohibition + hot-reload instance survival.
	cat, captured, mu := newJSProbeCatalog(t, WASMModuleConfig{}, nil)
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: js-wasm-tex-and-reload
nodes:
  s:
    type: source/emit@1
  tex_pass:
    type: wasm/test.probe@1
    params:
      action: texture_passthrough
  frame_reject:
    type: wasm/test.probe@1
    params:
      action: echo
  w1:
    type: wasm/test.probe@1
    params:
      action: echo
      prefix: "A:"
  sink:
    type: surface/sink@1
edges:
  - from: s.tex
    to: tex_pass.in
  - from: tex_pass.tex
    to: sink.in
  - from: s.any
    to: frame_reject.in
  - from: s.tag
    to: w1.tag
  - from: s.str
    to: w1.in
  - from: w1.out
    to: sink.in
`))
	if err != nil {
		t.Fatal(err)
	}

	var diags []Diagnostic
	eng, err := NewEngine(spec, cat, EngineOptions{
		Clock:    NewManualClock(time.Unix(0, 0)),
		NodeHost: host,
		OnDiagnostic: func(d Diagnostic) {
			diags = append(diags, d)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	origW1, _ := eng.Node("w1")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	texVal, _ := TextureValue(TextureHandle{ID: 777, Width: 1920, Height: 1080, Format: "rgba8"})
	if err := eng.Inject(ctx, "s", "tex", texVal); err != nil {
		t.Fatal(err)
	}
	frm, _ := NewRGBAFrame(image.NewRGBA(image.Rect(0, 0, 8, 8)))
	frmVal, _ := FrameValue(frm)
	if err := eng.Inject(ctx, "s", "any", frmVal); err != nil {
		t.Fatal(err)
	}

	if err := eng.Inject(ctx, "s", "tag", MustStringValue("live")); err != nil {
		t.Fatal(err)
	}
	if err := eng.Inject(ctx, "s", "str", MustStringValue("one")); err != nil {
		t.Fatal(err)
	}

	// Splice w2 without restarting w1.
	rep, err := eng.ApplyEdits(
		ctx,
		nodegraph.AddNode("w2", nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("wasm/test.probe@1"),
			Params: map[string]any{"action": "echo", "prefix": "B:"},
		}),
		nodegraph.Disconnect(
			nodegraph.PortRef{Node: "w1", Port: "out"},
			nodegraph.PortRef{Node: "sink", Port: "in"},
			"",
		),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "w1", Port: "out"},
			nodegraph.PortRef{Node: "w2", Port: "in"},
			"",
		),
		nodegraph.Connect(
			nodegraph.PortRef{Node: "w2", Port: "out"},
			nodegraph.PortRef{Node: "sink", Port: "in"},
			"",
		),
	)
	if err != nil {
		t.Fatalf("ApplyEdits splice w2: %v", err)
	}
	if curW1, _ := eng.Node("w1"); curW1 != origW1 || len(rep.RestartedNodes) != 0 {
		t.Fatalf("w1 instance unexpectedly restarted: rep=%+v", rep)
	}

	if err := eng.Inject(ctx, "s", "str", MustStringValue("two")); err != nil {
		t.Fatal(err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	if len(*captured) != 3 {
		t.Fatalf("expected 3 captured outputs, got %d: %v", len(*captured), *captured)
	}
	gotTex, ok := (*captured)[0].Texture()
	s1, _ := (*captured)[1].StringVal()
	s2, _ := (*captured)[2].StringVal()
	mu.Unlock()
	if !ok || gotTex.ID != 777 || s1 != "A:live:one" || s2 != "B:A:live:two" {
		t.Fatalf("unexpected outputs: tex=%+v s1=%q s2=%q", gotTex, s1, s2)
	}

	sawFrameForbidden := false
	for _, d := range diags {
		if d.NodeID == "frame_reject" && errors.Is(d.Err, ErrFrameCopyForbidden) {
			sawFrameForbidden = true
		}
	}
	if !sawFrameForbidden {
		t.Fatalf("expected ErrFrameCopyForbidden diagnostic, got %+v", diags)
	}
}

func TestJSWASMMalformedMemoryAndUnknownImportRejected(t *testing.T) {
	ctx := context.Background()
	host := NewJSNodeHost()
	defer func() { _ = host.Close(ctx) }()

	// 1. SHA-256 digest mismatch fails closed.
	minWASM := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	if _, err := host.Compile(ctx, WASMModuleConfig{
		Name:      "bad-sha",
		WASMBytes: minWASM,
		SHA256:    strings.Repeat("0", 64),
	}); err == nil {
		t.Fatal("expected SHA-256 mismatch error")
	}

	// 2. Malformed WASM header fails closed.
	if _, err := host.Compile(ctx, WASMModuleConfig{
		Name:      "bad-hdr",
		WASMBytes: []byte("not-a-wasm-binary"),
	}); err == nil {
		t.Fatal("expected malformed WASM error")
	}

	// 3. Initial memory pages exceeding MaxMemoryPages fails closed before compilation.
	oversizedMemWASM := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x05, 0x03, 0x01, 0x00, 0x04, // memory section: 1 memory, min=4 pages, no max
	}
	if _, err := host.Compile(ctx, WASMModuleConfig{
		Name:           "oversized-mem",
		WASMBytes:      oversizedMemWASM,
		MaxMemoryPages: 2,
	}); err == nil {
		t.Fatal("expected initial memory exceeding ceiling error")
	}

	// 4. Unknown host import namespace fails closed at Instantiate time.
	unknownImportWASM := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type 0: () -> ()
		0x02, 0x0e, 0x01, 0x03, 'e', 'n', 'v', 0x06, 's', 'e', 'c', 'r', 'e', 't', 0x00, 0x00, // import env.secret
	}
	cm, err := host.Compile(ctx, WASMModuleConfig{
		Name:      "unknown-import",
		WASMBytes: unknownImportWASM,
	})
	if err != nil {
		t.Fatalf("Compile unknown-import module: %v", err)
	}
	if _, err := cm.Instantiate(ctx, NodeInit{}); err == nil {
		t.Fatal("expected Instantiate to reject unknown import env.secret")
	}
}
