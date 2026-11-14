// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

func TestCLISubcommands(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"version"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("version exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "nebula") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"schema"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("schema exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"$schema"`) {
		t.Fatalf("expected JSON Schema output, got: %s", out.String())
	}

	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.yaml")
	bPath := filepath.Join(dir, "b.yaml")
	specA := "version: 1\nname: demo\nnodes:\n  n1:\n    type: source/timer@1\n    ui: {x: 10, y: 20}\nedges: []\n"
	specB := "version: 1\nname: demo\nnodes:\n  n1:\n    type: source/timer@1\n    ui: {x: 40, y: 80}\nedges: []\n"
	if err := os.WriteFile(aPath, []byte(specA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte(specB), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"fmt", "--json", aPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("fmt --json exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"name": "demo"`) {
		t.Fatalf("unexpected fmt --json output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"diff", aPath, bPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("diff exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "runtime_changes: false") {
		t.Fatalf("expected UI-only diff (runtime_changes: false), got:\n%s", out.String())
	}

	// Verify nebula diff text mode renders structural metadata, node type/capabilities, and edge kinds.
	cPath := filepath.Join(dir, "c.yaml")
	dPath := filepath.Join(dir, "d.yaml")
	specC := `version: 1
name: before-name
description: before
inlets:
  - name: in
    type: bytes
    target: n1.in
outlets:
  - name: out
    type: bytes
    target: n2.out
nodes:
  n1:
    type: source/http@1
    capabilities: [net:a.example.com]
  n2:
    type: transform/pass@1
edges:
  - from: n1.out
    to: n2.in
`
	specD := `version: 1
name: after-name
description: after
inlets:
  - name: in2
    type: bytes
    target: n1.in
outlets:
  - name: out2
    type: bytes
    target: n2.out
nodes:
  n1:
    type: source/ws@1
    capabilities: [net:b.example.com]
  n2:
    type: transform/pass@1
edges:
  - from: n1.out
    to: n2.in
    kind: frame
groups:
  g1:
    label: Main
    nodes: [n1]
`
	if err := os.WriteFile(cPath, []byte(specC), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dPath, []byte(specD), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"diff", cPath, dPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("diff c d exit %d: %s", code, errBuf.String())
	}
	diffText := out.String()
	for _, wantSub := range []string{
		"runtime_changes: true",
		"~ name: before-name -> after-name",
		"~ description",
		"~ inlets",
		"~ outlets",
		"~ groups",
		"~ node n1 (runtime=true type=true capabilities=true ui=false params=[])",
		"+ edge n1.out -> n2.in [kind=frame]",
		"- edge n1.out -> n2.in\n",
	} {
		if !strings.Contains(diffText, wantSub) {
			t.Errorf("diff output missing %q:\n%s", wantSub, diffText)
		}
	}

	// Verify nebula fmt -w preserves restrictive 0600 file permissions.
	privPath := filepath.Join(dir, "private.yaml")
	if err := os.WriteFile(privPath, []byte(specA), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(privPath, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"fmt", "-w", privPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("fmt -w exit %d: %s", code, errBuf.String())
	}
	info, err := os.Stat(privPath)
	if err != nil {
		t.Fatal(err)
	}
	if gotPerm := info.Mode().Perm(); gotPerm != 0o600 {
		t.Fatalf("fmt -w changed file permissions from 0600 to %04o", gotPerm)
	}

	// Verify catalog, validate, and run (fail-closed without --cap, success with --cap).
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"catalog"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("catalog exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "transform/hn-typesetter@1") || !strings.Contains(out.String(), "wasm/neomantra.hn-typesetter@1") || !strings.Contains(out.String(), "[frame-bound]") {
		t.Fatalf("unexpected catalog output:\n%s", out.String())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id": 1, "title": "CLI Run Story", "url": "https://example.com", "by": "cli", "score": 50, "descendants": 4}]`))
	}))
	defer srv.Close()

	runSpecPath := filepath.Join(dir, "hn-run.yaml")
	runSpec := fmt.Sprintf(`version: 1
name: cli-hn
nodes:
  hn:
    type: source/http@1
    capabilities: [net:127.0.0.1]
    params:
      url: %q
      poll: 60s
  typeset:
    type: transform/hn-typesetter@1
    params:
      limit: 5
  view:
    type: surface/nthtml@1
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
`, srv.URL+"/v0/topstories.json")
	if err := os.WriteFile(runSpecPath, []byte(runSpec), 0o600); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"validate", runSpecPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("validate exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "valid: cli-hn") {
		t.Fatalf("unexpected validate output: %s", out.String())
	}

	// Without --cap, nebula run MUST fail closed!
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"run", "--once", runSpecPath}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("nebula run without --cap unexpectedly succeeded")
	}
	if !strings.Contains(errBuf.String(), "capability denied") {
		t.Fatalf("expected capability denied error, got: %s", errBuf.String())
	}

	// With --cap net:127.0.0.1 and --allow-private-net, nebula run --once renders and exits 0.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"run", "--once", "--allow-private-net", "--cap", "net:127.0.0.1", runSpecPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("nebula run exit %d: %s", code, errBuf.String())
	}
	nativeOut := out.String()
	if !strings.Contains(nativeOut, "CLI Run Story") {
		t.Fatalf("expected rendered CLI Run Story in stdout:\n%s", nativeOut)
	}

	// Verify swapping transform/hn-typesetter@1 -> wasm/neomantra.hn-typesetter@1 produces identical output via CLI.
	wasmRunSpecPath := filepath.Join(dir, "hn-run-wasm.yaml")
	wasmRunSpec := strings.Replace(runSpec, "transform/hn-typesetter@1", "wasm/neomantra.hn-typesetter@1", 1)
	if err := os.WriteFile(wasmRunSpecPath, []byte(wasmRunSpec), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"run", "--once", "--allow-private-net", "--cap", "net:127.0.0.1", wasmRunSpecPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("nebula run wasm exit %d: %s", code, errBuf.String())
	}
	if out.String() != nativeOut {
		t.Fatalf("WASM CLI output differed from native CLI output:\ngot:\n%s\nwant:\n%s", out.String(), nativeOut)
	}
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestCLIWatchHotReload(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "watch-timer.yaml")
	v1 := `version: 1
name: cli-watch
nodes:
  t:
    type: source/timer@1
    params:
      interval: 15ms
  l:
    type: surface/log@1
    params:
      prefix: v1
edges:
  - from: t.count
    to: l.in
`
	if err := os.WriteFile(specPath, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}

	// Combining --watch and --once must fail closed with exit code 2.
	var badOut, badErr bytes.Buffer
	if code := run([]string{"run", "--watch", "--once", specPath}, strings.NewReader(""), &badOut, &badErr); code != 2 {
		t.Fatalf("expected exit 2 for --watch --once, got %d (%s)", code, badErr.String())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var stdout, stderr safeBuffer
	done := make(chan int, 1)
	go func() {
		done <- runContext(ctx, []string{"run", "--watch", "--watch-interval", "10ms", specPath}, strings.NewReader(""), &stdout, &stderr)
	}()

	waitForSubstr := func(buf *safeBuffer, sub string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(buf.String(), sub) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q in:\nstdout:\n%s\nstderr:\n%s", sub, stdout.String(), stderr.String())
	}

	waitForSubstr(&stdout, "v1: number(1)")

	// Atomically update prefix from v1 -> v2 while source/timer@1 keeps ticking!
	tmpPath := filepath.Join(dir, ".watch-timer.tmp")
	v2 := strings.Replace(v1, "prefix: v1", "prefix: v2", 1)
	if err := os.WriteFile(tmpPath, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpPath, specPath); err != nil {
		t.Fatal(err)
	}

	waitForSubstr(&stderr, "nebula [reload] runtime_changed=true kept=1 added=0 restarted=1 removed=0")
	waitForSubstr(&stdout, "v2: number(")

	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("nebula run --watch exit %d: %s", code, stderr.String())
	}

	// Because source/timer@1 was kept without restart, v2 must NOT have restarted at number(1)!
	if strings.Contains(stdout.String(), "v2: number(1)\n") {
		t.Fatalf("source/timer@1 appears to have restarted back to 1:\n%s", stdout.String())
	}
}

