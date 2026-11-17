// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package nebula

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

//go:embed testdata/testprobe.wasm.gz
var testProbeWASMGZ []byte

var (
	probeOnce  sync.Once
	probeBytes []byte
	probeErr   error
)

func loadTestProbeWASM() ([]byte, error) {
	probeOnce.Do(func() {
		probeBytes, probeErr = DecompressGzipWASM(testProbeWASMGZ)
	})
	return probeBytes, probeErr
}

func newProbeCatalog(t *testing.T, probeCfg WASMModuleConfig, caps []nodegraph.CapabilityRule) (*Catalog, *[]Value, *sync.Mutex) {
	t.Helper()
	if probeCfg.Loader == nil && len(probeCfg.WASMBytes) == 0 {
		probeCfg.Loader = loadTestProbeWASM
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

func TestWASMHostABIHotColdParamsLogsFrameAndSandbox(t *testing.T) {
	// Also exercise NewExtismNodeHost + Close lifecycle on a minimal valid WASM header.
	freshHost := NewExtismNodeHost()
	minWASM := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	if _, err := freshHost.Compile(context.Background(), WASMModuleConfig{Name: "min", WASMBytes: minWASM}); err != nil {
		t.Fatalf("Compile minimal WASM: %v", err)
	}
	if err := freshHost.Close(context.Background()); err != nil {
		t.Fatalf("Close freshHost: %v", err)
	}
	if _, err := freshHost.Compile(context.Background(), WASMModuleConfig{Name: "min", WASMBytes: minWASM}); err == nil {
		t.Fatal("expected error compiling on closed ExtismNodeHost")
	}

	host := DefaultNodeHost()

	cat, captured, mu := newProbeCatalog(t, WASMModuleConfig{}, nil)

	// 1. Verify nebula_init failure rejects invalid parameters at NewEngine time.
	badSpec, err := nodegraph.ParseYAML([]byte(`version: 1
name: bad-init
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
name: wasm-abi-and-sandbox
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

	// Cold update on echo.tag MUST NOT fire echo.
	if err := eng.Inject(ctx, "s", "tag", MustStringValue("cold")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(*captured) != 0 {
		t.Fatalf("cold inlet unexpectedly fired WASM node: %v", *captured)
	}
	mu.Unlock()

	// Hot arrival on s.str fires echo, fs_check, env_check, and dirties frame_p.
	if err := eng.Inject(ctx, "s", "str", MustStringValue("msg")); err != nil {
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
		`string("p=cold:msg")`,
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

func TestWASMCapabilityEnforcementAndDirectHTTPBypassBlocked(t *testing.T) {
	host := DefaultNodeHost()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-evil" {
			http.Redirect(w, r, "http://evil.example.com/pwn", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("scoped-ok"))
	}))
	defer srv.Close()

	netRule := []nodegraph.CapabilityRule{{Kind: "net", RequireScope: true}}

	// 1a. Static validation rejects a WASM node whose TypeDef requires net capability when undeclared in spec.
	cat1, _, _ := newProbeCatalog(t, WASMModuleConfig{}, netRule)
	specUndeclaredStatic, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: wasm-cap-undeclared-static
nodes:
  s:
    type: source/emit@1
  w:
    type: wasm/test.probe@1
    params:
      action: fetch_http
      url: %q
edges:
  - from: s.str
    to: w.in
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewEngine(specUndeclaredStatic, cat1, EngineOptions{NodeHost: host}); !errors.Is(err, nodegraph.ErrUndeclaredCapability) {
		t.Fatalf("expected static ErrUndeclaredCapability, got %v", err)
	}

	// 1b. Load-time capability check denies declared WASM capability when Policy is empty.
	spec1, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: wasm-cap-denied-load
nodes:
  s:
    type: source/emit@1
  w:
    type: wasm/test.probe@1
    capabilities: [net:127.0.0.1]
    params:
      action: fetch_http
      url: %q
edges:
  - from: s.str
    to: w.in
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewEngine(spec1, cat1, EngineOptions{NodeHost: host}); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("expected load-time ErrCapabilityDenied, got %v", err)
	}

	// 2. Call-time per-node capability isolation: sibling s has net:127.0.0.1, w_allowed has net:127.0.0.1,
	// w_undeclared has NO capabilities (must fail closed with ErrCapabilityDenied!), and w_bypass
	// tries Extism's raw http_request (must trap and isolate!).
	cat2, captured, mu := newProbeCatalog(t, WASMModuleConfig{}, nil)
	spec2, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: wasm-cap-runtime
nodes:
  s:
    type: source/emit@1
    capabilities: [net:127.0.0.1]
  w_allowed:
    type: wasm/test.probe@1
    capabilities: [net:127.0.0.1]
    params:
      action: fetch_http
  w_undeclared:
    type: wasm/test.probe@1
    params:
      action: fetch_http
  w_bypass:
    type: wasm/test.probe@1
    capabilities: [net:127.0.0.1]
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
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	var diags []Diagnostic
	eng, err := NewEngine(spec2, cat2, EngineOptions{
		Clock:    NewManualClock(time.Unix(0, 0)),
		NodeHost: host,
		Policy: Policy{
			Grants:          []nodegraph.Capability{nodegraph.MustParseCapability("net:127.0.0.1")},
			AllowPrivateNet: true,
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

	if err := eng.Inject(ctx, "s", "str", MustStringValue(srv.URL+"/ok")); err != nil {
		t.Fatal(err)
	}

	// Next, verify redirect to ungranted host evil.example.com is blocked even on w_allowed!
	if err := eng.Inject(ctx, "s", "str", MustStringValue(srv.URL+"/redirect-evil")); err != nil {
		t.Fatal(err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// w_allowed succeeded on /ok ("scoped-ok") and failed on /redirect-evil; w_undeclared never emitted; w_bypass faulted!
	mu.Lock()
	if len(*captured) != 1 {
		t.Fatalf("expected exactly 1 allowed HTTP body, got %d: %v", len(*captured), *captured)
	}
	gotBody, _ := (*captured)[0].Bytes()
	mu.Unlock()
	if string(gotBody) != "scoped-ok" {
		t.Fatalf("got body %q, want %q", gotBody, "scoped-ok")
	}

	if eng.Stats().FaultedNodes != 1 {
		t.Fatalf("expected w_bypass to fault and be isolated (FaultedNodes=1), got %d", eng.Stats().FaultedNodes)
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
		t.Fatalf("missing expected security diagnostics (undeclared=%v redirect=%v bypass=%v): %+v",
			sawUndeclaredDenied, sawRedirectDenied, sawBypassFault, diags)
	}
}

func TestWASMFaultOOMTimeoutIsolationAndFrameVsTexture(t *testing.T) {
	host := DefaultNodeHost()

	for _, faultAction := range []string{"panic", "fatal_status", "oom", "spin"} {
		t.Run("fault_"+faultAction, func(t *testing.T) {
			callTimeout := 5 * time.Second
			if faultAction == "spin" {
				callTimeout = 600 * time.Millisecond
			}
			cat, captured, mu := newProbeCatalog(t, WASMModuleConfig{
				CallTimeout: callTimeout,
			}, nil)

			spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: wasm-isolation-%s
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

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- eng.Run(ctx) }()

			if err := eng.Inject(ctx, "s", "str", MustStringValue("first")); err != nil {
				t.Fatalf("Inject 1: %v", err)
			}
			if eng.Stats().FaultedNodes != 1 {
				t.Fatalf("FaultedNodes after %s = %d, want 1", faultAction, eng.Stats().FaultedNodes)
			}

			// Verify bad node stays isolated on second wave while good WASM sibling keeps running!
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

	// Verify GPU texture handle passes through WASM without copy, while raw CPU frame is rejected.
	cat, captured, mu := newProbeCatalog(t, WASMModuleConfig{}, nil)
	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: wasm-tex-vs-frame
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
  sink:
    type: surface/sink@1
edges:
  - from: s.tex
    to: tex_pass.in
  - from: tex_pass.tex
    to: sink.in
  - from: s.any
    to: frame_reject.in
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

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	if len(*captured) != 1 {
		t.Fatalf("expected 1 texture output, got %d", len(*captured))
	}
	gotTex, ok := (*captured)[0].Texture()
	mu.Unlock()
	if !ok || gotTex.ID != 777 || gotTex.Width != 1920 || gotTex.Height != 1080 {
		t.Fatalf("unexpected texture passthrough: %+v", gotTex)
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

func TestWASMHotReloadPreservesSurvivingInstanceAndRollsBackInitFailure(t *testing.T) {
	host := DefaultNodeHost()
	cat, captured, mu := newProbeCatalog(t, WASMModuleConfig{}, nil)

	spec, err := nodegraph.ParseYAML([]byte(`version: 1
name: wasm-hot-reload
nodes:
  s:
    type: source/emit@1
  w1:
    type: wasm/test.probe@1
    params:
      action: echo
      prefix: "A:"
  sink:
    type: surface/sink@1
edges:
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

	eng, err := NewEngine(spec, cat, EngineOptions{
		Clock:    NewManualClock(time.Unix(0, 0)),
		NodeHost: host,
	})
	if err != nil {
		t.Fatal(err)
	}

	origW1, _ := eng.Node("w1")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	// Latch cold tag="live" on w1 and run Wave 1.
	if err := eng.Inject(ctx, "s", "tag", MustStringValue("live")); err != nil {
		t.Fatal(err)
	}
	if err := eng.Inject(ctx, "s", "str", MustStringValue("one")); err != nil {
		t.Fatal(err)
	}

	// Failed WASM nebula_init during ApplyEdits MUST roll back cleanly without restarting w1!
	if _, err := eng.ApplyEdits(ctx, nodegraph.SetParam("w1", "action", "init_fail")); err == nil {
		t.Fatal("expected WASM nebula_init failure during reload")
	}
	if curW1, _ := eng.Node("w1"); curW1 != origW1 {
		t.Fatal("failed reload unexpectedly replaced live w1 WASM instance")
	}

	// Splice a second WASM node w2 between w1 and sink without restarting w1!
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
	if curW1, _ := eng.Node("w1"); curW1 != origW1 {
		t.Fatal("splicing w2 unexpectedly replaced unaffected w1 WASM instance")
	}
	if len(rep.AddedNodes) != 1 || rep.AddedNodes[0] != "w2" || len(rep.RestartedNodes) != 0 {
		t.Fatalf("unexpected ReloadReport: %+v", rep)
	}

	// Wave 2: w1 still holds cold tag="live" without re-injecting -> "B:A:live:two"!
	if err := eng.Inject(ctx, "s", "str", MustStringValue("two")); err != nil {
		t.Fatal(err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*captured) != 2 {
		t.Fatalf("captured %d values, want 2: %v", len(*captured), *captured)
	}
	s0, _ := (*captured)[0].StringVal()
	s1, _ := (*captured)[1].StringVal()
	if s0 != "A:live:one" || s1 != "B:A:live:two" {
		t.Fatalf("got [%q, %q], want [\"A:live:one\", \"B:A:live:two\"]", s0, s1)
	}
}
