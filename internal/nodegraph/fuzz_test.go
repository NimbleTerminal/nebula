// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package nodegraph

import (
	"bytes"
	"testing"
)

func FuzzParseYAML(f *testing.F) {
	f.Add([]byte(hnBriefYAML))
	f.Add([]byte("version: 1\nname: minimal\nnodes: {}\nedges: []\n"))
	f.Add([]byte("version: 1\nname: sub\ninlets:\n  - name: x\n    type: frame<rgba8>\n    target: a.in\nnodes:\n  a:\n    type: surface/image@1\nedges: []\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		spec, err := ParseYAMLWithLimits(data, ParseLimits{
			MaxBytes:  64 << 10,
			MaxNodes:  128,
			MaxEdges:  256,
			MaxGroups: 32,
			MaxDepth:  16,
		})
		if err != nil {
			return
		}
		yaml1, err := MarshalYAML(spec)
		if err != nil {
			t.Fatalf("MarshalYAML failed after successful ParseYAML: %v", err)
		}
		spec2, err := ParseYAML(yaml1)
		if err != nil {
			t.Fatalf("ParseYAML failed on canonical output: %v\n%s", err, yaml1)
		}
		yaml2, err := MarshalYAML(spec2)
		if err != nil {
			t.Fatalf("second MarshalYAML failed: %v", err)
		}
		if !bytes.Equal(yaml1, yaml2) {
			t.Fatalf("MarshalYAML not idempotent:\n--- 1 ---\n%s\n--- 2 ---\n%s", yaml1, yaml2)
		}
		if d := Diff(spec, spec2); !d.IsEmpty() {
			t.Fatalf("YAML round-trip structural diff not empty: %+v", d)
		}
	})
}

func FuzzParseJSON(f *testing.F) {
	spec, err := ParseYAML([]byte(hnBriefYAML))
	if err != nil {
		f.Fatalf("seed ParseYAML: %v", err)
	}
	seedJSON, err := MarshalJSON(spec)
	if err != nil {
		f.Fatalf("seed MarshalJSON: %v", err)
	}
	f.Add(seedJSON)
	f.Add([]byte(`{"version":1,"name":"empty","nodes":{},"edges":[]}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		parsed, err := ParseJSONWithLimits(data, ParseLimits{
			MaxBytes:  64 << 10,
			MaxNodes:  128,
			MaxEdges:  256,
			MaxGroups: 32,
			MaxDepth:  16,
		})
		if err != nil {
			return
		}
		json1, err := MarshalJSON(parsed)
		if err != nil {
			t.Fatalf("MarshalJSON failed after successful ParseJSON: %v", err)
		}
		parsed2, err := ParseJSON(json1)
		if err != nil {
			t.Fatalf("ParseJSON failed on canonical output: %v\n%s", err, json1)
		}
		json2, err := MarshalJSON(parsed2)
		if err != nil {
			t.Fatalf("second MarshalJSON failed: %v", err)
		}
		if !bytes.Equal(json1, json2) {
			t.Fatalf("MarshalJSON not idempotent:\n--- 1 ---\n%s\n--- 2 ---\n%s", json1, json2)
		}
		if d := Diff(parsed, parsed2); !d.IsEmpty() {
			t.Fatalf("JSON round-trip structural diff not empty: %+v", d)
		}
	})
}

func FuzzParseDataType(f *testing.F) {
	for _, s := range []string{"bytes", "document", "frame<rgba8>", "texture<rgba16f>", "any", "event<string>"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		dt, err := ParseDataType(s)
		if err != nil {
			return
		}
		if !dt.Valid() {
			t.Fatalf("ParseDataType(%q) returned invalid DataType %+v", s, dt)
		}
		if dt.String() != s {
			t.Fatalf("ParseDataType(%q).String() = %q", s, dt.String())
		}
	})
}

func FuzzParseTypeID(f *testing.F) {
	for _, s := range []string{"source/http@1", "wasm/neomantra.hn-typesetter@1", "graph/sub@2"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		tid, err := ParseTypeID(s)
		if err != nil {
			return
		}
		if !tid.Valid() {
			t.Fatalf("ParseTypeID(%q) returned invalid TypeID %+v", s, tid)
		}
		if tid.String() != s {
			t.Fatalf("ParseTypeID(%q).String() = %q", s, tid.String())
		}
	})
}
