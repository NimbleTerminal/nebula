// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package nodegraph

import (
	"errors"
	"slices"
	"testing"
)

func TestHeadlessEditsAndStructuralDiff(t *testing.T) {
	base, err := ParseYAML([]byte(hnBriefYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	// 1. UI-only edits (move, label, group) must report HasRuntimeChanges() == false.
	uiEdited, err := ApplyEdits(
		base,
		MoveNode("hn", 80, 160),
		SetNodeLabel("hn", "Hacker News Top Stories"),
		PutGroup("ingest", GroupSpec{
			Label: "Ingest & Typeset",
			Nodes: []string{"typeset", "hn"},
			UI:    &GroupUI{X: 20, Y: 80, Width: 420, Height: 180},
		}),
	)
	if err != nil {
		t.Fatalf("ApplyEdits(UI): %v", err)
	}

	uiDiff := Diff(base, uiEdited)
	if uiDiff.IsEmpty() {
		t.Fatal("expected non-empty SpecDiff for UI edits")
	}
	if uiDiff.HasRuntimeChanges() {
		t.Fatalf("UI-only edits must not flag HasRuntimeChanges(): %+v", uiDiff)
	}
	if !uiDiff.GroupsChanged || len(uiDiff.ModifiedNodes) != 1 || uiDiff.ModifiedNodes[0].ID != "hn" || !uiDiff.ModifiedNodes[0].UIChanged {
		t.Fatalf("unexpected UI diff: %+v", uiDiff)
	}

	// 2. Runtime-affecting edits (param change, node removal) flag HasRuntimeChanges() == true.
	rtEdited, err := ApplyEdits(
		uiEdited,
		SetParam("typeset", "limit", 15),
		RemoveNode("view"),
	)
	if err != nil {
		t.Fatalf("ApplyEdits(runtime): %v", err)
	}
	rtDiff := Diff(uiEdited, rtEdited)
	if !rtDiff.HasRuntimeChanges() {
		t.Fatalf("expected HasRuntimeChanges() == true, got %+v", rtDiff)
	}
	if !slices.Equal(rtDiff.RemovedNodes, []string{"view"}) {
		t.Fatalf("RemovedNodes = %v, want [view]", rtDiff.RemovedNodes)
	}
	if len(rtDiff.RemovedEdges) != 1 || rtDiff.RemovedEdges[0].To.Node != "view" {
		t.Fatalf("expected cascade edge removal for view, got %+v", rtDiff.RemovedEdges)
	}
	if len(rtDiff.ModifiedNodes) != 1 || !slices.Equal(rtDiff.ModifiedNodes[0].ChangedParams, []string{"limit"}) {
		t.Fatalf("expected modified param [limit], got %+v", rtDiff.ModifiedNodes)
	}

	// 3. Failed transactional edit leaves input spec untouched.
	origTypesetLimit := base.Nodes["typeset"].Params["limit"]
	_, err = ApplyEdits(
		base,
		SetParam("typeset", "limit", 99),
		MoveNode("does-not-exist", 10, 10),
	)
	if !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("expected ErrUnknownNode, got %v", err)
	}
	if base.Nodes["typeset"].Params["limit"] != origTypesetLimit {
		t.Fatalf("ApplyEdits mutated input spec on failure")
	}
}