func TestCLIEditSubcommand(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"help"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("help exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "edit [flags] <spec.yaml>") {
		t.Fatalf("help output missing edit subcommand:\n%s", out.String())
	}

	dir := t.TempDir()
	capSpecPath := filepath.Join(dir, "cap-edit.yaml")
	capSpec := `version: 1
name: cap-edit
nodes:
  hn:
    type: source/http@1
    capabilities: [net:hacker-news.firebaseio.com]
    params:
      url: https://hacker-news.firebaseio.com/v0/topstories.json
edges: []
`
	if err := os.WriteFile(capSpecPath, []byte(capSpec), 0o600); err != nil {
		t.Fatal(err)
	}

	// Flag validation errors return exit code 2.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"edit", "--mode", "bogus", capSpecPath}, strings.NewReader(""), &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for invalid --mode, got %d (%s)", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"edit", "--layout", "bogus", capSpecPath}, strings.NewReader(""), &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for invalid --layout, got %d (%s)", code, errBuf.String())
	}

	// Fail-closed capability denial happens before Bubble Tea starts!
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"edit", capSpecPath}, strings.NewReader(""), &out, &errBuf); code != 1 {
		t.Fatalf("expected exit 1 for missing --cap, got %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "capability denied") {
		t.Fatalf("expected capability denied error in stderr, got: %s", errBuf.String())
	}

	// Creating a new spec via --new and immediately pressing ctrl+s then q saves canonical YAML and exits 0.
	newSpecPath := filepath.Join(dir, "brand-new.yaml")
	out.Reset()
	errBuf.Reset()
	// \x13 is Ctrl+S, followed by q to quit.
	if code := run(
		[]string{"edit", "--new", "brand-new-graph", "--mode", "grid", "--layout", "split", newSpecPath},
		strings.NewReader("\x13q"),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("nebula edit --new exit %d: %s", code, errBuf.String())
	}
	saved, err := os.ReadFile(newSpecPath)
	if err != nil {
		t.Fatalf("expected Ctrl+S to save %s: %v", newSpecPath, err)
	}
	if !strings.Contains(string(saved), "name: brand-new-graph") {
		t.Fatalf("unexpected saved YAML:\n%s", string(saved))
	}
	// Verify DEC mouse normalization on startup and explicit mouse/focus reset on quit.
	if !strings.Contains(out.String(), "\x1b[?9l\x1b[?1000l\x1b[?1003l\x1b[?1002h\x1b[?1006h\x1b[?1004h") {
		t.Fatalf("expected DEC mouse normalization sequence in edit output")
	}
	if !strings.Contains(out.String(), "\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l") {
		t.Fatalf("expected DEC mouse reset sequence in edit output")
	}

	// Verify teaProgramOptions leaves input/output unset for default os.Stdin/os.Stdout
	// so Bubble Tea's /dev/tty OpenTTY fallback works in Rex blocks, while wiring injected streams.
	if gotDefault := teaProgramOptions(context.Background(), os.Stdin, os.Stdout); len(gotDefault) != 2 {
		t.Fatalf("expected 2 base options when stdin==os.Stdin && stdout==os.Stdout, got %d", len(gotDefault))
	}
	if gotCustom := teaProgramOptions(context.Background(), strings.NewReader(""), &out); len(gotCustom) != 4 {
		t.Fatalf("expected 4 options with injected stdin/stdout, got %d", len(gotCustom))
	}
}

