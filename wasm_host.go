// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/wasmabi"
)

// Default safety bounds for sandboxed WebAssembly modules.
const (
	// DefaultWASMMaxMemoryPages caps linear memory per WASM instance to 1024
	// 64 KiB pages (64 MiB).
	DefaultWASMMaxMemoryPages uint32 = 1024

	// MaxWASMModuleBytes bounds uncompressed .wasm bytecode size (32 MiB).
	MaxWASMModuleBytes = 32 << 20

	// DefaultWASMCallTimeout bounds a single synchronous WASM entry-point call.
	DefaultWASMCallTimeout = 10 * time.Second
)

// Sentinel errors for WASM hosting and ABI boundaries.
var (
	ErrWASMHostUnavailable = errors.New("nebula: WASM node host unavailable on this target")
	ErrFrameCopyForbidden  = errors.New("nebula: raw CPU frame copy across WASM boundary forbidden; use texture handle")
)

// WASMCallEnv exposes the per-invocation host operations available to a
// single-threaded WASM node during nebula_init, nebula_on_input, or
// nebula_on_frame.
type WASMCallEnv interface {
	ReadInlet(name string) (Value, bool)
	WriteOutlet(ctx context.Context, name string, val Value) error
	GetParamJSON(name string) ([]byte, bool)
	Log(level DiagnosticLevel, msg string)
	FetchHTTP(ctx context.Context, method, rawURL string) (HTTPResponse, error)
}

// WASMModuleConfig describes the WebAssembly module and resource bounds for a
// registered wasm/* node type.
type WASMModuleConfig struct {
	// Name is a diagnostic module identifier (defaults to TypeDef.ID.String()).
	Name string

	// WASMBytes provides raw uncompressed .wasm bytecode directly. When empty,
	// Loader is invoked to obtain the uncompressed .wasm bytecode.
	WASMBytes []byte

	// Loader lazily produces uncompressed .wasm bytecode (for example via
	// DecompressGzipWASM over an embedded .wasm.gz asset).
	Loader func() ([]byte, error)

	// SHA256 optionally pins the expected lowercase hex SHA-256 digest of the
	// uncompressed .wasm bytecode.
	SHA256 string

	// MaxMemoryPages caps WASM linear memory in 64 KiB pages (0 defaults to
	// DefaultWASMMaxMemoryPages = 1024 = 64 MiB).
	MaxMemoryPages uint32

	// CallTimeout bounds each guest entry-point invocation (0 defaults to
	// DefaultWASMCallTimeout = 10s).
	CallTimeout time.Duration
}

// ResolveBytes loads and size-checks the uncompressed .wasm bytecode.
func (c WASMModuleConfig) ResolveBytes() ([]byte, error) {
	raw := c.WASMBytes
	if len(raw) == 0 && c.Loader != nil {
		var err error
		raw, err = c.Loader()
		if err != nil {
			return nil, err
		}
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty WASM bytecode", ErrWASMHostUnavailable)
	}
	if len(raw) > MaxWASMModuleBytes {
		return nil, fmt.Errorf("nebula: WASM module (%d bytes) exceeds %d-byte limit", len(raw), MaxWASMModuleBytes)
	}
	return raw, nil
}

// NodeHost compiles and instantiates sandboxed WebAssembly modules behind a
// runtime-owned seam, keeping Extism and wazero types out of Engine and Catalog.
type NodeHost interface {
	Compile(ctx context.Context, cfg WASMModuleConfig) (WASMCompiledModule, error)
	Close(ctx context.Context) error
}

// WASMCompiledModule represents pre-compiled WebAssembly code ready to spawn
// isolated per-node linear-memory instances.
type WASMCompiledModule interface {
	Instantiate(ctx context.Context, init NodeInit) (WASMInstance, error)
	Close(ctx context.Context) error
}

// WASMInstance is a single-threaded, isolated WebAssembly node instance.
type WASMInstance interface {
	HasExport(name string) bool
	Invoke(ctx context.Context, export string, trigger []byte, env WASMCallEnv) error
	Close(ctx context.Context) error
}

// DecompressGzipWASM gunzips a .wasm.gz byte slice up to MaxWASMModuleBytes.
func DecompressGzipWASM(gz []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, fmt.Errorf("nebula: invalid gzipped WASM asset: %w", err)
	}
	defer func() { _ = zr.Close() }()

	out, err := io.ReadAll(io.LimitReader(zr, MaxWASMModuleBytes+1))
	if err != nil {
		return nil, fmt.Errorf("nebula: decompress WASM asset: %w", err)
	}
	if len(out) > MaxWASMModuleBytes {
		return nil, fmt.Errorf("nebula: uncompressed WASM asset exceeds %d bytes", MaxWASMModuleBytes)
	}
	return out, nil
}

