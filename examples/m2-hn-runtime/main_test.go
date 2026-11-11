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
)

func TestM2HNRuntimeExample(t *testing.T) {
	onDisk, err := os.ReadFile("hn-frontpage.yaml")
	if err != nil {
		t.Fatalf("ReadFile(hn-frontpage.yaml): %v", err)
	}
	if !bytes.Equal(onDisk, defaultSpecYAML) {
		t.Fatal("hn-frontpage.yaml on disk drifted from embedded defaultSpecYAML")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	if err := runHNExample(ctx, onDisk, false, &stdout, &stderr); err != nil {
		t.Fatalf("runHNExample failed: %v\nstderr:\n%s", err, stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{
		"Hacker News — Top Stories (5)",
		"NimbleTerminal: Composable Vector Surfaces and Dataflow in Pure Go",
		"412 points by neomantra | 138 comments",
		"surface_renders=1 errors=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("example output missing %q:\n%s", want, out)
		}
	}
}
