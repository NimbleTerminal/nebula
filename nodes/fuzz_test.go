// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"testing"
	"unicode/utf8"

	"nimbleterminal.dev/nebula"
)

func FuzzHNTypesetter(f *testing.F) {
	f.Add([]byte(`[43910101, 43910042, 43909918]`))
	f.Add([]byte(`[{"id":1,"title":"Hello <world>","url":"https://example.com","by":"pg","score":42,"descendants":3}]`))
	f.Add([]byte(`{"hits":[{"objectID":"99","title":"WASM","url":"javascript:bad()","author":"bob","points":10,"num_comments":1}]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`[]`))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 || !utf8.Valid(data) || !json.Valid(data) {
			return
		}
		stories, err := parseHNPayload(data, 15)
		if err != nil {
			return
		}
		markup := renderHNHTML("Fuzz HN", stories)
		doc, err := nebula.NewDocument("Fuzz HN", markup)
		if err != nil {
			t.Fatalf("NewDocument failed on rendered HTML: %v", err)
		}
		if _, err := doc.Parse(context.Background()); err != nil {
			t.Fatalf("nthtml Document.Parse failed on rendered HTML: %v", err)
		}
	})
}