// ValueToWire converts a Nebula runtime Value into a portable wasmabi.WireValue.
//
// Raw CPU frames (frame<format>) are rejected with ErrFrameCopyForbidden; GPU
// textures cross by lightweight handle only.
func ValueToWire(val Value) (wasmabi.WireValue, error) {
	if !val.Valid() {
		return wasmabi.WireValue{}, fmt.Errorf("%w: invalid value %q", ErrInvalidValue, val.Type())
	}
	switch val.typ.Base {
	case nodegraph.BaseFrame:
		return wasmabi.WireValue{}, ErrFrameCopyForbidden

	case nodegraph.BaseBytes:
		cp, _ := val.Bytes()
		return wasmabi.WireValue{Tag: wasmabi.TagBytes, Bytes: cp}, nil

	case nodegraph.BaseString:
		return wasmabi.WireValue{Tag: wasmabi.TagString, Str: val.str}, nil

	case nodegraph.BaseNumber:
		return wasmabi.WireValue{Tag: wasmabi.TagNumber, Num: val.num}, nil

	case nodegraph.BaseBool:
		return wasmabi.WireValue{Tag: wasmabi.TagBool, Bool: val.b}, nil

	case nodegraph.BaseJSON:
		cp, _ := val.JSON()
		return wasmabi.WireValue{Tag: wasmabi.TagJSON, Bytes: cp}, nil

	case nodegraph.BaseTable:
		wt, err := tableToWire(val.tbl)
		if err != nil {
			return wasmabi.WireValue{}, err
		}
		return wasmabi.WireValue{Tag: wasmabi.TagTable, Table: wt}, nil

	case nodegraph.BaseDocument:
		return wasmabi.WireValue{
			Tag:      wasmabi.TagDocument,
			DocTitle: val.doc.Title(),
			DocHTML:  val.doc.HTMLBytes(),
		}, nil

	case nodegraph.BaseTexture:
		if val.tex.Width <= 0 || val.tex.Height <= 0 || val.tex.ID == 0 {
			return wasmabi.WireValue{}, fmt.Errorf("%w: invalid texture handle", ErrInvalidValue)
		}
		return wasmabi.WireValue{
			Tag:       wasmabi.TagTexture,
			TexID:     val.tex.ID,
			TexWidth:  uint32(val.tex.Width),
			TexHeight: uint32(val.tex.Height),
			TexFormat: val.tex.Format,
		}, nil

	case nodegraph.BaseEvent:
		if val.any == nil {
			return wasmabi.WireValue{Tag: wasmabi.TagEvent}, nil
		}
		innerVal, ok := val.any.(Value)
		if !ok {
			return wasmabi.WireValue{Tag: wasmabi.TagEvent}, nil
		}
		nested, err := ValueToWire(innerVal)
		if err != nil {
			return wasmabi.WireValue{}, err
		}
		return wasmabi.WireValue{Tag: wasmabi.TagEvent, EventPayload: &nested}, nil

	default:
		return wasmabi.WireValue{}, fmt.Errorf("%w: unsupported WASM wire type %s", ErrInvalidValue, val.typ)
	}
}

// WireToValue reconstructs an immutable Nebula runtime Value from wv.
func WireToValue(wv wasmabi.WireValue) (Value, error) {
	switch wv.Tag {
	case wasmabi.TagBytes:
		return BytesValue(wv.Bytes), nil
	case wasmabi.TagString:
		return StringValue(wv.Str)
	case wasmabi.TagNumber:
		return NumberValue(wv.Num)
	case wasmabi.TagBool:
		return BoolValue(wv.Bool), nil
	case wasmabi.TagJSON:
		return JSONValue(wv.Bytes)
	case wasmabi.TagTable:
		tbl, err := wireToTable(wv.Table)
		if err != nil {
			return Value{}, err
		}
		return TableValue(tbl)
	case wasmabi.TagDocument:
		doc, err := NewDocument(wv.DocTitle, wv.DocHTML)
		if err != nil {
			return Value{}, err
		}
		return DocumentValue(doc)
	case wasmabi.TagTexture:
		return TextureValue(TextureHandle{
			ID:     wv.TexID,
			Width:  int(wv.TexWidth),
			Height: int(wv.TexHeight),
			Format: wv.TexFormat,
		})
	case wasmabi.TagEvent:
		if wv.EventPayload == nil {
			return BangValue(), nil
		}
		nested, err := WireToValue(*wv.EventPayload)
		if err != nil {
			return Value{}, err
		}
		return EventValue(nested), nil
	default:
		return Value{}, fmt.Errorf("%w: unknown wire tag %d", ErrInvalidValue, wv.Tag)
	}
}

