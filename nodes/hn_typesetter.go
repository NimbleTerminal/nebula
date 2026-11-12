// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"math"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/hntypeset"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// HNTypesetterID is the native Go Hacker News typesetter node type identifier.
var HNTypesetterID = nodegraph.MustParseTypeID("transform/hn-typesetter@1")

// HNTypesetterDescriptor returns the NodeDescriptor for transform/hn-typesetter@1.
//
// Following Max/MSP semantics, leftmost inlet "json" is hot (triggers typesetting)
// while second inlet "limit" is cold (updates story limit state for subsequent
// evaluations without re-triggering on its own).
func HNTypesetterDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: hnTypesetterTypeDef(HNTypesetterID, "Typesets Hacker News stories JSON into a constrained NT HTML document."),
		Factory: newHNTypesetterNode,
	}
}

func hnTypesetterTypeDef(id nodegraph.TypeID, description string) nodegraph.TypeDef {
	return nodegraph.TypeDef{
		ID:          id,
		Description: description,
		Inlets: []nodegraph.PortDef{
			{Name: "json", Type: nodegraph.TypeJSON, Required: true, Description: "Hacker News stories or top-story IDs JSON (hot)."},
			{Name: "limit", Type: nodegraph.TypeNumber, Description: "Dynamic story count override 1..500 (cold)."},
		},
		Outlets: []nodegraph.PortDef{
			{Name: "document", Type: nodegraph.TypeDocument, Description: "Typeset NT HTML document."},
			{Name: "count", Type: nodegraph.TypeNumber, Description: "Number of stories rendered."},
		},
		Params: []nodegraph.ParamDef{
			{
				Name:        "limit",
				Type:        nodegraph.ParamInt,
				Default:     30,
				Min:         nodegraph.FloatBound(1),
				Max:         nodegraph.FloatBound(500),
				Description: "Maximum stories to typeset.",
			},
			{
				Name:        "title",
				Type:        nodegraph.ParamString,
				Default:     hntypeset.DefaultTitle,
				Description: "Document banner heading.",
			},
		},
		Backends: []string{nebula.BackendName},
	}
}

type hnTypesetterNode struct {
	defaultLimit int
	title        string
}

func newHNTypesetterNode(init nebula.NodeInit) (nebula.Node, error) {
	limit := int(init.Params.Int("limit", 30))
	if limit < 1 || limit > 500 {
		return nil, fmt.Errorf("%w: limit %d outside 1..500", nodegraph.ErrInvalidParam, limit)
	}
	title := hntypeset.NormalizeTitle(init.Params.String("title", hntypeset.DefaultTitle))
	return &hnTypesetterNode{
		defaultLimit: limit,
		title:        title,
	}, nil
}

func (n *hnTypesetterNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if inlet != "json" {
		return nil
	}
	rawJSON, ok := val.JSON()
	if !ok {
		return fmt.Errorf("%w: expected json value on inlet %q", nebula.ErrInvalidValue, inlet)
	}

	limit := n.defaultLimit
	if coldVal, hasCold := state.Get("limit"); hasCold {
		if num, ok := coldVal.Number(); ok && !math.IsNaN(num) {
			clamped := int(math.Round(num))
			clamped = max(1, min(500, clamped))
			limit = clamped
		}
	}

	stories, err := parseHNPayload(rawJSON, limit)
	if err != nil {
		return err
	}

	markup := renderHNHTML(n.title, stories)
	doc, err := nebula.NewDocument(n.title, markup)
	if err != nil {
		return err
	}
	docVal, err := nebula.DocumentValue(doc)
	if err != nil {
		return err
	}
	countVal, err := nebula.NumberValue(float64(len(stories)))
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "count", countVal); err != nil {
		return err
	}
	return out.Emit(ctx, "document", docVal)
}

func (n *hnTypesetterNode) Close() error { return nil }

func parseHNPayload(raw []byte, limit int) ([]hntypeset.Story, error) {
	return hntypeset.ParsePayload(raw, limit)
}

func renderHNHTML(title string, stories []hntypeset.Story) []byte {
	return hntypeset.RenderHTML(title, stories)
}
