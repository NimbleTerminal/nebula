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
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	nodegraph "nimbleterminal.dev/ntnodegraph"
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

// Catalog stores registered NodeDescriptors and reusable graph/* subgraph
// components, exposing a synchronized nodegraph.Registry view for static
// validation, palettes, and LLM/MCP schema inspection.
type Catalog struct {
	mu    sync.RWMutex
	descs map[nodegraph.TypeID]NodeDescriptor
	reg   *nodegraph.Registry
	lib   *nodegraph.Library
}

// NewCatalog creates an empty Nebula node Catalog.
func NewCatalog() *Catalog {
	return &Catalog{
		descs: make(map[nodegraph.TypeID]NodeDescriptor),
		reg:   nodegraph.NewRegistry(),
		lib:   nodegraph.NewLibrary(),
	}
}

// Library returns the Catalog's reusable graph/* component Library.
func (c *Catalog) Library() *nodegraph.Library {
	c.mu.Lock()
	if c.lib == nil {
		c.lib = nodegraph.NewLibrary()
	}
	lib := c.lib
	c.mu.Unlock()
	return lib
}

// Register validates and inserts desc into the Catalog.
func (c *Catalog) Register(desc NodeDescriptor) error {
	if desc.Factory == nil {
		return fmt.Errorf("%w: nil Factory for %q", nodegraph.ErrInvalidTypeDef, desc.TypeDef.ID)
	}
	if desc.TypeDef.ID.Namespace == nodegraph.NamespaceGraph {
		return fmt.Errorf("%w: use RegisterSubgraph for %q", nodegraph.ErrInvalidTypeDef, desc.TypeDef.ID)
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

// RegisterSubgraph validates spec as a reusable graph/* component, stores it
// in c.Library(), and upserts its synthesized TypeDef and execution hints into
// the Catalog. If validation or dependency synthesis fails, the Catalog is left
// unchanged.
func (c *Catalog) RegisterSubgraph(spec *nodegraph.Spec, origin string) (nodegraph.TypeDef, error) {
	if spec == nil {
		return nodegraph.TypeDef{}, fmt.Errorf("%w: nil subgraph spec", nodegraph.ErrInvalidSpec)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lib == nil {
		c.lib = nodegraph.NewLibrary()
	}

	tid, err := spec.ComponentTypeID()
	if err != nil {
		return nodegraph.TypeDef{}, err
	}
	prevEntry, hadPrev := c.lib.Get(tid)

	if _, err := c.lib.Put(spec, origin); err != nil {
		return nodegraph.TypeDef{}, err
	}
	if err := c.syncSubgraphsLocked(); err != nil {
		if hadPrev {
			_, _ = c.lib.Put(prevEntry.Spec, prevEntry.Origin)
		} else {
			c.lib.Delete(tid)
		}
		_ = c.syncSubgraphsLocked()
		return nodegraph.TypeDef{}, err
	}
	def, _ := c.reg.Lookup(tid)
	return def, nil
}

// SubgraphSource pairs a reusable component Spec with its human-readable origin
// (for example "stdlib" or a workspace library file path).
type SubgraphSource struct {
	Spec   *nodegraph.Spec
	Origin string
}

// RegisterSubgraphs atomically validates and registers a batch of reusable
// graph/* components (resolving cross-component dependencies regardless of
// input order). If any component fails validation or creates a cycle, the
// Catalog is restored unchanged.
func (c *Catalog) RegisterSubgraphs(items []SubgraphSource) ([]nodegraph.TypeDef, error) {
	if len(items) == 0 {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lib == nil {
		c.lib = nodegraph.NewLibrary()
	}

	backup := c.lib.Clone()
	seenBatch := make(map[nodegraph.TypeID]string, len(items))
	orderedIDs := make([]nodegraph.TypeID, 0, len(items))

	for _, item := range items {
		if item.Spec == nil {
			c.lib = backup
			return nil, fmt.Errorf("%w: nil subgraph spec", nodegraph.ErrInvalidSpec)
		}
		tid, err := item.Spec.ComponentTypeID()
		if err != nil {
			c.lib = backup
			return nil, err
		}
		if prevOrigin, dup := seenBatch[tid]; dup {
			c.lib = backup
			return nil, fmt.Errorf("%w: duplicate component %q in batch (%q and %q)", nodegraph.ErrDuplicateNodeType, tid, prevOrigin, item.Origin)
		}
		seenBatch[tid] = item.Origin
		if _, err := c.lib.Put(item.Spec, item.Origin); err != nil {
			c.lib = backup
			return nil, err
		}
		orderedIDs = append(orderedIDs, tid)
	}

	if err := c.syncSubgraphsLocked(); err != nil {
		c.lib = backup
		_ = c.syncSubgraphsLocked()
		return nil, err
	}

	defs := make([]nodegraph.TypeDef, 0, len(orderedIDs))
	for _, tid := range orderedIDs {
		if def, ok := c.reg.Lookup(tid); ok {
			defs = append(defs, def)
		}
	}
	return defs, nil
}

// MustRegisterSubgraph calls RegisterSubgraph and panics on error.
func (c *Catalog) MustRegisterSubgraph(spec *nodegraph.Spec, origin string) nodegraph.TypeDef {
	def, err := c.RegisterSubgraph(spec, origin)
	if err != nil {
		panic(err)
	}
	return def
}

// DeleteSubgraph removes id from the Catalog's component Library and Registry,
// failing if another registered component still depends on id.
func (c *Catalog) DeleteSubgraph(id nodegraph.TypeID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lib == nil {
		return nil
	}
	prevEntry, existed := c.lib.Get(id)
	if !existed {
		return nil
	}
	c.lib.Delete(id)
	if err := c.syncSubgraphsLocked(); err != nil {
		_, _ = c.lib.Put(prevEntry.Spec, prevEntry.Origin)
		_ = c.syncSubgraphsLocked()
		return err
	}
	return nil
}

func (c *Catalog) backendProfileLocked() *nodegraph.BackendProfile {
	p := BackendProfile()
	p.CycleBreakingEdge = func(edge nodegraph.EdgeSpec, _, toDef nodegraph.TypeDef) bool {
		desc, ok := c.descs[toDef.ID]
		if !ok {
			return false
		}
		return !desc.IsInletHot(edge.To.Port)
	}
	return p
}

// BackendProfile returns Nebula's BackendProfile bound to c's hot/cold inlet
// rules so static validation permits Max/MSP-style feedback edges into cold
// (state-only) inlets while rejecting synchronous hot-inlet cycles.
func (c *Catalog) BackendProfile() *nodegraph.BackendProfile {
	p := BackendProfile()
	if c == nil {
		return p
	}
	p.CycleBreakingEdge = func(edge nodegraph.EdgeSpec, _, toDef nodegraph.TypeDef) bool {
		desc, ok := c.Lookup(toDef.ID)
		if !ok {
			return false
		}
		return !desc.IsInletHot(edge.To.Port)
	}
	return p
}

func (c *Catalog) syncSubgraphsLocked() error {
	defs, err := c.lib.SyncRegistry(c.reg, nodegraph.ValidateOptions{Backend: c.backendProfileLocked()})
	if err != nil {
		return err
	}
	activeGraphIDs := make(map[nodegraph.TypeID]bool, len(defs))
	for _, def := range defs {
		activeGraphIDs[def.ID] = true
	}
	for id := range c.descs {
		if id.Namespace == nodegraph.NamespaceGraph && !activeGraphIDs[id] {
			delete(c.descs, id)
		}
	}
	// Synthesize execution hints across multiple passes so nested subgraphs see
	// inner component hints cleanly.
	entries := c.lib.List()
	for pass := 0; pass <= len(entries); pass++ {
		for _, entry := range entries {
			def, ok := c.reg.Lookup(entry.ID)
			if !ok {
				continue
			}
			hotInlets, frameBound := synthesizeExecutionHints(
				entry.Spec,
				func(tid nodegraph.TypeID) map[string]bool {
					d, found := c.descs[tid]
					if !found {
						return nil
					}
					hm := make(map[string]bool, len(d.TypeDef.Inlets))
					for _, in := range d.TypeDef.Inlets {
						hm[in.Name] = d.IsInletHot(in.Name)
					}
					return hm
				},
				func(tid nodegraph.TypeID) bool {
					return c.descs[tid].FrameBound
				},
			)
			compID := entry.ID
			c.descs[compID] = NodeDescriptor{
				TypeDef:    def,
				InletHot:   hotInlets,
				FrameBound: frameBound,
				Factory: func(NodeInit) (Node, error) {
					return nil, fmt.Errorf("%w: %s must be flattened before construction", nodegraph.ErrUnresolvedSubgraph, compID)
				},
			}
		}
	}
	return nil
}

func synthesizeExecutionHints(
	comp *nodegraph.Spec,
	hotLookup func(nodegraph.TypeID) map[string]bool,
	frameBoundLookup func(nodegraph.TypeID) bool,
) (hotInlets map[string]bool, frameBound bool) {
	if comp == nil {
		return nil, false
	}
	if frameBoundLookup != nil {
		for _, nid := range comp.SortedNodeIDs() {
			if frameBoundLookup(comp.Nodes[nid].Type) {
				frameBound = true
				break
			}
		}
	}
	if hotLookup != nil && len(comp.Inlets) > 0 {
		hotInlets = make(map[string]bool, len(comp.Inlets))
		for _, ex := range comp.Inlets {
			isHot := false
			for _, t := range ex.ResolvedTargets() {
				node, ok := comp.Nodes[t.Node]
				if !ok {
					continue
				}
				hm := hotLookup(node.Type)
				if hm == nil || hm[t.Port] {
					isHot = true
					break
				}
			}
			hotInlets[ex.Name] = isHot
		}
	}
	return hotInlets, frameBound
}

// BaseRegistry returns a snapshot nodegraph.Registry containing only concrete
// (non-graph/*) node TypeDefs registered in c.
func (c *Catalog) BaseRegistry() *nodegraph.Registry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	snap := nodegraph.NewRegistry()
	for _, td := range c.reg.Types() {
		if td.ID.Namespace == nodegraph.NamespaceGraph {
			continue
		}
		snap.MustRegister(td)
	}
	return snap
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

// SharedRegistry returns the Catalog's live concurrency-safe nodegraph.Registry
// so attached visual editors and MCP servers immediately observe newly
// registered or updated graph/* components.
func (c *Catalog) SharedRegistry() *nodegraph.Registry {
	c.mu.RLock()
	reg := c.reg
	c.mu.RUnlock()
	return reg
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

// CameraWorkerPaths carries trusted host-configured executable paths for
// confined native camera capture helpers (empty strings resolve beside the host
// executable per ntmediabox convention).
type CameraWorkerPaths struct {
	WorkerPath string
	StagePath  string
}

// CameraHost exposes capability-scoped camera device authorization to a single
// instantiated node. Nodes without matching "camera:<scope>" declarations and
// Policy grants fail closed with ErrCapabilityDenied.
type CameraHost interface {
	AuthorizeDevice(rawDevice string) (device string, paths CameraWorkerPaths, err error)
}

// AudioHost exposes capability-scoped audio output/input device authorization
// to a single instantiated node. Nodes without matching "audio:<scope>"
// declarations and Policy grants fail closed with ErrCapabilityDenied.
type AudioHost interface {
	AuthorizeDevice(rawDevice string) (device string, err error)
}

// HostServices exposes capability-scoped I/O and diagnostic hooks to a single
// instantiated node. A node never receives authority granted to sibling nodes.
type HostServices interface {
	FetchHTTP(ctx context.Context, method, rawURL string) (HTTPResponse, error)
	HTTPClient() *http.Client
	FS() FileHost
	Camera() CameraHost
	Audio() AudioHost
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
