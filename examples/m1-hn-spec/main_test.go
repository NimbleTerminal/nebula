// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestMilestone1Example(t *testing.T) {
	var buf bytes.Buffer
	if err := runExample(&buf); err != nil {
		t.Fatalf("runExample: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`Validated Graph "hn-frontpage"`,
		`Topological order: [hn typeset view]`,
		`coercion=bytes->json`,
		`UI drag diff -> empty=false runtime_changes=false`,
		`Rewire diff  -> added_nodes=[filter] added_edges=2 removed_edges=1 runtime_changes=true`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("example output missing %q:\n%s", want, out)
		}
	}
}