func tableToWire(tbl *Table) (*wasmabi.WireTable, error) {
	if tbl == nil {
		return nil, fmt.Errorf("%w: nil table", ErrInvalidValue)
	}
	cols := tbl.Columns()
	wcols := make([]wasmabi.WireTableColumn, len(cols))
	for i, c := range cols {
		wc := wasmabi.WireTableColumn{
			Name:  c.Name,
			Nulls: c.Nulls,
		}
		switch c.Kind {
		case ColumnString:
			wc.Kind = wasmabi.WireColumnString
			wc.Strings = c.Strings
		case ColumnNumber:
			wc.Kind = wasmabi.WireColumnNumber
			wc.Numbers = c.Numbers
		case ColumnBool:
			wc.Kind = wasmabi.WireColumnBool
			wc.Bools = c.Bools
		case ColumnTime:
			wc.Kind = wasmabi.WireColumnTime
			wc.Times = c.Times
		default:
			return nil, fmt.Errorf("%w: unsupported column kind %q", ErrInvalidValue, c.Kind)
		}
		wcols[i] = wc
	}
	return &wasmabi.WireTable{
		Name:     tbl.Name(),
		Format:   tbl.Format(),
		RowCount: tbl.NumRows(),
		Columns:  wcols,
	}, nil
}

func wireToTable(wt *wasmabi.WireTable) (*Table, error) {
	if wt == nil {
		return nil, fmt.Errorf("%w: nil wire table", ErrInvalidValue)
	}
	cols := make([]Column, len(wt.Columns))
	for i, wc := range wt.Columns {
		c := Column{
			Name:  wc.Name,
			Nulls: wc.Nulls,
		}
		switch wc.Kind {
		case wasmabi.WireColumnString:
			c.Kind = ColumnString
			c.Strings = wc.Strings
		case wasmabi.WireColumnNumber:
			c.Kind = ColumnNumber
			c.Numbers = wc.Numbers
		case wasmabi.WireColumnBool:
			c.Kind = ColumnBool
			c.Bools = wc.Bools
		case wasmabi.WireColumnTime:
			c.Kind = ColumnTime
			c.Times = wc.Times
		default:
			return nil, fmt.Errorf("%w: unknown wire column kind %d", ErrInvalidValue, wc.Kind)
		}
		cols[i] = c
	}
	return NewTable(wt.Name, wt.Format, cols)
}

// WASMNodeOption customizes execution attributes on NewWASMNodeDescriptor.
type WASMNodeOption func(*NodeDescriptor)

// WithWASMInletHot overrides hot/cold inlet configuration for a WASM node.
func WithWASMInletHot(inletHot map[string]bool) WASMNodeOption {
	return func(d *NodeDescriptor) {
		d.InletHot = maps.Clone(inletHot)
	}
}

// WithWASMFrameBound marks a WASM node as frame-bound (invoking nebula_on_frame
// on clock ticks rather than nebula_on_input per message).
func WithWASMFrameBound(frameBound bool) WASMNodeOption {
	return func(d *NodeDescriptor) {
		d.FrameBound = frameBound
	}
}

// NewWASMNodeDescriptor wraps a nodegraph.TypeDef and WASMModuleConfig into a
// standard Nebula NodeDescriptor resolved via HostServices.NodeHost().
func NewWASMNodeDescriptor(
	td nodegraph.TypeDef,
	modCfg WASMModuleConfig,
	opts ...WASMNodeOption,
) NodeDescriptor {
	if modCfg.Name == "" {
		modCfg.Name = td.ID.String()
	}
	if len(td.Backends) == 0 {
		td.Backends = []string{BackendName}
	}

	desc := NodeDescriptor{
		TypeDef: td,
	}
	for _, opt := range opts {
		opt(&desc)
	}

	declaredOutlets := make(map[string]nodegraph.DataType, len(td.Outlets))
	for _, od := range td.Outlets {
		declaredOutlets[od.Name] = od.Type
	}
	frameBound := desc.FrameBound

	desc.Factory = func(init NodeInit) (Node, error) {
		var host NodeHost
		if init.Host != nil {
			host = init.Host.NodeHost()
		}
		if host == nil {
			host = DefaultNodeHost()
		}

		ctx := context.Background()
		compiled, err := host.Compile(ctx, modCfg)
		if err != nil {
			return nil, err
		}

		paramsJSON, err := encodeParamsJSONMap(init.Params)
		if err != nil {
			return nil, err
		}

		inst, err := compiled.Instantiate(ctx, init)
		if err != nil {
			return nil, err
		}

		if frameBound && !inst.HasExport(wasmabi.ExportOnFrame) {
			_ = inst.Close(ctx)
			return nil, fmt.Errorf("WASM module %s is FrameBound but missing export %q", modCfg.Name, wasmabi.ExportOnFrame)
		}
		if !frameBound && len(td.Inlets) > 0 && !inst.HasExport(wasmabi.ExportOnInput) {
			_ = inst.Close(ctx)
			return nil, fmt.Errorf("WASM module %s has inlets but missing export %q", modCfg.Name, wasmabi.ExportOnInput)
		}

		wn := &wasmRuntimeNode{
			id:         init.ID,
			host:       init.Host,
			inst:       inst,
			paramsJSON: paramsJSON,
			outlets:    declaredOutlets,
		}

		if inst.HasExport(wasmabi.ExportInit) {
			initEnv := &wasmCallContext{
				node: wn,
			}
			if err := inst.Invoke(ctx, wasmabi.ExportInit, nil, initEnv); err != nil {
				_ = inst.Close(ctx)
				if errors.Is(err, ErrFatalNode) || errors.Is(err, ErrCapabilityDenied) {
					return nil, err
				}
				return nil, fmt.Errorf("%w: %w", nodegraph.ErrInvalidParam, err)
			}
		}

		return wn, nil
	}
	return desc
}

