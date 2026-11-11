// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// FilterTransformID is the node type identifier for the JSON collection keyword filter.
var FilterTransformID = nodegraph.MustParseTypeID("transform/filter@1")

var defaultEnvelopeArrayFields = []string{"stories", "hits", "items"}

// FilterTransformDescriptor returns the NodeDescriptor for transform/filter@1.
//
// Leftmost inlet "in" is hot (triggers filtering), while second inlet "keyword"
// is cold (updates the active substring filter without firing until "in" arrives).
func FilterTransformDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          FilterTransformID,
			Description: "Filters JSON arrays or story/hit envelopes by substring match.",
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeJSON, Required: true, Description: "JSON array or object envelope to filter (hot)."},
				{Name: "keyword", Type: nodegraph.TypeString, Description: "Dynamic substring filter override (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "out", Type: nodegraph.TypeJSON, Description: "Filtered JSON array or envelope."},
				{Name: "count", Type: nodegraph.TypeNumber, Description: "Number of items kept after filtering."},
				{Name: "total", Type: nodegraph.TypeNumber, Description: "Total items inspected before filtering."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "keyword",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Substring to match (empty matches all items unless invert is true).",
				},
				{
					Name:        "field",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional dot-separated element field path (e.g. title); empty inspects all scalar values.",
				},
				{
					Name:        "array_field",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional envelope array key; empty auto-detects stories, hits, or items.",
				},
				{
					Name:        "case_sensitive",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Match case-sensitively instead of case-insensitively.",
				},
				{
					Name:        "invert",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Keep non-matching items instead of matching items.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		Factory: newFilterTransformNode,
	}
}

type filterTransformNode struct {
	defaultKeyword string
	fieldSegments  []string
	arrayField     string
	caseSensitive  bool
	invert         bool
}

func newFilterTransformNode(init nebula.NodeInit) (nebula.Node, error) {
	field := strings.TrimSpace(init.Params.String("field", ""))
	var segments []string
	if field != "" {
		segments = strings.Split(field, ".")
		for _, seg := range segments {
			if seg == "" {
				return nil, fmt.Errorf("%w: invalid empty segment in field path %q", nodegraph.ErrInvalidParam, field)
			}
		}
	}
	return &filterTransformNode{
		defaultKeyword: init.Params.String("keyword", ""),
		fieldSegments:  segments,
		arrayField:     strings.TrimSpace(init.Params.String("array_field", "")),
		caseSensitive:  init.Params.Bool("case_sensitive", false),
		invert:         init.Params.Bool("invert", false),
	}, nil
}

func (n *filterTransformNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if inlet != "in" {
		return nil
	}
	rawJSON, ok := val.JSON()
	if !ok {
		return fmt.Errorf("%w: expected json value on inlet %q", nebula.ErrInvalidValue, inlet)
	}

	keyword := n.defaultKeyword
	if coldVal, hasCold := state.Get("keyword"); hasCold {
		if s, ok := coldVal.StringVal(); ok {
			keyword = s
		}
	}

	filteredBytes, keptCount, totalCount, err := n.filterPayload(ctx, rawJSON, keyword)
	if err != nil {
		return err
	}

	outVal, err := nebula.JSONValue(filteredBytes)
	if err != nil {
		return err
	}
	totalVal, err := nebula.NumberValue(float64(totalCount))
	if err != nil {
		return err
	}
	countVal, err := nebula.NumberValue(float64(keptCount))
	if err != nil {
		return err
	}

	if err := out.Emit(ctx, "total", totalVal); err != nil {
		return err
	}
	if err := out.Emit(ctx, "count", countVal); err != nil {
		return err
	}
	return out.Emit(ctx, "out", outVal)
}

func (n *filterTransformNode) Close() error { return nil }

