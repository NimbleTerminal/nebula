// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package nodegraph

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

const hnBriefYAML = `version: 1
name: hn-frontpage
nodes:
  hn:
    type: source/http@1
    capabilities: [net:hacker-news.firebaseio.com]
    params: { url: "https://hacker-news.firebaseio.com/v0/topstories.json", poll: 60s }
    ui: { x: 40, y: 120 }
  typeset:
    type: wasm/neomantra.hn-typesetter@1
    params: { limit: 30 }
    ui: { x: 320, y: 120 }
  view:
    type: surface/nthtml@1
    ui: { x: 600, y: 120 }
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
`

func TestYAMLJSONRoundTripAndDeterminism(t *testing.T) {
	specA, err := ParseYAML([]byte(hnBriefYAML))
	if err != nil {
		t.Fatalf("ParseYAML(hnBriefYAML): %v", err)
	}

	yamlA, err := MarshalYAML(specA)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	jsonA, err := MarshalJSON(specA)
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}

	// Construct an equivalent spec with reversed edge order and unsorted slices/maps.
	specB := &Spec{
		Version: 1,
		Name:    "hn-frontpage",
		Nodes: map[string]NodeSpec{
			"view": {
				Type: MustParseTypeID("surface/nthtml@1"),
				UI:   &NodeUI{X: 600, Y: 120},
			},
			"typeset": {
				Type:   MustParseTypeID("wasm/neomantra.hn-typesetter@1"),
				Params: map[string]any{"limit": 30},
				UI:     &NodeUI{X: 320, Y: 120},
			},
			"hn": {
				Type: MustParseTypeID("source/http@1"),
				Capabilities: []Capability{
					MustParseCapability("net:hacker-news.firebaseio.com"),
					MustParseCapability("net:hacker-news.firebaseio.com"), // duplicate compacted
				},
				Params: map[string]any{
					"poll": "60s",
					"url":  "https://hacker-news.firebaseio.com/v0/topstories.json",
				},
				UI: &NodeUI{X: 40, Y: 120},
			},
		},
		Edges: []EdgeSpec{
			{From: MustParsePortRef("typeset.document"), To: MustParsePortRef("view.document")},
			{From: MustParsePortRef("hn.body"), To: MustParsePortRef("typeset.json")},
		},
	}

	yamlB, err := MarshalYAML(specB)
	if err != nil {
		t.Fatalf("MarshalYAML(specB): %v", err)
	}
	jsonB, err := MarshalJSON(specB)
	if err != nil {
		t.Fatalf("MarshalJSON(specB): %v", err)
	}

	if !bytes.Equal(yamlA, yamlB) {
		t.Fatalf("non-deterministic YAML output:\n--- A ---\n%s\n--- B ---\n%s", yamlA, yamlB)
	}
	if !bytes.Equal(jsonA, jsonB) {
		t.Fatalf("non-deterministic JSON output:\n--- A ---\n%s\n--- B ---\n%s", jsonA, jsonB)
	}

	fromJSON, err := ParseJSON(jsonA)
	if err != nil {
		t.Fatalf("ParseJSON: %v", err)
	}
	if d := Diff(specA, fromJSON); !d.IsEmpty() {
		t.Fatalf("YAML -> JSON -> Spec round-trip diff not empty: %+v", d)
	}
}

func TestMinimalDiffOnEdgeAddition(t *testing.T) {
	before, err := ParseYAML([]byte(hnBriefYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	after, err := ApplyEdits(
		before,
		AddNode("audit", NodeSpec{
			Type: MustParseTypeID("surface/log@1"),
			UI:   &NodeUI{X: 600, Y: 260},
		}),
		Connect(MustParsePortRef("typeset.document"), MustParsePortRef("audit.in"), ""),
	)
	if err != nil {
		t.Fatalf("ApplyEdits: %v", err)
	}
	beforeYAML, err := MarshalYAML(before)
	if err != nil {
		t.Fatalf("MarshalYAML(before): %v", err)
	}
	afterYAML, err := MarshalYAML(after)
	if err != nil {
		t.Fatalf("MarshalYAML(after): %v", err)
	}

	// Every line of beforeYAML must still appear in order inside afterYAML:
	// adding a node and an edge never reshuffles unrelated nodes or edges.
	beforeLines := strings.Split(strings.TrimSpace(string(beforeYAML)), "\n")
	afterLines := strings.Split(strings.TrimSpace(string(afterYAML)), "\n")
	pos := 0
	for _, wantLine := range beforeLines {
		found := false
		for pos < len(afterLines) {
			if afterLines[pos] == wantLine {
				found = true
				pos++
				break
			}
			pos++
		}
		if !found {
			t.Fatalf("line %q from original YAML was reshuffled or lost:\n--- before ---\n%s\n--- after ---\n%s",
				wantLine, beforeYAML, afterYAML)
		}
	}
}

func TestStrictDecodeRejections(t *testing.T) {
	cases := []struct {
		name string
		in   string
		json bool
		want error
	}{
		{
			name: "unknown yaml field",
			in:   "version: 1\nname: bad\nscript: 'while(true){}'\nnodes: {}\nedges: []\n",
			want: ErrInvalidSpec,
		},
		{
			name: "yaml alias forbidden",
			in:   "version: 1\nname: bad\nnodes:\n  a: &anchor\n    type: source/timer@1\n  b: *anchor\nedges: []\n",
			want: ErrInvalidSpec,
		},
		{
			name: "multiple yaml docs",
			in:   "version: 1\nname: one\nnodes: {}\nedges: []\n---\nversion: 1\nname: two\nnodes: {}\nedges: []\n",
			want: ErrInvalidSpec,
		},
		{
			name: "unsupported version",
			in:   `{"version":2,"name":"future","nodes":{},"edges":[]}`,
			json: true,
			want: ErrUnsupportedVersion,
		},
		{
			name: "duplicate json key",
			in:   `{"version":1,"name":"dup","name":"dup2","nodes":{},"edges":[]}`,
			json: true,
			want: ErrInvalidSpec,
		},
		{
			name: "unknown json field",
			in:   `{"version":1,"name":"extra","if":"x > 1","nodes":{},"edges":[]}`,
			json: true,
			want: ErrInvalidSpec,
		},
		{
			name: "trailing json token",
			in:   `{"version":1,"name":"trail","nodes":{},"edges":[]} {}`,
			json: true,
			want: ErrInvalidSpec,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.json {
				_, err = ParseJSON([]byte(tc.in))
			} else {
				_, err = ParseYAML([]byte(tc.in))
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("got err = %v, want %v", err, tc.want)
			}
		})
	}

	if _, err := ParseYAMLWithLimits([]byte(hnBriefYAML), ParseLimits{MaxBytes: 32}); !errors.Is(err, ErrSpecTooLarge) {
		t.Fatalf("expected ErrSpecTooLarge, got %v", err)
	}
}
