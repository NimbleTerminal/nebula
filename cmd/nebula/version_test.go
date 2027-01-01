// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"runtime/debug"
	"testing"
)

func TestBuildVersionReportsTheModuleVersion(t *testing.T) {
	build := func(v string) *debug.BuildInfo { return &debug.BuildInfo{Main: debug.Module{Version: v}} }
	for _, tc := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"release tag", build("v0.1.0"), "v0.1.0"},
		{"modified checkout", build("v0.1.0+dirty"), "v0.1.0+dirty"},
		{"no version control", build("(devel)"), "dev"},
		{"empty version", build(""), "dev"},
		{"no build info", nil, "dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildVersion(tc.info); got != tc.want {
				t.Fatalf("buildVersion() = %q, want %q", got, tc.want)
			}
		})
	}
}
