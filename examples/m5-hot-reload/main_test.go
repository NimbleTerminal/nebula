// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func TestM5HotReloadExample(t *testing.T) {
	onDisk, err := os.ReadFile("hn-live-patch.yaml")
	if err != nil {
		t.Fatalf("ReadFile(hn-live-patch.yaml): %v", err)
	}
	if !bytes.Equal(onDisk, defaultPatchYAML) {
		t.Fatal("hn-live-patch.yaml on disk drifted from embedded defaultPatchYAML")
	}

	spec, err := nodegraph.ParseYAML(onDisk)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	canonical, err := nodegraph.MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	if !bytes.Equal(onDisk, canonical) {
		t.Fatalf("hn-live-patch.yaml is not canonical:\ngot:\n%s\nwant:\n%s", onDisk, canonical)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	if err := runM5Example(ctx, onDisk, &stdout, &stderr); err != nil {
		t.Fatalf("runM5Example failed: %v\nstderr:\n%s", err, stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{
		"Phase 1 [Initial Live Graph]",
		"Phase 2 [Hot-Reloaded Splice: kept=[bang hn typeset view] added=[count_log filter] restarted=[]]",
		"Phase 3 [Hot-Reloaded Param Retune: kept=[bang count_log hn typeset view] restarted=[filter]]",
		"Phase 5 [Restored Full Feed: removed=[count_log filter] core_restarts=0]",
		"reloads=3 surface_renders=4",
		"errors=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("example output missing %q:\n%s", want, out)
		}
	}
}
