// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package nebula

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	extism "github.com/extism/go-sdk"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/sys"

	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/wasmabi"
)

var (
	defaultHostOnce sync.Once
	defaultHostInst *ExtismNodeHost
)

// DefaultNodeHost returns the lazily initialized process-wide Extism/wazero
// NodeHost on native targets. Compiled modules are cached by SHA-256 digest and
// memory ceiling so multiple graph nodes share compiled machine code while
// keeping completely isolated linear memories.
func DefaultNodeHost() NodeHost {
	defaultHostOnce.Do(func() {
		defaultHostInst = NewExtismNodeHost()
	})
	return defaultHostInst
}

type wasmCacheKey struct {
	sha256Hex      string
	maxMemoryPages uint32
}

// ExtismNodeHost implements NodeHost on top of the Extism Go SDK and wazero
// (WASI preview 1), exposing the "nebula:host/v1" host module.
type ExtismNodeHost struct {
	mu     sync.Mutex
	closed bool
	cache  map[wasmCacheKey]*extismCompiledModule
}

// NewExtismNodeHost constructs a fresh Extism/wazero NodeHost with its own
// compiled-module cache.
func NewExtismNodeHost() *ExtismNodeHost {
	return &ExtismNodeHost{
		cache: make(map[wasmCacheKey]*extismCompiledModule),
	}
}

// Compile compiles (or returns a cached compilation of) cfg.
func (h *ExtismNodeHost) Compile(ctx context.Context, cfg WASMModuleConfig) (WASMCompiledModule, error) {
	wasmBytes, err := cfg.ResolveBytes()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(wasmBytes)
	sumHex := hex.EncodeToString(sum[:])
	if cfg.SHA256 != "" && !strings.EqualFold(cfg.SHA256, sumHex) {
		return nil, fmt.Errorf("nebula: WASM module %q SHA-256 mismatch: got %s, want %s", cfg.Name, sumHex, cfg.SHA256)
	}

	maxPages := cfg.MaxMemoryPages
	if maxPages == 0 {
		maxPages = DefaultWASMMaxMemoryPages
	}
	callTimeout := cfg.CallTimeout
	if callTimeout <= 0 {
		callTimeout = DefaultWASMCallTimeout
	}

	key := wasmCacheKey{sha256Hex: sumHex, maxMemoryPages: maxPages}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrEngineStopped
	}
	if existing, ok := h.cache[key]; ok {
		h.mu.Unlock()
		return existing.withCallTimeout(callTimeout), nil
	}
	h.mu.Unlock()

	rtCfg := wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(maxPages)

	manifest := extism.Manifest{
		Wasm: []extism.Wasm{
			extism.WasmData{
				Data: wasmBytes,
				Name: "main",
			},
		},
		Memory: &extism.ManifestMemory{
			MaxPages:             maxPages,
			MaxHttpResponseBytes: 0,
			MaxVarBytes:          1 << 20,
		},
		// Deny all built-in Extism network/filesystem access; all host I/O must
		// flow through Nebula's capability-scoped "nebula:host/v1" imports.
		AllowedHosts: nil,
		AllowedPaths: nil,
	}

	compiled, err := extism.NewCompiledPlugin(
		ctx,
		manifest,
		extism.PluginConfig{
			EnableWasi:    true,
			RuntimeConfig: rtCfg,
		},
		buildNebulaHostFunctions(),
	)
	if err != nil {
		return nil, fmt.Errorf("nebula: compile WASM module %q: %w", cfg.Name, err)
	}

	mod := &extismCompiledModule{
		name:        cfg.Name,
		compiled:    compiled,
		callTimeout: callTimeout,
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		_ = compiled.Close(ctx)
		return nil, ErrEngineStopped
	}
	if raced, ok := h.cache[key]; ok {
		_ = compiled.Close(ctx)
		return raced.withCallTimeout(callTimeout), nil
	}
	h.cache[key] = mod
	return mod, nil
}