func encodeParamsJSONMap(p Params) (map[string][]byte, error) {
	if len(p.values) == 0 {
		return nil, nil
	}
	out := make(map[string][]byte, len(p.values))
	for _, k := range slices.Sorted(maps.Keys(p.values)) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(p.values[k]); err != nil {
			return nil, fmt.Errorf("%w: marshal param %q: %w", nodegraph.ErrInvalidParam, k, err)
		}
		out[k] = bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	}
	return out, nil
}

type stagedEmission struct {
	outlet string
	val    Value
}

type wasmRuntimeNode struct {
	id         string
	host       HostServices
	inst       WASMInstance
	paramsJSON map[string][]byte
	outlets    map[string]nodegraph.DataType
}

func (n *wasmRuntimeNode) OnInput(
	ctx context.Context,
	inlet string,
	_ Value,
	state InletState,
	out Emitter,
) error {
	env := &wasmCallContext{
		node:  n,
		state: state,
	}
	if err := n.inst.Invoke(ctx, wasmabi.ExportOnInput, []byte(inlet), env); err != nil {
		return err
	}
	for _, em := range env.staged {
		if err := out.Emit(ctx, em.outlet, em.val); err != nil {
			return err
		}
	}
	return nil
}

func (n *wasmRuntimeNode) OnFrame(
	ctx context.Context,
	tick FrameTick,
	state InletState,
	out Emitter,
) error {
	env := &wasmCallContext{
		node:  n,
		state: state,
	}
	payload := wasmabi.EncodeFrameTick(tick.Seq, tick.At.UnixNano(), tick.Delta.Nanoseconds())
	if err := n.inst.Invoke(ctx, wasmabi.ExportOnFrame, payload, env); err != nil {
		return err
	}
	for _, em := range env.staged {
		if err := out.Emit(ctx, em.outlet, em.val); err != nil {
			return err
		}
	}
	return nil
}

func (n *wasmRuntimeNode) Close() error {
	return n.inst.Close(context.Background())
}

type levelDiagnosticLogger interface {
	LogLevel(level DiagnosticLevel, msg string)
}

type wasmCallContext struct {
	node   *wasmRuntimeNode
	state  InletState
	staged []stagedEmission
}

func (c *wasmCallContext) ReadInlet(name string) (Value, bool) {
	return c.state.Get(name)
}

func (c *wasmCallContext) WriteOutlet(_ context.Context, name string, val Value) error {
	declared, ok := c.node.outlets[name]
	if !ok {
		return fmt.Errorf("node %q: %w: outlet %q", c.node.id, nodegraph.ErrUnknownPort, name)
	}
	if !val.Valid() {
		return fmt.Errorf("node %q outlet %q: %w", c.node.id, name, ErrInvalidValue)
	}
	if !matchesDeclaredOutlet(val.Type(), declared) {
		return fmt.Errorf("node %q outlet %q: %w: emitted %q, declared %q",
			c.node.id, name, ErrInvalidValue, val.Type(), declared)
	}
	c.staged = append(c.staged, stagedEmission{outlet: name, val: val})
	return nil
}

func (c *wasmCallContext) GetParamJSON(name string) ([]byte, bool) {
	raw, ok := c.node.paramsJSON[name]
	return raw, ok
}

func (c *wasmCallContext) Log(level DiagnosticLevel, msg string) {
	if c.node.host == nil {
		return
	}
	if ll, ok := c.node.host.(levelDiagnosticLogger); ok {
		ll.LogLevel(level, msg)
		return
	}
	c.node.host.Logf("[%s] %s", level, msg)
}

func (c *wasmCallContext) FetchHTTP(ctx context.Context, method, rawURL string) (HTTPResponse, error) {
	if c.node.host == nil {
		return HTTPResponse{}, ErrCapabilityDenied
	}
	return c.node.host.FetchHTTP(ctx, method, rawURL)
}
