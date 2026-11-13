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
)

func TestM12WalkthroughAndCanonicalYAML(t *testing.T) {
	spec, err := nodegraph.ParseYAML(defaultGraphYAML)
	if err != nil {
		t.Fatalf("ParseYAML(graph.yaml): %v", err)
	}
	formatted, err := nodegraph.MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	if string(formatted) != string(defaultGraphYAML) {
		t.Fatalf("examples/m12-inspector-tap/graph.yaml is not canonical;\ngot:\n%s\nwant:\n%s", formatted, defaultGraphYAML)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var out bytes.Buffer
	if err := runM12Walkthrough(ctx, defaultGraphYAML, nebula.GPUBackendSoftware, &out); err != nil {
		t.Fatalf("runM12Walkthrough: %v", err)
	}

	got := out.String()
	for _, want := range []string{
		"Zero-Spec-Edit Intermediate Outlet Tap & Cached Replay",
		"keyer.texture ->",
		"grade.texture ->",
		"bloom.texture ->",
		"ntimgui Studio Dock -> pinned to \"grade\" while canvas selection is \"bloom\"",
		"Viewer Mode         -> A/B Split Compare (keyer.texture ⇄ monitor) · 0 spec edges mutated",
		"Milestone 12 verification complete.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("walkthrough output missing %q:\n%s", want, got)
		}
	}
}
