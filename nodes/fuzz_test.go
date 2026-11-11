// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"unicode/utf8"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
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

func FuzzFilterTransform(f *testing.F) {
	f.Add([]byte(`[{"id":1,"title":"Go and WASM","by":"alice"},{"id":2,"title":"Rust GPU","by":"bob"}]`), "go", "title", false, false)
	f.Add([]byte(`{"hits":[{"title":"NimbleTerminal","tags":["tui","go"]}],"nbHits":1}`), "tui", "tags", false, false)
	f.Add([]byte(`[43910101, 43910042, 43909918]`), "101", "", true, true)
	f.Add([]byte(`[]`), "", "", false, false)
	f.Add([]byte(`{"stories":[]}`), "x", "meta.topic", true, false)

	f.Fuzz(func(t *testing.T, data []byte, keyword, field string, caseSensitive, invert bool) {
		if len(data) > 64<<10 || len(keyword) > 256 || len(field) > 128 {
			return
		}
		if !utf8.Valid(data) || !utf8.ValidString(keyword) || !utf8.ValidString(field) || !json.Valid(data) {
			return
		}

		nodeAny, err := newFilterTransformNode(nebula.NodeInit{
			ID:   "fuzz-filter",
			Type: FilterTransformID,
			Params: nebula.NewParams(map[string]any{
				"keyword":        keyword,
				"field":          field,
				"case_sensitive": caseSensitive,
				"invert":         invert,
			}),
		})
		if err != nil {
			return
		}
		fn := nodeAny.(*filterTransformNode)

		out1, kept1, total1, err1 := fn.filterPayload(context.Background(), data, keyword)
		if err1 != nil {
			return
		}
		if !utf8.Valid(out1) || !json.Valid(out1) {
			t.Fatalf("filterPayload produced invalid UTF-8 JSON: %q", out1)
		}
		if kept1 < 0 || total1 < 0 || kept1 > total1 {
			t.Fatalf("invalid filter counts kept=%d total=%d", kept1, total1)
		}

		// Verify byte-for-byte determinism across repeated evaluations.
		out2, kept2, total2, err2 := fn.filterPayload(context.Background(), data, keyword)
		if err2 != nil {
			t.Fatalf("second filterPayload failed: %v", err2)
		}
		if kept1 != kept2 || total1 != total2 || !bytes.Equal(out1, out2) {
			t.Fatalf("non-deterministic output:\n1: %s\n2: %s", out1, out2)
		}
		_ = nodegraph.TypeJSON
	})
}
