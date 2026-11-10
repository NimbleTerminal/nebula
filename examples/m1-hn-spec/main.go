// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m1-hn-spec is the Milestone 1 runnable example demonstrating:
//   - Parsing the Hacker News frontpage spec (hn-frontpage.yaml)
//   - Validating node types, port compatibility/coercion, required inlets,
//     cycle rules, and URL-scoped capability declarations against a Registry
//   - Applying headless edits (UI-only move vs. inserting a filter node)
//   - Computing structural diffs and emitting diff-stable canonical YAML
package main

import (
	_ "embed"
	"fmt"
	"io"
	"os"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

//go:embed hn-frontpage.yaml
var hnSpecYAML []byte

func main() {
	if err := runExample(os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m1-hn-spec: %v\n", err)
		os.Exit(1)
	}
}

func buildRegistryAndBackend() (*nodegraph.Registry, *nodegraph.BackendProfile) {
	reg := nodegraph.NewRegistry()

	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("source/http@1"),
		Description: "Polls an HTTP(S) endpoint using host-granted net:<host> capability.",
		Outlets: []nodegraph.PortDef{
			{Name: "body", Type: nodegraph.TypeBytes, Description: "HTTP response payload."},
			{Name: "status", Type: nodegraph.TypeNumber, Description: "HTTP status code."},
		},
		Params: []nodegraph.ParamDef{
			{Name: "url", Type: nodegraph.ParamString, Required: true},
			{Name: "poll", Type: nodegraph.ParamDuration, Default: "60s"},
		},
		Capabilities: []nodegraph.CapabilityRule{
			{Kind: "net", RequireScope: true, HostFromURLParam: "url"},
		},
		Backends: []string{"nebula"},
	})

	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("transform/filter@1"),
		Description: "Filters JSON arrays or objects by keyword substring.",
		Inlets: []nodegraph.PortDef{
			{Name: "in", Type: nodegraph.TypeJSON, Required: true},
		},
		Outlets: []nodegraph.PortDef{
			{Name: "out", Type: nodegraph.TypeJSON},
		},
		Params: []nodegraph.ParamDef{
			{Name: "keyword", Type: nodegraph.ParamString, Required: true},
		},
		Backends: []string{"nebula"},
	})

	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("wasm/neomantra.hn-typesetter@1"),
		Description: "Typesets Hacker News stories JSON into an NT HTML document.",
		Inlets: []nodegraph.PortDef{
			{Name: "json", Type: nodegraph.TypeJSON, Required: true},
		},
		Outlets: []nodegraph.PortDef{
			{Name: "document", Type: nodegraph.TypeDocument},
		},
		Params: []nodegraph.ParamDef{
			{Name: "limit", Type: nodegraph.ParamInt, Default: 30, Min: nodegraph.FloatBound(1), Max: nodegraph.FloatBound(500)},
		},
		Backends: []string{"nebula"},
	})

	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("surface/nthtml@1"),
		Description: "Renders a typeset document on the NT HTML terminal/browser surface.",
		Inlets: []nodegraph.PortDef{
			{Name: "document", Type: nodegraph.TypeDocument, Required: true},
		},
		Backends: []string{"nebula"},
	})

	backend := &nodegraph.BackendProfile{
		Name:            "nebula",
		EdgeKinds:       []string{"signal", "frame", "event"},
		DefaultEdgeKind: "signal",
		AllowCycles:     false,
		Namespaces: []string{
			nodegraph.NamespaceSource,
			nodegraph.NamespaceTransform,
			nodegraph.NamespaceSurface,
			nodegraph.NamespaceWASM,
			nodegraph.NamespaceGPU,
		},
		Capabilities: []string{"net", "fs", "gpu", "storage", "tty"},
	}
	return reg, backend
}

func runExample(w io.Writer) error {
	reg, backend := buildRegistryAndBackend()

	spec, err := nodegraph.ParseYAML(hnSpecYAML)
	if err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}

	report, err := nodegraph.Validate(spec, reg, nodegraph.ValidateOptions{Backend: backend})
	if err != nil {
		return fmt.Errorf("validate spec: %w", err)
	}

	fmt.Fprintf(w, "=== Validated Graph %q (version %d) ===\n", spec.Name, spec.Version)
	fmt.Fprintf(w, "Topological order: %v\n", report.TopologicalOrder)
	for _, er := range report.Edges {
		coercion := string(er.Coercion)
		if coercion == "" {
			coercion = "exact"
		}
		fmt.Fprintf(w, "  edge %s (%s) -> %s (%s) [kind=%s coercion=%s]\n",
			er.Edge.From, er.OutletType, er.Edge.To, er.InletType, er.EffectiveKind, coercion)
	}

	// Headless UI-only edit: move view node without triggering runtime changes.
	moved, err := nodegraph.ApplyEdits(spec, nodegraph.MoveNode("view", 680, 120))
	if err != nil {
		return err
	}
	uiDiff := nodegraph.Diff(spec, moved)
	fmt.Fprintf(w, "\nUI drag diff -> empty=%v runtime_changes=%v\n", uiDiff.IsEmpty(), uiDiff.HasRuntimeChanges())

	// Headless topology edit: splice transform/filter@1 between hn and typeset.
	rewired, err := nodegraph.ApplyEdits(
		moved,
		nodegraph.AddNode("filter", nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("transform/filter@1"),
			Params: map[string]any{"keyword": "WebAssembly"},
			UI:     &nodegraph.NodeUI{X: 180, Y: 120},
		}),
		nodegraph.Disconnect(nodegraph.MustParsePortRef("hn.body"), nodegraph.MustParsePortRef("typeset.json"), ""),
		nodegraph.Connect(nodegraph.MustParsePortRef("hn.body"), nodegraph.MustParsePortRef("filter.in"), ""),
		nodegraph.Connect(nodegraph.MustParsePortRef("filter.out"), nodegraph.MustParsePortRef("typeset.json"), ""),
	)
	if err != nil {
		return err
	}
	if _, err := nodegraph.Validate(rewired, reg, nodegraph.ValidateOptions{Backend: backend}); err != nil {
		return fmt.Errorf("validate rewired spec: %w", err)
	}
	rtDiff := nodegraph.Diff(moved, rewired)
	fmt.Fprintf(w, "Rewire diff  -> added_nodes=%v added_edges=%d removed_edges=%d runtime_changes=%v\n",
		rtDiff.AddedNodes, len(rtDiff.AddedEdges), len(rtDiff.RemovedEdges), rtDiff.HasRuntimeChanges())

	canonYAML, err := nodegraph.MarshalYAML(rewired)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "\n=== Canonical Rewired YAML ===\n%s", canonYAML)
	return nil
}