func (n *filterTransformNode) filterPayload(ctx context.Context, raw []byte, keyword string) ([]byte, int, int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, 0, 0, fmt.Errorf("%w: filter: empty JSON payload", nebula.ErrInvalidValue)
	}

	switch trimmed[0] {
	case '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(trimmed, &elems); err != nil {
			return nil, 0, 0, fmt.Errorf("%w: filter: invalid JSON array: %v", nebula.ErrInvalidValue, err)
		}
		kept, err := n.filterRawElements(ctx, elems, keyword)
		if err != nil {
			return nil, 0, 0, err
		}
		encoded, err := marshalRawArray(kept)
		if err != nil {
			return nil, 0, 0, err
		}
		return encoded, len(kept), len(elems), nil

	case '{':
		var env map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, 0, 0, fmt.Errorf("%w: filter: invalid JSON object: %v", nebula.ErrInvalidValue, err)
		}
		targetKey, err := resolveEnvelopeArrayKey(env, n.arrayField)
		if err != nil {
			return nil, 0, 0, err
		}

		var elems []json.RawMessage
		if err := json.Unmarshal(env[targetKey], &elems); err != nil {
			return nil, 0, 0, fmt.Errorf("%w: filter: field %q is not a JSON array: %v", nebula.ErrInvalidValue, targetKey, err)
		}
		kept, err := n.filterRawElements(ctx, elems, keyword)
		if err != nil {
			return nil, 0, 0, err
		}
		encodedArr, err := marshalRawArray(kept)
		if err != nil {
			return nil, 0, 0, err
		}
		env[targetKey] = json.RawMessage(encodedArr)

		encodedObj, err := marshalDeterministicObject(env)
		if err != nil {
			return nil, 0, 0, err
		}
		return encodedObj, len(kept), len(elems), nil

	default:
		return nil, 0, 0, fmt.Errorf("%w: filter: expected JSON array or object envelope", nebula.ErrInvalidValue)
	}
}

func resolveEnvelopeArrayKey(env map[string]json.RawMessage, explicit string) (string, error) {
	if explicit != "" {
		if _, ok := env[explicit]; !ok {
			return "", fmt.Errorf("%w: filter: object missing array_field %q", nebula.ErrInvalidValue, explicit)
		}
		return explicit, nil
	}
	for _, candidate := range defaultEnvelopeArrayFields {
		if _, ok := env[candidate]; ok {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: filter: object has none of default array fields %v", nebula.ErrInvalidValue, defaultEnvelopeArrayFields)
}

func (n *filterTransformNode) filterRawElements(
	ctx context.Context,
	elems []json.RawMessage,
	keyword string,
) ([]json.RawMessage, error) {
	needle := keyword
	if !n.caseSensitive {
		needle = strings.ToLower(keyword)
	}

	kept := make([]json.RawMessage, 0, len(elems))
	for i, rawElem := range elems {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}

		matched := true
		if needle != "" {
			dec := json.NewDecoder(bytes.NewReader(rawElem))
			dec.UseNumber()
			var decoded any
			if err := dec.Decode(&decoded); err != nil {
				return nil, fmt.Errorf("%w: filter: decode element %d: %v", nebula.ErrInvalidValue, i, err)
			}
			if len(n.fieldSegments) > 0 {
				matched = matchAtFieldPath(decoded, n.fieldSegments, needle, n.caseSensitive)
			} else {
				matched = matchDecodedValue(decoded, needle, n.caseSensitive)
			}
		}
		if n.invert {
			matched = !matched
		}
		if matched {
			kept = append(kept, rawElem)
		}
	}
	return kept, nil
}

func matchAtFieldPath(val any, segments []string, needle string, caseSensitive bool) bool {
	if len(segments) == 0 {
		return matchDecodedValue(val, needle, caseSensitive)
	}
	switch v := val.(type) {
	case map[string]any:
		next, ok := v[segments[0]]
		if !ok {
			return false
		}
		return matchAtFieldPath(next, segments[1:], needle, caseSensitive)
	case []any:
		for _, item := range v {
			if matchAtFieldPath(item, segments, needle, caseSensitive) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func matchDecodedValue(val any, needle string, caseSensitive bool) bool {
	switch v := val.(type) {
	case string:
		return containsKeyword(v, needle, caseSensitive)
	case json.Number:
		return containsKeyword(v.String(), needle, caseSensitive)
	case bool:
		return containsKeyword(strconv.FormatBool(v), needle, caseSensitive)
	case []any:
		for _, item := range v {
			if matchDecodedValue(item, needle, caseSensitive) {
				return true
			}
		}
		return false
	case map[string]any:
		for _, item := range v {
			if matchDecodedValue(item, needle, caseSensitive) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func containsKeyword(haystack, needle string, caseSensitive bool) bool {
	if caseSensitive {
		return strings.Contains(haystack, needle)
	}
	return strings.Contains(strings.ToLower(haystack), needle)
}

func marshalRawArray(elems []json.RawMessage) ([]byte, error) {
	if elems == nil {
		elems = []json.RawMessage{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(elems); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func marshalDeterministicObject(env map[string]json.RawMessage) ([]byte, error) {
	keys := slices.Sorted(maps.Keys(env))
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		var keyBuf bytes.Buffer
		enc := json.NewEncoder(&keyBuf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(k); err != nil {
			return nil, err
		}
		buf.Write(bytes.TrimSuffix(keyBuf.Bytes(), []byte("\n")))
		buf.WriteByte(':')

		var valBuf bytes.Buffer
		if err := json.Compact(&valBuf, env[k]); err != nil {
			return nil, err
		}
		buf.Write(valBuf.Bytes())
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}
