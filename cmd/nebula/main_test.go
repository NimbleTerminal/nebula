// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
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
}
