// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func TestM4WASMHNExample(t *testing.T) {
	onDisk, err := os.ReadFile("hn-frontpage-wasm.yaml")
	if err != nil {
		t.Fatalf("ReadFile(hn-frontpage-wasm.yaml): %v", err)
	}
	if !bytes.Equal(onDisk, defaultWASMSpecYAML) {
		t.Fatal("hn-frontpage-wasm.yaml on disk drifted from embedded defaultWASMSpecYAML")
	}

	// Verify hn-frontpage-wasm.yaml is already in canonical YAML form.
	wasmSpec, err := nodegraph.ParseYAML(onDisk)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	canonical, err := nodegraph.MarshalYAML(wasmSpec)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	if !bytes.Equal(onDisk, canonical) {
		t.Fatalf("hn-frontpage-wasm.yaml is not canonical:\ngot:\n%s\nwant:\n%s", onDisk, canonical)
	}

	// Verify structural diff against Milestone 2's native hn-frontpage.yaml touches ONLY typeset.type.
	m2Raw, err := os.ReadFile(filepath.Join("..", "m2-hn-runtime", "hn-frontpage.yaml"))
	if err != nil {
		t.Fatalf("ReadFile(../m2-hn-runtime/hn-frontpage.yaml): %v", err)
	}
	m2Spec, err := nodegraph.ParseYAML(m2Raw)
	if err != nil {
		t.Fatalf("ParseYAML(m2): %v", err)
	}
	diff := nodegraph.Diff(m2Spec, wasmSpec)
	if !diff.HasRuntimeChanges() || len(diff.AddedNodes) != 0 || len(diff.RemovedNodes) != 0 ||
		len(diff.AddedEdges) != 0 || len(diff.RemovedEdges) != 0 || len(diff.ModifiedNodes) != 1 {
		t.Fatalf("expected strictly 1 modified node vs m2-hn-runtime, got: %+v", diff)
	}
	mod := diff.ModifiedNodes[0]
	if mod.ID != "typeset" || !mod.TypeChanged || mod.CapabilitiesChanged || mod.UIChanged || len(mod.ChangedParams) != 0 {
		t.Fatalf("expected only typeset.type to change vs m2-hn-runtime, got: %+v", mod)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	if err := runM4Example(ctx, onDisk, false, &stdout, &stderr); err != nil {
		t.Fatalf("runM4Example failed: %v\nstderr:\n%s", err, stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{
		"Hacker News — Top Stories (5)",
		"NimbleTerminal: Composable Vector Surfaces and Dataflow in Pure Go",
		"Running Sandboxed WASI Modules in Go with wazero",
		"parity=byte-identical",
		"surface_renders=1 errors=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("example output missing %q:\n%s", want, out)
		}
	}
}
