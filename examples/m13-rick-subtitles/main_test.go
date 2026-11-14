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

func TestM13WalkthroughAndCanonicalYAML(t *testing.T) {
	for name, raw := range map[string][]byte{
		"graph.yaml":          defaultGraphYAML,
		"rick-subtitles.yaml": rickSubtitlesYAML,
	} {
		spec, err := nodegraph.ParseYAML(raw)
		if err != nil {
			t.Fatalf("ParseYAML(%s): %v", name, err)
		}
		formatted, err := nodegraph.MarshalYAML(spec)
		if err != nil {
			t.Fatalf("MarshalYAML(%s): %v", name, err)
		}
		if string(formatted) != string(raw) {
			t.Fatalf("examples/m13-rick-subtitles/%s is not canonical;\ngot:\n%s\nwant:\n%s", name, formatted, raw)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var out bytes.Buffer
	if err := runM13Walkthrough(ctx, defaultGraphYAML, "../../../ntrick/media", nebula.GPUBackendSoftware, &out); err != nil {
		t.Fatalf("runM13Walkthrough: %v", err)
	}

	got := out.String()
	for _, want := range []string{
		"[1/4] Fail-Closed Subtitle & Media Capability Gate",
		"[2/4] PTS-Locked Curtain, Radial Swirl, tuiffects Cycle & Renderer Alternation",
		"mode=kitty effect=none",
		"mode=glyph effect=scattered",
		"mode=kitty effect=spray",
		"mode=glyph effect=slide",
		"mode=kitty effect=middle-out",
		"1 upload + 1 download/frame",
		"[3/4] Live Hot-Reload & Non-Linear Backward PTS Seek",
		"effect=decrypt",
		"Milestone 13 verification complete.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("walkthrough output missing %q:\n%s", want, got)
		}
	}
}