// Close releases all compiled wazero runtimes cached by h.
func (h *ExtismNodeHost) Close(ctx context.Context) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	mods := make([]*extismCompiledModule, 0, len(h.cache))
	for _, m := range h.cache {
		mods = append(mods, m)
	}
	h.cache = nil
	h.mu.Unlock()

	var firstErr error
	for _, m := range mods {
		if err := m.Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type extismCompiledModule struct {
	name        string
	compiled    *extism.CompiledPlugin
	callTimeout time.Duration
	instMu      sync.Mutex
}

func (m *extismCompiledModule) withCallTimeout(d time.Duration) WASMCompiledModule {
	if d == m.callTimeout {
		return m
	}
	return &timeoutCompiledModuleView{
		base:        m,
		callTimeout: d,
	}
}

func (m *extismCompiledModule) Instantiate(ctx context.Context, init NodeInit) (WASMInstance, error) {
	return m.instantiateWithTimeout(ctx, init, m.callTimeout)
}

func (m *extismCompiledModule) instantiateWithTimeout(
	ctx context.Context,
	init NodeInit,
	callTimeout time.Duration,
) (WASMInstance, error) {
	// Confine WASI preview 1 to an empty virtual FS, empty env/args, and
	// discarded stdio so untrusted WASM modules cannot read host files or emit
	// raw terminal escape sequences directly to stdout/stderr.
	modCfg := wazero.NewModuleConfig().
		WithFSConfig(wazero.NewFSConfig()).
		WithStdout(io.Discard).
		WithStderr(io.Discard)

	m.instMu.Lock()
	plugin, err := m.compiled.Instance(ctx, extism.PluginInstanceConfig{
		ModuleConfig: modCfg,
	})
	m.instMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("nebula: instantiate WASM module %q: %w", m.name, err)
	}

	// Populate immutable Extism config deterministically for optional config_get callers.
	if len(init.Params.values) > 0 {
		cfgMap := make(map[string]string, len(init.Params.values))
		for _, k := range slices.Sorted(maps.Keys(init.Params.values)) {
			if raw, mErr := json.Marshal(init.Params.values[k]); mErr == nil {
				cfgMap[k] = string(raw)
			}
		}
		plugin.Config = cfgMap
	}

	exports := make(map[string]bool, 4)
	for _, exp := range []string{
		wasmabi.ExportInit,
		wasmabi.ExportOnInput,
		wasmabi.ExportOnFrame,
	} {
		if plugin.FunctionExists(exp) {
			exports[exp] = true
		}
	}

	return &extismInstance{
		name:        m.name,
		plugin:      plugin,
		exports:     exports,
		callTimeout: callTimeout,
	}, nil
}

func (m *extismCompiledModule) Close(ctx context.Context) error {
	m.instMu.Lock()
	defer m.instMu.Unlock()
	return m.compiled.Close(ctx)
}

type timeoutCompiledModuleView struct {
	base        *extismCompiledModule
	callTimeout time.Duration
}

func (v *timeoutCompiledModuleView) Instantiate(ctx context.Context, init NodeInit) (WASMInstance, error) {
	return v.base.instantiateWithTimeout(ctx, init, v.callTimeout)
}

func (v *timeoutCompiledModuleView) Close(ctx context.Context) error {
	return v.base.Close(ctx)
}

type activeCallCtxKey struct{}

type activeWASMCall struct {
	env     WASMCallEnv
	hostErr error
}

type extismInstance struct {
	mu          sync.Mutex
	name        string
	plugin      *extism.Plugin
	exports     map[string]bool
	callTimeout time.Duration
	closed      bool
}

func (i *extismInstance) HasExport(name string) bool {
	return i.exports[name]
}

