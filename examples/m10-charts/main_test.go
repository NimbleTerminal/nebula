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

func TestM10GraphCanonicalAndWalkthrough(t *testing.T) {
	spec, err := nodegraph.ParseYAML(defaultGraphYAML)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if _, err := nodegraph.Validate(spec, nodes.DefaultCatalog().Registry(), nodegraph.ValidateOptions{
		Backend: nebula.BackendProfile(),
	}); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	formatted, err := nodegraph.MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	if !bytes.Equal(bytes.TrimSpace(formatted), bytes.TrimSpace(defaultGraphYAML)) {
		t.Fatalf("examples/m10-charts/graph.yaml is not canonical;\ngot:\n%s\nwant:\n%s", defaultGraphYAML, formatted)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	if err := runM10Walkthrough(ctx, defaultGraphYAML, nebula.GPUBackendSoftware, &stdout, &stderr); err != nil {
		t.Fatalf("runM10Walkthrough: %v\nstderr:\n%s", err, stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{
		"NEB/USD Daily Candlesticks & Volume",
		"Top Authors by Total Score",
		"Frame Clock Telemetry Stream",
		"3D cube frame:",
		"Restarted nodes: [author_bars]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in walkthrough output:\n%s", want, out)
		}
	}
}
