// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package nodegraph

import (
	"errors"
	"fmt"
	"slices"
)

// Sentinel errors returned by headless editing operations.
var (
	ErrNodeExists   = errors.New("nodegraph: node already exists")
	ErrGroupExists  = errors.New("nodegraph: group already exists")
	ErrUnknownGroup = errors.New("nodegraph: unknown group")
	ErrUnknownEdge  = errors.New("nodegraph: edge not found")
)

// EditOp is an atomic, pure transformation on an in-memory Spec.
// Both the visual editor and headless LLM/MCP callers emit EditOps rather than
// mutating runtime state directly.
type EditOp interface {
	Apply(spec *Spec) error
}

// EditFunc adapts a function to EditOp.
type EditFunc func(spec *Spec) error

// Apply implements EditOp.
func (f EditFunc) Apply(spec *Spec) error {
	return f(spec)
}

// NewSpec constructs a clean, initialized Spec with Version = SpecVersion.
func NewSpec(name string) (*Spec, error) {
	if !IsValidID(name) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidID, name)
	}
	return &Spec{
		Version: SpecVersion,
		Name:    name,
		Nodes:   make(map[string]NodeSpec),
		Edges:   []EdgeSpec{},
	}, nil
}

// ApplyEdits applies ops transactionally to a clone of spec and returns the
// canonicalized result. If any EditOp fails, the original spec is untouched.
func ApplyEdits(spec *Spec, ops ...EditOp) (*Spec, error) {
	if spec == nil {
		return nil, fmt.Errorf("%w: nil spec", ErrInvalidSpec)
	}
	working := spec.Clone()
	if working.Nodes == nil {
		working.Nodes = make(map[string]NodeSpec)
	}
	for i, op := range ops {
		if op == nil {
			continue
		}
		if err := op.Apply(working); err != nil {
			return nil, fmt.Errorf("edit[%d]: %w", i, err)
		}
	}
	return working.Canonicalize(), nil
}

// AddNode inserts a new node into the graph, failing if id already exists.
func AddNode(id string, node NodeSpec) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		if !IsValidID(id) {
			return fmt.Errorf("%w: %q", ErrInvalidID, id)
		}
		if !node.Type.Valid() {
			return fmt.Errorf("node %q: %w: %q", id, ErrInvalidTypeID, node.Type)
		}
		if _, exists := spec.Nodes[id]; exists {
			return fmt.Errorf("%w: %q", ErrNodeExists, id)
		}
		for _, c := range node.Capabilities {
			if !c.Valid() {
				return fmt.Errorf("node %q: %w: %q", id, ErrInvalidCapability, c)
			}
		}
		normParams, err := normalizeNodeParams(node.Params, DefaultMaxDepth)
		if err != nil {
			return fmt.Errorf("node %q: %w", id, err)
		}
		if node.UI != nil {
			if err := checkFiniteUI(node.UI.X, node.UI.Y); err != nil {
				return fmt.Errorf("node %q: %w", id, err)
			}
		}
		if spec.Nodes == nil {
			spec.Nodes = make(map[string]NodeSpec)
		}
		cp := cloneNodeSpec(node)
		cp.Params = normParams
		spec.Nodes[id] = cp
		return nil
	})
}

// RemoveNode deletes node id, detaches any incident edges, and removes id from
// any UI groups and exposed ports.
func RemoveNode(id string) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		if _, exists := spec.Nodes[id]; !exists {
			return fmt.Errorf("%w: %q", ErrUnknownNode, id)
		}
		delete(spec.Nodes, id)

		keptEdges := spec.Edges[:0]
		for _, e := range spec.Edges {
			if e.From.Node != id && e.To.Node != id {
				keptEdges = append(keptEdges, e)
			}
		}
		spec.Edges = keptEdges

		for gid, g := range spec.Groups {
			g.Nodes = slices.DeleteFunc(g.Nodes, func(member string) bool {
				return member == id
			})
			spec.Groups[gid] = g
		}
		spec.Inlets = slices.DeleteFunc(spec.Inlets, func(p ExposedPortSpec) bool {
			return p.Target.Node == id
		})
		spec.Outlets = slices.DeleteFunc(spec.Outlets, func(p ExposedPortSpec) bool {
			return p.Target.Node == id
		})
		return nil
	})
}

