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
}