func TestCLIMCPSubcommand(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "timer.yaml")
	specYAML := `version: 1
name: cli-mcp-timer
nodes:
  t:
    type: source/timer@1
    params:
      interval: 10ms
  l:
    type: surface/log@1
edges:
  - from: t.count
    to: l.in
`
	if err := os.WriteFile(specPath, []byte(specYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	sessionInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"validate","arguments":{}}}`,
	}, "\n") + "\n"

	var out, errBuf bytes.Buffer
	code := run([]string{"mcp", "--root", dir, "timer.yaml"}, strings.NewReader(sessionInput), &out, &errBuf)
	if code != 0 {
		t.Fatalf("nebula mcp exit %d: %s", code, errBuf.String())
	}
	got := out.String()
	for _, want := range []string{`"protocolVersion":"2025-06-18"`, `cli-mcp-timer`, `"valid":true`} {
		if !strings.Contains(got, want) {
			t.Fatalf("nebula mcp output missing %q:\n%s", want, got)
		}
	}

	// Reject combining --connect with --cap (capabilities belong to the Studio host).
	out.Reset()
	errBuf.Reset()
	if badCode := run([]string{"mcp", "--connect", "127.0.0.1:9999", "--cap", "net:example.com"}, strings.NewReader(""), &out, &errBuf); badCode != 2 {
		t.Fatalf("expected exit 2 for --connect + --cap, got %d", badCode)
	}
}

func TestLiveRunAltScreenViewport(t *testing.T) {
	specYAML := []byte(`version: 1
name: live-alt-gpu
nodes:
  gen:
    type: gpu/compute@1
    capabilities: [gpu]
    params:
      kernel: plasma
      width: 64
      height: 48
  view:
    type: surface/nt3d@1
    capabilities: [gpu]
    params:
      mesh: quad
      mode: glyph
      columns: 24
edges:
  - from: gen.texture
    to: view.texture