// SetParam sets or updates parameter key on node id.
func SetParam(nodeID, key string, value any) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		node, exists := spec.Nodes[nodeID]
		if !exists {
			return fmt.Errorf("%w: %q", ErrUnknownNode, nodeID)
		}
		if !IsValidID(key) {
			return fmt.Errorf("%w: param %q", ErrInvalidID, key)
		}
		nv, err := normalizeParamValue(value, 0, DefaultMaxDepth)
		if err != nil {
			return fmt.Errorf("node %q param %q: %w", nodeID, key, err)
		}
		if node.Params == nil {
			node.Params = make(map[string]any)
		}
		node.Params[key] = nv
		spec.Nodes[nodeID] = node
		return nil
	})
}

// DeleteParam removes parameter key from node id.
func DeleteParam(nodeID, key string) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		node, exists := spec.Nodes[nodeID]
		if !exists {
			return fmt.Errorf("%w: %q", ErrUnknownNode, nodeID)
		}
		delete(node.Params, key)
		if len(node.Params) == 0 {
			node.Params = nil
		}
		spec.Nodes[nodeID] = node
		return nil
	})
}

// SetCapabilities replaces the declared capability list on node id.
func SetCapabilities(nodeID string, caps ...Capability) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		node, exists := spec.Nodes[nodeID]
		if !exists {
			return fmt.Errorf("%w: %q", ErrUnknownNode, nodeID)
		}
		for _, c := range caps {
			if !c.Valid() {
				return fmt.Errorf("node %q: %w: %q", nodeID, ErrInvalidCapability, c)
			}
		}
		if len(caps) == 0 {
			node.Capabilities = nil
		} else {
			node.Capabilities = append([]Capability(nil), caps...)
		}
		spec.Nodes[nodeID] = node
		return nil
	})
}

// MoveNode updates the editor (x, y) coordinates on node id, preserving any
// existing UI label or collapsed state.
func MoveNode(nodeID string, x, y float64) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		node, exists := spec.Nodes[nodeID]
		if !exists {
			return fmt.Errorf("%w: %q", ErrUnknownNode, nodeID)
		}
		if err := checkFiniteUI(x, y); err != nil {
			return fmt.Errorf("node %q: %w", nodeID, err)
		}
		if node.UI == nil {
			node.UI = &NodeUI{X: x, Y: y}
		} else {
			uiCopy := *node.UI
			uiCopy.X = x
			uiCopy.Y = y
			node.UI = &uiCopy
		}
		spec.Nodes[nodeID] = node
		return nil
	})
}

// SetNodeLabel updates the editor UI display label on node id.
func SetNodeLabel(nodeID, label string) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		node, exists := spec.Nodes[nodeID]
		if !exists {
			return fmt.Errorf("%w: %q", ErrUnknownNode, nodeID)
		}
		if node.UI == nil {
			if label == "" {
				return nil
			}
			node.UI = &NodeUI{Label: label}
		} else {
			uiCopy := *node.UI
			uiCopy.Label = label
			node.UI = &uiCopy
		}
		spec.Nodes[nodeID] = node
		return nil
	})
}

// SetNodeCollapsed updates the editor UI collapsed state on node id.
func SetNodeCollapsed(nodeID string, collapsed bool) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		node, exists := spec.Nodes[nodeID]
		if !exists {
			return fmt.Errorf("%w: %q", ErrUnknownNode, nodeID)
		}
		if node.UI == nil {
			if !collapsed {
				return nil
			}
			node.UI = &NodeUI{Collapsed: true}
		} else {
			uiCopy := *node.UI
			uiCopy.Collapsed = collapsed
			node.UI = &uiCopy
		}
		spec.Nodes[nodeID] = node
		return nil
	})
}

