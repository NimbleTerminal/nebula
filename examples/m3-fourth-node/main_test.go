// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

func TestFourthNodeExampleSpecsCanonicalAndExecutable(t *testing.T) {
	cat := nodes.DefaultCatalog()
	for name, raw := range map[string][]byte{
		"hn-filtered-dual-surface.yaml": defaultFilteredSpecYAML,
		"hn-algolia-live.yaml":          liveAlgoliaSpecYAML,
	} {
		spec, err := nodegraph.ParseYAML(raw)
		if err != nil {
			t.Fatalf("%s ParseYAML: %v", name, err)
		}
		formatted, err := nodegraph.MarshalYAML(spec)
		if err != nil {
			t.Fatalf("%s MarshalYAML: %v", name, err)
		}
		if !bytes.Equal(raw, formatted) {
			t.Errorf("%s is not in canonical YAML format:\n--- got ---\n%s\n--- want ---\n%s", name, raw, formatted)
		}
		if _, err := nodegraph.Validate(spec, cat.Registry(), nodegraph.ValidateOptions{
			Backend: nebula.BackendProfile(),
		}); err != nil {
			t.Fatalf("%s Validate: %v", name, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	if err := runFourthNodeExample(ctx, defaultFilteredSpecYAML, false, nil, &stdout, &stderr); err != nil {
		t.Fatalf("runFourthNodeExample: %v (stderr=%s)", err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected diagnostics on stderr: %s", stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{
		"runtime_changes=true",
		"+ node filter       (transform/filter@1)",
		"+ node preview      (surface/image@1)",
		"+ edge raster.frame -> preview.frame [kind=frame]",
		"- edge hn.body -> typeset.json",
		"matched_stories: number(4)",
		"Composable Vector Surfaces and Dataflow in Pure Go",
		"Zero-CGO Cross-Compilation to js/wasm in Go 1.26",
		"NT HTML Raster Preview",
		"\x1b[48;2;",
		"▄",
		"surface_renders=3 errors=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("example output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Low-Jitter Audio Graphs in Rust") || strings.Contains(out, "DuckDB") {
		t.Errorf("non-Go stories leaked past transform/filter@1:\n%s", out)
	}

	// Verify keyword override via SetParam edit narrows matches to 1 story.
	stdout.Reset()
	stderr.Reset()
	kw := "wazero"
	if err := runFourthNodeExample(ctx, defaultFilteredSpecYAML, false, &kw, &stdout, &stderr); err != nil {
		t.Fatalf("runFourthNodeExample(wazero): %v", err)
	}
	if !strings.Contains(stdout.String(), "matched_stories: number(1)") {
		t.Fatalf("expected 1 match for keyword 'wazero', got:\n%s", stdout.String())
	}
}
