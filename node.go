// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// NodeConstructor instantiates a runtime Node for a validated graph node.
type NodeConstructor func(init NodeInit) (Node, error)

// NodeDescriptor binds an ntnodegraph TypeDef to Nebula's push-based execution
// semantics (hot/cold inlets, frame-bound scheduling, and Go constructor).
type NodeDescriptor struct {
	// TypeDef is the pure, backend-neutral ntnodegraph type schema.
	TypeDef nodegraph.TypeDef

	// InletHot optionally overrides Max/MSP's default inlet rule ("leftmost
	// inlet is hot, remaining inlets are cold"). Unlisted inlets use the default.
	InletHot map[string]bool

	// FrameBound marks surface and GPU nodes whose evaluation is coalesced to
	// the Engine's frame clock rather than firing immediately per message.
	FrameBound bool

	// Factory constructs a fresh Node instance per graph node.
	Factory NodeConstructor
}

// IsInletHot reports whether arrival on inlet triggers node computation (hot)
// or merely updates stored inlet state (cold).
//
// Following Max/MSP and the Nebula specification, the leftmost declared inlet
// (TypeDef.Inlets[0]) is hot by default and all other inlets are cold unless
// explicitly overridden in InletHot.
func (d NodeDescriptor) IsInletHot(inlet string) bool {
	if hot, explicit := d.InletHot[inlet]; explicit {
		return hot
	}
	return len(d.TypeDef.Inlets) > 0 && d.TypeDef.Inlets[0].Name == inlet
}

// Catalog stores registered NodeDescriptors and exposes a synchronized
// nodegraph.Registry view for static validation and schema inspection.
type Catalog struct {
	mu    sync.RWMutex
	descs map[nodegraph.TypeID]NodeDescriptor
	reg   *nodegraph.Registry
}

// NewCatalog creates an empty Nebula node Catalog.
func NewCatalog() *Catalog {
	return &Catalog{
		descs: make(map[nodegraph.TypeID]NodeDescriptor),
		reg:   nodegraph.NewRegistry(),
	}
}

// Register validates and inserts desc into the Catalog.
func (c *Catalog) Register(desc NodeDescriptor) error {
	if desc.Factory == nil {
		return fmt.Errorf("%w: nil Factory for %q", nodegraph.ErrInvalidTypeDef, desc.TypeDef.ID)
	}
	for inletName := range desc.InletHot {
		found := false
		for _, p := range desc.TypeDef.Inlets {
			if p.Name == inletName {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: %s InletHot references undeclared inlet %q",
				nodegraph.ErrInvalidTypeDef, desc.TypeDef.ID, inletName)
		}
	}
	if len(desc.TypeDef.Backends) == 0 {
		desc.TypeDef.Backends = []string{BackendName}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.reg.Register(desc.TypeDef); err != nil {
		return err
	}
	cpHot := make(map[string]bool, len(desc.InletHot))
	for k, v := range desc.InletHot {
		cpHot[k] = v
	}
	desc.InletHot = cpHot
	c.descs[desc.TypeDef.ID] = desc
	return nil
}

// MustRegister calls Register and panics on error.
func (c *Catalog) MustRegister(desc NodeDescriptor) {
	if err := c.Register(desc); err != nil {
		panic(err)
	}
}

// Lookup retrieves a registered NodeDescriptor by TypeID.
func (c *Catalog) Lookup(id nodegraph.TypeID) (NodeDescriptor, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.descs[id]
	return d, ok
}

// Descriptors returns all registered NodeDescriptors sorted deterministically by TypeID.
func (c *Catalog) Descriptors() []NodeDescriptor {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]NodeDescriptor, 0, len(c.descs))
	for _, d := range c.descs {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b NodeDescriptor) int {
		if n := cmp.Compare(a.TypeDef.ID.Namespace, b.TypeDef.ID.Namespace); n != 0 {
			return n
		}
		if n := cmp.Compare(a.TypeDef.ID.Name, b.TypeDef.ID.Name); n != 0 {
			return n
		}
		return cmp.Compare(a.TypeDef.ID.Major, b.TypeDef.ID.Major)
	})
	return out
}

// Registry returns a snapshot nodegraph.Registry containing all TypeDefs in c.
func (c *Catalog) Registry() *nodegraph.Registry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	snap := nodegraph.NewRegistry()
	for _, td := range c.reg.Types() {
		snap.MustRegister(td)
	}
	return snap
}

// Params provides typed read access to a node's validated static parameters
// (with TypeDef defaults already materialized).
type Params struct {
	values map[string]any
}

// NewParams wraps a parameter map (cloning top-level entries).
func NewParams(m map[string]any) Params {
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return Params{values: cp}
}

// Raw returns the raw parameter value for key, if present.
func (p Params) Raw(key string) (any, bool) {
	v, ok := p.values[key]
	return v, ok
}

