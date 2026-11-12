// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