func (i *extismInstance) Invoke(
	ctx context.Context,
	export string,
	trigger []byte,
	env WASMCallEnv,
) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return fmt.Errorf("%w: WASM instance %q is closed", ErrFatalNode, i.name)
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if i.callTimeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, i.callTimeout)
		defer cancel()
	}

	callState := &activeWASMCall{env: env}
	callCtx = context.WithValue(callCtx, activeCallCtxKey{}, callState)

	var (
		rc       uint32
		callErr  error
		trapped  bool
		trapInfo any
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				trapped = true
				trapInfo = r
			}
		}()
		rc, _, callErr = i.plugin.CallWithContext(callCtx, export, trigger)
	}()

	if trapped {
		_ = i.closeLocked(context.Background())
		return fmt.Errorf("%w: WASM host trap in %s.%s: %v", ErrFatalNode, i.name, export, trapInfo)
	}

	// If the caller's own Engine context was canceled during execution, close the
	// interrupted instance and propagate cancellation cleanly.
	if ctx.Err() != nil {
		_ = i.closeLocked(context.Background())
		return ctx.Err()
	}

	// Success.
	if rc == uint32(wasmabi.StatusOK) && callErr == nil && callState.hostErr == nil {
		return nil
	}

	// Clean recoverable guest errors (guest returned normally without WASI
	// proc_exit or WASM trap).
	var exitErr *sys.ExitError
	if !errors.As(callErr, &exitErr) {
		switch int32(rc) {
		case wasmabi.StatusCapabilityDenied:
			if callState.hostErr != nil && errors.Is(callState.hostErr, ErrCapabilityDenied) {
				return callState.hostErr
			}
			if callErr != nil {
				return fmt.Errorf("%w: %v", ErrCapabilityDenied, callErr)
			}
			return ErrCapabilityDenied

		case wasmabi.StatusError, wasmabi.StatusUnknownPort:
			if callState.hostErr != nil {
				return callState.hostErr
			}
			if callErr != nil {
				return callErr
			}
			return fmt.Errorf("WASM guest %s.%s failed with status %d", i.name, export, int32(rc))
		}
	}

	// Any other failure (WASM unreachable/OOM trap rc=1, Go panic proc_exit(2),
	// explicit StatusFatal, or call timeout) leaves linear memory unusable:
	// close the instance and report ErrFatalNode so Engine isolates the node.
	_ = i.closeLocked(context.Background())
	if callErr != nil {
		return fmt.Errorf("%w: WASM %s.%s fault (rc=%d): %w", ErrFatalNode, i.name, export, int32(rc), callErr)
	}
	if callState.hostErr != nil {
		return fmt.Errorf("%w: WASM %s.%s fault: %w", ErrFatalNode, i.name, export, callState.hostErr)
	}
	return fmt.Errorf("%w: WASM %s.%s fault (rc=%d)", ErrFatalNode, i.name, export, int32(rc))
}

func (i *extismInstance) Close(ctx context.Context) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.closeLocked(ctx)
}

func (i *extismInstance) closeLocked(ctx context.Context) error {
	if i.closed {
		return nil
	}
	i.closed = true
	return i.plugin.CloseWithContext(ctx)
}

func buildNebulaHostFunctions() []extism.HostFunction {
	readInletFn := extism.NewHostFunctionWithStack(
		wasmabi.HostFuncReadInlet,
		hostCallbackReadInlet,
		[]extism.ValueType{extism.ValueTypePTR},
		[]extism.ValueType{extism.ValueTypePTR},
	)
	readInletFn.SetNamespace(wasmabi.HostNamespace)

	writeOutletFn := extism.NewHostFunctionWithStack(
		wasmabi.HostFuncWriteOutlet,
		hostCallbackWriteOutlet,
		[]extism.ValueType{extism.ValueTypePTR, extism.ValueTypePTR},
		[]extism.ValueType{extism.ValueTypeI32},
	)
	writeOutletFn.SetNamespace(wasmabi.HostNamespace)

	getParamFn := extism.NewHostFunctionWithStack(
		wasmabi.HostFuncGetParam,
		hostCallbackGetParam,
		[]extism.ValueType{extism.ValueTypePTR},
		[]extism.ValueType{extism.ValueTypePTR},
	)
	getParamFn.SetNamespace(wasmabi.HostNamespace)

	logFn := extism.NewHostFunctionWithStack(
		wasmabi.HostFuncLog,
		hostCallbackLog,
		[]extism.ValueType{extism.ValueTypeI32, extism.ValueTypePTR},
		[]extism.ValueType{},
	)
	logFn.SetNamespace(wasmabi.HostNamespace)

	fetchHTTPFn := extism.NewHostFunctionWithStack(
		wasmabi.HostFuncFetchHTTP,
		hostCallbackFetchHTTP,
		[]extism.ValueType{extism.ValueTypePTR},
		[]extism.ValueType{extism.ValueTypePTR},
	)
	fetchHTTPFn.SetNamespace(wasmabi.HostNamespace)

	return []extism.HostFunction{
		readInletFn,
		writeOutletFn,
		getParamFn,
		logFn,
		fetchHTTPFn,
	}
}