// String returns key as a string, or fallback if absent or non-string.
func (p Params) String(key, fallback string) string {
	if s, ok := p.values[key].(string); ok {
		return s
	}
	return fallback
}

// Int returns key as an int64, or fallback if absent.
func (p Params) Int(key string, fallback int64) int64 {
	switch x := p.values[key].(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		if math.Trunc(x) == x && x >= math.MinInt64 && x < 9223372036854775808.0 {
			return int64(x)
		}
	}
	return fallback
}

// Float returns key as a float64, or fallback if absent.
func (p Params) Float(key string, fallback float64) float64 {
	switch x := p.values[key].(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	}
	return fallback
}

// Bool returns key as a bool, or fallback if absent.
func (p Params) Bool(key string, fallback bool) bool {
	if b, ok := p.values[key].(bool); ok {
		return b
	}
	return fallback
}

// Duration parses key as a Go duration string, returning fallback if absent or empty.
func (p Params) Duration(key string, fallback time.Duration) (time.Duration, error) {
	s, ok := p.values[key].(string)
	if !ok || s == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	return d, nil
}

// Strings returns key as a copied []string slice, or fallback if absent or empty.
func (p Params) Strings(key string, fallback []string) []string {
	switch raw := p.values[key].(type) {
	case []string:
		if len(raw) == 0 {
			break
		}
		out := make([]string, len(raw))
		copy(out, raw)
		return out
	case []any:
		if len(raw) == 0 {
			break
		}
		out := make([]string, 0, len(raw))
		for _, elem := range raw {
			s, ok := elem.(string)
			if !ok {
				return append([]string(nil), fallback...)
			}
			out = append(out, s)
		}
		return out
	}
	return append([]string(nil), fallback...)
}

// InletState holds the latest Value received on each inlet of a node (both hot
// and cold).
type InletState struct {
	values map[string]Value
}

// NewInletState wraps an inlet Value map (cloning top-level entries).
func NewInletState(m map[string]Value) InletState {
	cp := make(map[string]Value, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return InletState{values: cp}
}

// Get returns the latest Value stored on inlet, if any.
func (s InletState) Get(inlet string) (Value, bool) {
	v, ok := s.values[inlet]
	return v, ok
}

// Emitter publishes typed Values onto a node's declared outlets.
type Emitter interface {
	Emit(ctx context.Context, outlet string, val Value) error
}

// FrameRenderEvent captures a completed frame render from a surface node.
type FrameRenderEvent struct {
	NodeID     string
	Tick       FrameTick
	Document   *Document
	TTY        string
	Frame      *Frame
	RenderMode string
	Fit        string
	Overlay    *CellOverlay
}

// FileHost exposes capability-scoped read-only host filesystem access to a
// single instantiated node. Nodes without matching "fs:<scope>" declarations
// and Policy grants fail closed with ErrCapabilityDenied.
type FileHost interface {
	AuthorizeRead(rawPath string) (string, error)
	OpenRead(rawPath string) (*os.File, string, error)
}

// HostServices exposes capability-scoped I/O and diagnostic hooks to a single
// instantiated node. A node never receives authority granted to sibling nodes.
type HostServices interface {
	FetchHTTP(ctx context.Context, method, rawURL string) (HTTPResponse, error)
	FS() FileHost
	GPU() GPUHost
	Output() io.Writer
	NotifyRender(ev FrameRenderEvent)
	Logf(format string, args ...any)
	NodeHost() NodeHost
}

// NodeInit supplies construction-time configuration and host capabilities to a
// NodeConstructor.
type NodeInit struct {
	ID           string
	Type         nodegraph.TypeID
	Params       Params
	Capabilities []nodegraph.Capability
	Host         HostServices
}

// Node is the base lifecycle interface implemented by all Nebula runtime nodes.
type Node interface {
	Close() error
}

// SourceNode is implemented by autonomous source nodes (such as HTTP pollers
// and timers) that run a supervised background loop until ctx is canceled.
type SourceNode interface {
	Node
	Run(ctx context.Context, out Emitter) error
}

// InputNode is implemented by nodes that react when a hot inlet receives a Value.
type InputNode interface {
	Node
	OnInput(ctx context.Context, inlet string, val Value, state InletState, out Emitter) error
}

// FrameNode is implemented by FrameBound surface and GPU nodes driven by the
// Engine's frame clock whenever hot-inlet state has changed since the last tick.
type FrameNode interface {
	Node
	OnFrame(ctx context.Context, tick FrameTick, state InletState, out Emitter) error
}

// ErrFatalNode wraps an unrecoverable node failure that tears down and isolates
// the failing node while allowing the rest of the graph to keep running.
var ErrFatalNode = errors.New("nebula: fatal node fault")