// Connect adds an edge from outlet to inlet with optional delivery kind.
func Connect(from, to PortRef, kind string) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		if !from.Valid() {
			return fmt.Errorf("%w: %q", ErrInvalidPortRef, from)
		}
		if !to.Valid() {
			return fmt.Errorf("%w: %q", ErrInvalidPortRef, to)
		}
		if kind != "" && !isValidNamespace(kind) {
			return fmt.Errorf("%w: invalid edge kind %q", ErrInvalidSpec, kind)
		}
		if _, ok := spec.Nodes[from.Node]; !ok {
			return fmt.Errorf("%w: %q", ErrUnknownNode, from.Node)
		}
		if _, ok := spec.Nodes[to.Node]; !ok {
			return fmt.Errorf("%w: %q", ErrUnknownNode, to.Node)
		}
		candidate := EdgeSpec{From: from, To: to, Kind: kind}
		for _, existing := range spec.Edges {
			if existing == candidate {
				return fmt.Errorf("%w: %s -> %s", ErrDuplicateEdge, from, to)
			}
		}
		spec.Edges = append(spec.Edges, candidate)
		return nil
	})
}

// Disconnect removes an edge matching (from, to, kind). If kind is empty, it
// removes an edge with an empty kind, or if exactly one edge connects from -> to
// regardless of kind, removes that edge.
func Disconnect(from, to PortRef, kind string) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		exactIdx := -1
		var anyMatches []int
		for i, e := range spec.Edges {
			if e.From == from && e.To == to {
				anyMatches = append(anyMatches, i)
				if e.Kind == kind {
					exactIdx = i
					break
				}
			}
		}
		targetIdx := exactIdx
		if targetIdx < 0 && kind == "" && len(anyMatches) == 1 {
			targetIdx = anyMatches[0]
		}
		if targetIdx < 0 {
			return fmt.Errorf("%w: %s -> %s", ErrUnknownEdge, from, to)
		}
		spec.Edges = slices.Delete(spec.Edges, targetIdx, targetIdx+1)
		return nil
	})
}

// PutGroup creates or updates an editor UI group, verifying all member nodes exist.
func PutGroup(groupID string, group GroupSpec) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		if !IsValidID(groupID) {
			return fmt.Errorf("%w: %q", ErrInvalidID, groupID)
		}
		for _, member := range group.Nodes {
			if _, exists := spec.Nodes[member]; !exists {
				return fmt.Errorf("group %q: %w: %q", groupID, ErrUnknownNode, member)
			}
		}
		if group.UI != nil {
			if err := checkFiniteUI(group.UI.X, group.UI.Y); err != nil {
				return fmt.Errorf("group %q: %w", groupID, err)
			}
			if err := checkFiniteUI(group.UI.Width, group.UI.Height); err != nil {
				return fmt.Errorf("group %q: %w", groupID, err)
			}
			if group.UI.Width < 0 || group.UI.Height < 0 {
				return fmt.Errorf("%w: group %q negative dimensions", ErrInvalidSpec, groupID)
			}
		}
		if spec.Groups == nil {
			spec.Groups = make(map[string]GroupSpec)
		}
		cp := GroupSpec{
			Label:     group.Label,
			Nodes:     append([]string(nil), group.Nodes...),
			Collapsed: group.Collapsed,
		}
		if group.UI != nil {
			uiCopy := *group.UI
			cp.UI = &uiCopy
		}
		spec.Groups[groupID] = cp
		return nil
	})
}

// RemoveGroup deletes an editor UI group without removing its member nodes.
func RemoveGroup(groupID string) EditOp {
	return EditFunc(func(spec *Spec) error {
		if spec == nil {
			return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
		}
		if _, exists := spec.Groups[groupID]; !exists {
			return fmt.Errorf("%w: %q", ErrUnknownGroup, groupID)
		}
		delete(spec.Groups, groupID)
		if len(spec.Groups) == 0 {
			spec.Groups = nil
		}
		return nil
	})
}