func hostCallbackReadInlet(ctx context.Context, p *extism.CurrentPlugin, stack []uint64) {
	namePtr := stack[0]
	stack[0] = 0
	cs, ok := ctx.Value(activeCallCtxKey{}).(*activeWASMCall)
	if !ok || cs == nil || namePtr == 0 {
		return
	}
	nameBytes, err := readAndFreePluginBytes(ctx, p, namePtr, 1024)
	if err != nil {
		cs.hostErr = err
		return
	}
	val, exists := cs.env.ReadInlet(string(nameBytes))
	if !exists {
		return
	}
	wv, err := ValueToWire(val)
	if err != nil {
		cs.hostErr = err
		return
	}
	encoded, err := wasmabi.EncodeWireValue(wv)
	if err != nil {
		cs.hostErr = err
		return
	}
	outPtr, err := writePluginBytes(ctx, p, encoded)
	if err != nil {
		cs.hostErr = err
		return
	}
	stack[0] = outPtr
}

func hostCallbackWriteOutlet(ctx context.Context, p *extism.CurrentPlugin, stack []uint64) {
	namePtr := stack[0]
	valPtr := stack[1]
	stack[0] = extism.EncodeI32(wasmabi.StatusError)

	cs, ok := ctx.Value(activeCallCtxKey{}).(*activeWASMCall)
	if !ok || cs == nil || namePtr == 0 || valPtr == 0 {
		return
	}
	nameBytes, nameErr := readAndFreePluginBytes(ctx, p, namePtr, 1024)
	valBytes, valErr := readAndFreePluginBytes(ctx, p, valPtr, wasmabi.MaxWireBytes)
	if nameErr != nil {
		cs.hostErr = nameErr
		return
	}
	if valErr != nil {
		cs.hostErr = valErr
		return
	}

	wv, err := wasmabi.DecodeWireValue(valBytes)
	if err != nil {
		cs.hostErr = err
		return
	}
	val, err := WireToValue(wv)
	if err != nil {
		cs.hostErr = err
		return
	}
	if err := cs.env.WriteOutlet(ctx, string(nameBytes), val); err != nil {
		cs.hostErr = err
		if errors.Is(err, nodegraph.ErrUnknownPort) {
			stack[0] = extism.EncodeI32(wasmabi.StatusUnknownPort)
		}
		return
	}
	stack[0] = extism.EncodeI32(wasmabi.StatusOK)
}

func hostCallbackGetParam(ctx context.Context, p *extism.CurrentPlugin, stack []uint64) {
	namePtr := stack[0]
	stack[0] = 0
	cs, ok := ctx.Value(activeCallCtxKey{}).(*activeWASMCall)
	if !ok || cs == nil || namePtr == 0 {
		return
	}
	nameBytes, err := readAndFreePluginBytes(ctx, p, namePtr, 1024)
	if err != nil {
		cs.hostErr = err
		return
	}
	rawJSON, exists := cs.env.GetParamJSON(string(nameBytes))
	if !exists || len(rawJSON) == 0 {
		return
	}
	outPtr, err := writePluginBytes(ctx, p, rawJSON)
	if err != nil {
		cs.hostErr = err
		return
	}
	stack[0] = outPtr
}

func hostCallbackLog(ctx context.Context, p *extism.CurrentPlugin, stack []uint64) {
	rawLevel := extism.DecodeI32(stack[0])
	msgPtr := stack[1]
	cs, ok := ctx.Value(activeCallCtxKey{}).(*activeWASMCall)
	if !ok || cs == nil || msgPtr == 0 {
		return
	}
	msgBytes, err := readAndFreePluginBytes(ctx, p, msgPtr, 16<<10)
	if err != nil {
		cs.hostErr = err
		return
	}
	level := DiagInfo
	switch rawLevel {
	case wasmabi.LogWarn:
		level = DiagWarn
	case wasmabi.LogError:
		level = DiagError
	}
	cs.env.Log(level, strings.TrimSpace(string(msgBytes)))
}