`)
	spec, err := nodegraph.ParseYAML(specYAML)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	clk, err := nebula.NewTickerClock(60)
	if err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := runGraphAltScreen(
		context.Background(),
		spec,
		"",
		specYAML,
		nodes.DefaultCatalog(),
		nebula.Policy{
			Grants:     []nodegraph.Capability{nodegraph.MustParseCapability("gpu")},
			GPUBackend: nebula.GPUBackendSoftware,
		},
		clk,
		0,
		false,
		nebula.DefaultWatchInterval,
		strings.NewReader("rq"),
		&out,
		&errBuf,
	)
	if code != 0 {
		t.Fatalf("runGraphAltScreen exit %d: %s", code, errBuf.String())
	}
	// Bubble Tea v2 AltScreen enters ?1049h and exits ?1049l cleanly, leaving scrollback untouched.
	if !strings.Contains(out.String(), "\x1b[?1049h") || !strings.Contains(out.String(), "\x1b[?1049l") {
		t.Fatalf("expected AltScreen enter/exit sequences in output, got len=%d", out.Len())
	}
	if !strings.Contains(out.String(), liveNormalizeMouseAndFocusCSI) || !strings.Contains(out.String(), liveResetMouseAndFocusCSI) {
		t.Fatalf("expected live TUI DEC mouse normalize and reset sequences in output")
	}
}

func TestCLISubgraphLibraryFlag(t *testing.T) {
	dir := t.TempDir()
	libDir := filepath.Join(dir, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	compYAML := `version: 1
component_version: 1
name: custom-typeset
description: Reusable filter + HN typesetter stage
inlets:
  - name: json
    type: json
    target: filter.in
    required: true
outlets:
  - name: document
    type: document
    target: typeset.document
params:
  - name: keyword
    type: string
    target: filter.keyword
    default: ""
  - name: limit
    type: int
    target: typeset.limit
    default: 5
nodes:
  filter:
    type: transform/filter@1
  typeset:
    type: transform/hn-typesetter@1
edges:
  - from: filter.out
    to: typeset.json
`
	if err := os.WriteFile(filepath.Join(libDir, "custom-typeset.yaml"), []byte(compYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if code := run([]string{"catalog", "--lib", libDir}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("catalog --lib exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "graph/lyric-overlay@1") || !strings.Contains(out.String(), "graph/custom-typeset@1") {
		t.Fatalf("expected stdlib and custom --lib components in catalog output:\n%s", out.String())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id": 1, "title": "Composable Subgraph Story", "url": "https://example.com/1", "by": "evan", "score": 99, "descendants": 7},
			{"id": 2, "title": "Unmatched Item", "url": "https://example.com/2", "by": "other", "score": 10, "descendants": 1}
		]`))
	}))
	defer srv.Close()

	graphPath := filepath.Join(dir, "composed.yaml")
	graphYAML := fmt.Sprintf(`version: 1
name: cli-composed
nodes:
  hn:
    type: source/http@1
    capabilities: [net:127.0.0.1]
    params:
      url: %q
      poll: 60s
  stage:
    type: graph/custom-typeset@1
    params:
      keyword: Composable
      limit: 3
  view:
    type: surface/nthtml@1
edges:
  - from: hn.body
    to: stage.json
  - from: stage.document
    to: view.document
`, srv.URL+"/stories.json")
	if err := os.WriteFile(graphPath, []byte(graphYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Without --lib, validate fails closed for unknown graph/custom-typeset@1.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"validate", graphPath}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("validate unexpectedly succeeded without --lib")
	}

	// With --lib, validate succeeds!
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"validate", "--lib", libDir, graphPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("validate --lib exit %d: %s", code, errBuf.String())
	}

	// Missing outer capabilities on stdlib graph/cinema-stage@1 fails validate with undeclared_capability!
	missingCapPath := filepath.Join(dir, "missing-cap.yaml")
	missingCapYAML := `version: 1
name: missing-cap
nodes:
  vid:
    type: source/video@1
  stage:
    type: graph/cinema-stage@1
edges:
  - from: vid.frame
    to: stage.texture
`
	if err := os.WriteFile(missingCapPath, []byte(missingCapYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"validate", missingCapPath}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("expected validate to reject graph/cinema-stage@1 without capabilities: [gpu]")
	}
	if !strings.Contains(errBuf.String(), "undeclared_capability") {
		t.Fatalf("expected undeclared_capability error, got: %s", errBuf.String())
	}

	// nebula run --once --lib executes the flattened custom component end-to-end!
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"run", "--once", "--allow-private-net", "--cap", "net:127.0.0.1", "--lib", libDir, graphPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("run --lib exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Composable Subgraph Story") || strings.Contains(out.String(), "Unmatched Item") {
		t.Fatalf("unexpected run --lib output:\n%s", out.String())
	}

	// Verify diff reports component_version and params changes.
	compV2Path := filepath.Join(dir, "custom-typeset-v2.yaml")
	compV2 := strings.Replace(strings.Replace(compYAML, "component_version: 1", "component_version: 2", 1), "default: 5", "default: 10", 1)
	if err := os.WriteFile(compV2Path, []byte(compV2), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"diff", filepath.Join(libDir, "custom-typeset.yaml"), compV2Path}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("diff component v1 v2 exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "~ component_version: 1 -> 2") || !strings.Contains(out.String(), "~ params") {
		t.Fatalf("expected component_version and params in diff output, got:\n%s", out.String())
	}
}
