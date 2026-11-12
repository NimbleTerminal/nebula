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

func TestM6StudioSpecCanonicalAndDemoWalkthrough(t *testing.T) {
	spec, err := nodegraph.ParseYAML(defaultStudioYAML)
	if err != nil {
		t.Fatalf("ParseYAML(hn-studio.yaml): %v", err)
	}
	canonical, err := nodegraph.MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML(hn-studio.yaml): %v", err)
	}
	if !bytes.Equal(defaultStudioYAML, canonical) {
		t.Fatalf("hn-studio.yaml is not in canonical YAML format;\ngot:\n%s\nwant:\n%s", defaultStudioYAML, canonical)
	}

	if _, err := nodegraph.Validate(spec, nodes.DefaultCatalog().Registry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	}); err != nil {
		t.Fatalf("Validate(hn-studio.yaml): %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var out bytes.Buffer
	if err := runStudioDemo(ctx, defaultStudioYAML, &out); err != nil {
		t.Fatalf("runStudioDemo: %v", err)
	}

	got := out.String()
	for _, want := range []string{
		"Step 1: Nebula Studio Initialized",
		"Step 2: Atomic Edge Splice",
		"Sandboxed WASI Transforms in Pure Go with wazero",
		"Step 3: Live Inspector Retune",
		"Kitty Graphics Unicode Placeholders Explained",
		"Unaffected nodes survived without restart: hn=true typeset(WASI)=true view=true",
		"Studio TUI View active (split panes): true",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("demo output missing %q:\n%s", want, got)
		}
	}
}