func hostCallbackFetchHTTP(ctx context.Context, p *extism.CurrentPlugin, stack []uint64) {
	reqPtr := stack[0]
	stack[0] = 0
	cs, ok := ctx.Value(activeCallCtxKey{}).(*activeWASMCall)
	if !ok || cs == nil || reqPtr == 0 {
		return
	}
	reqBytes, err := readAndFreePluginBytes(ctx, p, reqPtr, wasmabi.MaxHTTPReqBytes)
	if err != nil {
		cs.hostErr = err
		respBytes := wasmabi.EncodeHTTPError(wasmabi.StatusError, err.Error())
		if outPtr, wErr := writePluginBytes(ctx, p, respBytes); wErr == nil {
			stack[0] = outPtr
		}
		return
	}

	var req wasmabi.HTTPRequestWire
	if err := json.Unmarshal(reqBytes, &req); err != nil {
		cs.hostErr = err
		respBytes := wasmabi.EncodeHTTPError(wasmabi.StatusError, "invalid HTTP request JSON")
		if outPtr, wErr := writePluginBytes(ctx, p, respBytes); wErr == nil {
			stack[0] = outPtr
		}
		return
	}

	resp, err := cs.env.FetchHTTP(ctx, req.Method, req.URL)
	if err != nil {
		cs.hostErr = err
		code := wasmabi.StatusError
		if errors.Is(err, ErrCapabilityDenied) {
			code = wasmabi.StatusCapabilityDenied
		}
		respBytes := wasmabi.EncodeHTTPError(code, err.Error())
		if outPtr, wErr := writePluginBytes(ctx, p, respBytes); wErr == nil {
			stack[0] = outPtr
		}
		return
	}

	encoded, err := wasmabi.EncodeHTTPSuccess(wasmabi.HTTPResponseWire{
		StatusCode:  resp.StatusCode,
		ContentType: resp.ContentType,
		FinalURL:    resp.FinalURL,
		Body:        resp.Body,
	})
	if err != nil {
		cs.hostErr = err
		respBytes := wasmabi.EncodeHTTPError(wasmabi.StatusError, err.Error())
		if outPtr, wErr := writePluginBytes(ctx, p, respBytes); wErr == nil {
			stack[0] = outPtr
		}
		return
	}
	outPtr, err := writePluginBytes(ctx, p, encoded)
	if err != nil {
		cs.hostErr = err
		return
	}
	stack[0] = outPtr
}

func readAndFreePluginBytes(ctx context.Context, p *extism.CurrentPlugin, offset uint64, maxBytes int) ([]byte, error) {
	length, err := p.LengthWithContext(ctx, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = p.FreeWithContext(ctx, offset) }()

	if length > uint64(maxBytes) {
		return nil, fmt.Errorf("nebula: WASM handle length %d exceeds %d-byte limit", length, maxBytes)
	}
	mem := p.Memory()
	if mem == nil {
		return nil, errors.New("nebula: nil Extism memory")
	}
	buf, ok := mem.Read(uint32(offset), uint32(length))
	if !ok {
		return nil, errors.New("nebula: out-of-bounds Extism handle read")
	}
	cp := make([]byte, len(buf))
	copy(cp, buf)
	return cp, nil
}

func writePluginBytes(ctx context.Context, p *extism.CurrentPlugin, data []byte) (uint64, error) {
	if len(data) == 0 {
		return 0, nil
	}
	ptr, err := p.AllocWithContext(ctx, uint64(len(data)))
	if err != nil {
		return 0, err
	}
	mem := p.Memory()
	if mem == nil || !mem.Write(uint32(ptr), data) {
		_ = p.FreeWithContext(ctx, ptr)
		return 0, errors.New("nebula: failed to write Extism handle bytes")
	}
	return ptr, nil
}
